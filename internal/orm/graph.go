package orm

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type Step struct {
	Edge    *Association
	Reverse bool
}

func (s Step) reversed() Step {
	s.Reverse = !s.Reverse
	return s
}

func (s Step) Target() schema.GroupVersionKind {
	if s.Reverse {
		return s.Edge.From
	}
	return s.Edge.To
}

// Use the same discovery mapper as kubectl. A group-qualified resource can
// contain two or more dots, so try resource.version.group and resource.group.
func (c *Catalog) ResolveQueryKind(mapper meta.RESTMapper, resource string) (schema.GroupVersionKind, error) {
	if local, ok := mapper.(*FileMapper); ok {
		return local.Index.Resolve(resource)
	}
	if kind, err := c.VirtualKind(resource); !kind.Empty() || err != nil {
		return kind, err
	}
	fullKind, groupKind := schema.ParseKindArg(resource)
	// A copied Kind.version.group names an exact catalog type. A different
	// resource in that group may have the lowercased Kind as its API name.
	exact := schema.GroupVersion{Version: groupKind.Group}.WithKind(groupKind.Kind)
	if fullKind != nil {
		exact = *fullKind
	}
	if exact.Version != "" && c.RelationsByKind.hasKind(exact) {
		m, err := mapper.RESTMapping(exact.GroupKind(), exact.Version)
		if err != nil {
			return schema.GroupVersionKind{}, err
		}
		return m.GroupVersionKind, nil
	}
	full, partial := schema.ParseResourceArg(strings.ToLower(resource))
	if full != nil {
		kind, err := mapper.KindFor(*full)
		if err == nil || !meta.IsNoMatchError(err) {
			return kind, err
		}
	}
	kind, err := mapper.KindFor(partial.WithVersion(""))
	if err == nil || !meta.IsNoMatchError(err) {
		return kind, err
	}
	// A CRD may use resource and singular names unrelated to its Kind.
	if fullKind != nil {
		if m, err := mapper.RESTMapping(fullKind.GroupKind(), fullKind.Version); err == nil {
			return mapper.KindFor(m.Resource)
		}
	}
	// RESTMapping expects a concrete API group for a Kind. A short Kind
	// without a matching singular resource name can use its catalog declaration.
	if groupKind.Group == "" {
		matched := false
		for declared := range c.RelationsByKind {
			if !strings.EqualFold(declared.Kind, groupKind.Kind) {
				continue
			}
			if matched && groupKind != declared.GroupKind() {
				return schema.GroupVersionKind{}, fmt.Errorf("ambiguous kind %q: specify its API group", resource)
			}
			groupKind, matched = declared.GroupKind(), true
		}
	}
	m, err := mapper.RESTMapping(groupKind)
	if err != nil {
		return schema.GroupVersionKind{}, err
	}
	return mapper.KindFor(m.Resource)
}

// The graph contains both traversal directions, while each arrow in the
// expression can only cross relations declared in its requested direction.
type Graph map[schema.GroupVersionKind][]Step

func (rels RelationCatalog) Graph(extraKinds ...schema.GroupVersionKind) Graph {
	return rels.GraphWithSubresources(nil, extraKinds...)
}

func (rels RelationCatalog) GraphWithSubresources(has func(schema.GroupVersionKind, string) bool, extraKinds ...schema.GroupVersionKind) Graph {
	g := make(Graph)
	for _, kind := range extraKinds {
		g[kind] = nil
	}
	for kind, edges := range rels {
		g[kind] = nil
		for _, edge := range edges {
			if !edge.AnyTarget {
				g[edge.To] = nil
			}
		}
	}
	for from, edges := range rels {
		targets := make(map[schema.GroupVersionKind][]*Association)
		for _, e := range edges {
			if !e.AnyTarget {
				targets[e.To] = append(targets[e.To], e)
				continue
			}
			for kind := range g {
				if kind.Group == VirtualGroup || slices.Contains(e.ExcludeGroups, kind.Group) ||
					(len(e.MatchKinds) > 0 && !slices.Contains(e.MatchKinds, TargetGroupKind{Group: kind.Group, Kind: kind.Kind})) ||
					(e.Subresource != "" && (has == nil || !has(kind, e.Subresource))) {
					continue
				}
				edge := *e
				edge.To = kind
				targets[kind] = append(targets[kind], &edge)
			}
		}
		for to, parallel := range targets {
			e := unionEdges(from, to, parallel)
			if len(parallel) > 1 && !e.ExplicitOnly {
				var implicit []*Association
				for _, variant := range parallel {
					if !variant.ExplicitOnly {
						implicit = append(implicit, variant)
					}
				}
				if len(implicit) != len(parallel) {
					e.implicit = unionEdges(from, to, implicit)
				}
			}
			g[e.From] = append(g[e.From], Step{Edge: e})
			g[e.To] = append(g[e.To], Step{Edge: e, Reverse: true})
		}
	}
	for _, steps := range g {
		sort.Slice(steps, func(i, j int) bool {
			a, b := steps[i], steps[j]
			if a.Reverse != b.Reverse {
				return !a.Reverse
			}
			if a.Target() == b.Target() {
				return a.Edge.ID < b.Edge.ID
			}
			return a.Target().String() < b.Target().String()
		})
	}
	return g
}

