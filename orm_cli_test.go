package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
	"k8s.io/client-go/util/jsonpath"
	"sigs.k8s.io/yaml"
)

const externalSecretSpec = `.items[?(@.kind=="ExternalSecret")].spec`

// Patch the matched mappings so test cases are independent of YAML layout.
func editSecretFixture(t *testing.T, input []byte, path, fields string) []byte {
	t.Helper()
	if path == "" {
		return input
	}
	var manifest, patch map[string]any
	if err := yaml.Unmarshal(input, &manifest); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(fields), &patch); err != nil {
		t.Fatal(err)
	}
	selector := jsonpath.New("fixture")
	if err := selector.Parse("{" + path + "}"); err != nil {
		t.Fatal(err)
	}
	rows, err := selector.FindResults(manifest)
	if err != nil || len(rows) != 1 || len(rows[0]) == 0 {
		t.Fatalf("fixture selector %s returned no matches: %v", path, err)
	}
	for _, match := range rows[0] {
		obj, ok := match.Interface().(map[string]any)
		if !ok {
			t.Fatalf("expected a mapping at %s, got %T", path, match.Interface())
		}
		for key, value := range patch {
			if value == nil {
				delete(obj, key)
			} else {
				obj[key] = value
			}
		}
	}
	data, err := yaml.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestORMGeneratedSecretChecks(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))
	base, err := os.ReadFile("testdata/orm-external-secret.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, fields string
		code               int
		want               string
	}{
		{"automatic", "", "", 0, "derived from ExternalSecret/shop/db-sync"},
		{"beta manifests", `.items[?(@.apiVersion=="external-secrets.io/v1")]`, "apiVersion: external-secrets.io/v1beta1", 0, "derived from ExternalSecret/shop/db-sync"},
		{"typo", "..secretKeyRef", "name: db-logni", 1, "Secret/shop/db-logni"},
		{"wrong key", "..secretKeyRef", "key: other", 1, "MISSING KEY"},
		{"optional", "..secretKeyRef", "{optional: true, name: other}", 0, "OPTIONAL"},
		{"merge", externalSecretSpec + ".target", "creationPolicy: Merge", 1, "MISSING"},
		{"orphan", externalSecretSpec + ".target", "creationPolicy: Orphan", 0, "derived from"},
		{"none", externalSecretSpec + ".target", "creationPolicy: None", 1, "MISSING"},
		{"create or merge", externalSecretSpec + ".target", "creationPolicy: CreateOrMerge", 0, "derived from"},
		{"different target type", externalSecretSpec + ".target", "manifest: {apiVersion: v1, kind: ConfigMap}", 1, "MISSING"},
		{"store absent", externalSecretSpec + ".secretStoreRef", "name: absent", 1, "ClusterSecretStore/absent"},
		{"bulk", externalSecretSpec, "{data: null, dataFrom: [{extract: {key: shop/db}}]}", 2, "UNCHECKED"},
		{"replace", externalSecretSpec + ".target", "template: {data: {login: user}}", 1, "MISSING KEY"},
		{"merge template", externalSecretSpec + ".target", "template: {mergePolicy: Merge, data: {login: user}}", 0, "0 broken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := editSecretFixture(t, base, tc.path, tc.fields)
			code, out, err := runCLI(string(input), "check", "--offline", "-f", "-")
			if code != tc.code || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d: %s%s", code, out, err)
			}
		})
	}
	t.Run("real wins", func(t *testing.T) {
		input := string(base) + "\n---\n{apiVersion: v1, kind: Secret, metadata: {namespace: shop, name: db-login}, data: {different: YQ==}}\n"
		if code, out, err := runCLI(input, "check", "--offline", "-f", "-"); code != 1 || !strings.Contains(out, "MISSING KEY") {
			t.Fatalf("exit %d: %s%s", code, out, err)
		}
	})
	for _, q := range []string{"FROM Secret s", "FROM Deployment d JOIN d.envSecret s", "FROM Pod p JOIN p.envSecret s", "FROM Pod p JOIN p.env-secret s"} {
		code, out, err := runCLI(string(base), "query", q, "-f", "-")
		if code != 0 || !strings.Contains(out, "Secret/shop/db-login") {
			t.Fatalf("%s: %d %s %s", q, code, out, err)
		}
	}
	input := editSecretFixture(t, base, externalSecretSpec, "target: null")
	input = editSecretFixture(t, input, "..secretKeyRef", "name: db-sync")
	if code, out, err := runCLI(string(input), "check", "-f", "-"); code != 0 || !strings.Contains(out, "Secret/shop/db-sync") {
		t.Fatalf("%d %s%s", code, out, err)
	}
}

