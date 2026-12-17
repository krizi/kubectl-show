package orm

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/cli-runtime/pkg/resource"
)

// A snapshot has no client or discovery fallback. Missing objects and empty
// collections follow the same lookup contract as Kubernetes GET and LIST.
type FileSnapshot struct {
	objects map[ObjectCacheKey]*unstructured.Unstructured
	byKind  map[schema.GroupVersionKind][]*unstructured.Unstructured
	Kinds   []schema.GroupVersionKind
}

type FileMapper struct {
	*meta.DefaultRESTMapper
	Index *RelationIndex
}

var CoreSecret = schema.GroupVersionKind{Version: "v1", Kind: "Secret"}

func (c *Catalog) IndexFileKinds(infos []*resource.Info) ([]schema.GroupVersionKind, error) {
	inventory, err := offlineInventory()
	if err != nil {
		return nil, err
	}
	if c.Resources == nil {
		c.Resources = make(map[schema.GroupVersionKind]ResourceInfo)
	}
	if c.RelationsByKind == nil {
		c.RelationsByKind = make(RelationCatalog)
	}
	var kinds []schema.GroupVersionKind
	seen := make(map[schema.GroupVersionKind]bool)
	c.Preferred = make(map[schema.GroupKind]schema.GroupVersionKind)
	var crds []*unstructured.Unstructured
	for _, info := range infos {
		obj, ok := info.Object.(*unstructured.Unstructured)
		if !ok || obj.GetAPIVersion() == "" || obj.GetKind() == "" || obj.GetName() == "" {
			return nil, fmt.Errorf("resource in %s needs apiVersion, kind and metadata.name", info.Source)
		}
		kind := obj.GroupVersionKind()
		if !seen[kind] {
			kinds = append(kinds, kind)
			seen[kind] = true
		}
		if c.Virtual[kind] != nil {
			return nil, fmt.Errorf("%s: %s is a virtual resource derived from its parent", info.Source, kind.Kind)
		}
		settings, known := c.Resources[kind]
		if !known {
			settings = inventory[kind]
			settings.Definition = kind
		}
		if !settings.ScopeKnown {
			settings.Namespaced = true
			if kind.Group == "metrics.k8s.io" {
				switch kind.Kind {
				case "PodMetrics":
					settings.Plural, settings.ScopeKnown = "pods", true
				case "NodeMetrics":
					settings.Plural, settings.ScopeKnown, settings.Namespaced = "nodes", true, false
				}
			}
		}
		c.Resources[kind] = settings
		if _, ok := c.RelationsByKind[kind]; !ok {
			c.RelationsByKind[kind] = nil
		}
		best := c.Preferred[kind.GroupKind()]
		if best.Empty() || version.CompareKubeAwareVersionStrings(kind.Version, best.Version) > 0 {
			c.Preferred[kind.GroupKind()] = kind
		}
		if kind.Group == "apiextensions.k8s.io" && kind.Kind == "CustomResourceDefinition" {
			crds = append(crds, obj)
		}
	}
	for _, crd := range crds {
		c.RegisterFileCRD(crd)
	}
	return kinds, nil
}

func IndexFiles(c *Catalog, infos []*resource.Info, ns string) (*FileSnapshot, *FileMapper, error) {
	kinds, err := c.IndexFileKinds(infos)
	if err != nil {
		return nil, nil, err
	}
	s := &FileSnapshot{Kinds: kinds, objects: make(map[ObjectCacheKey]*unstructured.Unstructured), byKind: make(map[schema.GroupVersionKind][]*unstructured.Unstructured)}
	if ns == "" {
		ns = metav1.NamespaceDefault
	}
	m := c.fileMapper()
	for _, info := range infos {
		obj := info.Object.(*unstructured.Unstructured)
		kind := obj.GroupVersionKind()
		if kind == CoreSecret && obj.Object["stringData"] != nil {
			if err := mergeSecretStringData(obj); err != nil {
				return nil, nil, fmt.Errorf("%s: Secret %q: %w", info.Source, obj.GetName(), err)
			}
		}
		if c.ScopeForKind(kind).Name() == meta.RESTScopeNameRoot {
			obj.SetNamespace("")
		} else if obj.GetNamespace() == "" {
			obj.SetNamespace(ns)
		}
		key := CacheKey(obj)
		if s.objects[key] != nil {
			return nil, nil, fmt.Errorf("%s: duplicate %s %s/%s in input", info.Source, kind.GroupKind(), key.namespace, key.name)
		}
		s.objects[key] = obj
		s.byKind[kind] = append(s.byKind[kind], obj)
	}
	return s, m, nil
}

func (c *Catalog) fileMapper() *FileMapper {
	m := &FileMapper{meta.NewDefaultRESTMapper(nil), c.RelationIndex()}
	for kind := range m.Index.labels {
		info := c.Resources[kind]
		gv := kind.GroupVersion()
		singular := info.Singular
		if singular == "" {
			singular = strings.ToLower(kind.Kind)
		}
		m.AddSpecific(kind, c.ResourceForKind(kind).WithVersion(kind.Version), gv.WithResource(singular), c.ScopeForKind(kind))
	}
	return m
}

// Kubernetes merges stringData into data on write. Keep both fields available
// to offline views and give authored string values the same precedence as the API.
func mergeSecretStringData(obj *unstructured.Unstructured) error {
	plain, _, err := unstructured.NestedStringMap(obj.Object, "stringData")
	if err != nil {
		return fmt.Errorf("stringData must be a map of strings")
	}
	if len(plain) == 0 {
		return nil
	}
	data := make(map[string]string)
	if obj.Object["data"] != nil {
		data, _, err = unstructured.NestedStringMap(obj.Object, "data")
		if err != nil {
			return fmt.Errorf("data must be a map of strings")
		}
	}
	for key, value := range plain {
		data[key] = base64.StdEncoding.EncodeToString([]byte(value))
	}
	return unstructured.SetNestedStringMap(obj.Object, data, "data")
}

