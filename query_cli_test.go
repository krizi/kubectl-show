package main

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestCLIQueryPreflight(t *testing.T) {
	f := newAPIFixture(t)
	for _, tc := range []struct {
		query, view, diagnostic string
	}{
		{"pods <-", "overview", "<-"},
		{"pods <- widgets", "overview", "Widget"},
		{"pods", "unknown-view", "unknown-view"},
	} {
		code, output, diagnostic := f.run("", "pods", "--query", tc.query, "--view", tc.view)
		if code == 0 || output != "" || !strings.Contains(strings.ToLower(diagnostic), strings.ToLower(tc.diagnostic)) {
			t.Errorf("%s (%s): code=%d, stdout=%q, stderr=%q", tc.query, tc.view, code, output, diagnostic)
		}
	}
	if f.requested("/namespaces/") {
		t.Fatal("preflight fetched objects before checking the whole query and its views")
	}
}

func TestCLIListsCertificateViewsOffline(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	for _, spelling := range []string{"certificate", "certificates", "certificates.cert-manager.io", "cert/db"} {
		code, out, diagnostic := runLayoutCLI("", "layouts", spelling)
		names := strings.Fields(out)
		if code != 0 || !slices.Contains(names, "cn") || !slices.Contains(names, "issuer") || slices.Contains(names, "resource") {
			t.Errorf("%s: views=%q, stderr=%q", spelling, out, diagnostic)
		}
	}
}

func newRelationAPI(t *testing.T) *apiFixture {
	t.Helper()
	return newRelationFixture(t, "testdata/query.yaml", "apps", "cert-manager.io")
}

func newRelationFixture(t *testing.T, file string, groups ...string) *apiFixture {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var objects unstructured.UnstructuredList
	if err := yaml.Unmarshal(data, &objects); err != nil {
		t.Fatal(err)
	}
	resources := map[string][]metav1.APIResource{}
	short := map[string]string{"StatefulSet": "sts", "Pod": "po", "Service": "svc", "PersistentVolume": "pv", "PersistentVolumeClaim": "pvc", "StorageClass": "sc", "Deployment": "deploy", "Certificate": "cert"}
	for _, obj := range objects.Items {
		gv, kind := obj.GetAPIVersion(), obj.GetKind()
		if slices.ContainsFunc(resources[gv], func(r metav1.APIResource) bool { return r.Kind == kind }) {
			continue
		}
		resourceKind := obj.GroupVersionKind()
		if resourceKind.Group == "metrics.k8s.io" {
			// PodMetrics and NodeMetrics are served as pods and nodes.
			resourceKind.Kind = strings.TrimSuffix(kind, "Metrics")
		}
		plural, singular := meta.UnsafeGuessKindToResource(resourceKind)
		resource := metav1.APIResource{Name: plural.Resource, SingularName: singular.Resource, Kind: kind, Namespaced: obj.GetNamespace() != "", Verbs: metav1.Verbs{"get", "list"}}
		if alias := short[kind]; alias != "" {
			resource.ShortNames = []string{alias}
		}
		resources[gv] = append(resources[gv], resource)
	}
	return newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		write := func(value any) { _ = json.NewEncoder(w).Encode(value) }
		switch r.URL.Path {
		case "/api":
			write(metav1.APIVersions{Versions: []string{"v1"}})
			return
		case "/apis":
			list := metav1.APIGroupList{}
			for _, group := range groups {
				name, apiVersion, explicit := strings.Cut(group, "/")
				if !explicit {
					apiVersion = "v1"
				}
				version := metav1.GroupVersionForDiscovery{GroupVersion: name + "/" + apiVersion, Version: apiVersion}
				list.Groups = append(list.Groups, metav1.APIGroup{Name: name, Versions: []metav1.GroupVersionForDiscovery{version}, PreferredVersion: version})
			}
			write(list)
			return
		}
		for gv, kinds := range resources {
			base := "/apis/" + gv
			if gv == "v1" {
				base = "/api/v1"
			}
			if r.URL.Path == base {
				write(metav1.APIResourceList{GroupVersion: gv, APIResources: kinds})
				return
			}
			relative, match := strings.CutPrefix(r.URL.Path, base+"/")
			if !match {
				continue
			}
			parts := strings.Split(relative, "/")
			namespace := ""
			if len(parts) > 2 && parts[0] == "namespaces" {
				namespace, parts = parts[1], parts[2:]
			}
			for _, resource := range kinds {
				if parts[0] != resource.Name || len(parts) > 2 {
					continue
				}
				selector, err := labels.Parse(r.URL.Query().Get("labelSelector"))
				if err != nil {
					t.Error(err)
					return
				}
				items := []any{}
				metadataOnly := strings.Contains(r.Header.Get("Accept"), "as=PartialObjectMetadata")
				for _, obj := range objects.Items {
					if obj.GetKind() != resource.Kind || obj.GetAPIVersion() != gv || (namespace != "" && namespace != obj.GetNamespace()) || !selector.Matches(labels.Set(obj.GetLabels())) {
						continue
					}
					value := obj.Object
					if metadataOnly {
						value = map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadata", "metadata": value["metadata"]}
					}
					if len(parts) == 2 && parts[1] == obj.GetName() {
						write(value)
						return
					}
					items = append(items, value)
				}
				if len(parts) == 1 {
					listKind := resource.Kind + "List"
					if metadataOnly {
						gv, listKind = "meta.k8s.io/v1", "PartialObjectMetadataList"
					}
					write(map[string]any{"apiVersion": gv, "kind": listKind, "items": items})
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)
		write(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Code: 404, Reason: metav1.StatusReasonNotFound, Message: "fixture object not found"})
	})
}

