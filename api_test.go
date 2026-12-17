package main

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

type apiFixture struct {
	t                       *testing.T
	server                  *httptest.Server
	config, views, manifest string
	mu                      sync.Mutex
	requests                []string
	accepts                 []string
}

func newAPIFixture(t *testing.T) *apiFixture {
	return newAPIFixtureWith(t, serveFixtureObjects)
}

func newAPIFixtureWith(t *testing.T, serve http.HandlerFunc) *apiFixture {
	dir := t.TempDir()
	f := &apiFixture{t: t, views: filepath.Join(dir, "views")}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.URL.RequestURI())
		f.accepts = append(f.accepts, r.Header.Get("Accept"))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		serve(w, r)
	}))
	t.Cleanup(f.server.Close)
	f.config = testutil.WriteFile(t, dir, "config", fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: test
clusters:
  - name: cluster
    cluster: {server: %s}
contexts:
  - name: test
    context: {cluster: cluster, namespace: demo}
users: []
`, f.server.URL))
	f.manifest = testutil.WriteFile(t, dir, "manifests/pod.yaml", "apiVersion: v1\nkind: Pod\nmetadata: {name: web, namespace: demo}\n")
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", f.views)
	t.Setenv("KUBECONFIG", f.config)
	t.Setenv("KUBECACHEDIR", filepath.Join(dir, "cache"))
	t.Setenv("PATH", "") // The plugin talks directly to the API.
	return f
}

func (f *apiFixture) run(input string, args ...string) (int, string, string) {
	return runLayoutCLI(input, args...)
}

func (f *apiFixture) success(input string, args ...string) string {
	f.t.Helper()
	c, o, e := f.run(input, args...)
	if c != 0 || e != "" {
		f.t.Fatalf("%v: code=%d stdout=%q stderr=%q", args, c, o, e)
	}
	return o
}

func (f *apiFixture) requested(fragment string) bool {
	return f.requestCount(fragment) > 0
}

func (f *apiFixture) requestCount(fragment string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, r := range f.requests {
		if strings.Contains(r, fragment) {
			count++
		}
	}
	return count
}

func serveFixtureObjects(w http.ResponseWriter, r *http.Request) {
	write := func(s string) { _, _ = fmt.Fprint(w, s) }
	pod := `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"demo","resourceVersion":"42","labels":{"app":"web"}},"spec":{"containers":[{"name":"app","resources":{"requests":{"cpu":"4m","memory":"256Mi"}}}],"initContainers":[{"name":"proxy","restartPolicy":"Always","resources":{"requests":{"cpu":"500m","memory":"1Gi"}}}]},"status":{"phase":"Running","containerStatuses":[{"name":"app","restartCount":1}],"initContainerStatuses":[{"name":"proxy","restartCount":4}]}}`
	deploy := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","namespace":"demo","resourceVersion":"40"},"status":{"replicas":2,"readyReplicas":2,"conditions":[{"status":"True"}]}}`
	empty := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"startup","namespace":"demo"},"status":{"conditions":[]}}`
	expired := `{"apiVersion":"v1","kind":"Status","status":"Failure","code":410,"reason":"Expired","message":"The requested resource version has expired."}`
	switch r.URL.Path {
	case "/api":
		write(`{"kind":"APIVersions","apiVersion":"v1","versions":["v1"]}`)
	case "/apis":
		write(`{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}},{"name":"example.com","versions":[{"groupVersion":"example.com/v1","version":"v1"}],"preferredVersion":{"groupVersion":"example.com/v1","version":"v1"}}]}`)
	case "/api/v1", "/apis/apps/v1", "/apis/example.com/v1":
		type resource struct {
			Name       string   `json:"name"`
			Singular   string   `json:"singularName"`
			Kind       string   `json:"kind"`
			Short      []string `json:"shortNames"`
			Verbs      []string `json:"verbs"`
			Namespaced bool     `json:"namespaced"`
		}
		verbs := []string{"get", "list", "watch"}
		var resources []resource
		var gv string
		switch r.URL.Path {
		case "/api/v1":
			gv = "v1"
			resources = []resource{{"pods", "pod", "Pod", []string{"po"}, verbs, true}, {"services", "service", "Service", []string{"svc"}, verbs, true}}
		case "/apis/apps/v1":
			gv = "apps/v1"
			resources = []resource{{"deployments", "deployment", "Deployment", []string{"deploy"}, verbs, true}}
		default:
			gv = "example.com/v1"
			resources = []resource{{"widgets", "widget", "Widget", []string{"wi"}, verbs, true}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "APIResourceList", "groupVersion": gv, "resources": resources})
	case "/api/v1/namespaces/demo/pods/web":
		write(pod)
	case "/api/v1/namespaces/demo/pods/failure":
		write(expired)
	case "/api/v1/namespaces/demo/pods", "/api/v1/pods":
		q := r.URL.Query()
		if q.Get("watch") == "true" {
			write("{\"type\":\"MODIFIED\",\"object\":" + pod + "}\n")
			write("{\"type\":\"ERROR\",\"object\":" + expired + "}\n")
			return
		}
		if q.Get("labelSelector") == "empty=true" {
			write(`{"apiVersion":"v1","kind":"PodList","items":[]}`)
			return
		}
		if q.Get("limit") == "500" && q.Get("labelSelector") == "app=web" && q.Get("continue") == "" {
			write(`{"apiVersion":"v1","kind":"PodList","metadata":{"resourceVersion":"42","continue":"page2"},"items":[` + pod + "]}")
			return
		}
		if q.Get("continue") == "page2" {
			pod = strings.Replace(pod, "\"name\":\"web\"", "\"name\":\"alpha\"", 1)
		}
		write(`{"apiVersion":"v1","kind":"PodList","metadata":{"resourceVersion":"42"},"items":[` + pod + "]}")
	case "/apis/apps/v1/namespaces/demo/deployments/api":
		write(deploy)
	case "/apis/apps/v1/namespaces/demo/deployments":
		write(`{"apiVersion":"apps/v1","kind":"DeploymentList","items":[` + deploy + "," + empty + "]}")
	case "/apis/example.com/v1/namespaces/demo/widgets/one":
		write(`{"apiVersion":"example.com/v1","kind":"Widget","metadata":{"namespace":"demo","name":"one"},"spec":{"size":"3G"}}`)
	case "/api/v1/namespaces/demo/services/api":
		write(`{"apiVersion":"v1","kind":"Service","metadata":{"namespace":"demo","name":"api"}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		write(`{"apiVersion":"v1","kind":"Status","status":"Failure","code":404,"reason":"NotFound","message":"resource does not exist"}`)
	}
}

func TestCLIResolvesLiveKindsAndNativeSidecars(t *testing.T) {
	f := newAPIFixture(t)
	testutil.CheckRows(t, f.success("", "pod/web"), "NAMESPACE NAME\ndemo web")
	want := f.success("", "pod/web", "--view", "resources,status")
	testutil.CheckRows(t, want, "NAMESPACE NAME CPU-REQ MEMORY-REQ STATUS RESTARTS START\ndemo web Running <none>\n├── Container app 4 mCPU 256.0 MiB 1\n└── Sidecar proxy 500 mCPU 1.00 GiB 4")
	for _, args := range [][]string{{"pod", "web"}, {"pods", "web"}, {"po/web"}, {"-n", "demo", "po"}, {"-f", f.manifest}, {"-f", filepath.Dir(f.manifest)}} {
		got := f.success("", append(args, "--view=resources,status")...)
		if got != want {
			t.Fatalf("%v:\n%s", args, got)
		}
	}
	manifest, err := os.ReadFile(f.manifest)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.success(string(manifest), "-f", "-", "--view", "resources,status"); got != want {
		t.Fatal(got)
	}
	for _, args := range [][]string{{"pod/web", "deploy/api"}, {"deployment/api", "po/web"}} {
		got := f.success("", append(args, "--view", "status")...)
		for _, want := range []string{"REPLICAS", "Running", "STATUS", "2      True", "Deployment", "Pod"} {
			if !strings.Contains(got, want) {
				t.Errorf("%v missing %q:\n%s", args, want, got)
			}
		}
	}
	got := f.success("", "deployments", "--view", "overview,status")
	if strings.Count(got, "LAST-STATUS") != 1 {
		t.Fatal(got)
	}
	testutil.CheckRows(t, got, "NAMESPACE NAME REPLICAS READY LAST-STATUS STATUS\ndemo api 2 2 True Reconciling\ndemo startup <none> <none> <none> Reconciling")
	testutil.CheckRows(t, f.success("", "svc/api"), "NAMESPACE NAME\ndemo api")
	testutil.WriteView(t, f.views, "resource/widgets.example.com/capacity.yaml", "example.com/v1", "Widget", "capacity", "columns: [{header: SIZE, path: .spec.size, type: bytes}]")
	testutil.CheckRows(t, f.success("", "wi/one", "--view", "capacity"), "NAMESPACE NAME SIZE\ndemo one 2.79 GiB")
}

func TestCLIWatchReportsKubernetesFailure(t *testing.T) {
	f := newAPIFixture(t)
	for _, args := range [][]string{{"po/web", "-w"}, {"pods", "-w"}} {
		code, out, stderr := f.run("", append(args, "--view", "name")...)
		if code == 0 || !strings.Contains(stderr, "410 Expired") || !strings.Contains(stderr, "resource version has expired") || strings.Contains(out, "ERROR") {
			t.Fatalf("%v: %d %q %q", args, code, out, stderr)
		}
		if !strings.Contains(out, "MODIFIED") || !strings.Contains(out, "ADDED") {
			t.Fatal(out)
		}
	}
	if !f.requested("resourceVersion=42") || !f.requested("fieldSelector=metadata.name%3Dweb") {
		t.Fatal("watch did not use the last resource version and the name selector")
	}
	if c, o, e := f.run("", "pod/failure"); c == 0 || o != "" || !strings.Contains(e, "410 Expired") {
		t.Fatalf("%d %s %s", c, o, e)
	}
}

func TestCLIPaginationSelectorsAndErrors(t *testing.T) {
	f := newAPIFixture(t)
	got := f.success("", "pods", "-A", "-l", "app=web", "--field-selector", "status.phase=Running", "--sort-by", ".metadata.name", "--view", "name", "--show-kind", "--no-headers")
	testutil.CheckRows(t, got, "Pod demo alpha\nPod demo web")
	if !f.requested("/api/v1/pods?") || !f.requested("continue=page2") || !f.requested("fieldSelector=status.phase%3DRunning") || !f.requested("labelSelector=app%3Dweb") {
		t.Fatal("missing request options")
	}
	if c, _, e := f.run("", "po", "-l", "empty=true", "--view", "bogus"); c == 0 || !strings.Contains(e, "unknown layout") {
		t.Fatal(c, e)
	}
	if c, _, e := f.run("", "po/missing"); c == 0 || !strings.Contains(e, "404 NotFound") {
		t.Fatal(c, e)
	}

}

func TestCLIUsesKubeconfigForTLSAndAuthentication(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer local-test-token" || r.Header.Get("Impersonate-User") != "reader" {
			http.Error(w, "unexpected request credentials", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		serveFixtureObjects(w, r)
	}))
	defer server.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	config := testutil.WriteFile(t, t.TempDir(), "config", fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
  - name: local
    cluster: {server: %s, certificate-authority-data: %s}
contexts:
  - name: qa
    context: {cluster: local, user: test}
users:
  - name: test
    user: {token: local-test-token, as: reader}
`, server.URL, base64.StdEncoding.EncodeToString(cert)))
	t.Setenv("KUBECACHEDIR", t.TempDir())
	code, out, stderr := runLayoutCLI("", "--kubeconfig", config, "--context", "qa", "-n", "demo", "pod/web", "--view", "name")
	if code != 0 || !strings.Contains(out, "web") || stderr != "" {
		t.Fatalf("%d %q %q", code, out, stderr)
	}
}

func TestCLIRequestsOnlyFieldsRequiredByView(t *testing.T) {
	f := newRelationAPI(t)
	const identity = "resource: {apiVersion: v1, kind: Secret}\n"
	testutil.WriteManifest(t, f.views, "secret-render.yaml", "Resource", "secret-render",
		identity+"render: '{{.Resource.kind}} {{.Resource.metadata.name}}'")
	file := testutil.WriteFile(t, t.TempDir(), "secret.yaml", "apiVersion: v1\nkind: Secret\nmetadata: {name: db-auth, namespace: demo}\n")
	testutil.WriteView(t, f.views, "username.yaml", "v1", "Secret", "username", "columns: [{header: USER, path: .data.username}]")
	for _, tc := range []struct {
		args    []string
		partial bool
	}{
		{[]string{"secrets", "--view", "name"}, true},
		{[]string{"secret/db-auth", "--view", "overview"}, true},
		{[]string{"-f", file, "--view", "name", "--field-selector", "metadata.name=db-auth"}, true},
		{[]string{"-f", file, "--view", "name", "--field-selector", "data.username!=absent"}, false},
		{[]string{"secrets", "--view", "username"}, false},
		{[]string{"secret/db-auth", "--view", "name", "--sort-by", ".data.username"}, false},
	} {
		from := len(f.requests)
		out := f.success("", tc.args...)
		if !strings.Contains(out, "db-auth") {
			t.Fatalf("%v: %s", tc.args, out)
		}
		reads := 0
		for i := from; i < len(f.requests); i++ {
			if strings.Contains(f.requests[i], "/namespaces/demo/secrets") {
				reads++
				if strings.Contains(f.accepts[i], "as=PartialObjectMetadata") != tc.partial {
					t.Errorf("%v: unexpected Accept header for %s: %s", tc.args, f.requests[i], f.accepts[i])
				}
			}
		}
		if reads != 1 {
			t.Errorf("%v: %d object reads, want 1", tc.args, reads)
		}
	}
	before := f.requestCount("/namespaces/demo/secrets")
	code, _, msg := f.run("", "-f", file, "--view", "bad-view")
	if code == 0 || !strings.Contains(msg, "bad-view") || f.requestCount("/namespaces/demo/secrets") != before {
		t.Fatalf("invalid view issued a read or lacked a diagnostic: %d %s", code, msg)
	}
	testutil.WriteManifest(t, f.views, "secret-render.yaml", "Resource", "secret-render",
		identity+"render: 'account={{.Resource.data.username}}'")
	testutil.CheckRows(t, f.success("", "secret/db-auth", "--query", "secrets", "--view", "name"),
		"NAMESPACE NAME\ndemo account=YXBwLXVzZXI=")
	testutil.WriteManifest(t, f.views, "secret-render.yaml", "Resource", "secret-render",
		identity+"render: '{{index .Resource.data.username .Resource.data.unrelated}}'")
	code, _, msg = f.run("", "secret/db-auth", "--view", "name")
	if code == 0 || !strings.Contains(msg, "spec.render") || !strings.Contains(msg, "db-auth") ||
		strings.Contains(msg, "YXBwLXVzZXI=") || strings.Contains(msg, "ZGVtby1vbmx5") {
		t.Fatalf("expected a diagnostic without Secret values: code=%d, %q", code, msg)
	}
}

func TestCLIMetadataWatchReportsUnexpectedClose(t *testing.T) {
	f := newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("watch") == "true" {
			if !strings.Contains(r.Header.Get("Accept"), "as=PartialObjectMetadata") || r.URL.Query().Get("resourceVersion") != "42" {
				t.Errorf("watch negotiation: %s, %s", r.Header.Get("Accept"), r.URL)
			}
			fmt.Fprintln(w, `{"type":"MODIFIED","object":{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata","metadata":{"name":"web","namespace":"demo","resourceVersion":"43"}}}`)
			return
		}
		serveFixtureObjects(w, r)
	})
	testutil.WriteManifest(t, f.views, "pod-label.yaml", "Resource", "pod-label",
		"resource: {apiVersion: v1, kind: Pod}\nrender: 'watch-{{.Resource.kind}}-{{.Resource.metadata.name}}'")
	code, out, msg := f.run("", "pods", "--view", "name", "--watch", "--show-kind")
	if code == 0 || !strings.Contains(msg, "watch for pods closed") || !strings.Contains(out, "MODIFIED  Pod") || strings.Contains(out, "PartialObjectMetadata") || strings.Count(out, "watch-Pod-web") != 2 {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, msg)
	}
}
