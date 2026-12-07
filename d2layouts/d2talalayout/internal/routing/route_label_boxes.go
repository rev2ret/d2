package routing

import (
	"math"

	"github.com/d2lang/d2/d2layouts/d2talalayout/internal/labeling"
	"github.com/d2lang/d2/d2layouts/d2talalayout/internal/layoutgraph"
	"github.com/d2lang/d2/lib/geo"
	"github.com/d2lang/d2/lib/label"
)

// routeLabelBoxes holds the node-label and pre-existing edge-label obstacles of
// one router's searches. Route flavors search concurrently against a shared
// graph that no flavor mutates, so pre-existing label boxes are identical in
// every search of a router. Each search avoids the boxes of every labelled node
// except the edge's endpoints and every pre-existing edge except the edge being
// routed; the per-edge intersection lists below are computed once and filtered
// per search.
type routeLabelBoxes struct {
	includesLabels bool
	nodes          []*layoutgraph.Node
	ownerEdges     []*layoutgraph.Edge
	boxes          []geo.Box
	bounds         []routeLabelBoxBounds
	edgeBoxStart   int
	// edges is the OVG's edge list; spans, indexed like it, locate each
	// edge's hit list (the indices of the boxes segmentIntersectsBox reports
	// for it, in insertion order) in pool once computed.
	edges []*OVGEdge
	spans []routeLabelHitSpan
	pool  []int32
	// other holds hit lists of edges outside the OVG's edge list.
	other map[*OVGEdge][]int32
}

type routeLabelHitSpan struct {
	start int32
	// count is negative until the span is computed.
	count int32
}

// routeLabelBoxBounds are the box extents exactly as segmentIntersectsBox
// computes them, so its first rejection test can run without calling it.
type routeLabelBoxBounds struct {
	left, right, top, bottom float64
	// valid is false for a box without a top-left point, which
	// segmentIntersectsBox never reports.
	valid bool
}

func makeRouteLabelBoxBounds(box geo.Box) routeLabelBoxBounds {
	if box.TopLeft == nil {
		return routeLabelBoxBounds{}
	}
	return routeLabelBoxBounds{
		left:   math.Min(box.TopLeft.X, box.TopLeft.X+box.Width),
		right:  math.Max(box.TopLeft.X, box.TopLeft.X+box.Width),
		top:    math.Min(box.TopLeft.Y, box.TopLeft.Y+box.Height),
		bottom: math.Max(box.TopLeft.Y, box.TopLeft.Y+box.Height),
		valid:  true,
	}
}

func newRouteLabelBoxes(nodes []*layoutgraph.Node, existingEdges []*layoutgraph.Edge, edges []*OVGEdge, guard workBudget) (*routeLabelBoxes, error) {
	return newRouteObstacleBoxes(nodes, existingEdges, edges, true, guard)
}

func newRouteObstacleBoxes(nodes []*layoutgraph.Node, existingEdges []*layoutgraph.Edge, edges []*OVGEdge, includeLabels bool, guard workBudget) (*routeLabelBoxes, error) {
	index := &routeLabelBoxes{includesLabels: includeLabels}
	addBox := func(n *layoutgraph.Node, ownerEdge *layoutgraph.Edge, box geo.Box) {
		index.nodes = append(index.nodes, n)
		index.ownerEdges = append(index.ownerEdges, ownerEdge)
		index.boxes = append(index.boxes, box)
		index.bounds = append(index.bounds, makeRouteLabelBoxBounds(box))
	}
	for _, n := range nodes {
		if guard != nil {
			if err := guard.step(); err != nil {
				return nil, err
			}
		}
		if n == nil || n.IsInvisible {
			continue
		}
		if includeLabels && n.Label != nil && n.Label.Text != "" {
			addBox(n, nil, geo.Box{
				TopLeft: n.LabelTopLeft(n.Label.Position, n.Label.Width, n.Label.Height),
				Width:   n.Label.Width,
				Height:  n.Label.Height,
			})
		}
		if n.HasIconDecoration() && n.Icon.Position.IsOutside() {
			size := n.IconSize(n.Icon.Position)
			addBox(n, nil, geo.Box{
				TopLeft: n.IconTopLeft(n.Icon.Position, size, size),
				Width:   size,
				Height:  size,
			})
		}
	}
	index.edgeBoxStart = len(index.boxes)
	if includeLabels {
		for _, e := range existingEdges {
			if guard != nil {
				if err := guard.step(); err != nil {
					return nil, err
				}
			}
			if e == nil || e.IsInvisible || !hasCompleteEdgeRoute(e) {
				continue
			}
			if e.Label != nil && e.Label.Text != "" && e.Label.Position != label.Unset && e.Label.Width > 0 && e.Label.Height > 0 {
				if tl := e.LabelTopLeft(e.Label.Position, e.Label.Width, e.Label.Height); tl != nil {
					addBox(nil, e, geo.Box{
						TopLeft: tl,
						Width:   e.Label.Width,
						Height:  e.Label.Height,
					})
				}
			}
			if e.SourceArrowheadLabel != nil {
				if pal := labeling.PositionArrowheadLabel(e, false, e.Points); pal != nil && pal.Box.TopLeft != nil {
					addBox(nil, e, pal.Box)
				}
			}
			if e.TargetArrowheadLabel != nil {
				if pal := labeling.PositionArrowheadLabel(e, true, e.Points); pal != nil && pal.Box.TopLeft != nil {
					addBox(nil, e, pal.Box)
				}
			}
		}
	}
	if len(index.boxes) > 0 {
		index.edges = edges
		index.spans = make([]routeLabelHitSpan, len(edges))
		for i := range index.spans {
			index.spans[i].count = -1
		}
	}
	return index, nil
}

