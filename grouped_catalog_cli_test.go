package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestGroupedCatalogOverviewWorksOffline(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken-config", "{"))
	testutil.WriteManifest(t, dir, "resource/zoo.example/solitaire/resource.yaml", "Resource", "solitaire", "resource: {apiVersion: zoo.example/v1, kind: Solitaire}\n")
	code, out, diagnostic := runLayoutCLI("", "relations")
	if code != 0 || diagnostic != "" {
		t.Fatalf("offline relations: %d, %s", code, diagnostic)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if got := strings.Fields(lines[0]); !slices.Equal(got, []string{"GROUP", "QUERY", "RELATIONS"}) {
		t.Fatalf("overview columns %v", got)
	}
	var previousGroup, previousQuery string
	want := map[string]string{
		"apps":        "deployments -> replicasets",
		"core":        "pods -> secrets",
		"zoo.example": "solitaire",
	}
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			t.Fatalf("incomplete resource row %q", line)
		}
		group, query := fields[0], fields[1]
		if len(fields) >= 4 && (fields[2] == "->" || fields[2] == "<-") {
			query = strings.Join(fields[1:4], " ")
		}
		if group < previousGroup || group == previousGroup && query < previousQuery {
			t.Fatalf("unordered catalog row %q/%q after %q/%q", group, query, previousGroup, previousQuery)
		}
		previousGroup, previousQuery = group, query
		if fragment, ok := want[group]; ok && strings.Contains(strings.ToLower(strings.Join(fields[1:], " ")), fragment) {
			delete(want, group)
		}
	}
	if len(want) != 0 {
		t.Errorf("overview missing resource rows in %v", want)
	}
	code, out, diagnostic = runLayoutCLI("", "relations", "--discover")
	if code == 0 || out != "" || diagnostic == "" {
		t.Fatalf("explicit discovery with an invalid kubeconfig: exit %d, stderr %q", code, diagnostic)
	}
}

func TestGroupedCatalogPreservesFlatViewOverrides(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteView(t, f.views, "resource/pod/image.yaml", "v1", "Pod", "image", "columns: [{header: FLAT-OVERRIDE, path: .metadata.name}]")
	testutil.WriteView(t, f.views, "resource/core/pod/zone.yaml", "v1", "Pod", "zone", "columns: [{header: GROUP-VIEW, path: .metadata.namespace}]")
	testutil.WriteManifest(t, f.views, "resource/tenant.example/pod/resource.yaml", "Resource", "pod", `resource: {apiVersion: tenant.example/v1, kind: Pod}
relations:
  - {id: upstream, via: nameRef, path: .spec.source, to: {apiVersion: v1, kind: Pod}}
`)
	testutil.WriteView(t, f.views, "resource/tenant.example/pod/tenant.yaml", "tenant.example/v1", "Pod", "tenant", "columns: [{header: TENANT, path: .metadata.name}]")
	testutil.CheckRows(t, f.success("", "po/web", "--view", "pod/image,pod/zone"), "NAMESPACE NAME FLAT-OVERRIDE GROUP-VIEW\ndemo web web demo")
	out := f.success("", "relations", "Pod.v1.tenant.example", "pods", "--show-views")
	views := make(map[string][]string)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || slices.Contains(fields, "->") {
			continue
		}
		for _, view := range fields[1:] {
			views[fields[0]] = append(views[fields[0]], strings.TrimSuffix(view, ","))
		}
	}
	core, tenant := views["pods"], views["Pod.v1.tenant.example"]
	if !slices.Contains(core, "zone") || !slices.Contains(core, "image") || slices.Contains(core, "tenant") ||
		!slices.Contains(tenant, "tenant") || slices.Contains(tenant, "zone") || slices.Contains(tenant, "image") {
		t.Fatalf("views crossed the core/tenant boundary:\n%s", out)
	}

	testutil.WriteView(t, f.views, "resource/deployment/apps-only.yaml", "apps/v1", "Deployment", "apps-only", "columns: [{header: APPS, path: .metadata.name}]")
	testutil.WriteManifest(t, f.views, "resource/tenant.example/deployment/resource.yaml", "Resource", "deployment", `resource: {apiVersion: tenant.example/v1, kind: Deployment}
relations:
  - {id: upstream, via: nameRef, path: .spec.source, to: {apiVersion: v1, kind: Pod}}
`)
	testutil.CheckRows(t, f.success("", "deploy/api", "--view", "apps-only"), "NAMESPACE NAME APPS\ndemo api api")
	out = f.success("", "relations", "Deployment.v1.tenant.example", "pods", "--show-views")
	if strings.Contains(out, "apps-only") {
		t.Fatalf("legacy Deployment view inherited by tenant.example/Deployment:\n%s", out)
	}
}

