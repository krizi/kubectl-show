package show

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Limit automatic lookups to served kinds (or the contents of the file snapshot).
// A virtual kind is available with its backing resource.
func (q *queryReader) overviewGraph(anchors []schema.GroupVersionKind) orm.Graph {
	c := q.catalog
	kinds := make(map[schema.GroupVersionKind]bool)
	if q.Local == nil {
		for _, kind := range c.Preferred {
			kinds[kind] = true
		}
		// A version-qualified starting kind selects the representation used
		// for that resource. The API serves the same objects at both versions.
		for _, kind := range anchors {
			delete(kinds, c.Preferred[kind.GroupKind()])
		}
	} else {
		for _, kind := range q.Local.Kinds {
			kinds[kind] = true
		}
	}
	for _, kind := range anchors {
		kinds[kind] = true
	}
	definitions := make(map[schema.GroupVersionKind]bool)
	for kind := range kinds {
		definitions[c.DefinitionOf(kind)] = true
	}
	for kind, v := range c.Virtual {
		if definitions[c.DefinitionOf(v.Root)] {
			kinds[kind] = true
		}
	}
	g := c.Graph(slices.Collect(maps.Keys(kinds))...)
	// Keep the declaration on each observed arc. Only a match on an ordinary
	// edge may recurse, even when an explicit-only edge reaches the same kind.
	for from, steps := range g {
		if !kinds[from] {
			delete(g, from)
			continue
		}
		var keep []orm.Step
		for _, step := range steps {
			if !kinds[step.Target()] {
				continue
			}
			for _, edge := range step.Edge.Alternatives() {
				keep = append(keep, orm.Step{Edge: edge, Reverse: step.Reverse})
			}
		}
		g[from] = keep
	}
	return g
}

type overviewNode struct {
	obj      *unstructured.Unstructured
	outgoing []overviewArc
	incoming bool
}

type overviewArc struct {
	edge *orm.Association
	to   *overviewNode
}

type overviewArrival struct {
	node, previous *overviewNode
	step           orm.Step
}

type relationOverview struct {
	reader     *queryReader
	graph      orm.Graph
	contextual map[orm.Step]bool
	nodes      map[orm.QueryIdentity]*overviewNode
	order      []*overviewNode
}

func (g *relationOverview) node(obj *unstructured.Unstructured) *overviewNode {
	id := orm.IdentityOf(obj)
	if node := g.nodes[id]; node != nil {
		return node
	}
	node := &overviewNode{obj: obj}
	g.nodes[id] = node
	g.order = append(g.order, node)
	return node
}

// Most objects have the same neighbors however we reach them. A collection
// selection depends on the preceding object, including in a reverse walk.
func (g *relationOverview) visitKey(a overviewArrival) overviewArrival {
	if a.previous != nil {
		scoped, known := g.contextual[a.step]
		if !known {
			scoped = slices.ContainsFunc(g.graph[a.step.Target()], func(s orm.Step) bool { return orm.ScopedTransition(a.step, s) })
			g.contextual[a.step] = scoped
		}
		if scoped {
			return a
		}
	}
	return overviewArrival{node: a.node}
}