func (index *routeLabelBoxes) edgeLabelBoxes() []geo.Box {
	if index == nil || index.edgeBoxStart >= len(index.boxes) {
		return nil
	}
	return index.boxes[index.edgeBoxStart:]
}

func (index *routeLabelBoxes) appliesTo(boxIndex int, gEdge *layoutgraph.Edge) bool {
	if gEdge == nil {
		return true
	}
	if n := index.nodes[boxIndex]; n != nil && (n == gEdge.From || n == gEdge.To) {
		return false
	}
	if owner := index.ownerEdges[boxIndex]; owner != nil && owner == gEdge {
		return false
	}
	return true
}

func (index *routeLabelBoxes) segmentEdgeLabelHitCount(first, second *geo.Point, gEdge *layoutgraph.Edge, guard workBudget) (int, error) {
	if index == nil || first == nil || second == nil || index.edgeBoxStart >= len(index.boxes) {
		return 0, nil
	}
	minX, maxX := math.Min(first.X, second.X), math.Max(first.X, second.X)
	minY, maxY := math.Min(first.Y, second.Y), math.Max(first.Y, second.Y)
	hits := 0
	for i := index.edgeBoxStart; i < len(index.boxes); i++ {
		if guard != nil {
			if err := guard.step(); err != nil {
				return 0, err
			}
		}
		bounds := &index.bounds[i]
		if !bounds.valid || !index.appliesTo(i, gEdge) {
			continue
		}
		if maxX < bounds.left || bounds.right < minX || maxY < bounds.top || bounds.bottom < minY {
			continue
		}
		if segmentIntersectsBox(first, second, &index.boxes[i]) {
			hits++
		}
	}
	return hits, nil
}

// routeIntersectsEdgeLabel reports whether any drawn segment of an OVG route
// [sourceCenter, sourcePort, ..., targetPort, targetCenter] intersects a
// pre-existing edge-label box applicable to gEdge.
func (index *routeLabelBoxes) routeIntersectsEdgeLabel(ovgNodes []*OVGNode, gEdge *layoutgraph.Edge, guard workBudget) (bool, error) {
	if index == nil || index.edgeBoxStart >= len(index.boxes) || len(ovgNodes) < 4 {
		return false, nil
	}
	for i := 1; i+1 < len(ovgNodes)-1; i++ {
		if guard != nil {
			if err := guard.step(); err != nil {
				return false, err
			}
		}
		if ovgNodes[i] == nil || ovgNodes[i+1] == nil {
			continue
		}
		hits, err := index.segmentEdgeLabelHitCount(ovgNodes[i].Point, ovgNodes[i+1].Point, gEdge, guard)
		if err != nil {
			return false, err
		}
		if hits > 0 {
			return true, nil
		}
	}
	return false, nil
}

func (index *routeLabelBoxes) pointsEdgeLabelHitCount(points []*geo.Point, gEdge *layoutgraph.Edge, guard workBudget) (int, error) {
	if index == nil || index.edgeBoxStart >= len(index.boxes) || len(points) < 2 {
		return 0, nil
	}
	total := 0
	for i := 0; i+1 < len(points); i++ {
		if guard != nil {
			if err := guard.step(); err != nil {
				return 0, err
			}
		}
		hits, err := index.segmentEdgeLabelHitCount(points[i], points[i+1], gEdge, guard)
		if err != nil {
			return 0, err
		}
		total += hits
	}
	return total, nil
}

// hitsFor returns the indices of the boxes e intersects according to
// segmentIntersectsBox, along with whether the list had to be computed on this
// call (cache miss) versus served from the per-edge cache. A box failing
// segmentIntersectsBox's own bounding-box rejection, computed from the same
// values, is skipped without the call.
func (index *routeLabelBoxes) hitsFor(e *OVGEdge) ([]int32, bool) {
	if i := int(e.index); i < len(index.edges) && index.edges[i] == e {
		span := &index.spans[i]
		if span.count >= 0 {
			end := span.start + span.count
			return index.pool[span.start:end:end], false
		}
		start := len(index.pool)
		index.pool = index.appendHits(index.pool, e)
		*span = routeLabelHitSpan{start: int32(start), count: int32(len(index.pool) - start)}
		return index.pool[start:len(index.pool):len(index.pool)], true
	}
	if hits, ok := index.other[e]; ok {
		return hits, false
	}
	if index.other == nil {
		index.other = make(map[*OVGEdge][]int32)
	}
	hits := index.appendHits(nil, e)
	index.other[e] = hits
	return hits, true
}

func (index *routeLabelBoxes) appendHits(hits []int32, e *OVGEdge) []int32 {
	first, second := e.From.Point, e.To.Point
	if first == nil || second == nil {
		return hits
	}
	minX, maxX := math.Min(first.X, second.X), math.Max(first.X, second.X)
	minY, maxY := math.Min(first.Y, second.Y), math.Max(first.Y, second.Y)
	for i := range index.boxes {
		bounds := &index.bounds[i]
		if !bounds.valid {
			continue
		}
		if maxX < bounds.left || bounds.right < minX || maxY < bounds.top || bounds.bottom < minY {
			continue
		}
		if segmentIntersectsBox(first, second, &index.boxes[i]) {
			hits = append(hits, int32(i))
		}
	}
	return hits
}
