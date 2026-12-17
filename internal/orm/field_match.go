package orm

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type fieldPairSpec struct {
	Source  string  `yaml:"source"`
	Target  string  `yaml:"target"`
	Default *string `yaml:"default"`
}

// A shared parent can determine the namespace and membership of both ends
// of a reference, even when the reference itself contains only a name.
type relationDomainSpec struct {
	Resource        KindSpec `yaml:"resource"`
	Sources         string   `yaml:"sources"`
	Targets         string   `yaml:"targets"`
	FirstBy         string   `yaml:"firstBy"`
	OfflineFallback string   `yaml:"offlineFallback"`
}

type fieldPair struct {
	source   SelectorPath
	target   []string
	fallback *string
}

type fieldMatch struct {
	pairs   []fieldPair
	Domain  *relationDomainSpec
	parent  schema.GroupVersionKind
	firstBy []string
}

// A path through a member of two domains must keep the domain it arrived from.
func EntersDomain(member, joined Step) bool {
	if member.Edge == nil || joined.Edge == nil || member.Reverse {
		return false
	}
	for _, edge := range joined.Edge.Alternatives() {
		m := edge.FieldMatch
		if m == nil || m.Domain == nil || member.Edge.From.GroupKind() != m.parent.GroupKind() {
			continue
		}
		id := m.Domain.Sources
		if joined.Reverse {
			id = m.Domain.Targets
		}
		if slices.ContainsFunc(member.Edge.Alternatives(), func(e *Association) bool { return e.ID == id }) {
			return true
		}
	}
	return false
}

func compileFieldMatch(specs []fieldPairSpec, domain *relationDomainSpec) (*fieldMatch, error) {
	if len(specs) == 0 {
		return nil, fmt.Errorf("fieldMatch requires at least one pair of fields")
	}
	m := &fieldMatch{Domain: domain}
	for _, spec := range specs {
		source, err := CompileSelectorPath("match", spec.Source)
		if err != nil || spec.Source == "" {
			return nil, fmt.Errorf("invalid match source %q", spec.Source)
		}
		target, err := staticFieldPath(spec.Target)
		if err != nil || len(target) == 0 {
			return nil, fmt.Errorf("invalid match target %q", spec.Target)
		}
		m.pairs = append(m.pairs, fieldPair{source, target, spec.Default})
	}
	if domain != nil {
		parent, err := domain.Resource.GVK()
		if err != nil || domain.Targets == "" {
			return nil, fmt.Errorf("within requires a parent resource and its targets relation ID")
		}
		m.parent = parent
		if domain.OfflineFallback != "" && domain.OfflineFallback != "sameNamespace" {
			return nil, fmt.Errorf("within.offlineFallback must be sameNamespace when set")
		}
		if domain.FirstBy != "" {
			m.firstBy, err = staticFieldPath(domain.FirstBy)
			if err != nil || len(m.firstBy) == 0 {
				return nil, fmt.Errorf("invalid within.firstBy %q", domain.FirstBy)
			}
		}
	}
	return m, nil
}

func (m *fieldMatch) sourceValues(source *unstructured.Unstructured) ([][]string, error) {
	var values [][]string
	for _, pair := range m.pairs {
		positions, err := pair.source.positions(source.Object)
		if err != nil {
			return nil, err
		}
		var choices []string
		for _, pos := range positions {
			value, ok := pos.raw.(string)
			if !ok {
				return nil, fmt.Errorf("fieldMatch on %s %q requires string source values", source.GetKind(), source.GetName())
			}
			choices = append(choices, value)
		}
		if len(choices) == 0 && pair.fallback != nil {
			choices = append(choices, *pair.fallback)
		}
		if len(choices) == 0 {
			return nil, nil
		}
		values = append(values, choices)
	}
	return values, nil
}

func (m *fieldMatch) matches(values [][]string, target *unstructured.Unstructured) bool {
	if len(values) == 0 {
		return false
	}
	for i, pair := range m.pairs {
		raw := FieldAt(target.Object, pair.target)
		value, ok := raw.(string)
		if raw == nil && pair.fallback != nil {
			value, ok = *pair.fallback, true
		}
		if !ok || !slices.Contains(values[i], value) {
			return false
		}
	}
	return true
}

// Reuse the paged object lists. Evaluate the same field and namespace
// conditions in both directions, including for an unqualified reverse query.
func (q *Reader) relatedByFields(ctx context.Context, obj *unstructured.Unstructured, step Step, parent *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	edge, m := step.Edge, step.Edge.FieldMatch
	obj, err := q.WithFields(ctx, obj)
	if err != nil || obj == nil {
		return nil, err
	}
	var values [][]string
	if !step.Reverse {
		values, err = m.sourceValues(obj)
		if err != nil || len(values) == 0 {
			return nil, err
		}
	}
	var candidates []*unstructured.Unstructured
	if m.Domain != nil {
		candidates, err = q.domainCandidates(ctx, obj, step, parent)
	} else {
		names := []string{obj.GetNamespace()}
		if !step.Reverse {
			names, err = q.targetNamespaces(ctx, obj, edge)
		} else if edge.Namespaces != nil {
			names = []string{metav1.NamespaceAll}
		}
		if err != nil {
			return nil, err
		}
		candidates, err = q.fieldCandidates(ctx, step, names, values)
	}
	if err != nil {
		return nil, err
	}
	var result []*unstructured.Unstructured
	for _, candidate := range candidates {
		target := candidate
		if step.Reverse {
			target = obj
			if edge.Namespaces != nil && target.GetNamespace() != "" {
				names, err := q.targetNamespaces(ctx, candidate, edge)
				if err != nil {
					return nil, err
				}
				if !slices.Contains(names, "") && !slices.Contains(names, target.GetNamespace()) {
					continue
				}
			}
			values, err = m.sourceValues(candidate)
			if err != nil {
				return nil, err
			}
		}
		if m.matches(values, target) {
			result = append(result, candidate)
		}
	}
	return result, nil
}

