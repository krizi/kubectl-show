package show

import (
	"fmt"
	"slices"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type querySegment struct {
	from, to  schema.GroupVersionKind
	direction orm.RouteDirection
	routes    [][]orm.Step
}

// Place an omitted selection on one of the arrows. The other segments keep
// their normal routes, so the smallest extra distance minimizes the full path.
func preferAnchor(g orm.Graph, segments []querySegment, anchor schema.GroupVersionKind) error {
	position, extraSteps := -1, 0
	var best [][]orm.Step
	var alternative string
	for i, segment := range segments {
		if len(segment.routes) == 0 {
			return nil // Normal validation reports the disconnected endpoints.
		}
		via := routesThrough(g, segment, anchor)
		if len(via) == 0 {
			continue
		}
		extra := len(via[0]) - len(segment.routes[0])
		switch {
		case position == -1 || extra < extraSteps:
			position, extraSteps = i, extra
			best, alternative = via, ""
		case extra == extraSteps:
			alternative = orm.QueryRouteLabel(segment.from, via[0], orm.GroupKindName)
		}
	}
	if position >= 0 {
		if alternative != "" {
			first := orm.QueryRouteLabel(segments[position].from, best[0], orm.GroupKindName)
			return fmt.Errorf("ambiguous position for selected %s: name its level in %s or %s", orm.GroupKindName(anchor), first, alternative)
		}
		segments[position].routes = best
	}
	return nil
}

// Find up to two shortest loop-free paths through the selection. If the two
// shortest legs intersect, every valid path must avoid that kind on at least
// one side. Rerun those two constrained searches using the same graph rules.
func routesThrough(g orm.Graph, segment querySegment, anchor schema.GroupVersionKind) [][]orm.Step {
	if segment.from == segment.to {
		return nil // Only an explicitly configured self-edge connects repeated endpoints.
	}
	before := map[schema.GroupVersionKind]bool{segment.to: true}
	after := map[schema.GroupVersionKind]bool{segment.from: true}
	bestLength := len(g) - 1 // A simple path visits each kind at most once.
	var found [][]orm.Step
	var search func()
	search = func() {
		prefixes := g.ShortestRoutesAvoiding(segment.from, anchor, segment.direction, before)
		if len(prefixes) == 0 {
			return
		}
		suffixes := g.ShortestRoutesAvoiding(anchor, segment.to, segment.direction, after)
		if len(suffixes) == 0 {
			return
		}
		length := len(prefixes[0]) + len(suffixes[0])
		if length > bestLength || length == bestLength && len(found) == 2 {
			return
		}
		var overlap schema.GroupVersionKind
		for _, prefix := range prefixes {
			used := make(map[schema.GroupVersionKind]bool, len(prefix))
			for _, step := range prefix {
				used[step.Target()] = true
			}
			for _, suffix := range suffixes {
				i := slices.IndexFunc(suffix, func(s orm.Step) bool { return used[s.Target()] })
				if i >= 0 {
					overlap = suffix[i].Target()
					continue
				}
				if length < bestLength {
					bestLength = length
					found = nil
				}
				path := slices.Concat(prefix, suffix)
				if len(found) == 0 || !slices.Equal(found[0], path) {
					found = append(found, path)
				}
				if len(found) == 2 {
					return
				}
			}
		}
		if !overlap.Empty() {
			before[overlap] = true
			search()
			delete(before, overlap)
			after[overlap] = true
			search()
			delete(after, overlap)
		}
	}
	search()
	return found
}
