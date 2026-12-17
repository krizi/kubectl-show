package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestOfflineSecretStringDataInWorkloadViews(t *testing.T) {
	f := newAPIFixture(t)
	const secrets = `apiVersion: v1
kind: Secret
metadata: {name: settings}
data: {BOTH: c3RhbGU=, ENCODED: cHJlc2VydmVk}
stringData: {BOTH: replacement}
---
apiVersion: v1
kind: Secret
metadata: {name: plain}
stringData: {ONLY: plaintext}
---
`
	const spec = `{containers: [{name: app, envFrom: [{prefix: SRC_, secretRef: {name: settings}}], env: [{name: EXPLICIT, valueFrom: {secretKeyRef: {name: settings, key: BOTH}}}, {name: PLAIN, valueFrom: {secretKeyRef: {name: plain, key: ONLY}}}]}]}`
	for _, workload := range []string{
		"apiVersion: v1\nkind: Pod\nmetadata: {name: web}\nspec: " + spec,
		"apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec: {template: {spec: " + spec + "}}",
	} {
		kind := "pod"
		if strings.Contains(workload, "kind: Deployment") {
			kind = "deploy"
		}
		out := f.success(secrets+workload, "--offline", "-f", "-", kind, "--view", "env")
		for name, value := range map[string]string{"SRC_BOTH": "replacement", "SRC_ENCODED": "preserved", "EXPLICIT": "replacement", "PLAIN": "plaintext"} {
			found := false
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, name) && strings.HasSuffix(strings.TrimSpace(line), value) {
					found = true
				}
			}
			if !found {
				t.Errorf("%s env %s: expected %s in\n%s", kind, name, value, out)
			}
		}
		if strings.Contains(out, "stale") {
			t.Errorf("overridden Secret data in %s", kind)
		}
	}
}

func TestSecretColumnErrorsOmitValues(t *testing.T) {
	f := newAPIFixture(t)
	const value = "c2FtcGxl"
	const object = "apiVersion: v1\nkind: Secret\nmetadata: {name: sample, namespace: demo}\ndata: {token: " + value + "}"
	for _, family := range []string{"bytes", "time"} {
		testutil.WriteView(t, f.views, "check.yaml", "v1", "Secret", "check",
			"columns: [{header: CHECK, path: .data.token, type: "+family+"}]")
		for _, selector := range [][]string{nil, {"--query", "secret"}} {
			args := append([]string{"secret/sample", "--offline", "-f", "-", "--view", "check"}, selector...)
			code, out, diagnostic := f.run(object, args...)
			if code == 0 || strings.Contains(out+diagnostic, value) || !strings.Contains(diagnostic, "Secret demo/sample") ||
				!strings.Contains(diagnostic, "CHECK") || !strings.Contains(diagnostic, family) {
				t.Fatalf("invalid %s: exit %d, out %q, stderr %q", family, code, out, diagnostic)
			}
		}
	}
}

