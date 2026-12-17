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

func TestDeploymentTemplateEnvView(t *testing.T) {
	const file = "testdata/deployment-env.yaml"
	f := newRelationFixture(t, file, "apps")
	for _, args := range [][]string{
		{"deploy/web", "--view", "env"},
		{"deploy/web", "--offline", "-f", file, "--view", "deploy/env"},
	} {
		testutil.CheckRows(t, f.success("", args...), `NAMESPACE NAME SOURCE VALUE
demo web
├── Container app
│ ├── Env APP_LOG ConfigMap/settings#LOG info
│ ├── Env APP_MODE literal production
│ ├── Env USER Secret/auth#user alice
│ └── Env POD_NAME fieldRef/metadata.name <runtime>
└── Init container setup
├── Env INIT_user Secret/auth#user alice
└── Env APP_MODE ConfigMap/settings#MODE default`)
	}
	if f.requested("/pods") || f.requested("/replicasets") {
		t.Fatalf("template view fetched workload children: %v", f.requests)
	}
}

// The target's plural and cluster scope must come from discovery. Neither its
// name nor its value map follows the conventions of the bundled Pod view.
func newScopedRelationAPI(t *testing.T, targetPath string) *apiFixture {
	t.Helper()
	group := schema.GroupVersion{Group: "example.com", Version: "v1"}
	widget := testutil.Object(group.WithKind("Widget"), "demo", "one")
	widget.Object["spec"] = map[string]any{"backends": []any{
		map[string]any{"name": "front", "settings": map[string]any{"name": "shared", "key": "tone.blue"}},
		map[string]any{"name": "worker", "settings": map[string]any{"name": "shared", "key": "tone.red"}},
	}}
	book := testutil.Object(group.WithKind("ColorBook"), "", "shared")
	book.SetLabels(map[string]string{"tone.blue": "label-blue", "tone.red": "label-red"})
	book.Object["spec"] = map[string]any{"entries": map[string]any{"tone.blue": "azure", "tone.red": "ruby", "extra": "unselected"}}
	verbs := metav1.Verbs{"get", "list"}
	f := newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/example.com/v1":
			testutil.WriteJSON(w, metav1.APIResourceList{GroupVersion: group.String(), APIResources: []metav1.APIResource{
				{Name: "widgets", SingularName: "widget", Kind: "Widget", Namespaced: true, Verbs: verbs},
				{Name: "palettes", SingularName: "palette", Kind: "ColorBook", Verbs: verbs},
			}})
		case "/apis/example.com/v1/namespaces/demo/widgets/one":
			testutil.WriteJSON(w, widget)
		case "/apis/example.com/v1/namespaces/demo/widgets":
			testutil.WriteJSON(w, map[string]any{"apiVersion": group.String(), "kind": "WidgetList", "items": []any{widget}})
		case "/apis/example.com/v1/palettes/shared":
			if strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadata") {
				testutil.WriteJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadata", "metadata": book.Object["metadata"]})
			} else {
				testutil.WriteJSON(w, book)
			}
		default:
			serveFixtureObjects(w, r)
		}
	})
	testutil.WriteManifest(t, f.views, "resource/widget/resource.yaml", "Resource", "widget", `resource: {apiVersion: example.com/v1, kind: Widget}
scopes:
  backend: {path: '.spec.backends[*]'}
relations:
  - id: settings
    from: backend
    via: nameRef
    bind: {path: .settings, name: .name, key: .key}
    to: {apiVersion: example.com/v1, kind: ColorBook}
`)
	testutil.WriteView(t, f.views, "resource/widget/colors.yaml", "example.com/v1", "Widget", "colors", `rows:
  - label: Backend
    sources:
      - from: backend
        name: .name
        value: [{relation: settings, targetPath: `+targetPath+`}]
`)
	return f
}