func TestCLIQueryMixedArrowsAndViews(t *testing.T) {
	f := newRelationAPI(t)
	query := "sts -> pods -> secrets <- certificates"
	output := f.success("", "po", "-l", "app=db", "--query", query, "--view", "resources,env,cn,issuer")
	testutil.CheckRows(t, output, `NAMESPACE NAME CPU-REQ MEMORY-REQ SOURCE VALUE CN ISSUER
demo StatefulSet/db
└── Pod/db-0
├── Container db 100 mCPU 128.0 MiB
│ ├── Env LOG_LEVEL ConfigMap/settings#level info
│ └── Env DB_USER Secret/db-auth#username app-user
├── Secret/db-tls
│ └── Certificate/db-cert db.example.test ClusterIssuer/homelab
└── Secret/db-auth`)
	for _, absent := range []string{"db-1", "namespace-cert", "demo-only", "ZGVtby1vbmx5"} {
		if strings.Contains(output, absent) {
			t.Errorf("unexpected %q in\n%s", absent, output)
		}
	}
	if !f.requested("labelSelector=app%3Ddb") {
		t.Fatal("the API did not receive the Pod selector")
	}
}

func TestCLIQueryHiddenLayersAndTypedIssuer(t *testing.T) {
	f := newRelationAPI(t)
	for _, tc := range []struct{ anchor, query, want, absent string }{
		{"pod/app-xyz", "deploy -> pods", "Pod/app-xyz", "ReplicaSet/"},
		{"deployment/app", "pods <- deployments", "Deployment/app", "ReplicaSet/"},
		{"pod/db-0", "sts -> secrets", "Secret/db-tls", "Pod/db-0"},
		{"clusterissuer/homelab", "clusterissuers <- certificates", "Certificate/db-cert", "Certificate/namespace-cert"},
		{"issuer/homelab", "issuers <- certificates", "Certificate/namespace-cert", "Certificate/db-cert"},
		{"certificate/db-cert", "certificates -> clusterissuers", "ClusterIssuer/homelab", "Certificate/namespace-cert"},
		{"certificate/namespace-cert", "certificates -> issuers", "Issuer/homelab", "ClusterIssuer/homelab"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got := f.success("", tc.anchor, "--query", tc.query)
			if !strings.Contains(got, tc.want) || strings.Contains(got, tc.absent) {
				t.Fatalf("%s %q:\n%s", tc.anchor, tc.query, got)
			}
		})
	}
	got := f.success("", "pod/db-0", "--view", "env")
	if !strings.Contains(got, "app-user") || !strings.Contains(got, "info") {
		t.Fatalf("standalone env view:\n%s", got)
	}
}

func TestCLIQueryPodNodeAssignment(t *testing.T) {
	f := newRelationAPI(t)
	out := f.success("", "pods", "--query", "statefulsets -> pods -> nodes")
	testutil.CheckRows(t, out, `NAMESPACE NAME
demo StatefulSet/db
├── Pod/db-0
- │ └── Node/worker-a
└── Pod/db-1`)
	if !f.requested("/api/v1/nodes/worker-a") || f.requested("/api/v1/nodes?") {
		t.Fatal("expected a named GET for the assigned Node without listing candidate Nodes")
	}

	out = f.success("", "nodes", "--query", "nodes <- pods")
	testutil.CheckRows(t, out, `NAMESPACE NAME
- Node/worker-a
demo └── Pod/db-0
- Node/worker-b`)
}