func TestOfflineViewsAndRelationTrees(t *testing.T) {
	f := newAPIFixture(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"po/web", "--view", "pod/cpu-usage,container/cpu-usage,container/image"}, `NAMESPACE NAME CPU-USAGE IMAGE
demo web 100 mCPU
├── Container app 75 mCPU web:1
└── Init container setup 25 mCPU setup:2`},
		{[]string{"--query", "deploy -> pods -> nodes", "--view", "usage"}, `NAMESPACE NAME CPU-USAGE MEMORY-USAGE
demo Deployment/web
└── Pod/web 100 mCPU 72.0 MiB
- └── Node/worker 1.50 CPU 2.00 GiB`},
		{[]string{"containers", "--sort-by", ".metadata.name", "--view", "cpu-usage"}, `NAMESPACE NAME CPU-USAGE
demo app 75 mCPU
demo setup 25 mCPU`},
		{[]string{"container/app", "--query", "containers <- pods", "--view", "name"}, `NAMESPACE NAME
demo Container/app
└── Pod/web`},
		{[]string{"--query", "secrets <- env <- containers <- pods", "--view", "name"}, `NAMESPACE NAME
demo Secret/auth
└── Env/P_USER
└── Container/app
└── Pod/web`},
	} {
		args := append([]string{"--offline", "-f", "testdata/virtual.yaml"}, tc.args...)
		testutil.CheckRows(t, f.success("", args...), tc.want)
	}
	out := f.success("", "pod/db-0", "--offline", "-n", "demo", "-f", "testdata/query.yaml", "--query", "sts -> secrets <- certificates", "--view", "cn,issuer")
	for _, expected := range []string{"StatefulSet/db", "Secret/db-auth", "Certificate/db-cert", "db.example.test", "ClusterIssuer/homelab"} {
		if !strings.Contains(out, expected) {
			t.Errorf("missing %q in tree:\n%s", expected, out)
		}
	}
	if strings.Contains(out, "Pod/") || strings.Contains(out, "west") {
		t.Fatal(out)
	}
	out = f.success("", "po/web", "--offline", "-f", "testdata/virtual.yaml", "--view", "env")
	for _, expected := range []string{"overridden", "alice", "info", "Container app"} {
		if !strings.Contains(out, expected) {
			t.Errorf("missing %q in env view:\n%s", expected, out)
		}
	}
	if len(f.requests) != 0 {
		t.Fatalf("offline queries contacted the API: %v", f.requests)
	}
}

func TestOfflineDirectoryStdinSelectorsAndOwners(t *testing.T) {
	f := newAPIFixture(t)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "does-not-exist"))
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "pods.json", `{"apiVersion":"v1","kind":"PodList","items":[
{"metadata":{"name":"app","labels":{"app":"web"},"ownerReferences":[{"apiVersion":"apps/v1","kind":"StatefulSet","name":"work","controller":true}]},"spec":{"nodeName":"worker","containers":[{"name":"app","image":"local:1"}]}},
{"metadata":{"name":"stale","ownerReferences":[{"apiVersion":"apps/v1","kind":"StatefulSet","name":"work","uid":"old","controller":true}]}},
{"metadata":{"name":"other","namespace":"elsewhere","labels":{"app":"web"}}}
]}`)
	const extra = `apiVersion: apps/v1
kind: StatefulSet
metadata: {name: work}
---
apiVersion: v1
kind: Service
metadata: {name: front}
spec: {selector: {app: web}}
`
	args := []string{"--offline", "-f", dir, "-f", "-", "-n", "app"}
	out := f.success(extra, append(args, "--query", "sts -> pods", "--view", "pod/image")...)
	testutil.CheckRows(t, out, `NAMESPACE NAME IMAGE IMAGE_PULL_POLICY
app StatefulSet/work
└── Pod/app
└── Container app local:1 <none>`)
	out = f.success(extra, append(args, "--query", "svc -> pods", "--view", "name")...)
	testutil.CheckRows(t, out, `NAMESPACE NAME
app Service/front
└── Pod/app`)
	out = f.success("", "--offline", "-f", dir, "pods", "-l", "app=web", "--field-selector", "spec.nodeName=worker", "--sort-by", ".metadata.name", "--view", "image")
	testutil.CheckRows(t, out, `NAMESPACE NAME IMAGE IMAGE_PULL_POLICY
default app
└── Container app local:1 <none>`)
	out = f.success("", "--offline", "-f", dir, "po", "other", "--query", "pods -> secrets", "--view", "name")
	testutil.CheckRows(t, out, "NAMESPACE NAME\nelsewhere Pod/other")
}

func TestOfflineCustomKindsUseCatalogAndLocalCRD(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteView(t, f.views, "custom.yaml", "books.example/v1", "Book", "title", "columns: [{header: TITLE, path: .spec.title}]")
	const book = `apiVersion: books.example/v1
kind: Book
metadata: {name: one}
spec: {title: Contents}
`
	out := f.success(book, "--offline", "-f", "-", "--view", "title", "--kubeconfig", filepath.Join(t.TempDir(), "missing"))
	testutil.CheckRows(t, out, "NAMESPACE NAME TITLE\ndefault one Contents")
	const crd = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: shelves.books.example}
