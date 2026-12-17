package show

import (
	"errors"
	"fmt"
	"slices"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type queryPlan struct {
	showRelationNames bool
	Kinds             []schema.GroupVersionKind
	Steps             []orm.Step
	// Parents[i] is the source level of Steps[i]. The target is level i+1.
	Parents  []int
	Visible  []bool
	Anchor   int
	Mapper   meta.RESTMapper
	Mappings map[schema.GroupVersionKind]*meta.RESTMapping
}

func newQueryPlan(mapper meta.RESTMapper, root schema.GroupVersionKind) *queryPlan {
	return &queryPlan{Mapper: mapper, Kinds: []schema.GroupVersionKind{root}, Visible: []bool{true}}
}

func (p *queryPlan) appendPath(parent int, steps []orm.Step) {
	for _, step := range steps {
		p.Parents = append(p.Parents, parent)
		parent = len(p.Kinds)
		p.Steps = append(p.Steps, step)
		p.Kinds = append(p.Kinds, step.Target())
		p.Visible = append(p.Visible, false)
	}
}

func (p *queryPlan) appendLevel(g orm.Graph, parent int, steps []orm.Step, anchor schema.GroupVersionKind) {
	if _, files := p.Mapper.(*orm.FileMapper); files && len(steps) > 1 {
		from := p.Kinds[parent]
		steps = g.WithFileReferences(from, steps, anchor)
	}
	p.appendPath(parent, steps)
	p.Visible[len(p.Visible)-1] = true
}

// Bind a named/selected input to its exact position, including an implicit
// intermediate. If omitted, the input may lead to the first visible kind by
// a unique shortest connector in either direction.
func (p *queryPlan) bindAnchor(g orm.Graph, anchor schema.GroupVersionKind) error {
	for _, visible := range []bool{true, false} {
		bound := false
		for i, kind := range p.Kinds {
			if kind != anchor || p.Visible[i] != visible {
				continue
			}
			// In "pods -> secrets <- pods", the first named Pod level is the
			// selection and the last one contains all related Pods.
			if visible {
				p.Anchor = i
				return nil
			}
			if bound {
				return fmt.Errorf("query anchor %s occurs in multiple hidden steps: name its level in the query", anchor.GroupKind())
			}
			p.Anchor, bound = i, true
		}
		if bound {
			return nil
		}
	}
	first := p.Kinds[0]
	forward := g.ShortestRoutes(anchor, first, orm.ForwardOnly)
	reverse := g.ShortestRoutes(anchor, first, orm.ReverseOnly)
	switch {
	case len(forward) == 0:
		forward = reverse
	case len(reverse) == 0:
	case len(reverse[0]) < len(forward[0]):
		forward = reverse
	case len(reverse[0]) == len(forward[0]):
		forward = append(forward, reverse...)
	}
	steps, err := orm.UniqueQueryRoute(anchor, first, "to", forward, orm.GroupKindName)
	if err != nil {
		return fmt.Errorf("cannot bind query anchor: %w", err)
	}
	prefix := queryPlan{Kinds: []schema.GroupVersionKind{anchor}, Visible: []bool{false}}
	prefix.appendPath(0, steps)
	for i := range p.Parents {
		p.Parents[i] += len(steps)
	}
	p.Parents = append(prefix.Parents, p.Parents...)
	p.Kinds = append(prefix.Kinds[:len(steps)], p.Kinds...)
	p.Visible = append(prefix.Visible[:len(steps)], p.Visible...)
	p.Steps = append(prefix.Steps, p.Steps...)
	p.Anchor = 0
	return nil
}

func (c *Catalog) planQuery(mapper meta.RESTMapper, anchor schema.GroupVersionKind, expression string) (*queryPlan, error) {
	terms, err := parseQuery(expression)
	if err != nil {
		return nil, err
	}
	if mapper == nil {
		return nil, errors.New("missing Kubernetes resource mapper")
	}
	var kinds []schema.GroupVersionKind
	for _, term := range terms {
		kind, err := c.ResolveQueryKind(mapper, term.name)
		if err != nil {
			return nil, fmt.Errorf("query resource %q: %w", term.name, err)
		}
		kinds = append(kinds, kind)
	}
	g := c.Graph(append(slices.Clone(kinds), anchor)...)
	p := newQueryPlan(mapper, kinds[0])
	segments := make([]querySegment, len(terms)-1)
	for i, term := range terms[1:] {
		from, to := kinds[term.parent], kinds[i+1]
		segments[i] = querySegment{from, to, term.direction, g.Routes(from, to, term.direction)}
	}
	if !slices.Contains(kinds, anchor) {
		if err := preferAnchor(g, segments, anchor); err != nil {
			return nil, err
		}
	}
	levels := make([]int, len(terms))
	for i, segment := range segments {
		steps, err := orm.UniqueQueryRoute(segment.from, segment.to, segment.direction.Arrow(), segment.routes, orm.GroupKindName)
		if err != nil {
			return nil, err
		}
		p.appendLevel(g, levels[terms[i+1].parent], steps, anchor)
		levels[i+1] = len(p.Kinds) - 1
	}
	if err := p.bindAnchor(g, anchor); err != nil {
		return nil, err
	}
	if err := p.resolveMappings(c); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *queryPlan) resolveMappings(c *Catalog) error {
	p.Mappings = make(map[schema.GroupVersionKind]*meta.RESTMapping)
	for _, kind := range p.Kinds {
		if p.Mappings[kind] != nil {
			continue
		}
		if c.Virtual[kind] != nil {
			p.Mappings[kind] = c.VirtualMapping(kind)
			continue
		}
		m, err := p.Mapper.RESTMapping(kind.GroupKind(), kind.Version)
		if err != nil {
			return fmt.Errorf("query resource %s: %w", kind, err)
		}
		p.Mappings[kind] = m
	}
	return nil
}