func (q *Reader) fieldCandidates(ctx context.Context, step Step, namespaces []string, values [][]string) ([]*unstructured.Unstructured, error) {
	if len(namespaces) == 0 {
		return nil, nil
	}
	kind := step.Target()
	mapping, err := q.Mapping(kind)
	if err != nil {
		return nil, err
	}
	var targetNames []string
	if !step.Reverse && q.Catalog.Virtual[kind] == nil {
		for i, pair := range step.Edge.FieldMatch.pairs {
			if slices.Equal(pair.target, []string{"metadata", "name"}) {
				targetNames = values[i]
				break
			}
		}
	}
	var result ObjectMatches
	for _, ns := range namespaces {
		// A known name and namespace need only GET permission (e.g. localOutputRefs).
		if len(targetNames) > 0 && (ns != "" || mapping.Scope.Name() == meta.RESTScopeNameRoot) {
			for _, name := range targetNames {
				if name == "" {
					continue
				}
				item, err := q.Get(ctx, kind, ns, name, true)
				if apierrors.IsNotFound(err) {
					continue
				}
				if err != nil {
					return nil, err
				}
				result.Add(item)
			}
			continue
		}
		items, err := q.Selected(ctx, kind, ns, true, metav1.ListOptions{Limit: q.ChunkSize})
		if err != nil {
			return nil, err
		}
		result.Add(items...)
	}
	return result.Items, nil
}

func (c *Catalog) DirectRelation(kind schema.GroupVersionKind, id string) (*Association, error) {
	var match *Association
	for _, edge := range c.RelationsByKind.ForKind(kind) {
		if edge.ID != id {
			continue
		}
		if match != nil || edge.AnyTarget {
			return nil, fmt.Errorf("relation %q on %s needs a single target kind", id, kind.Kind)
		}
		match = edge
	}
	if match == nil {
		return nil, fmt.Errorf("unknown relation %q on %s", id, kind.Kind)
	}
	return match, nil
}

func (c *Catalog) DomainEdges(edge *Association) (*Association, *Association, error) {
	m := edge.FieldMatch
	parent := c.PreferredVersion(m.parent)
	member := func(id string, want schema.GroupKind) (*Association, error) {
		e, err := c.DirectRelation(parent, id)
		if err != nil {
			return nil, err
		}
		if e.To.GroupKind() != want || e.FieldMatch != nil && e.FieldMatch.Domain != nil {
			return nil, fmt.Errorf("within: %s.%s must be an independent relation to %s", parent.Kind, id, want)
		}
		copy := *e
		copy.To = c.PreferredVersion(e.To)
		return &copy, nil
	}
	t, err := member(m.Domain.Targets, edge.To.GroupKind())
	if err != nil {
		return nil, nil, err
	}
	if m.Domain.Sources == "" {
		if parent.GroupKind() != edge.From.GroupKind() {
			return nil, nil, fmt.Errorf("within.sources is required when %s is not the parent %s", edge.From.Kind, parent.Kind)
		}
		return nil, t, nil
	}
	s, err := member(m.Domain.Sources, edge.From.GroupKind())
	return s, t, err
}

func (q *Reader) domainCandidates(ctx context.Context, obj *unstructured.Unstructured, step Step, parent *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	m := step.Edge.FieldMatch
	if q.Local != nil && m.Domain.OfflineFallback == "sameNamespace" &&
		!slices.ContainsFunc(q.Local.Kinds, func(k schema.GroupVersionKind) bool { return k.GroupKind() == m.parent.GroupKind() }) {
		return q.Selected(ctx, step.Target(), obj.GetNamespace(), true, metav1.ListOptions{Limit: q.ChunkSize})
	}
	sources, targets, err := q.Catalog.DomainEdges(step.Edge)
	if err != nil {
		return nil, err
	}
	targets.To = step.Edge.To
	if sources != nil {
		sources.To = step.Edge.From
	}
	from := sources
	if step.Reverse {
		from = targets
	}
	if from == nil {
		parent = obj // The reference is declared directly on the domain's parent.
	}
	parents := []*unstructured.Unstructured{parent}
	if parent == nil {
		parents, err = q.Related(ctx, obj, Step{Edge: from, Reverse: true}, true)
		if err != nil {
			return nil, err
		}
	}
	var candidates ObjectMatches
	for _, owner := range parents {
		available, err := q.Related(ctx, owner, Step{Edge: targets}, true)
		if err != nil {
			return nil, err
		}
		if path := step.Edge.FieldMatch.firstBy; len(path) > 0 {
			// Select independently in each domain, in namespace/name order.
			available = slices.Clone(available)
			slices.SortStableFunc(available, func(a, b *unstructured.Unstructured) int {
				return strings.Compare(a.GetNamespace()+"/"+a.GetName(), b.GetNamespace()+"/"+b.GetName())
			})
			seen := make(map[string]bool)
			available = slices.DeleteFunc(available, func(o *unstructured.Unstructured) bool {
				k, ok := FieldAt(o.Object, path).(string)
				if !ok || seen[k] {
					return true
				}
				seen[k] = true
				return false
			})
		}
		if step.Reverse {
			if !slices.ContainsFunc(available, func(o *unstructured.Unstructured) bool { return IdentityOf(o) == IdentityOf(obj) }) {
				continue
			}
			if sources == nil {
				candidates.Add(owner)
				continue
			}
			available, err = q.Related(ctx, owner, Step{Edge: sources}, true)
			if err != nil {
				return nil, err
			}
		}
		candidates.Add(available...)
	}
	return candidates.Items, nil
}