func TestGroupedCatalogViewsDisambiguateKinds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken-config", "{"))
	const column = "columns: [{header: SOURCE, path: .metadata.name}]"
	for _, group := range []string{"cat", "dog"} {
		base := "resource/" + group + ".example/widget/"
		testutil.WriteManifest(t, dir, base+"resource.yaml", "Resource", group, "resource: {apiVersion: "+group+".example/v1, kind: Widget}\n")
		testutil.WriteView(t, dir, base+group+".yaml", group+".example/v1", "Widget", group, column)
	}
	code, out, diagnostic := runLayoutCLI("", "layouts", "widget")
	if code == 0 || out != "" || !strings.Contains(diagnostic, "Widget.v1.cat.example") || !strings.Contains(diagnostic, "Widget.v1.dog.example") {
		t.Fatalf("ambiguous offline kind: exit %d, stdout %q, stderr %q", code, out, diagnostic)
	}
	for _, tc := range []struct{ name, view, other string }{
		{"widgets.cat.example", "cat", "dog"}, {"Widget.v1.dog.example", "dog", "cat"},
	} {
		code, out, diagnostic := runLayoutCLI("", "layouts", tc.name)
		views := strings.Fields(out)
		if code != 0 || diagnostic != "" || !slices.Contains(views, tc.view) || slices.Contains(views, tc.other) {
			t.Errorf("views %s: exit %d, stdout %q, stderr %q", tc.name, code, out, diagnostic)
		}
	}
	testutil.WriteFile(t, dir, "resource/legacy/site.yaml", column)
	code, out, diagnostic = runLayoutCLI("", "layouts", "legacy")
	if code == 0 || out != "" || !strings.Contains(diagnostic, `unknown resource "legacy"`) {
		t.Fatalf("expected an unknown resource diagnostic: exit %d, stdout %q, stderr %q", code, out, diagnostic)
	}
}