spec:
  group: books.example
  scope: Cluster
  names: {kind: Book, plural: shelves, singular: volume, shortNames: [bk]}
  versions: [{name: v1, served: true, storage: true}]
`
	out = f.success(book+"---\n"+crd, "--offline", "-f", "-", "bk/one", "--query", "shelves.books.example", "--view", "title")
	testutil.CheckRows(t, out, "NAME TITLE\nBook/one Contents")
	for _, name := range []string{"volume", "volume.books.example", "shelves.v1.books.example"} {
		out = f.success(book+"---\n"+crd, "--offline", "-f", "-", name+"/one", "--view", name+"/title")
		testutil.CheckRows(t, out, "NAME TITLE\none Contents")
	}
	if len(f.requests) != 0 {
		t.Fatal(f.requests)
	}
}

func TestOfflineMissingInputsAndExternalTargets(t *testing.T) {
	f := newAPIFixture(t)
	const pod = "apiVersion: v1\nkind: Pod\nmetadata: {name: web}\n"
	testutil.WriteView(t, f.views, "probe.yaml", "v1", "Pod", "probe", "columns: [{header: PROBE, target: prometheus, query: {promql: up}}]")
	testutil.WriteManifest(t, f.views, "endpoint.yaml", "Target", "prometheus", "provider: prometheus\nconnection: {mode: direct, endpoint: "+f.server.URL+"}")
	for _, tc := range []struct {
		input string
		args  []string
		error string
	}{
		{"", []string{"pods"}, "requires at least one -f"},
		{pod, []string{"-f", "-", "--watch"}, "--watch"},
		{"", []string{"-f", f.server.URL + "/pod.yaml"}, "local files"},
		{pod, []string{"-f", "-", "-f", "-"}, "stdin can only"},
		{pod + "---\n" + pod, []string{"-f", "-"}, "duplicate Pod"},
		{pod + "---\napiVersion: v1\nkind: Pod\nmetadata: {}", []string{"-f", "-"}, "metadata.name"},
		{pod, []string{"-f", "-", "--view", "probe"}, "PROBE"},
		{pod, []string{"-f", "-", "--query", "pods", "--view", "probe"}, "--offline"},
		{pod, []string{"-f", "-", "--query", "pods -> unknown-kind"}, "unknown-kind"},
	} {
		code, out, msg := f.run(tc.input, append([]string{"--offline"}, tc.args...)...)
		if code == 0 || out != "" || !strings.Contains(msg, tc.error) {
			t.Errorf("%v: code=%d stdout=%q stderr=%q, want %q", tc.args, code, out, msg, tc.error)
		}
	}
	testutil.CheckRows(t, f.success(pod, "--offline", "-f", "-", "--view", "usage"), "NAMESPACE NAME CPU-USAGE MEMORY-USAGE\ndefault web <none> <none>")
	if len(f.requests) != 0 {
		t.Fatalf("unexpected external requests: %v", f.requests)
	}
}

func TestOfflineDeploymentTemplateReferences(t *testing.T) {
	f := newAPIFixture(t)
	const manifests = `apiVersion: v1
kind: List
items:
- apiVersion: apps/v1
  kind: Deployment
  metadata: {name: app, namespace: shop}
  spec:
    template:
      spec:
        imagePullSecrets: [{name: pull}]
        initContainers: [{name: init, envFrom: [{secretRef: {name: auth}}]}]
        containers:
        - name: app
          env: [{name: KEY, valueFrom: {secretKeyRef: {name: auth, key: k}}}]
        volumes: [{name: keys, projected: {sources: [{secret: {name: tls}}, {secret: {name: absent}}]}}]
- {apiVersion: v1, kind: Secret, metadata: {name: pull, namespace: shop}}
- {apiVersion: v1, kind: Secret, metadata: {name: auth, namespace: shop}}
- {apiVersion: v1, kind: Secret, metadata: {name: tls, namespace: shop}}
- {apiVersion: v1, kind: Secret, metadata: {name: absent, namespace: elsewhere}}
`
	const children = `---