func TestCLIScopedRelationsUseDiscoveryAndSharedObjects(t *testing.T) {
	for _, tc := range []struct{ name, anchor, query string }{
		{"direct", "widget/one", ""},
		{"viewTargetOutsideQuery", "widget/one", "widgets"},
		{"forward", "widget/one", "widgets -> palettes"},
		{"reverse", "palette/shared", "palettes <- widgets"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopedRelationAPI(t, ".spec.entries")
			args := []string{tc.anchor, "--view", "colors"}
			if tc.query != "" {
				args = append(args, "--query", tc.query)
			}
			out := f.success("", args...)
			words := strings.Join(strings.Fields(out), " ")
			for _, want := range []string{"Backend front ColorBook/shared#tone.blue azure", "Backend worker ColorBook/shared#tone.red ruby"} {
				if !strings.Contains(words, want) {
					t.Fatalf("missing %q in\n%s", want, out)
				}
			}
			if strings.Contains(out, "unselected") {
				t.Fatal("projected unrelated map key")
			}
			if tc.name == "forward" || tc.name == "reverse" {
				var visible int
				for _, line := range strings.Split(out, "\n") {
					if strings.HasSuffix(strings.TrimSpace(line), "ColorBook/shared") {
						visible++
					}
				}
				if visible != 1 {
					t.Errorf("expected one shared target in tree: %s", out)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			var full int
			for i, path := range f.requests {
				if path == "/apis/example.com/v1/palettes/shared" && !strings.Contains(f.accepts[i], "PartialObjectMetadata") {
					full++
				}
			}
			if full != 1 {
				t.Errorf("got %d full palette GETs, want one; requests %v", full, f.requests)
			}
		})
	}
}

func TestCLIScopedRelationReadsTargetMetadata(t *testing.T) {
	f := newScopedRelationAPI(t, ".metadata.labels")
	out := f.success("", "widget/one", "--view", "colors")
	if !strings.Contains(out, "label-blue") || !strings.Contains(out, "label-red") {
		t.Fatal(out)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var reads int
	for i, path := range f.requests {
		if path == "/apis/example.com/v1/palettes/shared" {
			reads++
			if !strings.Contains(f.accepts[i], "PartialObjectMetadata") {
				t.Error("requested full target for metadata-only path")
			}
		}
	}
	if reads != 1 {
		t.Errorf("got %d metadata GETs, want one", reads)
	}
}

func TestCLIEnvReadsOnlyItsValueRelations(t *testing.T) {
	f := newRelationAPI(t)
	out := f.success("", "pod/db-0", "--view", "env")
	if !strings.Contains(out, "app-user") || !strings.Contains(out, "info") || f.requested("/secrets/db-tls") {
		t.Fatalf("env should read only its bound sources: %s", out)
	}
	out = f.success("", "pod/db-0", "--query", "pods -> secrets")
	if !strings.Contains(out, "Secret/db-tls") || !strings.Contains(out, "Secret/db-auth") {
		t.Fatalf("the query should still include volume and environment references: %s", out)
	}
}

func TestCLIReverseMetadataRelationFetchesOnlyMatchingSecret(t *testing.T) {
	f := newRelationAPI(t)
	testutil.WriteManifest(t, f.views, "resource/secret/resource.yaml", "Resource", "secret", `resource: {apiVersion: v1, kind: Secret}
relations:
  - {id: settings, via: nameRef, path: .metadata.annotations.settings, to: {apiVersion: v1, kind: ConfigMap}}
`)
	testutil.WriteView(t, f.views, "resource/secret/detail.yaml", "v1", "Secret", "detail", "columns: [{header: DETAIL, path: .data.username}]")
	out := f.success("", "configmap/settings", "--query", "configmaps <- secrets", "--view", "detail")
	if !strings.Contains(out, "Secret/db-tls") || strings.Contains(out, "Secret/db-auth") {
		t.Fatal(out)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var reads []string
	const collection = "/api/v1/namespaces/demo/secrets"
	for i, request := range f.requests {
		path, _, _ := strings.Cut(request, "?")
		if !strings.HasPrefix(path, collection) {
			continue
		}
		mode := "full"
		if strings.Contains(f.accepts[i], "PartialObjectMetadata") {
			mode = "metadata"
		}
		reads = append(reads, mode+" "+path)
	}
	if !slices.Equal(reads, []string{"metadata " + collection, "full " + collection + "/db-tls"}) {
		t.Fatalf("Secret requests: %v", reads)
	}
}

func TestProjectedValueStaysOutOfFormatErrors(t *testing.T) {
	f := newRelationAPI(t)
	testutil.WriteView(t, f.views, "resource/pod/typed-env.yaml", "v1", "Pod", "typed-env", `rows:
  - label: Env
    under: container
    columns: [{header: SIZE, path: .value, type: bytes}]
    sources:
      - from: variable
        name: .name
        value: [{relation: env-secret, targetPath: .data, decode: base64}]
`)
	code, out, diagnostic := f.run("", "pod/db-0", "--view", "typed-env")
	if code == 0 || !strings.Contains(diagnostic, "SIZE") || strings.Contains(out+diagnostic, "app-user") {
		t.Fatalf("unexpected projected-column failure: code=%d, mentions column=%t, leaks value=%t",
			code, strings.Contains(diagnostic, "SIZE"), strings.Contains(out+diagnostic, "app-user"))
	}
}