func (g *relationOverview) collect(ctx context.Context, maxDepth int) error {
	type visit struct {
		overviewArrival
		scopedOnly bool
	}
	var level []visit
	seen := make(map[overviewArrival]bool)
	// All selected objects have been interned before the first lookup.
	for _, node := range g.order {
		arrival := overviewArrival{node: node}
		seen[arrival] = true
		level = append(level, visit{overviewArrival: arrival})
	}
	type link struct {
		from *overviewNode
		overviewArc
	}
	links := make(map[link]bool)
	for depth := 0; len(level) > 0 && (maxDepth == 0 || depth < maxDepth); depth++ {
		var next []visit
		for _, a := range level {
			if err := ctx.Err(); err != nil {
				return err
			}
			var previous *unstructured.Unstructured
			if a.previous != nil {
				previous = a.previous.obj
			}
			for _, step := range g.graph[a.node.obj.GroupVersionKind()] {
				if a.scopedOnly && !orm.ScopedTransition(a.step, step) {
					continue
				}
				matches, err := g.reader.RelatedAfter(ctx, previous, a.step, a.node.obj, step, false)
				if err != nil {
					return fmt.Errorf("relation from %s %q to %s: %w", a.node.obj.GetKind(), a.node.obj.GetName(), step.Target().GroupKind(), err)
				}
				for _, obj := range matches {
					n := g.node(obj)
					if n == a.node {
						continue
					}
					from, to := a.node, n
					if step.Reverse {
						from, to = to, from
					}
					arc := overviewArc{step.Edge, to}
					k := link{from, arc}
					if !links[k] {
						from.outgoing = append(from.outgoing, arc)
						to.incoming = true
						links[k] = true
					}
					if step.Edge.ExplicitOnly {
						continue
					}
					arrival := overviewArrival{n, a.node, step}
					key := g.visitKey(arrival)
					// Returning to the previous object can supply a new listener
					// selection. Only revisit the transitions that selection changes.
					revisit := n == a.previous
					if revisit && key.previous == nil {
						continue
					}
					if full, exists := seen[key]; !exists || !full && !revisit {
						seen[key] = !revisit
						next = append(next, visit{arrival, revisit})
					}
				}
			}
		}
		level = next
	}
	return nil
}

// Orient rows by the catalog's arrows. Shared targets remain visible under
// each parent. Expand their subtree once per listener context and omit cycles.
func (g *relationOverview) forest(ctx context.Context, views map[schema.GroupVersionKind]*tableView) (queryNodes, error) {
	var roots queryNodes
	for _, n := range g.order {
		if views[n.obj.GroupVersionKind()].needsObject() {
			obj, err := g.reader.WithFields(ctx, n.obj)
			if err != nil {
				return roots, err
			}
			n.obj = obj // an object that disappeared or was replaced drops out
		}
	}
	expanded := make(map[overviewArrival]bool)
	displayed := make(map[*overviewNode]bool)
	path := make(map[*overviewNode]bool)
	var add func(*queryNodes, overviewArrival) error
	add = func(dest *queryNodes, a overviewArrival) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := a.node
		if n.obj == nil || path[n] {
			return nil
		}
		row := dest.add(&queryNode{obj: n.obj, reader: g.reader})
		if a.previous != nil {
			dest.via.Record(orm.IdentityOf(n.obj), g.reader.MatchNames(a.step, a.previous.obj, n.obj))
		}
		displayed[n] = true
		key := g.visitKey(a)
		if expanded[key] {
			return nil
		}
		expanded[key], path[n] = true, true
		defer delete(path, n)
		// The same Gateway can occur under different HTTPRoutes. Intersect
		// the observed arcs with this route's listener before displaying them.
		for _, arc := range n.outgoing {
			if arc.to.obj == nil || path[arc.to] {
				continue
			}
			step := orm.Step{Edge: arc.edge}
			if orm.EntersDomain(a.step, step) {
				peers, err := g.reader.RelatedAfter(ctx, a.previous.obj, a.step, n.obj, step, false)
				if err != nil {
					return err
				}
				if !slices.ContainsFunc(peers, func(p *unstructured.Unstructured) bool { return orm.IdentityOf(p) == orm.IdentityOf(arc.to.obj) }) {
					continue
				}
			} else if orm.ScopedTransition(a.step, step) {
				matches, err := g.reader.RelatedInScope(ctx, a.previous.obj, a.step.Edge, n.obj, arc.edge, arc.to.obj, false)
				if err != nil {
					return err
				}
				if len(matches) == 0 {
					continue
				}
			}
			if err := add(&row.children, overviewArrival{arc.to, n, step}); err != nil {
				return err
			}
		}
		return nil
	}
	for _, n := range g.order {
		if !n.incoming {
			if err := add(&roots, overviewArrival{node: n}); err != nil {
				return roots, err
			}
		}
	}
	// A component consisting of a cycle has no natural root. Prefer the
	// selected objects, which were inserted before any discovered neighbor.
	for _, n := range g.order {
		if !displayed[n] {
			if err := add(&roots, overviewArrival{node: n}); err != nil {
				return roots, err
			}
		}
	}
	return roots, nil
}

