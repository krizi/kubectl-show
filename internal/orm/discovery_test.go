package orm

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

type partialResourceDiscovery struct {
	discovery.DiscoveryInterface
	lists []*metav1.APIResourceList
	err   error
}

func (d partialResourceDiscovery) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	return nil, d.lists, d.err
}

func TestPartialDiscoveryRetainsUsableGroups(t *testing.T) {
	failure := &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
		{Group: "unavailable.example", Version: "v1"}: errors.New("unavailable"),
	}}
	gv := schema.GroupVersion{Group: "tools.example", Version: "v1"}
	lists := []*metav1.APIResourceList{{GroupVersion: gv.String(), APIResources: []metav1.APIResource{
		{Name: "gadgets", Kind: "Gadget", Namespaced: true, ShortNames: []string{"g"}, Verbs: metav1.Verbs{"list"}},
		{Name: "gadgets/reset", Kind: "Reset", Verbs: metav1.Verbs{"create"}},
	}}}
	kind := gv.WithKind("Gadget")
	catalog := Catalog{Resources: map[schema.GroupVersionKind]ResourceInfo{
		kind: {Definition: kind, Plural: "stale-gadgets", ShortNames: []string{"old"}, Subresources: []string{"scale"}},
	}}
	err := catalog.Discover(partialResourceDiscovery{lists: lists, err: failure})
	if !discovery.IsGroupDiscoveryFailedError(err) {
		t.Fatalf("expected a partial-discovery warning, got %v", err)
	}
	index := catalog.RelationIndex()
	got, err := index.Resolve("g")
	if err != nil || got != kind || !catalog.Resources[kind].Namespaced || catalog.HasSubresource(kind, "scale") || !catalog.HasSubresource(kind, "reset") {
		t.Fatalf("available API group: %s, %v", got, err)
	}
	for _, old := range []string{"old", "stale-gadgets"} {
		if _, err := index.Resolve(old); err == nil {
			t.Errorf("discovery retained old spelling %q", old)
		}
	}
	err = catalog.Discover(partialResourceDiscovery{err: failure})
	if err == nil || discovery.IsGroupDiscoveryFailedError(err) || !strings.Contains(err.Error(), "unavailable.example") {
		t.Fatalf("failure of every API group must stop discovery: %v", err)
	}
}

func TestFileCRDOverridesResourceDiscoveryPerVersion(t *testing.T) {
	gk := schema.GroupKind{Group: "books.example", Kind: "Book"}
	v1, v2 := gk.WithVersion("v1"), gk.WithVersion("v2")
	c := Catalog{Resources: map[schema.GroupVersionKind]ResourceInfo{
		v1: {Definition: v1, ShortNames: []string{"old"}, Namespaced: true, ScopeKnown: true},
	}}
	c.RegisterFileCRD(&unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"group": gk.Group, "scope": "Cluster",
			"names": map[string]any{"kind": gk.Kind, "plural": "shelves", "singular": "volume", "shortNames": []any{"bk"}},
			"versions": []any{
				map[string]any{"name": "v1", "served": true, "subresources": map[string]any{"status": map[string]any{}}},
				map[string]any{"name": "v2", "served": true, "subresources": map[string]any{"scale": map[string]any{}}},
				map[string]any{"name": "v3", "served": false},
			},
		},
	}})
	for _, kind := range []schema.GroupVersionKind{v1, v2} {
		got := c.Resources[kind]
		if !got.ScopeKnown || got.Namespaced || got.Plural != "shelves" || got.Singular != "volume" || !slices.Equal(got.ShortNames, []string{"bk"}) {
			t.Errorf("%s metadata = %+v", kind, got)
		}
	}
	if !c.HasSubresource(v1, "status") || c.HasSubresource(v1, "scale") || !c.HasSubresource(v2, "scale") || c.HasSubresource(v2, "status") {
		t.Errorf("per-version subresources: v1=%v v2=%v", c.Resources[v1].Subresources, c.Resources[v2].Subresources)
	}
	if _, ok := c.Resources[gk.WithVersion("v3")]; ok {
		t.Fatal("registered an unserved version")
	}
	if got, err := c.RelationIndex().Resolve("bk"); err != nil || got != v2 {
		t.Fatalf("preferred CRD version: %v, %v", got, err)
	}
}

func TestVirtualScopeUsesServedParentVersion(t *testing.T) {
	gk := schema.GroupKind{Group: "work.example", Kind: "Board"}
	base, served := gk.WithVersion("v1"), gk.WithVersion("v1beta1")
	child := schema.GroupVersionKind{Group: VirtualGroup, Version: "v1", Kind: "Card"}
	c := Catalog{
		Virtual:   map[schema.GroupVersionKind]*VirtualResource{child: {Root: base}},
		Preferred: map[schema.GroupKind]schema.GroupVersionKind{gk: served},
		Resources: map[schema.GroupVersionKind]ResourceInfo{
			base: {Definition: base}, served: {Definition: base, ScopeKnown: true, Namespaced: true},
		},
	}
	if got := c.VirtualMapping(child).Scope.Name(); got != meta.RESTScopeNameNamespace {
		t.Fatalf("virtual scope = %s", got)
	}
}