// This API serves ColorBook under an irregular plural and a short name that are
// deliberately absent in the local YAML. Both versions expose the same resource.
func newCatalogDiscoveryFixture(t *testing.T) *apiFixture {
	t.Helper()
	gv := schema.GroupVersion{Group: "example.com", Version: "v1"}
	book := testutil.Object(gv.WithKind("ColorBook"), "demo", "ink")
	book.Object["spec"] = map[string]any{"pod": "web"}
	hpa := testutil.Object(schema.GroupVersion{Group: "autoscaling", Version: "v2"}.WithKind("HorizontalPodAutoscaler"), "demo", "books")
	hpa.Object["spec"] = map[string]any{"scaleTargetRef": map[string]any{"apiVersion": gv.String(), "kind": "ColorBook", "name": "ink"}}
	return newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis":
			v1 := metav1.GroupVersionForDiscovery{GroupVersion: gv.String(), Version: "v1"}
			beta := metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1beta1", Version: "v1beta1"}
			scaling := metav1.GroupVersionForDiscovery{GroupVersion: "autoscaling/v2", Version: "v2"}
			testutil.WriteJSON(w, metav1.APIGroupList{Groups: []metav1.APIGroup{
				{Name: gv.Group, PreferredVersion: v1, Versions: []metav1.GroupVersionForDiscovery{v1, beta}},
				{Name: "autoscaling", PreferredVersion: scaling, Versions: []metav1.GroupVersionForDiscovery{scaling}},
			}})
		case "/apis/autoscaling/v2":
			testutil.WriteJSON(w, metav1.APIResourceList{GroupVersion: "autoscaling/v2", APIResources: []metav1.APIResource{
				{Name: "horizontalpodautoscalers", SingularName: "horizontalpodautoscaler", Kind: "HorizontalPodAutoscaler", ShortNames: []string{"hpa"}, Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
			}})
		case "/apis/autoscaling/v2/namespaces/demo/horizontalpodautoscalers/books":
			testutil.WriteJSON(w, hpa)
		case "/apis/example.com/v1", "/apis/example.com/v1beta1":
			testutil.WriteJSON(w, metav1.APIResourceList{GroupVersion: strings.TrimPrefix(r.URL.Path, "/apis/"), APIResources: []metav1.APIResource{
				{Name: "palettes", SingularName: "palette", Kind: "ColorBook", ShortNames: []string{"pal"}, Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
				{Name: "palettes/scale", Group: "autoscaling", Version: "v1", Kind: "Scale", Namespaced: true, Verbs: metav1.Verbs{"get"}},
				{Name: "palettes/status", Kind: "SubresourceOnly", Namespaced: true, Verbs: metav1.Verbs{"get"}},
				{Name: "journals", SingularName: "journal", Kind: "Ledger", ShortNames: []string{"jr"}, Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
				{Name: "reviews", Kind: "CreationOnly", Verbs: metav1.Verbs{"create"}},
			}})
		case "/apis/example.com/v1/namespaces/demo/palettes/ink", "/apis/example.com/v1beta1/namespaces/demo/palettes/ink":
			result := book.DeepCopy()
			result.SetAPIVersion(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/apis/"), "/namespaces/demo/palettes/ink"))
			testutil.WriteJSON(w, result)
		case "/apis/example.com/v1/namespaces/demo/palettes":
			testutil.WriteJSON(w, map[string]any{"apiVersion": gv.String(), "kind": "ColorBookList", "items": []any{book}})
		default:
			serveFixtureObjects(w, r)
		}
	})
}

func TestGroupedCatalogDiscoveryAndConfiguredCRD(t *testing.T) {
	f := newCatalogDiscoveryFixture(t)
	baseline := f.success("", "relations")
	if strings.Contains(baseline, "example.com") || f.requested("/api") {
		t.Fatal("offline overview consulted discovery")
	}
	out := f.success("", "relations", "--discover")
	var found bool
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(strings.ToLower(line))
		if len(fields) > 1 && fields[0] == "example.com" && (strings.Contains(fields[1], "colorbook") || strings.Contains(fields[1], "palette")) {
			found = true
		}
	}
	if !found || strings.Contains(strings.ToLower(out), "subresourceonly") || strings.Contains(strings.ToLower(out), "creationonly") {
		t.Fatalf("unexpected discovered CRD resources (found ColorBook %t)", found)
	}
	if !f.requested("/apis/example.com/v1") || f.requested("/palettes") || f.requested("/namespaces/") {
		t.Fatal("discovery should identify available kinds using API metadata only")
	}
	isolated := f.success("", "relations", "jr", "--discover")
	if !strings.Contains(strings.ToLower(isolated), "no configured relations") {
		t.Fatalf("discovery invented configured neighbors for an unconfigured CRD:\n%s", isolated)
	}
	scalable := f.success("", "relations", "pal", "--discover")
	if !strings.Contains(scalable, "<-") || !strings.Contains(scalable, "scale-target") {
		t.Fatalf("missing incoming HPA relation on a CRD serving /scale:\n%s", scalable)
	}
	hpaPath := strings.TrimSpace(f.success("", "relations", "hpa", "pal", "--discover"))
	if tree := f.success("", "hpa/books", "--query", hpaPath, "--view", "name"); !strings.Contains(tree, "ColorBook/ink") {
		t.Fatalf("query %s missed the HPA's custom scale target:\n%s", hpaPath, tree)
	}
	testutil.WriteManifest(t, f.views, "resource/example.com/colorbook/resource.yaml", "Resource", "colorbook", `resource: {apiVersion: example.com/v1, kind: ColorBook}
versions: [v1beta1]
relations:
  - {id: reader, via: nameRef, path: .spec.pod, to: {apiVersion: v1, kind: Pod}}
`)
	const pigment = "columns: [{header: PIGMENT, path: .metadata.name}]"
	testutil.WriteView(t, f.views, "resource/example.com/colorbook/pigment.yaml", "example.com/v1", "ColorBook", "pigment", pigment)
	testutil.WriteView(t, f.views, "resource/other-layout/beta/pigment.yaml", "example.com/v1beta1", "ColorBook", "pigment", pigment)
	for _, tc := range []struct{ source, target, anchor, arrow string }{
		{"pal", "po", "pal/ink", "->"},
		{"po", "palettes", "po/web", "<-"},
		{"ColorBook.v1beta1.example.com", "po", "palettes.v1beta1.example.com/ink", "->"},
	} {
		details := f.success("", "relations", tc.source, tc.target, "--discover", "--show-views")
		path, _, _ := strings.Cut(details, "\n")
		if !strings.Contains(path, tc.arrow) || !strings.Contains(details, "pigment") {
			t.Fatalf("expected direction %s and the grouped local view:\n%s", tc.arrow, details)
		}
		if strings.Contains(tc.source, "v1beta1") && !strings.Contains(path, "v1beta1") {
			t.Fatalf("path lost the selected API version: %s", path)
		}
		result := f.success("", tc.anchor, "--query", path, "--view", "pigment")
		for _, item := range []string{"ColorBook/ink", "Pod/web", "PIGMENT"} {
			if !strings.Contains(result, item) {
				t.Fatalf("discovered route %q did not return %q:\n%s", path, item, result)
			}
		}
	}
	if !f.requested("/apis/example.com/v1beta1/namespaces/demo/palettes/ink") {
		t.Fatal("the qualified query did not read the explicitly selected API version")
	}
}