func TestORMSecretStoreObjectReferenceChecksGeneratedKey(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	objects, err := os.ReadFile("testdata/orm-external-secret.yaml")
	if err != nil {
		t.Fatal(err)
	}
	input := string(objects) + `
---
apiVersion: external-secrets.io/v1
kind: SecretStore
metadata: {name: consumer, namespace: shop}
spec: {provider: {vault: {auth: {tokenSecretRef: {name: db-login, key: wrong}}}}}
`
	for _, tc := range []struct {
		command []string
		code    int
	}{
		{[]string{"check"}, 1},
		{[]string{"query", "SELECT key, status, origin FROM views.secret-refs WHERE source='consumer'"}, 0},
	} {
		code, out, diag := runCLI(input, append(tc.command, "--offline", "-f", "-")...)
		if code != tc.code || !strings.Contains(out, "MISSING KEY") || !strings.Contains(out, "wrong") || !strings.Contains(out, "derived from ExternalSecret/shop/db-sync") {
			t.Fatalf("%v: %d %s%s", tc.command, code, out, diag)
		}
	}
}

func TestORMCustomProducerAndPolicy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "operator/resource.yaml", "Resource", "printer", `resource: {apiVersion: tools.example/v1, kind: Printer}
relations:
  - id: printed
    via: nameRef
    to: {apiVersion: v1, kind: ConfigMap}
    path: .spec.output
    produces: {keys: message}`)
	input := `apiVersion: tools.example/v1
kind: Printer
metadata: {name: press}
spec: {output: letter}
---
apiVersion: v1
kind: Pod
metadata: {name: consumer}
spec: {containers: [{name: c, env: [{name: text, valueFrom: {configMapKeyRef: {name: letter, key: message}}}]}]}
`
	if code, out, err := runCLI(input, "check", "-f", "-"); code != 0 || !strings.Contains(out, "derived from Printer/default/press") {
		t.Fatalf("%d %s%s", code, out, err)
	}
	missing := input[strings.Index(input, "---")+3:]
	const allowance = `allowMissing:
  - from:
      apiVersion: v1
      kind: Pod
      namespace: default
      name: consumer
    relation: env-configmap
    to:
      apiVersion: v1
      kind: ConfigMap
      namespace: default
      name: letter
    reason: managed in platform repo`
	for _, policy := range []struct{ yaml, want string }{
		{`provides:
  - apiVersion: v1
    kind: ConfigMap
    metadata: {namespace: default, name: letter}
    keys: [message]`, "provided by"},
		{allowance, "ALLOWED"},
		{strings.Replace(allowance, "env-configmap", "envConfigmap", 1), "ALLOWED"},
	} {
		f := testutil.WriteFile(t, t.TempDir(), "policy.yaml", policy.yaml)
		code, out, err := runCLI(missing, "check", "-f", "-", "--policy", f)
		if code != 0 || !strings.Contains(out, policy.want) {
			t.Fatalf("%d %s%s", code, out, err)
		}
		code, _, _ = runCLI(strings.ReplaceAll(missing, "name: letter", "name: typo"), "check", "-f", "-", "--policy", f)
		if code != 1 {
			t.Fatalf("typo exit %d", code)
		}
	}
}

func TestORMCheckNamedFieldMatch(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	base := `apiVersion: logging.banzaicloud.io/v1beta1
kind: Flow
metadata: {name: app}
spec: {loggingRef: web, localOutputRefs: [logs]}
---
apiVersion: logging.banzaicloud.io/v1beta1
kind: Output
metadata: {name: logs}
spec: {loggingRef: web}
`
	for _, tc := range []struct {
		input, want string
		code        int
	}{
		{base, "Output/default/logs", 0},
		{strings.Replace(base, "[logs]", "[typo]", 1), "MISSING", 1},
		{strings.Replace(base, "web}", "another}", 1), "INVALID", 1},
		{strings.Replace(base, "localOutputRefs", "globalOutputRefs", 1), "UNCHECKED", 2},
	} {
		code, out, err := runCLI(tc.input, "check", "-f", "-")
		if code != tc.code || !strings.Contains(out, tc.want) {
			t.Fatalf("%d %s%s", code, out, err)
		}
	}
}