apiVersion: v1
kind: List
items:
- apiVersion: apps/v1
  kind: ReplicaSet
  metadata: {name: app-rs, namespace: shop, ownerReferences: [{apiVersion: apps/v1, kind: Deployment, name: app, controller: true}]}
- apiVersion: v1
  kind: Pod
  metadata: {name: web, namespace: shop, ownerReferences: [{apiVersion: apps/v1, kind: ReplicaSet, name: app-rs, controller: true}]}
  spec: {imagePullSecrets: [{name: auth}, {name: runtime}]}
- {apiVersion: v1, kind: Secret, metadata: {name: runtime, namespace: shop}}
`
	run := func(data, root, query string) string {
		return f.success(data, root, "--offline", "-f", "-", "--query", query, "--view", "name")
	}
	for _, data := range []string{manifests, manifests + children} {
		out := run(data, "deploy/app", "deploy -> secrets")
		for _, name := range []string{"Deployment/app", "Secret/pull", "Secret/auth", "Secret/tls"} {
			if strings.Count(out, name) != 1 {
				t.Errorf("expected %s once in:\n%s", name, out)
			}
		}
		if strings.Contains(out, "absent") || strings.Contains(out, "Pod/") || strings.Contains(out, "ReplicaSet/") || strings.Contains(out, "Secret/runtime") != (data != manifests) {
			t.Error(out)
		}
		testutil.CheckRows(t, run(data, "secret/tls", "secrets <- deploy"), "NAMESPACE NAME\nshop Secret/tls\n└── Deployment/app")
	}
	for _, data := range []string{manifests, manifests + children} {
		out := f.success(data, "deploy/app", "--offline", "-f", "-", "--relations", "pods,secrets", "--view", "name")
		for _, name := range []string{"Secret/tls", "Secret/auth", "Secret/pull"} {
			if strings.Count(out, name) != 1 {
				t.Fatalf("expected %s once in:\n%s", name, out)
			}
		}
		if strings.Contains(out, "Pod/web") != (data != manifests) {
			t.Error(out)
		}
	}
	for _, tc := range []struct{ anchor, rows string }{
		{"secret/auth", "└── Pod/web replicasets → pods\n└── Secret/auth secrets"},
		{"secret/tls", "└── Secret/tls template-secrets"},
	} {
		out := f.success(manifests+children, tc.anchor, "--offline", "-f", "-", "--relations", "pods,deploy", "--view", "name")
		testutil.CheckRows(t, out, "NAMESPACE NAME RELATION\nshop Deployment/app\n"+tc.rows)
	}
	const certificate = `---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: site, namespace: shop}
spec: {secretName: tls, commonName: shop.example}
`
	for _, names := range []string{"secrets,cert", "pods,secrets,cert", "cert"} {
		out := f.success(manifests+certificate, "deploy/app", "--offline", "-f", "-", "--relations", names, "--view", "cert/cn")
		if !strings.Contains(out, "Certificate/site") || !strings.Contains(out, "shop.example") || strings.Contains(out, "Pod/") || strings.Contains(out, "Secret/tls") != strings.Contains(names, "secrets") {
			t.Error(out)
		}
	}
	testutil.CheckRows(t, f.success(manifests, "secret/tls", "--offline", "-f", "-", "--relations", "deploy", "--view", "name"),
		"NAMESPACE NAME RELATION\nshop Deployment/app\n└── Secret/tls template-secrets")
	testutil.CheckRows(t, run(manifests, "deploy/app", "deploy -> pods -> secrets"), "NAMESPACE NAME\nshop Deployment/app")
	for _, tc := range []struct{ root, path string }{
		{"pod/web", "deploy -> secrets"},
		{"deploy/app", "deploy -> pods -> secrets"},
	} {
		out := run(manifests+children, tc.root, tc.path)
		if strings.Contains(out, "Secret/tls") || !strings.Contains(out, "Secret/runtime") {
			t.Error(out)
		}
	}
	if len(f.requests) != 0 {
		t.Fatalf("offline query contacted the API: %v", f.requests)
	}
}
