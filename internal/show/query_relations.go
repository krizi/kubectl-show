package show

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// near is the preceding visible kind when walking away from the selected objects.
// An uninterrupted run of incoming relations puts the reached kind above them.
type inferredLink struct {
	near  schema.GroupVersionKind
	above bool
}

func (s *querySelection) planRelations(c *Catalog, mapper meta.RESTMapper, anchor schema.GroupVersionKind, names []string) error {
	wanted := map[schema.GroupVersionKind]bool{anchor: true}
	var requests []orm.NeighborRequest
	for _, entry := range names {
		resource, id, _ := strings.Cut(entry, "@")
		req := orm.NeighborRequest{ID: id}
		if resource != "" {
			kind, err := c.ResolveQueryKind(mapper, resource)
			if err != nil {
				return fmt.Errorf("--relations resource %q: %w", resource, err)
			}
			req.Kind, wanted[kind] = kind, true
		}
		requests = append(requests, req)
	}
	g := c.Graph(slices.Collect(maps.Keys(wanted))...)
	named, err := g.SelectNamed(anchor, requests)
	if err != nil {
		return err
	}
	s.named = named
	for kind := range named {
		wanted[kind] = true
	}
	kinds := slices.SortedFunc(maps.Keys(wanted), func(a, b schema.GroupVersionKind) int {
		return strings.Compare(a.String(), b.String())
	})
	s.links = make(map[schema.GroupVersionKind]inferredLink)
	for _, kind := range kinds {
		named, exact := s.named[kind]
		if kind == anchor && len(kinds) > 1 && !exact {
			continue
		}
		p := newQueryPlan(mapper, anchor)
		if kind != anchor || exact {
			var routes [][]orm.Step
			if exact {
				routes = [][]orm.Step{{named}}
			} else {
				routes = g.Routes(anchor, kind, orm.EitherDirection)
			}
			steps, err := orm.UniqueQueryRoute(anchor, kind, "to", routes, orm.GroupKindName)
			if err != nil {
				if len(routes) > 1 {
					return fmt.Errorf("%w. Use --query to choose the path", err)
				}
				return err
			}
			if err := s.addRelationPath(p, g, steps, wanted); err != nil {
				return err
			}
		}
		if err := p.resolveMappings(c); err != nil {
			return err
		}
		s.plans = append(s.plans, p)
		if _, files := mapper.(*orm.FileMapper); files {
			if direct := p.fileShortcuts(g); direct != nil {
				s.plans = append(s.plans, direct)
			}
		}
	}
	return nil
}

func (s *querySelection) filterSelectorRows(views map[schema.GroupVersionKind]*tableView) {
	for _, step := range s.named {
		edge := step.Edge
		if view := views[edge.From]; view != nil {
			view.selectorRows = slices.DeleteFunc(view.selectorRows, func(row *orm.Association) bool {
				return row.To == edge.To && !slices.ContainsFunc(edge.Alternatives(), func(v *orm.Association) bool { return v.ID == row.ID })
			})
		}
	}
}

func (s *querySelection) addRelationPath(p *queryPlan, g orm.Graph, steps []orm.Step, wanted map[schema.GroupVersionKind]bool) error {
	anchor := p.Kinds[0]
	near, above, start := anchor, true, 0
	for i, step := range steps {
		kind := step.Target()
		above = above && step.Reverse
		// Split at hidden turns too. Each directed segment can then use the
		// template references declared for its endpoints in a file snapshot.
		turn := i+1 < len(steps) && steps[i+1].Reverse != step.Reverse
		if !wanted[kind] && !turn {
			continue
		}
		p.appendLevel(g, len(p.Kinds)-1, steps[start:i+1], anchor)
		start = i + 1
		if !wanted[kind] {
			p.Visible[len(p.Visible)-1] = false
			continue
		}
		link := inferredLink{near: near, above: above}
		if old, seen := s.links[kind]; seen && old != link {
			return fmt.Errorf("--relations gives %s conflicting positions via %s and %s. Use --query to choose the hierarchy", kind.GroupKind(), old.near.GroupKind(), near.GroupKind())
		}
		s.links[kind] = link
		near = kind
	}
	return nil
}

// Reorient matched rows after walking from the filtered objects. Each selected
// object stays visible even if none of its requested parents exist.
func (s queryNodes) hierarchy(links map[schema.GroupVersionKind]inferredLink) queryNodes {
	var nodes, roots queryNodes
	hasParent := make(map[*queryNode]bool)
	var visit func(*queryNode, queryNodes)
	visit = func(near *queryNode, branch queryNodes) {
		var deeper map[orm.QueryIdentity]*queryNode
		for _, source := range branch.order {
			if near != nil && near.obj.GroupVersionKind() == source.obj.GroupVersionKind() {
				// A named self-reference is one hop. Sharing the canonical target's
				// children here would turn mutual references into a rendering cycle.
				near.children.add(source)
				key := orm.IdentityOf(source.obj)
				near.children.via.Record(key, branch.via[key])
				continue
			}
			node := nodes.add(&queryNode{obj: source.obj, reader: source.reader})
			link := links[node.obj.GroupVersionKind()]
			attach := near != nil
			if attach && link.near != near.obj.GroupVersionKind() {
				// Prefer the real intermediate rows when they reach this same object.
				if deeper == nil {
					deeper = make(map[orm.QueryIdentity]*queryNode)
					branch.indexDescendants(deeper)
				}
				attach = deeper[orm.IdentityOf(node.obj)] == nil
			}
			if attach {
				parent, child := near, node
				via := branch.via[orm.IdentityOf(node.obj)]
				if link.above {
					parent, child = node, near
					via = via.Reversed()
				}
				parent.children.add(child)
				parent.children.via.Record(orm.IdentityOf(child.obj), via)
				hasParent[child] = true
			}
			visit(node, source.children)
		}
	}
	visit(nil, s)
	for _, node := range nodes.order {
		if !hasParent[node] {
			roots.add(node)
		}
	}
	return roots
}

func (s queryNodes) indexDescendants(index map[orm.QueryIdentity]*queryNode) {
	for _, node := range s.order {
		maps.Copy(index, node.children.byID)
		node.children.indexDescendants(index)
	}
}