func TestORMTypedJoinsAndViews(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "pods.yaml", "View", "placements", `query: "SELECT p.name AS pod, n.name AS node FROM Pod p LEFT JOIN p.node n"`)
	for _, tc := range []struct{ expr, want string }{
		{"FROM Pod p INNER JOIN Deployment d", "Deployment/demo/web"},
		{"SELECT p.name AS pod, d.name AS deployment FROM Pod p JOIN p.deployment d", "Deployment/demo/web web └── Pod/demo/web web"},
		{"FROM Container c INNER JOIN c.pod p", "Pod/demo/web ├── Container/demo/app └── Container/demo/setup"},
		{"SELECT count(c.name) AS total FROM Pod p JOIN p.containers c", "total 2"},
		{"FROM views.placements WHERE pod = 'web'", "web worker"},
		{"SELECT v.pod,n.name FROM views.placements v JOIN Node n ON v.node=n.name", "web worker"},
		{"SELECT n.name,v.pod FROM Node n JOIN views.placements v ON n.name=v.node", "worker web"},
	} {
		code, out, err := runCLI("", "query", tc.expr, "--offline", "-f", "testdata/virtual.yaml")
		if code != 0 || !strings.Contains(strings.Join(strings.Fields(out), " "), tc.want) {
			t.Fatalf("%s: %d %s%s", tc.expr, code, out, err)
		}
	}
	if code, _, err := runCLI("", "query", "FROM Pod p JOIN Node n", "-f", "testdata/virtual.yaml"); code == 0 || !strings.Contains(err, "p.candidateNodes") || !strings.Contains(err, "p.node") {
		t.Fatalf("ambiguous: %d %s", code, err)
	}
	input := `apiVersion: events.k8s.io/v1
kind: Event
metadata: {name: warning, namespace: shop}
reason: BackOff
type: Warning
note: retry
regarding: {apiVersion: v1, kind: Pod, namespace: shop, name: worker}
related: {apiVersion: v1, kind: Pod, namespace: shop, name: api}
---
apiVersion: v1
kind: Pod
metadata: {name: worker, namespace: shop}
---
apiVersion: v1
kind: Pod
metadata: {name: api, namespace: shop}
`
	code, out, err := runCLI(input, "view", "events", "-f", "-")
	if code != 0 || !strings.Contains(out, "BackOff") {
		t.Fatalf("%d %s%s", code, out, err)
	}
	code, out, err = runCLI(input, "query", `SELECT p.name FROM "events.k8s.io/v1/Event" e JOIN Pod p VIA e.regarding`, "-f", "-")
	if code != 0 || strings.Join(strings.Fields(out), " ") != "RESOURCE name Pod/shop/worker worker └── Event/shop/warning" {
		t.Fatalf("polymorphic association: %d %s%s", code, out, err)
	}
}

func TestORMQueryViewCatalog(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))
	code, names, diag := runCLI("", "view")
	if code != 0 || names != "container-images\nevents\npod-placement\nsecret-refs\n" {
		t.Fatalf("view: %d %s%s", code, names, diag)
	}
	for _, view := range strings.Fields(names) {
		args := []string{"--offline", "-f", "testdata/orm-external-secret.yaml"}
		code, direct, diag := runCLI("", append([]string{"view", view}, args...)...)
		if code != 0 {
			t.Fatalf("view %s: %s", view, diag)
		}
		code, nested, diag := runCLI("", append([]string{"query", "FROM views." + view}, args...)...)
		if code != 0 || nested != direct {
			t.Fatalf("%s: %d %s%s; view: %s", view, code, nested, diag, direct)
		}
	}
	for _, name := range []string{"pod/status", "status", "pod-images", "missing"} {
		if code, _, diag := runCLI("", "view", name); code == 0 || !strings.Contains(diag, "unknown query view") {
			t.Fatalf("%s: %d %s", name, code, diag)
		}
	}
	if code, _, diag := runCLI("", "query", "FROM"); code == 0 || !strings.Contains(diag, "expected an entity") {
		t.Fatalf("syntax error before live read: %d %s", code, diag)
	}
	testutil.WriteManifest(t, dir, "override.yaml", "View", "pod-placement", `query: "SELECT count(*) AS total FROM Pod p"`)
	testutil.WriteManifest(t, dir, "report.yaml", "View", "counts", `query: "FROM views.pod-placement WHERE total > 0"`)
	for _, test := range [][]string{{"view", "pod-placement"}, {"view", "counts"}, {"query", "FROM views.counts"}} {
		code, out, diag := runCLI("", append(test, "-f", "testdata/virtual.yaml")...)
		if code != 0 || strings.Join(strings.Fields(out), " ") != "total 1" {
			t.Fatalf("%v: %d %s%s", test, code, out, diag)
		}
	}
}

