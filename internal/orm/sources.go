package orm

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
)

var EventKind = schema.GroupVersionKind{Group: "events.k8s.io", Version: "v1", Kind: "Event"}

// Both Event APIs represent the same collection. Prefer the modern rendition
// when an offline export includes both, and list a single API collection live.
func (s *Snapshot) Events(ctx context.Context) ([]*unstructured.Unstructured, error) {
	kinds := []schema.GroupVersionKind{EventKind, {Version: "v1", Kind: "Event"}}
	seen := map[types.NamespacedName]bool{}
	var rows []*unstructured.Unstructured
	var apiErr error
	for _, kind := range kinds {
		if s.Local == nil && !s.Catalog.Resources[kind].listable {
			continue
		}
		items, err := s.Selected(ctx, kind, s.Namespace, true, metav1.ListOptions{Limit: s.ChunkSize})
		if err != nil {
			if s.Local != nil || !(apierrors.IsForbidden(err) || apierrors.IsNotFound(err) || meta.IsNoMatchError(err)) {
				return nil, err
			}
			apiErr = err
			continue
		}
		for _, obj := range items {
			key := types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}
			if seen[key] {
				continue
			}
			seen[key] = true
			if kind != EventKind {
				obj = obj.DeepCopy()
				obj.SetGroupVersionKind(EventKind)
				for from, to := range map[string]string{
					"involvedObject": "regarding", "message": "note", "count": "deprecatedCount",
					"firstTimestamp": "deprecatedFirstTimestamp", "lastTimestamp": "deprecatedLastTimestamp",
					"source": "deprecatedSource", "reportingComponent": "reportingController",
				} {
					if value, ok := obj.Object[from]; ok {
						obj.Object[to] = value
						delete(obj.Object, from)
					}
				}
			}
			rows = append(rows, obj)
		}
		if s.Local == nil {
			return rows, nil
		}
	}
	if s.Local == nil {
		if apiErr != nil {
			return nil, apiErr
		}
		return nil, fmt.Errorf("no listable Kubernetes Event API was discovered")
	}
	return rows, nil
}

// Only declared targets can produce a reference row. Selectors and inferred
// inverse associations have no authored target name.
func (c *Catalog) referenceTo(e *Association, target schema.GroupVersionKind) bool {
	if !readsReferences(e) && e.FieldMatch == nil && e.PropertyRef == nil {
		return false
	}
	if !e.AnyTarget {
		return e.To.GroupKind() == target.GroupKind()
	}
	return !slices.Contains(e.ExcludeGroups, target.Group) &&
		(len(e.MatchKinds) == 0 || slices.Contains(e.MatchKinds, TargetGroupKind{target.Group, target.Kind})) &&
		(e.Subresource == "" || c.HasSubresource(target, e.Subresource))
}

func (s *Snapshot) secretReferenceSources() []schema.GroupVersionKind {
	hasReferences := func(kind schema.GroupVersionKind) bool {
		return slices.ContainsFunc(s.Catalog.RelationsByKind.ForKind(kind), func(e *Association) bool {
			return (kind.Group != VirtualGroup || !e.projectionSource) && s.Catalog.referenceTo(e, CoreSecret)
		})
	}
	var virtual []schema.GroupVersionKind
	for _, k := range s.Catalog.sortedMappedVirtuals() {
		if hasReferences(k) {
			virtual = append(virtual, k)
		}
	}
	if s.Local != nil {
		kinds := virtual
		for _, kind := range s.Local.Kinds {
			if hasReferences(kind) {
				kinds = append(kinds, kind)
			}
		}
		return kinds
	}
	// Discovery can advertise multiple served versions of the same resources.
	served := map[schema.GroupKind]schema.GroupVersionKind{}
	for kind, info := range s.Catalog.Resources {
		if !info.listable || !hasReferences(kind) {
			continue
		}
		gk := kind.GroupKind()
		best, exists := served[gk]
		preferred := s.Catalog.Preferred[gk]
		if !exists || kind == preferred || best != preferred && version.CompareKubeAwareVersionStrings(kind.Version, best.Version) > 0 {
			served[gk] = kind
		}
	}
	if _, ok := served[EventKind.GroupKind()]; ok {
		delete(served, schema.GroupKind{Kind: "Event"})
	}
	kinds := append(virtual, slices.Collect(maps.Values(served))...)
	slices.SortFunc(kinds, func(a, b schema.GroupVersionKind) int { return strings.Compare(a.String(), b.String()) })
	return kinds
}

// VisitSecretReferences visits the identities and diagnostics for mapped Secret references.
func (r *Snapshot) VisitSecretReferences(ctx context.Context, skipped func(string), visit func(SecretReference) error) error {
	for _, kind := range r.secretReferenceSources() {
		var items []*unstructured.Unstructured
		var err error
		if r.Local == nil && kind == EventKind {
			items, err = r.Events(ctx)
		} else if r.Catalog.Virtual[kind] != nil {
			items, err = r.Objects(ctx, kind)
		} else {
			items, err = r.Selected(ctx, kind, r.Namespace, true, metav1.ListOptions{Limit: r.ChunkSize})
		}
		if err != nil {
			if r.Local == nil && apierrors.IsForbidden(err) {
				skipped("cannot list " + kind.GroupKind().String())
				continue
			}
			return fmt.Errorf("read %s for Secret references: %w", kind.GroupKind(), err)
		}
		for _, obj := range items {
			_, file := r.Location(obj)
			refs, err := r.expectations(ctx, obj, &CoreSecret)
			if err != nil {
				if r.Local == nil && apierrors.IsForbidden(err) {
					skipped("cannot evaluate references for " + Label(obj))
					continue
				}
				return fmt.Errorf("%s: %w", Label(obj), err)
			}
			for _, ref := range refs {
				result, err := r.assessReference(ctx, obj, ref)
				if r.Local == nil && apierrors.IsForbidden(err) {
					result.status, result.detail = "UNCHECKED", "permission denied reading target"
					skipped("cannot read " + result.target.Label())
				} else if err != nil {
					return fmt.Errorf("%s %s: %w", Label(obj), ref.field, err)
				}
				if err := visit(SecretReference{
					Namespace: obj.GetNamespace(), SourceKind: obj.GetKind(), Source: obj.GetName(),
					Relation: ref.relation, Field: ref.field, SecretNamespace: result.target.Namespace, Secret: result.target.Name,
					Key: ref.Key, Status: result.status, Origin: result.origin, Detail: result.detail, File: file,
				}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

type SecretReference struct {
	Namespace, SourceKind, Source string
	Relation, Field               string
	SecretNamespace, Secret, Key  string
	Status, Origin, Detail, File  string
}
