package orm

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// An object reference can select members of a collection on its target.
// For example, a parentRef can select a named listener on a shared gateway.
type targetCollectionSpec struct {
	RefKey     string     `yaml:"refKey"`
	Collection string     `yaml:"collection"`
	MemberKey  string     `yaml:"memberKey"`
	ForTargets []KindSpec `yaml:"forTargets,omitempty"`
}

type targetCollection struct {
	refKey, collection, memberKey []string
	targets                       []schema.GroupVersionKind
}

func (s targetCollectionSpec) compile() (*targetCollection, error) {
	result := &targetCollection{}
	for _, field := range []struct {
		name, path string
		dst        *[]string
	}{{"refKey", s.RefKey, &result.refKey}, {"collection", s.Collection, &result.collection}, {"memberKey", s.MemberKey, &result.memberKey}} {
		parts, err := staticFieldPath(field.path)
		if err != nil || len(parts) == 0 {
			return nil, fmt.Errorf("selects.%s requires a field path", field.name)
		}
		*field.dst = parts
	}
	for _, target := range s.ForTargets {
		kind, err := target.GVK()
		if err != nil {
			return nil, fmt.Errorf("forTargets: %w", err)
		}
		result.targets = append(result.targets, kind)
	}
	return result, nil
}

func (s *targetCollection) appliesTo(kind schema.GroupVersionKind) bool {
	return len(s.targets) == 0 || slices.ContainsFunc(s.targets, func(target schema.GroupVersionKind) bool {
		return target.GroupKind() == kind.GroupKind()
	})
}

// Fields in an unstructured object represent a port as an integer or its name
// as a string. Keep these types distinct when comparing a reference to a member.
func selectionValue(value any) (any, bool) {
	switch v := value.(type) {
	case string, int64:
		return v, true
	case int:
		return int64(v), true
	case float64:
		if v == float64(int64(v)) {
			return int64(v), true
		}
	}
	return nil, false
}

func (s *targetCollection) value(ref any) (any, error) {
	value := FieldAt(ref, s.refKey)
	if value == nil {
		return nil, nil
	}
	key, ok := selectionValue(value)
	if !ok {
		return nil, fmt.Errorf("selection key .%s must be a string or integer", strings.Join(s.refKey, "."))
	}
	return key, nil
}

// Copy only the maps leading to the selected list. Views and other branches
// continue to see the complete object in the reader's cache.
func (s *targetCollection) restrict(obj *unstructured.Unstructured, keys map[any]bool) (*unstructured.Unstructured, error) {
	value := FieldAt(obj.Object, s.collection)
	if value == nil {
		return obj, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("selected collection on %s %q must be a list", obj.GetKind(), obj.GetName())
	}
	var keep []any
	for _, item := range items {
		key, ok := selectionValue(FieldAt(item, s.memberKey))
		if ok && keys[key] {
			keep = append(keep, item)
		}
	}
	if len(keep) == len(items) {
		return obj, nil
	}
	scoped := &unstructured.Unstructured{Object: maps.Clone(obj.Object)}
	dst := scoped.Object
	for _, key := range s.collection[:len(s.collection)-1] {
		// fieldAt already traversed these maps to find the list above.
		nested := maps.Clone(dst[key].(map[string]any))
		dst[key] = nested
		dst = nested
	}
	dst[s.collection[len(s.collection)-1]] = keep
	return scoped, nil
}

func (e *Association) Alternatives() []*Association {
	if len(e.Variants) != 0 {
		return e.Variants
	}
	return []*Association{e}
}

func readsReferences(e *Association) bool { return e.Via == "objectRef" || e.Via == "nameRef" }

func scopedHops(first, second *Association) bool {
	return slices.ContainsFunc(first.Alternatives(), func(e *Association) bool { return e.selects != nil }) &&
		slices.ContainsFunc(second.Alternatives(), readsReferences)
}

func ScopedTransition(incoming, next Step) bool {
	if EntersDomain(incoming, next) || EntersDomain(next.reversed(), incoming.reversed()) {
		return true
	}
	if incoming.Edge == nil || incoming.Reverse != next.Reverse {
		return false
	}
	if next.Reverse {
		return scopedHops(next.Edge, incoming.Edge)
	}
	return scopedHops(incoming.Edge, next.Edge)
}

func (ref RelationTarget) matches(source, target *unstructured.Unstructured, mapping *meta.RESTMapping) bool {
	ns, valid := ref.targetNamespace(mapping, source.GetNamespace())
	return valid && ns == target.GetNamespace() && ref.Name == target.GetName() && (ref.uid == "" || ref.uid == target.GetUID())
}