func TestORMSecretReferenceRows(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))
	base, err := os.ReadFile("testdata/orm-external-secret.yaml")
	if err != nil {
		t.Fatal(err)
	}
	query := "SELECT sourceKind, secret, key, status, origin FROM views.secret-refs WHERE relation='env-secret' ORDER BY sourceKind"
	for _, tc := range []struct{ path, fields, status, origin string }{
		{"", "", "OK", "derived from ExternalSecret/shop/db-sync"},
		{"..secretKeyRef", "name: db-logni", "MISSING", "<none>"},
		{"..secretKeyRef", "key: other", "MISSING KEY", "derived from ExternalSecret/shop/db-sync"},
		{externalSecretSpec, "{data: null, dataFrom: [{extract: {key: shop/db}}]}", "UNCHECKED", "derived from ExternalSecret/shop/db-sync"},
	} {
		input := editSecretFixture(t, base, tc.path, tc.fields)
		code, out, diag := runCLI(string(input), "query", query, "-f", "-")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if code != 0 || len(lines) != 3 {
			t.Fatalf("%s: %d %s%s", tc.status, code, out, diag)
		}
		for i, kind := range []string{"Deployment", "Pod"} {
			if !strings.HasPrefix(lines[i+1], kind) || !strings.Contains(lines[i+1], tc.status) || !strings.Contains(lines[i+1], tc.origin) {
				t.Fatalf("%s: %s", tc.status, out)
			}
		}
	}
}

func TestORMEventAndPlacementRows(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	input := `apiVersion: v1
kind: List
items:
- {apiVersion: v1, kind: Event, metadata: {name: same}, involvedObject: {kind: Pod, name: web}, message: legacy}
- {apiVersion: events.k8s.io/v1, kind: Event, metadata: {name: same}, regarding: {kind: Pod, name: web}, note: modern, series: {count: 11, lastObservedTime: '2026-01-01T10:00:00+10:00'}}
- {apiVersion: v1, kind: Event, metadata: {name: other}, involvedObject: {kind: Node, name: worker}, message: joined, count: 2, firstTimestamp: '2026-01-01T02:00:00Z'}
- {apiVersion: v1, kind: Pod, metadata: {name: pending}, status: {phase: Pending}}
- {apiVersion: v1, kind: Pod, metadata: {name: web, ownerReferences: [{apiVersion: v1, kind: ConfigMap, name: unrelated}, {apiVersion: apps/v1, kind: ReplicaSet, name: rs, controller: true}]}, spec: {nodeName: outside}}
`
	for _, tc := range []struct{ expr, want string }{
		{"SELECT objectKind,object,note,count FROM views.events ORDER BY count", "objectKind object note count Node worker joined 2 Pod web modern 11"},
		{"SELECT note FROM views.events WHERE count > 9", "note modern"},
		{"SELECT note FROM views.events", "note joined modern"},
		{"SELECT e.regarding.name AS recorded FROM orm.events e ORDER BY recorded", "recorded web worker"},
		{"SELECT pod,controllerKind,controller,node FROM views.pod-placement ORDER BY pod", "pod controllerKind controller node pending <none> <none> <none> web ReplicaSet rs outside"},
	} {
		code, out, diag := runCLI(input, "query", tc.expr, "-f", "-")
		if code != 0 || strings.Join(strings.Fields(out), " ") != tc.want {
			t.Fatalf("%s: %d %s%s", tc.expr, code, out, diag)
		}
	}
}