func TestCLIQueryStatefulSetVolumesThroughSelectedPods(t *testing.T) {
	f := newRelationAPI(t)
	run := func(args ...string) string {
		return f.success("", append(args, "--query", "sts ->  pv", "--view", "overview")...)
	}
	testutil.CheckRows(t, run("pod", "-A"), `NAMESPACE NAME
demo StatefulSet/db
- ├── PersistentVolume/disk-0
- └── PersistentVolume/disk-1
west StatefulSet/db
- └── PersistentVolume/disk-west`)
	selected := `NAMESPACE NAME
demo StatefulSet/db
- └── PersistentVolume/disk-0`
	testutil.CheckRows(t, run("pod/db-0", "-n", "demo"), selected)
	testutil.CheckRows(t, run("pod", "-A", "-l", "app=db"), selected)
	reverse := f.success("", "pod/db-0", "--query", "pv <- sts", "--view", "overview")
	testutil.CheckRows(t, reverse, `NAMESPACE NAME
- PersistentVolume/disk-0
demo └── StatefulSet/db`)
	testutil.CheckRows(t, run("sts/db", "-n", "demo"), `NAMESPACE NAME
demo StatefulSet/db
- └── PersistentVolume/disk-unused`)
}

func TestQueryMetadataOnlySelection(t *testing.T) {
	f := newRelationAPI(t)
	f.success("", "secrets", "--query", "secrets", "--sort-by", ".metadata.name")
	manifest := testutil.WriteFile(t, t.TempDir(), "secret.yaml", "apiVersion: v1\nkind: Secret\nmetadata: {name: db-tls, namespace: demo}\n")
	f.success("", "-f", manifest, "--query", "secrets", "--field-selector", "metadata.name=db-tls")
	f.mu.Lock()
	defer f.mu.Unlock()
	var requests int
	for i, path := range f.requests {
		if strings.Contains(path, "/secrets") {
			requests++
			if !strings.Contains(f.accepts[i], "PartialObjectMetadata") {
				t.Errorf("%s requested full objects for a metadata-only query", path)
			}
		}
	}
	if requests != 2 {
		t.Fatalf("got %d Secret requests; want one LIST and one GET", requests)
	}
}

func TestQueryMetadataOnlyRelations(t *testing.T) {
	f := newRelationAPI(t)
	testutil.WriteManifest(t, f.views, "resource/secret/resource.yaml", "Resource", "secret", `resource: {apiVersion: v1, kind: Secret}
relations:
  - {id: settings, via: nameRef, path: .metadata.annotations.settings, to: {apiVersion: v1, kind: ConfigMap}}
`)
	for _, tc := range []struct{ anchor, expr, want string }{
		{"secret/db-tls", "secrets -> configmaps", "ConfigMap/settings"},
		{"configmap/settings", "configmaps <- secrets", "Secret/db-tls"},
	} {
		if got := f.success("", tc.anchor, "--query", tc.expr); !strings.Contains(got, tc.want) {
			t.Fatal(got)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, path := range f.requests {
		if strings.Contains(path, "/namespaces/") && !strings.Contains(f.accepts[i], "PartialObjectMetadata") {
			t.Errorf("unexpected full object request %s", path)
		}
	}
}

func TestQueryRequiresReachableParentAndEnvSource(t *testing.T) {
	f := newRelationAPI(t)
	if out := f.success("", "pod/orphan", "--query", "sts -> pods -> secrets", "--view", "env"); out != "" || f.requested("/secrets/missing") {
		t.Fatalf("pod without a StatefulSet entered tree: %q", out)
	}
	code, _, diagnostic := f.run("", "pod/orphan", "--view", "env")
	if code == 0 || !strings.Contains(diagnostic, "missing") {
		t.Fatalf("required env source was silently ignored: %d %s", code, diagnostic)
	}
}

func TestQueryRevisitsKindViaSharedSecret(t *testing.T) {
	f := newRelationAPI(t)
	got := f.success("", "pod/db-0", "--query", "pods -> secrets <- pods")
	_, rows, _ := strings.Cut(got, "\n")
	root, _, _ := strings.Cut(rows, "\n")
	if strings.Join(strings.Fields(root), " ") != "demo Pod/db-0" || !strings.Contains(got, "Pod/db-1") || strings.Contains(got, "Pod/orphan") {
		t.Fatalf("expected db-0 as the root and db-1 through their shared Secret:\n%s", got)
	}
}
