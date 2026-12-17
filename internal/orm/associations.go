package orm

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
)

func (s *Snapshot) Graph(kinds ...schema.GroupVersionKind) Graph {
	if s.Local == nil {
		return s.Catalog.relationGraph(true, kinds...)
	}
	return s.Catalog.graphForVersions(true, func(source schema.GroupVersionKind, e *Association) bool {
		if len(e.SourceVersions) == 0 {
			return true
		}
		return slices.ContainsFunc(s.objectVersions(source), func(k schema.GroupVersionKind) bool { return e.supportsVersion(k.Version) })
	}, kinds...)
}

func (s *Snapshot) Associations() Graph {
	if s.graph == nil {
		s.graph = s.Graph()
	}
	return s.graph
}

func (e *Association) ormOnly() bool {
	return e.PropertyRef != nil || e.Via == "relationPath" || e.Via == "nodeAffinity" || e.Via == "scopeMembers"
}

func (s *Snapshot) EntityKind(name string) (schema.GroupVersionKind, error) {
	if api, kind, ok := strings.Cut(strings.TrimPrefix(name, "/"), "/"); ok {
		if group, version, k := strings.Cut(kind, "/"); k {
			api, kind = api+"/"+group, version
		}
		gvk, err := (KindSpec{api, kind}).GVK()
		if err != nil {
			return gvk, err
		}
		_, err = s.Mapping(gvk)
		return gvk, err
	}
	if kind, ok := s.Catalog.entityNames[strings.ToLower(name)]; ok {
		return s.Catalog.PreferredVersion(kind), nil
	}
	return s.Catalog.ResolveQueryKind(s.Mapper, name)
}