func TestORMNodeAssociationsAndTemplateIdentity(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	input := `apiVersion: v1
kind: List
items:
- {apiVersion: v1, kind: Node, metadata: {name: current, labels: {arch: arm64, zone: old}}}
- {apiVersion: v1, kind: Node, metadata: {name: other, labels: {arch: arm64, zone: west}}}
- {apiVersion: v1, kind: Node, metadata: {name: excluded, labels: {arch: amd64, zone: west}}}
- apiVersion: v1
  kind: Pod
  metadata: {name: web}
  spec:
    nodeName: current
    nodeSelector: {arch: arm64}
    affinity:
      nodeAffinity:
        requiredDuringSchedulingIgnoredDuringExecution:
          nodeSelectorTerms: [{matchExpressions: [{key: zone, operator: In, values: [west]}]}]
- {apiVersion: v1, kind: Pod, metadata: {name: pending}}
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: blue}, spec: {template: {spec: {containers: [{name: app, image: blue:1}]}}}}
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: green}, spec: {template: {spec: {containers: [{name: app, image: green:2}]}}}}
- {apiVersion: apps/v1, kind: StatefulSet, metadata: {name: storage}, spec: {template: {spec: {containers: [{name: app, image: disk:3}]}}}}
`
	for _, tc := range []struct{ expr, want string }{
		{"SELECT p.name AS pod, n.name AS node FROM Pod p LEFT JOIN p.node n ORDER BY pod", "pod node pending <none> web current"},
		{"SELECT n.name FROM Pod p JOIN p.candidateNodes n WHERE p.name='web'", "name other"},
		{"SELECT n.name FROM Node n JOIN n.candidatePods p WHERE p.name='web'", "name other"},
		{"SELECT d.name AS parent,c.image FROM Container c JOIN c.deploymentTemplate d ORDER BY parent", "parent image blue blue:1 green green:2"},
		{"SELECT c.image FROM StatefulSet s JOIN s.templateContainers c", "image disk:3"},
		{"SELECT ownerKind,owner,container,image FROM views.container-images ORDER BY owner", "ownerKind owner container image Deployment blue app blue:1 Deployment green app green:2 StatefulSet storage app disk:3"},
		{"FROM Deployment d INNER JOIN Pod p", "d p"},
	} {
		code, out, err := runCLI(input, "query", tc.expr, "--flat", "-f", "-")
		if got := strings.Join(strings.Fields(out), " "); code != 0 || got != tc.want {
			t.Fatalf("%s: %d %q %s", tc.expr, code, got, err)
		}
	}
	if code, out, err := runCLI(input, "check", "-f", "-"); code != 0 {
		t.Fatalf("check: %d %s%s", code, out, err)
	}
}