func TestGroupedCatalogRetainsHealthyDiscoveryGroups(t *testing.T) {
	f := newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis":
			groups := metav1.APIGroupList{}
			for _, group := range []string{"example.com", "unavailable.example"} {
				version := metav1.GroupVersionForDiscovery{GroupVersion: group + "/v1", Version: "v1"}
				groups.Groups = append(groups.Groups, metav1.APIGroup{Name: group, Versions: []metav1.GroupVersionForDiscovery{version}, PreferredVersion: version})
			}
			testutil.WriteJSON(w, groups)
		case "/apis/unavailable.example/v1":
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			serveFixtureObjects(w, r)
		}
	})
	code, out, diagnostic := f.run("", "relations", "--discover")
	if code != 0 || !strings.Contains(out, "Widget.v1.example.com") || !strings.Contains(diagnostic, "unavailable.example") {
		t.Fatalf("incomplete discovery: exit %d, healthy widget shown %t, stderr %q", code, strings.Contains(out, "Widget.v1.example.com"), diagnostic)
	}
}

func TestGroupedCatalogBuiltinQueries(t *testing.T) {
	f := newRelationFixture(t, "testdata/grouped-topology.yaml", "networking.k8s.io", "rbac.authorization.k8s.io")
	testutil.WriteView(t, f.views, "resource/core/persistentvolumeclaim/site.yaml", "v1", "PersistentVolumeClaim", "site", "columns: [{header: SITE, path: .metadata.labels.site}]")
	for _, tc := range []struct {
		name, anchor, query, view, namespace string
		want, absent                         []string
	}{
		{"ingress backend and service selector", "ingress/shop", "ingresses -> services -> pods", "name", "demo",
			[]string{"Ingress/shop", "Service/storefront", "Pod/green"}, []string{"Pod/worker", "Pod/elsewhere"}},
		{"reversed service selector", "pod/green", "pods <- services <- ingresses", "name", "demo",
			[]string{"Pod/green", "Service/storefront", "Ingress/shop"}, []string{"Service/external"}},
		{"service without selector", "service/external", "services -> pods", "name", "demo",
			[]string{"Service/external"}, []string{"Pod/"}},
		{"cross namespace claim", "persistentvolume/west-volume", "persistentvolumes -> persistentvolumeclaims", "site", "demo",
			[]string{"PersistentVolume/west-volume", "PersistentVolumeClaim/data", "western-site"}, []string{"primary-site"}},
		{"reversed claim reference and uid", "persistentvolumeclaim/data", "persistentvolumeclaims <- persistentvolumes", "name", "west",
			[]string{"PersistentVolumeClaim/data", "PersistentVolume/west-volume"}, []string{"PersistentVolume/demo-volume", "PersistentVolume/old-volume"}},
		{"cluster role reference", "clusterrole/reader", "clusterroles <- rolebindings", "name", "demo",
			[]string{"ClusterRole/reader", "RoleBinding/cluster-read"}, []string{"RoleBinding/local-read"}},
		{"local role reference", "rolebinding/local-read", "rolebindings -> roles", "name", "demo",
			[]string{"RoleBinding/local-read", "Role/reader"}, []string{"ClusterRole/reader"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, diagnostic := f.run("", tc.anchor, "-n", tc.namespace, "--query", tc.query, "--view", tc.view)
			if code != 0 || diagnostic != "" {
				t.Fatalf("%s (--query %q): %d %s", tc.anchor, tc.query, code, diagnostic)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("%s missing in\n%s", want, out)
				}
			}
			for _, forbidden := range tc.absent {
				if strings.Contains(out, forbidden) {
					t.Errorf("unexpected %s in\n%s", forbidden, out)
				}
			}
		})
	}
}

func TestGroupedCatalogProjectsVolumeClaimInItsNamespace(t *testing.T) {
	f := newRelationFixture(t, "testdata/grouped-topology.yaml", "networking.k8s.io", "rbac.authorization.k8s.io")
	testutil.WriteView(t, f.views, "resource/core/persistentvolume/claim-site.yaml", "v1", "PersistentVolume", "claim-site", `rows:
  - label: Claim
    sources:
      - name: .spec.claimRef.name
        value: [{relation: claim, targetPath: .metadata.labels.site}]
`)
	out := f.success("", "persistentvolume/west-volume", "-n", "demo", "--view", "claim-site")
	if !strings.Contains(out, "western-site") || strings.Contains(out, "primary-site") {
		t.Fatalf("projected claim was not resolved in west:\n%s", out)
	}
	_, out, _ = f.run("", "persistentvolume/old-volume", "-n", "demo", "--view", "claim-site")
	if strings.Contains(out, "western-site") || strings.Contains(out, "primary-site") {
		t.Fatalf("projected a claim with a stale UID:\n%s", out)
	}
}