func unionEdges(from, to schema.GroupVersionKind, edges []*Association) *Association {
	if len(edges) == 1 {
		return edges[0]
	}
	union := &Association{From: from, To: to, Variants: edges, MetadataOnly: true, ExplicitOnly: true, AnyTarget: true}
	for _, edge := range edges {
		union.MetadataOnly = union.MetadataOnly && edge.MetadataOnly
		union.ExplicitOnly = union.ExplicitOnly && edge.ExplicitOnly
		union.AnyTarget = union.AnyTarget && edge.AnyTarget
	}
	return union
}

func (g Graph) Routes(from, to schema.GroupVersionKind, direction RouteDirection) [][]Step {
	// A directed, declared dependency takes precedence over a context-only
	// shortcut such as two objects sharing a namespace or a Pod template.
	// A fully named direct step can also include its explicitly selectable variants.
	var direct [][]Step
	for _, step := range g[from] {
		if step.Target() != to || direction == ForwardOnly && step.Reverse || direction == ReverseOnly && !step.Reverse {
			continue
		}
		if !step.Edge.ExplicitOnly {
			// Graph neighbors are ordered forward first when both directions exist.
			return [][]Step{{step}}
		}
		if direct == nil || direct[0][0].Edge.AnyTarget && !step.Edge.AnyTarget {
			direct = [][]Step{{step}}
		}
	}
	if direction != EitherDirection {
		if ordinary := g.ShortestRoutes(from, to, direction); len(ordinary) > 0 {
			return ordinary
		}
		return direct
	}
	var directed [][]Step
	for _, d := range []RouteDirection{ForwardOnly, ReverseOnly} {
		candidates := g.ShortestRoutes(from, to, d)
		if len(candidates) == 0 {
			continue
		}
		if len(directed) == 0 || len(candidates[0]) < len(directed[0]) {
			directed = candidates
		} else if len(candidates[0]) == len(directed[0]) {
			directed = append(directed, candidates...)
		}
	}
	if direct != nil && !direct[0][0].Edge.AnyTarget {
		if len(directed) > 0 {
			return directed
		}
		return direct
	}
	mixed := g.ShortestRoutes(from, to, EitherDirection)
	if len(directed) != 0 && (len(mixed) == 0 || len(mixed[0]) == len(directed[0])) {
		return directed
	}
	if len(mixed) == 0 {
		return direct
	}
	return mixed
}

// Two shortest routes suffice to report ambiguity. Keep at most two visits
// per kind at its minimum distance, even for a graph with cycles or diamonds.
func (g Graph) ShortestRoutes(from, to schema.GroupVersionKind, direction RouteDirection) [][]Step {
	return g.ShortestRoutesAvoiding(from, to, direction, nil)
}

func (g Graph) ShortestRoutesAvoiding(from, to schema.GroupVersionKind, direction RouteDirection, excluded map[schema.GroupVersionKind]bool) [][]Step {
	type route struct {
		kind  schema.GroupVersionKind
		steps []Step
	}
	queue := []route{{kind: from}}
	distance := map[schema.GroupVersionKind]int{from: 0}
	visits := map[schema.GroupVersionKind]int{from: 1}
	var results [][]Step
	for head := 0; head < len(queue); head++ {
		current := queue[head]
		length := len(current.steps) + 1
		if len(results) > 0 && length > len(results[0]) {
			break
		}
		for _, step := range g[current.kind] {
			if direction == ForwardOnly && step.Reverse || direction == ReverseOnly && !step.Reverse {
				continue
			}
			next := step.Target()
			if step.Edge.ExplicitOnly || excluded[next] || from.Group != VirtualGroup && to.Group != VirtualGroup && next.Group == VirtualGroup {
				continue
			}
			if step.Edge.implicit != nil {
				step.Edge = step.Edge.implicit
			}
			if next == to && (from != to || length == 1) {
				results = append(results, append(slices.Clone(current.steps), step))
				if len(results) == 2 {
					return results
				}
				continue
			}
			if depth, seen := distance[next]; seen && (length > depth || visits[next] >= 2) {
				continue
			}
			distance[next] = length
			visits[next]++
			queue = append(queue, route{next, append(slices.Clone(current.steps), step)})
		}
	}
	return results
}