func TestORMPlacementViewNamedBranches(t *testing.T) {
	const input = `apiVersion: v1
kind: List
items:
- {apiVersion: v1, kind: Node, metadata: {name: a, labels: {arch: arm64, zone: west}}}
- {apiVersion: v1, kind: Node, metadata: {name: b, labels: {arch: arm64, zone: east}}}
- {apiVersion: v1, kind: Node, metadata: {name: c, labels: {arch: amd64, zone: west}}}
- {apiVersion: v1, kind: Node, metadata: {name: d, labels: {arch: arm64, zone: west}}}
- apiVersion: v1
  kind: Pod
  metadata: {name: bound, namespace: demo, ownerReferences: [{apiVersion: apps/v1, kind: StatefulSet, name: db, controller: true}]}
  status: {phase: Running}
  spec:
    nodeName: b
    nodeSelector: {arch: arm64}
    affinity:
      nodeAffinity:
        requiredDuringSchedulingIgnoredDuringExecution:
          nodeSelectorTerms: [{matchExpressions: [{key: zone, operator: In, values: [west]}]}]
- {apiVersion: v1, kind: Pod, metadata: {name: pending, namespace: demo}, spec: {nodeSelector: {pool: gpu}}, status: {phase: Pending, nominatedNodeName: c}}
- apiVersion: v1
  kind: Pod
  metadata: {name: preferred, namespace: demo}
  spec:
    nodeName: a
    affinity:
      nodeAffinity:
        preferredDuringSchedulingIgnoredDuringExecution:
        - weight: 100
          preference: {matchExpressions: [{key: arch, operator: In, values: [amd64]}]}
`
	file := testutil.WriteFile(t, t.TempDir(), "placement.yaml", input)
	api := newRelationFixture(t, file)
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	offline := hierarchyCLI(t, "", "view", "pod-placement", "--offline", "-f", file)
	testutil.CheckRows(t, offline, `RESOURCE PHASE
Pod/demo/bound Running
├── node
│ └── Node/b
└── candidateNodes
├── Node/a
└── Node/d
Pod/demo/pending Pending
├── node (unassigned)
└── candidateNodes (0 of 4 Nodes match)
Pod/demo/preferred <none>
├── node
│ └── Node/a
└── candidateNodes
├── Node/a
├── Node/b
├── Node/c
└── Node/d`)
	if live := hierarchyCLI(t, "", "view", "pod-placement", "-n", "demo"); live != offline {
		t.Fatalf("live view:\n%s\noffline view:\n%s", live, offline)
	}
	if api.requestCount("/api/v1/nodes?") != 1 || api.requested("/api/v1/nodes/") {
		t.Fatalf("expected one shared Node list, got %v", api.requests)
	}
	if nested := hierarchyCLI(t, "", "query", "FROM views.pod-placement", "-f", file); nested != offline {
		t.Fatalf("bare saved view:\n%s", nested)
	}
	flat := hierarchyCLI(t, "", "view", "pod-placement", "--flat", "-f", file)
	testutil.CheckRows(t, flat, `namespace pod phase controllerKind controller node candidateNode
demo bound Running StatefulSet db b a
demo bound Running StatefulSet db b d
demo pending Pending <none> <none> <none> <none>
demo preferred <none> <none> <none> a a
demo preferred <none> <none> <none> a b
demo preferred <none> <none> <none> a c
demo preferred <none> <none> <none> a d`)
	query := "SELECT pod,node,candidateNode FROM views.pod-placement WHERE candidateNode='a' ORDER BY pod"
	testutil.CheckRows(t, hierarchyCLI(t, "", "query", query, "-f", file), "pod node candidateNode\nbound b a\npreferred a a")
}

func TestORMPlacementViewMissingAssignedNode(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const pod = `apiVersion: v1
kind: Pod
metadata: {name: edge, namespace: demo}
spec: {nodeName: external}
`
	testutil.CheckRows(t, hierarchyCLI(t, pod, "view", "pod-placement", "--offline", "-f", "-"), `RESOURCE PHASE
Pod/demo/edge <none>
├── node
│ └── external (Node absent from input)
└── candidateNodes (no Nodes supplied)`)
}

func TestORMJobTemplateAndPodStayDistinct(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	input := `apiVersion: v1
kind: List
items:
- {apiVersion: batch/v1, kind: CronJob, metadata: {name: worker}, spec: {jobTemplate: {spec: {template: {spec: {containers: [{name: app, image: cron:1}]}}}}}}
- {apiVersion: v1, kind: Pod, metadata: {name: worker}, spec: {containers: [{name: app, image: live:2}]}}
`
	code, out, diag := runCLI(input, "query", "SELECT ownerKind,owner,container,image FROM views.container-images ORDER BY ownerKind", "-f", "-")
	if code != 0 || strings.Join(strings.Fields(out), " ") != "ownerKind owner container image CronJob worker app cron:1 Pod worker app live:2" {
		t.Fatalf("%d %s%s", code, out, diag)
	}
}

func TestORMRecursiveInputsAndCatalogValidation(t *testing.T) {
	root := t.TempDir()
	dirs := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dirs)
	testutil.WriteFile(t, root, "a/nested/pod.yaml", "apiVersion: v1\nkind: Pod\nmetadata: {name: a, namespace: blue}\nspec: {imagePullSecrets: [{name: login}]}\n")
	testutil.WriteFile(t, root, "b/secret.yaml", "apiVersion: v1\nkind: Secret\nmetadata: {name: login, namespace: red}\n")
	if code, out, err := runCLI("", "check", "-f", root); code != 1 || !strings.Contains(out, "Secret/blue/login") {
		t.Fatalf("%d %s%s", code, out, err)
	}
	testutil.WriteFile(t, root, "c/secret.yaml", "apiVersion: v1\nkind: Secret\nmetadata: {name: login, namespace: blue}\n")
	if code, out, err := runCLI("", "check", "-f", root); code != 0 {
		t.Fatalf("%d %s%s", code, out, err)
	}
	testutil.WriteManifest(t, dirs, "recursive.yaml", "View", "recursive", "query: FROM views.recursive")
	if code, _, err := runCLI("", "config", "validate"); code == 0 || !strings.Contains(err, "cyclic query view") {
		t.Fatalf("recursive view: %d %s", code, err)
	}
}