// The selection is local to this particular pair of objects. A reference with
// no key includes the whole collection, even if another reference names a key.
func (q *Reader) selectedSources(ctx context.Context, source *unstructured.Unstructured, via *Association, middle *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	source, err := q.WithFields(ctx, source)
	if err != nil || source == nil {
		return nil, err
	}
	m, err := q.Mapping(middle.GroupVersionKind())
	if err != nil {
		return nil, err
	}
	var result []*unstructured.Unstructured
	for _, edge := range via.Alternatives() {
		if edge.selects == nil {
			// An independent relation between the same kinds can also reach
			// this object without selecting a member.
			matches, err := q.Related(ctx, source, Step{Edge: edge}, false)
			if err != nil {
				return nil, err
			}
			for _, match := range matches {
				if IdentityOf(match) == IdentityOf(middle) {
					return []*unstructured.Unstructured{middle}, nil
				}
			}
			continue
		}
		refs, err := q.references(edge, source, m.Resource.GroupResource())
		if err != nil {
			return nil, err
		}
		keys := make(map[any]bool)
		for _, ref := range refs {
			if !ref.matches(source, middle, m) {
				continue
			}
			if ref.selection == nil {
				return []*unstructured.Unstructured{middle}, nil
			}
			keys[ref.selection] = true
		}
		if len(keys) != 0 {
			scoped, err := edge.selects.restrict(middle, keys)
			if err != nil {
				return nil, err
			}
			result = append(result, scoped)
		}
	}
	return result, nil
}

// Follow a pair of references in its path context. In reverse, test candidate
// sources against the already-known target without GETs for other secrets.
func (q *Reader) RelatedAfter(ctx context.Context, previous *unstructured.Unstructured, incoming Step, obj *unstructured.Unstructured, step Step, full bool) ([]*unstructured.Unstructured, error) {
	if previous != nil && EntersDomain(incoming, step) {
		var matches ObjectMatches
		for _, edge := range step.Edge.Alternatives() {
			hop := Step{Edge: edge, Reverse: step.Reverse}
			var items []*unstructured.Unstructured
			var err error
			if EntersDomain(incoming, hop) {
				items, err = q.relatedByFields(ctx, obj, hop, previous)
			} else {
				items, err = q.Related(ctx, obj, hop, full)
			}
			if err != nil {
				return nil, err
			}
			matches.Add(items...)
		}
		return matches.Items, nil
	}
	reverseDomain := previous != nil && EntersDomain(step.reversed(), incoming.reversed())
	if reverseDomain {
		owners, err := q.Related(ctx, obj, step, true)
		if err != nil {
			return nil, err
		}
		var result []*unstructured.Unstructured
		for _, owner := range owners {
			peers, err := q.RelatedAfter(ctx, owner, step.reversed(), obj, incoming.reversed(), false)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(peers, func(p *unstructured.Unstructured) bool { return IdentityOf(p) == IdentityOf(previous) }) {
				result = append(result, owner)
			}
		}
		return result, nil
	}
	scoped := previous != nil && ScopedTransition(incoming, step)
	if scoped && !step.Reverse {
		return q.RelatedInScope(ctx, previous, incoming.Edge, obj, step.Edge, nil, full)
	}
	// Different routes can lead through the same Service. Reuse its Pod LIST
	// while keeping each route's listener selection local to its own path.
	key := neighborLookup{IdentityOf(obj), step}
	cached, ok := q.neighbors[key]
	if !ok || full && !cached.full {
		items, err := q.Related(ctx, obj, step, full)
		if err != nil {
			return nil, err
		}
		cached = queryCollection{items, full}
		q.neighbors[key] = cached
	}
	candidates := cached.objects
	if !scoped {
		return candidates, nil
	}
	var matches ObjectMatches
	for _, candidate := range candidates {
		found, err := q.RelatedInScope(ctx, candidate, step.Edge, obj, incoming.Edge, previous, false)
		if err != nil {
			return nil, err
		}
		if len(found) != 0 {
			matches.Add(candidate)
		}
	}
	return matches.Items, nil
}

func (q *Reader) RelatedInScope(ctx context.Context, source *unstructured.Unstructured, via *Association, middle *unstructured.Unstructured, outgoing *Association, target *unstructured.Unstructured, full bool) ([]*unstructured.Unstructured, error) {
	middle, err := q.WithFields(ctx, middle)
	if err != nil || middle == nil {
		return nil, err
	}
	scopes, err := q.selectedSources(ctx, source, via, middle)
	if err != nil || len(scopes) == 0 {
		return nil, err
	}
	m, err := q.Mapping(outgoing.To)
	if err != nil {
		return nil, err
	}
	var matches ObjectMatches
	for _, edge := range outgoing.Alternatives() {
		if !readsReferences(edge) {
			objects, err := q.Related(ctx, middle, Step{Edge: edge}, full)
			if err != nil {
				return nil, err
			}
			for _, obj := range objects {
				if target == nil || IdentityOf(obj) == IdentityOf(target) {
					matches.Add(obj)
				}
			}
			continue
		}
		for _, scope := range scopes {
			refs, err := q.references(edge, scope, m.Resource.GroupResource())
			if err != nil {
				return nil, err
			}
			if target != nil {
				for _, ref := range refs {
					if ref.matches(middle, target, m) {
						return []*unstructured.Unstructured{target}, nil
					}
				}
				continue
			}
			objects, err := q.fetchReferences(ctx, middle, m, refs, full)
			if err != nil {
				return nil, err
			}
			matches.Add(objects...)
		}
	}
	return matches.Items, nil
}
