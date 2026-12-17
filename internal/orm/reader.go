package orm

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"unicode"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	pathvalidation "k8s.io/apimachinery/pkg/api/validation/path"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
)

const PageSize = 500

func MatchesFields(obj *unstructured.Unstructured, selector fields.Selector) bool {
	values := fields.Set{}
	for _, r := range selector.Requirements() {
		value := FieldAt(obj.Object, strings.Split(r.Field, "."))
		if value != nil {
			values[r.Field] = fmt.Sprint(value)
		}
	}
	return selector.Matches(values)
}

func FailedStatus(obj *unstructured.Unstructured) error {
	if obj.GetAPIVersion() == "v1" && obj.GetKind() == "Status" && obj.Object["status"] == "Failure" {
		return apierrors.FromObject(obj)
	}
	return nil
}

type ResourceScope struct {
	kind      schema.GroupVersionKind
	namespace string
}

type ObjectCacheKey struct {
	ResourceScope
	name string
}

type CachedObject struct {
	Object *unstructured.Unstructured
	Full   bool
	err    error
}

type queryCollection struct {
	objects []*unstructured.Unstructured
	full    bool
}

type listCacheKey struct {
	ResourceScope
	labels, fields string
}

type neighborLookup struct {
	source QueryIdentity
	step   Step
}

type relationIndexKey struct {
	edge *Association
	ResourceScope
}

type RelationTarget struct {
	Namespace, Name string
	uid             types.UID
	resource        string // pending REST resource check for a projected GVR reference
	selection       any    // optional comparable member key (string or int64) supplied by this objectRef
}

func (ref RelationTarget) targetNamespace(mapping *meta.RESTMapping, sourceNamespace string) (string, bool) {
	if mapping.Scope.Name() == meta.RESTScopeNameRoot {
		return "", ref.Namespace == ""
	}
	if ref.Namespace != "" {
		return ref.Namespace, true
	}
	return sourceNamespace, true
}

type indexedReferrer struct {
	source    *unstructured.Unstructured
	targetUID types.UID
}

type referenceIndex map[types.NamespacedName][]indexedReferrer

// A source can reach the same object through several paths or selectors.
// Keep API order and emit each matched object once.
type ObjectMatches struct {
	Items []*unstructured.Unstructured
	seen  map[QueryIdentity]bool
}

func (m *ObjectMatches) Add(objects ...*unstructured.Unstructured) {
	if m.seen == nil {
		m.seen = make(map[QueryIdentity]bool)
	}
	for _, obj := range objects {
		key := IdentityOf(obj)
		if !m.seen[key] {
			m.Items = append(m.Items, obj)
			m.seen[key] = true
		}
	}
}

type Reader struct {
	AllowMissingSources bool // an automatic overview can include incomplete projections
	Local               *FileSnapshot
	Catalog             *Catalog
	VirtualRows         map[*unstructured.Unstructured]*VirtualRow
	expansions          map[virtualExpansion][]*unstructured.Unstructured
	Client              dynamic.Interface
	Metadata            metadata.Interface
	Mapper              meta.RESTMapper
	Mappings            map[schema.GroupVersionKind]*meta.RESTMapping
	ChunkSize           int64
	Namespace           string
	objects             map[ObjectCacheKey]CachedObject
	lists               map[listCacheKey]queryCollection
	indexes             map[relationIndexKey]referenceIndex
	namespaceSelections map[string][]string
	SelectorLocations   map[SelectorLink][]string
	neighbors           map[neighborLookup]queryCollection
}