type RouteDirection int

const (
	ForwardOnly RouteDirection = iota
	ReverseOnly
	EitherDirection
)

func (d RouteDirection) Arrow() string {
	if d == ReverseOnly {
		return "<-"
	}
	return "->"
}

func GroupKindName(kind schema.GroupVersionKind) string { return kind.GroupKind().String() }

func QueryRouteLabel(first schema.GroupVersionKind, steps []Step, name func(schema.GroupVersionKind) string) string {
	var label strings.Builder
	label.WriteString(name(first))
	for _, step := range steps {
		if step.Reverse {
			label.WriteString(" <- ")
		} else {
			label.WriteString(" -> ")
		}
		label.WriteString(name(step.Target()))
	}
	return label.String()
}

func UniqueQueryRoute(from, to schema.GroupVersionKind, arrow string, candidates [][]Step, name func(schema.GroupVersionKind) string) ([]Step, error) {
	switch len(candidates) {
	case 0:
		return nil, fmt.Errorf("no relation path for %s %s %s", name(from), arrow, name(to))
	case 1:
		return candidates[0], nil
	}
	return nil, fmt.Errorf("ambiguous relation path for %s %s %s: %s or %s", name(from), arrow, name(to),
		QueryRouteLabel(from, candidates[0], name), QueryRouteLabel(from, candidates[1], name))
}

type NeighborRequest struct {
	Kind schema.GroupVersionKind
	ID   string
}

// Restrict the first hop so that paths continuing through a named neighbor
// respect the same selection. A bare kind includes all relations to that kind.
func (g Graph) SelectNamed(anchor schema.GroupVersionKind, requests []NeighborRequest) (map[schema.GroupVersionKind]Step, error) {
	unfiltered := make(map[schema.GroupVersionKind]bool)
	choices := make(map[schema.GroupVersionKind]map[Step]bool)
	for _, req := range requests {
		if req.ID == "" {
			unfiltered[req.Kind] = true
			continue
		}
		match, err := g.namedNeighbor(anchor, req.Kind, req.ID)
		if err != nil {
			return nil, err
		}
		kind := match.Target()
		if choices[kind] == nil {
			choices[kind] = make(map[Step]bool)
		}
		choices[kind][match] = true
	}
	if len(choices) == 0 {
		return nil, nil
	}
	named := make(map[schema.GroupVersionKind]Step)
	var neighbors []Step
	for _, step := range g[anchor] {
		kind := step.Target()
		selected := choices[kind]
		if selected == nil || unfiltered[kind] {
			neighbors = append(neighbors, step)
			continue
		}
		var variants []*Association
		for _, edge := range step.Edge.Alternatives() {
			if selected[Step{Edge: edge, Reverse: step.Reverse}] {
				variants = append(variants, edge)
			}
		}
		if len(variants) == 0 {
			continue
		}
		if _, exists := named[kind]; exists {
			return nil, fmt.Errorf("--relations: named connections to %s have opposite directions", kind.Kind)
		}
		edge := *unionEdges(step.Edge.From, step.Edge.To, variants)
		edge.namedSelection = true
		step.Edge = &edge
		neighbors = append(neighbors, step)
		named[kind] = step
	}
	g[anchor] = neighbors
	return named, nil
}

func (g Graph) namedNeighbor(anchor, target schema.GroupVersionKind, id string) (Step, error) {
	var match Step
	for _, step := range g[anchor] {
		if !target.Empty() && target != step.Target() {
			continue
		}
		for _, edge := range step.Edge.Alternatives() {
			if edge.ID != id {
				continue
			}
			// A self-reference appears twice in the graph. Its name selects the declaration.
			if match.Edge == edge && edge.From == edge.To {
				continue
			}
			if match.Edge != nil {
				if target.Empty() {
					return Step{}, fmt.Errorf("--relations: ambiguous @%s from %s; qualify the neighbor as kind@%s (see kubectl orm relations %s)", id, anchor.Kind, id, anchor.Kind)
				}
				return Step{}, fmt.Errorf("--relations: both directions between %s and %s declare %q; use --query to choose a direction", anchor.Kind, target.Kind, id)
			}
			match = Step{Edge: edge, Reverse: step.Reverse}
		}
	}
	if match.Edge == nil {
		return match, fmt.Errorf("--relations: no direct relation %q from %s for this selection (see kubectl orm relations %s)", id, anchor.Kind, anchor.Kind)
	}
	return match, nil
}