// Catalog IDs also appear in check policies and reference reports. Expose
// their dash-separated words as a single identifier in the query language.
func AssociationName(id string) string {
	if !strings.Contains(id, "-") {
		return id
	}
	parts := strings.Split(id, "-")
	for i, part := range parts {
		if !IsIdentifier(part) {
			return id
		}
		if i > 0 {
			parts[i] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.Join(parts, "")
}

func AssociationKey(id string) string { return strings.ToLower(AssociationName(id)) }

func (step Step) CatalogName() string {
	if !step.Reverse {
		return step.Edge.ID
	}
	if step.Edge.Inverse != "" {
		return step.Edge.Inverse
	}
	if step.Edge.Children != nil {
		return strings.ToLower(step.Edge.From.Kind)
	}
	return step.Edge.From.Kind + "_" + step.Edge.ID
}

func (step Step) Name() string { return AssociationName(step.CatalogName()) }

func (step Step) MatchesName(name string) bool {
	id := step.CatalogName()
	return strings.EqualFold(id, name) || strings.Contains(id, "-") && strings.EqualFold(AssociationName(id), name)
}

// An offline snapshot can contain different objects at different compatible
// API versions. Live discovery selects a single served version of a resource.
func (s *Snapshot) objectVersions(kind schema.GroupVersionKind) []schema.GroupVersionKind {
	var kinds []schema.GroupVersionKind
	if s.Local != nil {
		base := s.Catalog.DefinitionOf(kind)
		for _, k := range s.Local.Kinds {
			if s.Catalog.DefinitionOf(k) == base {
				kinds = append(kinds, k)
			}
		}
	}
	if len(kinds) == 0 {
		return []schema.GroupVersionKind{kind}
	}
	return kinds
}

func (s *Snapshot) Objects(ctx context.Context, kind schema.GroupVersionKind) ([]*unstructured.Unstructured, error) {
	var result []*unstructured.Unstructured
	for _, k := range s.objectVersions(kind) {
		items, err := s.ObjectsExact(ctx, k)
		if err != nil {
			return nil, err
		}
		result = append(result, items...)
	}
	return result, nil
}

func (s *Snapshot) ObjectsExact(ctx context.Context, k schema.GroupVersionKind) ([]*unstructured.Unstructured, error) {
	v := s.Catalog.Virtual[k]
	if v == nil {
		return s.Selected(ctx, k, s.Namespace, true, metav1.ListOptions{Limit: s.ChunkSize})
	}
	if s.expanding[k] {
		return nil, fmt.Errorf("cyclic virtual entity sources for %s", k)
	}
	if s.expanding == nil {
		s.expanding = make(map[schema.GroupVersionKind]bool)
	}
	s.expanding[k] = true
	defer delete(s.expanding, k)
	owners, err := s.Objects(ctx, s.Catalog.PreferredVersion(v.Parent))
	if err != nil {
		return nil, err
	}
	var items []*unstructured.Unstructured
	for _, owner := range owners {
		children, err := s.VirtualChildren(ctx, owner, v)
		if err != nil {
			return nil, err
		}
		items = append(items, children...)
	}
	for _, edge := range s.TemplateSources(k) {
		owners, err := s.Objects(ctx, s.Catalog.PreferredVersion(edge.From))
		if err != nil {
			return nil, err
		}
		for _, owner := range owners {
			if !edge.supportsVersion(owner.GroupVersionKind().Version) {
				continue
			}
			children, err := s.ormStepExact(ctx, owner, Step{Edge: edge})
			if err != nil {
				return nil, err
			}
			items = append(items, children...)
		}
	}
	return items, nil
}

// A stable order also keeps unchanged virtual queries quiet under watch.
func (s *Snapshot) TemplateSources(kind schema.GroupVersionKind) []*Association {
	var edges []*Association
	for from, relations := range s.Catalog.RelationsByKind {
		if s.Catalog.DefinitionOf(from) != from || s.Local == nil && !s.Catalog.Resources[s.Catalog.PreferredVersion(from)].listable {
			continue
		}
		for _, e := range relations {
			if e.TemplateScope != nil && e.To == kind {
				edges = append(edges, e)
			}
		}
	}
	slices.SortFunc(edges, func(a, b *Association) int {
		if a.From != b.From {
			return strings.Compare(a.From.String(), b.From.String())
		}
		return strings.Compare(a.ID, b.ID)
	})
	return edges
}

func (g Graph) Expand(step Step) ([]Step, error) { return g.expand(step, make(map[*Association]bool)) }

func (g Graph) expand(step Step, visiting map[*Association]bool) ([]Step, error) {
	e := step.Edge
	if e.Via != "relationPath" {
		return []Step{step}, nil
	}
	if visiting[e] {
		return nil, fmt.Errorf("cyclic relationPath %s.%s", e.From.Kind, e.ID)
	}
	visiting[e] = true
	defer delete(visiting, e)
	src := e.From
	var route []Step
	for _, name := range e.Steps {
		choices := g.NamedSteps(src, name)
		if len(choices) != 1 {
			return nil, fmt.Errorf("relationPath %s.%s: %s.%s has %d matches", e.From.Kind, e.ID, src.Kind, name, len(choices))
		}
		path, err := g.expand(choices[0], visiting)
		if err != nil {
			return nil, err
		}
		route = append(route, path...)
		src = choices[0].Target()
	}
	if src != e.To {
		return nil, fmt.Errorf("relationPath %s.%s ends at %s, expected %s", e.From.Kind, e.ID, src, e.To)
	}
	if step.Reverse {
		route = reverseSteps(route)
	}
	return route, nil
}

func (s *Snapshot) followORM(ctx context.Context, src *unstructured.Unstructured, route []Step) ([]*unstructured.Unstructured, error) {
	hops, err := s.WalkAssociation(ctx, []Hop{{Object: src}}, Step{}, route, schema.GroupVersionKind{}, false)
	if err != nil {
		return nil, err
	}
	items := make([]*unstructured.Unstructured, len(hops))
	for i, hop := range hops {
		items[i] = hop.Object
	}
	return items, nil
}

type Hop struct {
	previous, Object *unstructured.Unstructured
}

// A scoped transition (such as HTTPRoute -> selected Gateway listener -> Secret)
// must see how the middle object was reached. Other transitions can collapse all
// paths to the same object before continuing.
func (s *Snapshot) WalkAssociation(ctx context.Context, hops []Hop, incoming Step, route []Step, pinned schema.GroupVersionKind, keepLast bool) ([]Hop, error) {
	for i, step := range route {
		last := i == len(route)-1
		keepParent := last && keepLast || !last && ScopedTransition(step, route[i+1])
		seen := make(map[[2]QueryIdentity]bool)
		var next []Hop
		for _, hop := range hops {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			matches, err := s.ormStepAfter(ctx, hop.previous, incoming, hop.Object, step)
			if err != nil {
				return nil, err
			}
			if !pinned.Empty() && last {
				matches = slices.DeleteFunc(slices.Clone(matches), func(o *unstructured.Unstructured) bool { return o.GroupVersionKind() != pinned })
			}
			if step.ToOne() && len(matches) > 1 {
				return nil, fmt.Errorf("%w: %s.%s returned %d targets", ErrBrokenReferences, Label(hop.Object), step.Name(), len(matches))
			}
			var previous *unstructured.Unstructured
			var parentKey QueryIdentity
			if keepParent {
				previous, parentKey = hop.Object, IdentityOf(hop.Object)
			}
			for _, obj := range matches {
				key := [2]QueryIdentity{parentKey, IdentityOf(obj)}
				if !seen[key] {
					seen[key] = true
					next = append(next, Hop{previous: previous, Object: obj})
				}
			}
		}
		hops, incoming = next, step
	}
	return hops, nil
}

func (s Step) ToOne() bool {
	cardinality := s.Cardinality()
	return cardinality == "one-to-one" || cardinality == "many-to-one"
}

func podAffinity(obj *unstructured.Unstructured) (nodeaffinity.RequiredNodeAffinity, error) {
	var pod corev1.Pod
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &pod); err != nil {
		return nodeaffinity.RequiredNodeAffinity{}, fmt.Errorf("%s: invalid Pod fields: %w", Label(obj), err)
	}
	return nodeaffinity.GetRequiredNodeAffinity(&pod), nil
}

func (s *Snapshot) Step(ctx context.Context, o *unstructured.Unstructured, p Step) ([]*unstructured.Unstructured, error) {
	return s.ormStepAfter(ctx, nil, Step{}, o, p)
}

type edgeVersion struct {
	edge     *Association
	from, to schema.GroupVersionKind
}

// Reader indexes and neighbor caches use the edge pointer as part of their key.
// All objects traversing the same version pair must share the same bound edge.
func (s *Snapshot) VersionedStep(p Step, source, target schema.GroupVersionKind) Step {
	if p.Reverse {
		source, target = target, source
	}
	if p.Edge.From == source && p.Edge.To == target {
		return p
	}
	key := edgeVersion{p.Edge, source, target}
	if s.versionedEdges == nil {
		s.versionedEdges = make(map[edgeVersion]*Association)
	}
	edge := s.versionedEdges[key]
	if edge == nil {
		bound := *p.Edge
		bound.From, bound.To = source, target
		edge = &bound
		s.versionedEdges[key] = edge
	}
	return Step{Edge: edge, Reverse: p.Reverse}
}

func (s *Snapshot) ormStepAfter(ctx context.Context, previous *unstructured.Unstructured, incoming Step, o *unstructured.Unstructured, p Step) ([]*unstructured.Unstructured, error) {
	scoped := previous != nil && ScopedTransition(incoming, p)
	if scoped && s.Local != nil {
		incoming = s.VersionedStep(incoming, previous.GroupVersionKind(), o.GroupVersionKind())
	}
	resolve := func(step Step) ([]*unstructured.Unstructured, error) {
		if scoped {
			return s.RelatedAfter(ctx, previous, incoming, o, step, true)
		}
		return s.ormStepExact(ctx, o, step)
	}
	if s.Local == nil || p.Edge.PropertyRef != nil {
		return resolve(p)
	}
	var matches ObjectMatches
	for _, k := range s.objectVersions(p.Target()) {
		step := s.VersionedStep(p, o.GroupVersionKind(), k)
		if !step.Edge.supportsVersion(step.Edge.From.Version) {
			continue
		}
		items, err := resolve(step)
		if err != nil {
			return nil, err
		}
		matches.Add(items...)
	}
	return matches.Items, nil
}

func (s *Snapshot) ormStepExact(ctx context.Context, o *unstructured.Unstructured, p Step) ([]*unstructured.Unstructured, error) {
	e := p.Edge
	if e.PropertyRef != nil {
		found, _, err := s.byProperty(ctx, o, p)
		return found, err
	}
	if e.Children != nil || e.TemplateScope != nil {
		if p.Reverse {
			row := s.VirtualRows[o]
			if row == nil || row.Parent.GroupVersionKind().GroupKind() != e.From.GroupKind() {
				return nil, nil
			}
			return []*unstructured.Unstructured{row.Parent}, nil
		}
		if e.TemplateScope != nil {
			v := &VirtualResource{Kind: e.To, Parent: e.From, Root: e.From, Scope: e.TemplateScope, name: []string{"name"}}
			return s.VirtualChildren(ctx, o, v)
		}
	}
	if e.Via == "nodeAffinity" {
		candidates, err := s.Selected(ctx, p.Target(), s.Namespace, true, metav1.ListOptions{Limit: s.ChunkSize})
		if err != nil {
			return nil, err
		}
		var result []*unstructured.Unstructured
		var affinity nodeaffinity.RequiredNodeAffinity
		if !p.Reverse {
			affinity, err = podAffinity(o)
			if err != nil {
				return nil, err
			}
		}
		for _, candidate := range candidates {
			node := candidate
			if p.Reverse {
				node = o
				affinity, err = podAffinity(candidate)
				if err != nil {
					return nil, err
				}
			}
			match, err := affinity.Match(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node.GetName(), Labels: node.GetLabels()}})
			if err != nil {
				return nil, err
			}
			if match {
				result = append(result, candidate)
			}
		}
		return result, nil
	}
	return s.Related(ctx, o, p, true)
}

// ValidatePaths checks every declared relationPath against this snapshot.
func (s *Snapshot) ValidatePaths() error {
	g := s.Associations()
	for kind, edges := range s.Catalog.RelationsByKind {
		for _, edge := range edges {
			if edge.Via == "relationPath" {
				if _, err := g.Expand(Step{Edge: edge}); err != nil {
					return fmt.Errorf("%s.%s: %w", kind.Kind, edge.ID, err)
				}
			}
		}
	}
	return nil
}