func NewReader(client dynamic.Interface, metadataClient metadata.Interface, mapper meta.RESTMapper, mappings map[schema.GroupVersionKind]*meta.RESTMapping, chunkSize int64, namespace string) *Reader {
	resolved := make(map[schema.GroupVersionKind]*meta.RESTMapping, len(mappings))
	maps.Copy(resolved, mappings)
	return &Reader{

		Client: client, Metadata: metadataClient, Mapper: mapper, Mappings: resolved, Namespace: namespace, ChunkSize: chunkSize,
		objects: make(map[ObjectCacheKey]CachedObject), lists: make(map[listCacheKey]queryCollection),
		indexes: make(map[relationIndexKey]referenceIndex), namespaceSelections: make(map[string][]string),
		neighbors: make(map[neighborLookup]queryCollection),
	}
}

// Query steps have mappings from preflight. A view may follow an additional
// relation to any served GVK, including kinds outside the visible query.
func (q *Reader) Mapping(kind schema.GroupVersionKind) (*meta.RESTMapping, error) {
	if m := q.Mappings[kind]; m != nil {
		return m, nil
	}
	if q.Catalog != nil && q.Catalog.Virtual[kind] != nil {
		return q.Catalog.VirtualMapping(kind), nil
	}
	if q.Mapper == nil {
		return nil, fmt.Errorf("no API mapping for %s", kind)
	}
	m, err := q.Mapper.RESTMapping(kind.GroupKind(), kind.Version)
	if err != nil {
		return nil, fmt.Errorf("resolve API mapping for %s: %w", kind, err)
	}
	q.Mappings[kind] = m
	return m, nil
}

func CacheKey(obj *unstructured.Unstructured) ObjectCacheKey {
	return ObjectCacheKey{ResourceScope{obj.GroupVersionKind(), obj.GetNamespace()}, obj.GetName()}
}

func (q *Reader) Reset() {
	clear(q.VirtualRows)
	clear(q.expansions)
	clear(q.objects)
	clear(q.lists)
	clear(q.indexes)
	clear(q.namespaceSelections)
	clear(q.SelectorLocations)
	clear(q.neighbors)

}

func fromPartialObject(p *metav1.PartialObjectMetadata, kind schema.GroupVersionKind) (*unstructured.Unstructured, error) {
	fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&p.ObjectMeta)
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"metadata": fields}}
	obj.SetGroupVersionKind(kind)
	return obj, nil
}

func (q *Reader) Get(ctx context.Context, kind schema.GroupVersionKind, namespace, name string, full bool) (*unstructured.Unstructured, error) {
	if q == nil {
		return nil, fmt.Errorf("an API client is required to read %s %q", kind.Kind, name)
	}
	if q.Catalog != nil && q.Catalog.Virtual[kind] != nil {
		return nil, fmt.Errorf("%s/%s requires its virtual parent", kind.Kind, name)
	}
	if name == "" || !validReferenceSegment(name) || !validReferenceSegment(namespace) {
		return nil, fmt.Errorf("invalid resource reference to %s with name %q in namespace %q", kind.Kind, name, namespace)
	}
	m, err := q.Mapping(kind)
	if err != nil {
		return nil, err
	}
	if m.Scope.Name() == meta.RESTScopeNameRoot {
		namespace = ""
	} else if namespace == "" {
		return nil, fmt.Errorf("a reference to %s %q needs a namespace", kind.Kind, name)
	}
	key := ObjectCacheKey{ResourceScope{kind, namespace}, name}
	if q.Local != nil {
		if obj := q.Local.objects[key]; obj != nil {
			return obj, nil
		}
		return nil, fmt.Errorf("in supplied files: %w", apierrors.NewNotFound(m.Resource.GroupResource(), name))
	}
	if cached, ok := q.objects[key]; ok && (cached.err != nil || cached.Full || !full) {
		return cached.Object, cached.err
	}
	var obj *unstructured.Unstructured
	if full {
		obj, err = q.Client.Resource(m.Resource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			err = FailedStatus(obj)
			obj.SetGroupVersionKind(kind)
		}
	} else {
		var partial *metav1.PartialObjectMetadata
		partial, err = q.Metadata.Resource(m.Resource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			obj, err = fromPartialObject(partial, kind)
		}
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			q.objects[key] = CachedObject{err: err}
		}
		return nil, err
	}
	q.objects[key] = CachedObject{Object: obj, Full: full}
	return obj, nil
}