// Validate explicit columns and views against reachable kinds before any
// object reads. A possible kind can still have zero matching objects.
func possibleOverviewKinds(g orm.Graph, anchors []schema.GroupVersionKind, maxDepth int) []schema.GroupVersionKind {
	kinds := slices.Clone(anchors)
	level := anchors
	queued := make(map[schema.GroupVersionKind]bool)
	for _, kind := range anchors {
		queued[kind] = true
	}
	for depth := 0; len(level) > 0 && (maxDepth == 0 || depth < maxDepth); depth++ {
		var next []schema.GroupVersionKind
		for _, from := range level {
			for _, step := range g[from] {
				kind := step.Target()
				kinds = append(kinds, kind)
				if !step.Edge.ExplicitOnly && !queued[kind] {
					queued[kind] = true
					next = append(next, kind)
				}
			}
		}
		level = next
	}
	return kinds
}

func overviewLayout(mapper meta.RESTMapper, kinds []schema.GroupVersionKind) *queryPlan {
	p := &queryPlan{Mapper: mapper}
	seen := make(map[schema.GroupVersionKind]bool)
	for _, kind := range kinds {
		if !seen[kind] {
			seen[kind] = true
			p.Kinds = append(p.Kinds, kind)
			p.Visible = append(p.Visible, true)
		}
	}
	return p
}

func (o *Options) showAllRelations(ctx context.Context, w io.Writer, base *queryReader, selections []*querySelection) error {
	var anchorKinds []schema.GroupVersionKind
	for _, s := range selections {
		anchorKinds = append(anchorKinds, s.targets[0].mapping.GroupVersionKind)
	}
	graph := base.overviewGraph(anchorKinds)
	fields := displaySelections(o.Views, o.Columns)
	if len(fields) > 0 {
		possible := overviewLayout(base.Mapper, possibleOverviewKinds(graph, anchorKinds, o.MaxDepth))
		if _, err := base.catalog.queryTables(possible, fields); err != nil {
			return err
		}
	}
	byScope := make(map[string]*relationOverview)
	var overviews []*relationOverview
	for _, s := range selections {
		g := byScope[s.scope]
		if g == nil {
			g = &relationOverview{
				reader: base.forNamespace(s.scope, nil), graph: graph,
				nodes: make(map[orm.QueryIdentity]*overviewNode), contextual: make(map[orm.Step]bool),
			}
			g.reader.AllowMissingSources = true
			if o.ShowRelationNames {
				g.reader.SelectorLocations = make(map[orm.SelectorLink][]string)
			}
			byScope[s.scope] = g
			overviews = append(overviews, g)
		}
		kind := s.targets[0].mapping.GroupVersionKind
		full := slices.ContainsFunc(graph[kind], func(step orm.Step) bool { return !step.Reverse && !step.Edge.MetadataOnly })
		objects, err := o.queryAnchors(ctx, g.reader, s, full)
		if err != nil {
			return err
		}
		for _, obj := range objects {
			g.node(obj)
		}
	}
	visible := slices.Clone(anchorKinds)
	for _, g := range overviews {
		if err := g.collect(ctx, o.MaxDepth); err != nil {
			return err
		}
		for _, n := range g.order {
			visible = append(visible, n.obj.GroupVersionKind())
		}
	}
	// Use only actual row kinds for headers, even if a valid selection has no matches.
	layout := overviewLayout(base.Mapper, visible)
	layout.showRelationNames = o.ShowRelationNames
	views, err := base.catalog.buildQueryTables(layout, fields, false)
	if err != nil {
		return err
	}
	var roots queryNodes
	for _, g := range overviews {
		if g.reader.SelectorLocations == nil && usesSelectorRows(views) {
			// The concrete arcs are sufficient to reuse this view's selector rows.
			g.reader.SelectorLocations = make(map[orm.SelectorLink][]string)
		}
		tree, err := g.forest(ctx, views)
		if err != nil {
			return err
		}
		roots.merge(tree)
	}
	return writeQuery(ctx, w, &roots, views, o.tableOptions(w), base.metrics)
}