// Supplied CRDs describe the scope and API spellings of custom objects without discovery.
func (c *Catalog) RegisterFileCRD(obj *unstructured.Unstructured) {
	spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
	group, _, _ := unstructured.NestedString(spec, "group")
	kind, _, _ := unstructured.NestedString(spec, "names", "kind")
	scope, _, _ := unstructured.NestedString(spec, "scope")
	if group == "" || kind == "" || (scope != "Namespaced" && scope != "Cluster") {
		return
	}
	plural, _, _ := unstructured.NestedString(spec, "names", "plural")
	singular, _, _ := unstructured.NestedString(spec, "names", "singular")
	short, _, _ := unstructured.NestedStringSlice(spec, "names", "shortNames")
	versions, _, _ := unstructured.NestedSlice(spec, "versions")
	gk := schema.GroupKind{Group: group, Kind: kind}
	var preferred schema.GroupVersionKind
	for _, item := range versions {
		entry, _ := item.(map[string]any)
		name, _ := entry["name"].(string)
		if name == "" || entry["served"] == false {
			continue
		}
		gvk := gk.WithVersion(name)
		if preferred.Empty() || version.CompareKubeAwareVersionStrings(name, preferred.Version) > 0 {
			preferred = gvk
		}
		info, ok := c.Resources[gvk]
		if !ok {
			info.Definition = gvk
		}
		info.Namespaced, info.ScopeKnown = scope == "Namespaced", true
		info.Plural, info.Singular = plural, singular
		info.ShortNames = short
		info.Subresources = nil
		subresources, _ := entry["subresources"].(map[string]any)
		for _, sub := range []string{"scale", "status"} {
			if subresources[sub] != nil {
				info.Subresources = append(info.Subresources, sub)
			}
		}
		c.Resources[gvk] = info
	}
	if !preferred.Empty() && c.Preferred[gk].Empty() {
		if c.Preferred == nil {
			c.Preferred = make(map[schema.GroupKind]schema.GroupVersionKind)
		}
		c.Preferred[gk] = preferred
	}
}

func visitMatchingObjects(ctx context.Context, items []*unstructured.Unstructured, namespace string, opts metav1.ListOptions, emit func(*unstructured.Unstructured) error) error {
	label, err := labels.Parse(opts.LabelSelector)
	if err != nil {
		return err
	}
	field, err := fields.ParseSelector(opts.FieldSelector)
	if err != nil {
		return err
	}
	for _, obj := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if (namespace == "" || obj.GetNamespace() == namespace) && label.Matches(labels.Set(obj.GetLabels())) && MatchesFields(obj, field) {
			if err := emit(obj); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *FileSnapshot) Metric(obj *unstructured.Unstructured) *unstructured.Unstructured {
	for _, v := range []string{"v1", "v1beta1"} {
		kind := schema.GroupVersionKind{Group: "metrics.k8s.io", Version: v, Kind: obj.GetKind() + "Metrics"}
		if sample := s.objects[ObjectCacheKey{ResourceScope{kind, obj.GetNamespace()}, obj.GetName()}]; sample != nil {
			return sample
		}
	}
	return nil
}

// A workload manifest can name its dependencies even when its generated children are absent.
func (g Graph) WithFileReferences(from schema.GroupVersionKind, path []Step, anchor schema.GroupVersionKind) []Step {
	to := path[len(path)-1].Target()
	for i, step := range path {
		if step.Edge.namedSelection || step.Reverse != path[0].Reverse || i < len(path)-1 && step.Target() == anchor {
			return path
		}
	}
	for _, direct := range g[from] {
		if direct.Target() != to || direct.Reverse != path[0].Reverse {
			continue
		}
		var refs []*Association
		for _, edge := range direct.Edge.Alternatives() {
			if !edge.AnyTarget && readsReferences(edge) {
				refs = append(refs, edge)
			}
		}
		if len(refs) == 0 {
			continue
		}
		if direct.Reverse {
			path = reverseSteps(path)
		}
		edge := direct.Edge
		refs = append(refs, &Association{From: edge.From, To: edge.To, filePath: path})
		direct.Edge = unionEdges(edge.From, edge.To, refs)
		return []Step{direct}
	}
	return path
}

func reverseSteps(steps []Step) []Step {
	result := slices.Clone(steps)
	slices.Reverse(result)
	for i := range result {
		result[i].Reverse = !result[i].Reverse
	}
	return result
}

func (q *Reader) followFilePath(ctx context.Context, obj *unstructured.Unstructured, step Step) ([]*unstructured.Unstructured, RelationNames, error) {
	path := step.Edge.filePath
	if step.Reverse {
		path = reverseSteps(path)
	}
	var matches ObjectMatches
	var names RelationNames
	var visit func(int, *unstructured.Unstructured, *unstructured.Unstructured, RelationPaths) error
	visit = func(i int, previous, current *unstructured.Unstructured, via RelationPaths) error {
		var incoming Step
		if i > 0 {
			incoming = path[i-1]
		}
		objects, reasons, err := q.RelatedWithNames(ctx, previous, incoming, current, path[i], true)
		if err != nil {
			return err
		}
		for _, next := range objects {
			key := IdentityOf(next)
			hops := via.Then(reasons[key])
			if i+1 == len(path) {
				matches.Add(next)
				names.Record(key, hops)
			} else if err := visit(i+1, current, next, hops); err != nil {
				return err
			}
		}
		return nil
	}
	err := visit(0, nil, obj, nil)
	return matches.Items, names, err
}