func TestORMLiveQuery(t *testing.T) {
	f := newAPIFixture(t)
	out := f.success("", "query", "SELECT p.name FROM Pod p", "-n", "demo")
	if !strings.Contains(out, "web") {
		t.Fatal(out)
	}
}

func TestORMLiveViewsReadReferencedObjects(t *testing.T) {
	api := newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch r.URL.Path {
		case "/apis":
			body = `{"apiVersion":"v1","kind":"APIGroupList","groups":[{"name":"events.k8s.io","versions":[{"groupVersion":"events.k8s.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"events.k8s.io/v1","version":"v1"}}]}`
		case "/api/v1":
			body = `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","kind":"Pod","namespaced":true,"verbs":["list","get"]},{"name":"secrets","kind":"Secret","namespaced":true,"verbs":["get"]},{"name":"nodes","kind":"Node","verbs":["get","list"]},{"name":"events","kind":"Event","namespaced":true,"verbs":["get","list"]}]}`
		case "/apis/events.k8s.io/v1":
			body = `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"events.k8s.io/v1","resources":[{"name":"events","kind":"Event","namespaced":true,"verbs":["list","get"]}]}`
		case "/apis/events.k8s.io/v1/namespaces/demo/events":
			w.WriteHeader(http.StatusForbidden)
			body = `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`
		case "/api/v1/namespaces/demo/events":
			body = `{"apiVersion":"v1","kind":"EventList","items":[{"apiVersion":"v1","kind":"Event","metadata":{"name":"started","namespace":"demo"},"involvedObject":{"kind":"Pod","name":"web"},"message":"Starting","count":4}]}`
		case "/api/v1/namespaces/demo/pods":
			body = `{"apiVersion":"v1","kind":"PodList","items":[{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"demo"},"spec":{"nodeName":"worker","containers":[{"name":"app","image":"app:3","env":[{"name":"P","valueFrom":{"secretKeyRef":{"name":"login","key":"password"}}},{"name":"Q","valueFrom":{"secretKeyRef":{"name":"login","key":"other"}}},{"name":"R","valueFrom":{"secretKeyRef":{"name":"lost","key":"other"}}}]}]}}]}`
		case "/api/v1/nodes":
			body = `{"apiVersion":"v1","kind":"NodeList","items":[{"apiVersion":"v1","kind":"Node","metadata":{"name":"worker"}}]}`
		case "/api/v1/namespaces/demo/secrets/login":
			body = `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"login","namespace":"demo"},"data":{"password":"dmFsdWU="}}`
		default:
			serveFixtureObjects(w, r)
			return
		}
		fmt.Fprint(w, body)
	})
	for _, tc := range []struct {
		name   string
		values []string
	}{
		{"events", []string{"Pod", "web", "Starting", "4"}},
		{"pod-placement", []string{"web", "worker"}},
		{"container-images", []string{"Pod", "web", "app:3"}},
		{"secret-refs", []string{"OK", "MISSING KEY", "MISSING", "Secret/demo/login[password]", "lost"}},
	} {
		code, out, diag := runCLI("", "view", tc.name)
		if code != 0 {
			t.Fatalf("%s: %d %s%s", tc.name, code, out, diag)
		}
		for _, v := range tc.values {
			if !strings.Contains(out, v) {
				t.Errorf("%s missing %s: %s", tc.name, v, out)
			}
		}
		if strings.Contains(out, "dmFsdWU=") {
			t.Fatalf("unexpected Secret payload in %s", tc.name)
		}
	}
	if api.requestCount("/secrets/login") != 1 || api.requestCount("/secrets/lost") != 1 || api.requestCount("/nodes/") != 0 {
		t.Fatalf("unexpected reads: %v", api.requests)
	}
}