func validReferenceSegment(value string) bool {
	return !strings.ContainsFunc(value, unicode.IsControl) && len(pathvalidation.IsValidPathSegmentName(value)) == 0
}

func (q *Reader) Selected(ctx context.Context, kind schema.GroupVersionKind, namespace string, full bool, opts metav1.ListOptions) ([]*unstructured.Unstructured, error) {
	if q.Catalog != nil && q.Catalog.Virtual[kind] != nil {
		objects, err := q.selectedVirtual(ctx, q.Catalog.Virtual[kind], namespace)
		if err != nil || opts.LabelSelector == "" && opts.FieldSelector == "" {
			return objects, err
		}
		var selected []*unstructured.Unstructured
		err = visitMatchingObjects(ctx, objects, namespace, opts, func(obj *unstructured.Unstructured) error {
			selected = append(selected, obj)
			return nil
		})
		return selected, err
	}
	if !validReferenceSegment(namespace) {
		return nil, fmt.Errorf("invalid namespace %q", namespace)
	}
	m, err := q.Mapping(kind)
	if err != nil {
		return nil, err
	}
	if m.Scope.Name() == meta.RESTScopeNameRoot {
		namespace = ""
	}
	key := listCacheKey{ResourceScope{kind, namespace}, opts.LabelSelector, opts.FieldSelector}
	cacheable := opts.Continue == "" && opts.ResourceVersion == ""
	if c, ok := q.lists[key]; cacheable && ok && (c.full || !full) {
		return c.objects, nil
	}
	var objects []*unstructured.Unstructured
	_, err = q.VisitList(ctx, m, namespace, full, opts, func(obj *unstructured.Unstructured) error {
		objects = append(objects, obj)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, obj := range objects {
		key := CacheKey(obj)
		if cached := q.objects[key]; full || !cached.Full || cached.Object.GetUID() != obj.GetUID() {
			q.objects[key] = CachedObject{Object: obj, Full: full}
		}
	}
	if cacheable {
		q.lists[key] = queryCollection{objects, full}
	}
	return objects, nil
}

// visitList streams pages to plain tables. Queries collect the same objects for traversal.
func (q *Reader) VisitList(ctx context.Context, m *meta.RESTMapping, ns string, full bool, opts metav1.ListOptions, emit func(*unstructured.Unstructured) error) (string, error) {
	if q.Local != nil {
		items := q.Local.byKind[m.GroupVersionKind]
		if v := q.Catalog.Virtual[m.GroupVersionKind]; v != nil {
			var err error
			items, err = q.selectedVirtual(ctx, v, ns)
			if err != nil {
				return "", err
			}
		}
		return "", visitMatchingObjects(ctx, items, ns, opts, emit)
	}
	for {
		var page metav1.ListInterface
		if full {
			list, err := q.Client.Resource(m.Resource).Namespace(ns).List(ctx, opts)
			if err != nil {
				return "", err
			}
			page = list
			for i := range list.Items {
				obj := &list.Items[i]
				if err := FailedStatus(obj); err != nil {
					return "", err
				}
				obj.SetGroupVersionKind(m.GroupVersionKind)
				if err := emit(obj); err != nil {
					return "", err
				}
			}
		} else {
			list, err := q.Metadata.Resource(m.Resource).Namespace(ns).List(ctx, opts)
			if err != nil {
				return "", err
			}
			page = list
			for i := range list.Items {
				obj, err := fromPartialObject(&list.Items[i], m.GroupVersionKind)
				if err != nil {
					return "", err
				}
				if err := emit(obj); err != nil {
					return "", err
				}
			}
		}
		opts.Continue = page.GetContinue()
		if opts.Continue == "" {
			return page.GetResourceVersion(), nil
		}
	}
}

func (q *Reader) Related(ctx context.Context, obj *unstructured.Unstructured, step Step, full bool) ([]*unstructured.Unstructured, error) {
	if len(step.Edge.filePath) != 0 {
		items, _, err := q.followFilePath(ctx, obj, step)
		return items, err
	}
	if len(step.Edge.Variants) > 0 {
		var objects ObjectMatches
		for _, edge := range step.Edge.Variants {
			matches, err := q.Related(ctx, obj, Step{Edge: edge, Reverse: step.Reverse}, full)
			if err != nil {
				return nil, err
			}
			objects.Add(matches...)
		}
		return objects.Items, nil
	}
	edge := step.Edge
	next := step.Target()
	if !step.Reverse && !edge.MetadataOnly && edge.Via != "controllerOwner" {
		var err error
		obj, err = q.WithFields(ctx, obj)
		if err != nil || obj == nil {
			return nil, err
		}
	}
	if v := edge.Children; v != nil {
		if step.Reverse {
			row := q.VirtualRows[obj]
			if row == nil || row.Definition != v {
				return nil, fmt.Errorf("%s/%s has no virtual parent", obj.GetKind(), obj.GetName())
			}
			matches := []*unstructured.Unstructured{row.Parent}
			if row.Parent.GroupVersionKind() != next {
				return q.matchingObjects(ctx, next, matches, true)
			}
			return matches, nil
		}
		return q.VirtualChildren(ctx, obj, v)
	}
	if edge.Via == "labelSelector" {
		return q.relatedBySelector(ctx, obj, step, full)
	}
	if edge.Ordered != nil {
		return q.relatedByOrderedSelector(ctx, obj, step, full)
	}
	if edge.FieldMatch != nil {
		return q.relatedByFields(ctx, obj, step, nil)
	}
	// Owner references live on the child. Name and object references live on
	// the declared source. Starting at that end gives us names for direct GETs.
	if step.Reverse == (edge.Via == "controllerOwner") {
		return q.followReferences(ctx, obj, edge, next, full)
	}
	return q.findReferrers(ctx, obj, edge, next, full)
}

func (q *Reader) WithFields(ctx context.Context, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if _, cached := q.objects[CacheKey(obj)]; !cached {
		return obj, nil
	}
	fresh, err := q.Get(ctx, obj.GroupVersionKind(), obj.GetNamespace(), obj.GetName(), true)
	if apierrors.IsNotFound(err) || err == nil && obj.GetUID() != fresh.GetUID() {
		return nil, nil
	}
	return fresh, err
}

func (q *Reader) followReferences(ctx context.Context, source *unstructured.Unstructured, edge *Association, next schema.GroupVersionKind, full bool) ([]*unstructured.Unstructured, error) {
	m, err := q.Mapping(next)
	if err != nil {
		return nil, err
	}
	refs, err := q.references(edge, source, m.Resource.GroupResource())
	if err != nil {
		return nil, err
	}
	return q.fetchReferences(ctx, source, m, refs, full)
}

func (q *Reader) fetchReferences(ctx context.Context, source *unstructured.Unstructured, m *meta.RESTMapping, refs []RelationTarget, full bool) ([]*unstructured.Unstructured, error) {
	var matches ObjectMatches
	for _, ref := range refs {
		ns, ok := ref.targetNamespace(m, source.GetNamespace())
		if !ok {
			continue
		}
		obj, err := q.Get(ctx, m.GroupVersionKind, ns, ref.Name, full)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if ref.uid == "" || ref.uid == obj.GetUID() {
			matches.Add(obj)
		}
	}
	return matches.Items, nil
}

func (q *Reader) findReferrers(ctx context.Context, target *unstructured.Unstructured, edge *Association, next schema.GroupVersionKind, full bool) ([]*unstructured.Unstructured, error) {
	sourceMapping, err := q.Mapping(next)
	if err != nil {
		return nil, err
	}
	targetMapping, err := q.Mapping(target.GroupVersionKind())
	if err != nil {
		return nil, err
	}
	scope := ResourceScope{kind: next}
	if sourceMapping.Scope.Name() == meta.RESTScopeNameNamespace {
		scope.namespace = target.GetNamespace()
		// An objectRef may name a target outside the source namespace.
		// Search candidate referrers within the selected scope, including -A.
		if scope.namespace == "" || edge.Via == "objectRef" || (edge.Bind != nil && (edge.Bind.namespace != nil || edge.Bind.namespaceFallback != nil)) {
			scope.namespace = q.Namespace
		}
	}
	key := relationIndexKey{edge, scope}
	index := q.indexes[key]
	var projected *VirtualResource
	if edge.projectionSource && q.Catalog != nil {
		projected = q.Catalog.Virtual[next]
		if projected != nil && projected.Projection == nil {
			projected = nil
		}
	}
	if index == nil {
		// Only the reference fields are needed to build the index. A selected
		// view can fetch the full matching objects after unrelated ones drop out.
		candidates := scope.kind
		if projected != nil {
			candidates = q.virtualParentKind(projected)
		}
		objects, err := q.Selected(ctx, candidates, scope.namespace, edge.Via != "controllerOwner" && !edge.MetadataOnly, metav1.ListOptions{Limit: q.ChunkSize})
		if err != nil {
			return nil, err
		}
		index = make(referenceIndex)
		for _, candidate := range objects {
			var refs []RelationTarget
			if projected != nil {
				refs, err = projected.Projection.possibleSources(q, candidate, target.GroupVersionKind(), targetMapping.Resource.GroupResource())
			} else {
				refs, err = q.references(edge, candidate, targetMapping.Resource.GroupResource())
			}
			if err != nil {
				return nil, err
			}
			for _, ref := range refs {
				ns, ok := ref.targetNamespace(targetMapping, candidate.GetNamespace())
				if !ok {
					continue
				}
				id := types.NamespacedName{Namespace: ns, Name: ref.Name}
				index[id] = append(index[id], indexedReferrer{source: candidate, targetUID: ref.uid})
			}
		}
		q.indexes[key] = index
	}
	id := types.NamespacedName{Namespace: target.GetNamespace(), Name: target.GetName()}
	var matches ObjectMatches
	for _, ref := range index[id] {
		if ref.targetUID == "" || target.GetUID() == ref.targetUID {
			matches.Add(ref.source)
		}
	}
	if projected != nil {
		var effective ObjectMatches
		for _, owner := range matches.Items {
			rows, err := q.VirtualChildren(ctx, owner, projected)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				refs, err := edge.References(row, targetMapping.Resource.GroupResource())
				if err != nil {
					return nil, err
				}
				for _, ref := range refs {
					ns, ok := ref.targetNamespace(targetMapping, row.GetNamespace())
					if ok && ns == id.Namespace && ref.Name == id.Name && (ref.uid == "" || ref.uid == target.GetUID()) {
						effective.Add(row)
					}
				}
			}
		}
		return effective.Items, nil
	}
	return q.matchingObjects(ctx, next, matches.Items, full)
}

func (q *Reader) matchingObjects(ctx context.Context, next schema.GroupVersionKind, matches []*unstructured.Unstructured, full bool) ([]*unstructured.Unstructured, error) {
	if !full || q.Catalog != nil && q.Catalog.Virtual[next] != nil {
		return matches, nil
	}
	var results []*unstructured.Unstructured
	for _, candidate := range matches {
		obj, err := q.Get(ctx, next, candidate.GetNamespace(), candidate.GetName(), true)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if candidate.GetUID() == obj.GetUID() {
			results = append(results, obj)
		}
	}
	return results, nil
}

func (q *Reader) MissingSourcesAllowed() bool { return q.AllowMissingSources }
