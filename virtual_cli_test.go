package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestResourceRenderOnTablesAndVirtualTreeRows(t *testing.T) {
	f := newRelationFixture(t, "testdata/virtual.yaml", "apps")
	testutil.WriteManifest(t, f.views, "pod-label.yaml", "Resource", "pod-label",
		"resource: {apiVersion: v1, kind: Pod}\nrender: 'pod={{.Resource.metadata.name}}@{{.Resource.spec.nodeName}}'")
	testutil.WriteManifest(t, f.views, "container-label.yaml", "Resource", "container-label",
		"resource: {apiVersion: virtual/v1, kind: Container}\nrender: 'image={{.Resource.image}}'")
	testutil.WriteManifest(t, f.views, "env-label.yaml", "Resource", "env-label",
		"resource: {apiVersion: virtual/v1, kind: Env}\nrender: 'variable={{.Resource.metadata.name}}'")
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"pod/web", "--view", "name"}, []string{"pod=web@worker"}},
		{[]string{"pod/web", "--query", "deploy -> pods -> containers", "--view", "name"}, []string{"Deployment/web", "pod=web@worker", "image=web:1", "image=setup:2"}},
		{[]string{"pod/web", "--relations", "deploy,containers", "--view", "name"}, []string{"Deployment/web", "pod=web@worker", "image=web:1", "image=setup:2"}},
		{[]string{"pod/web", "--view", "container/image"}, []string{"pod=web@worker", "image=web:1", "image=setup:2"}},
		{[]string{"pod/web", "--view", "image"}, []string{"pod=web@worker", "image=web:1", "image=setup:2"}},
		{[]string{"pod/web", "--view", "env"}, []string{"pod=web@worker", "image=web:1", "image=setup:2", "variable=LOG"}},
		{[]string{"--offline", "-f", "testdata/virtual.yaml", "cm/config", "--query", "configmaps <- env <- containers <- pods"}, []string{"ConfigMap/config", "variable=LOG", "image=web:1", "pod=web@worker"}},
	} {
		out := f.success("", tc.args...)
		for _, label := range tc.want {
			if strings.Count(out, label) != 1 {
				t.Errorf("%v: expected %q once in:\n%s", tc.args, label, out)
			}
		}
	}
	testutil.WriteManifest(t, f.views, "container-label.yaml", "Resource", "container-label",
		"resource: {apiVersion: virtual/v1, kind: Container}\nrender: '{{printf \"same\\nrow\"}}'")
	out := f.success("", "pod/web", "--query", "pods -> containers", "--view", "name")
	testutil.CheckRows(t, out, `NAMESPACE NAME
demo pod=web@worker
├── "same\nrow"
└── "same\nrow"`)
}

func TestResourceRenderOnNestedScopeRows(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteManifest(t, f.views, "process.yaml", "Resource", "process", `resource: {apiVersion: virtual/v1, kind: Process}
virtual: {parent: {apiVersion: v1, kind: Pod}, scope: container}`)
	testutil.WriteManifest(t, f.views, "variable.yaml", "Resource", "variable", `resource: {apiVersion: virtual/v1, kind: Variable}
virtual: {parent: {apiVersion: virtual/v1, kind: Process}, scope: variable, reuseScopeRows: true}
render: 'setting={{.Resource.metadata.name}}'`)
	testutil.WriteView(t, f.views, "vars.yaml", "v1", "Pod", "vars", "columns: [{header: KEY, path: '.spec.containers[*].env[*].name'}]")
	out := f.success("", "po/web", "--offline", "-f", "testdata/virtual.yaml", "--view", "vars")
	if !strings.Contains(out, "setting=LOG") || !strings.Contains(out, "setting=P_KEY") || strings.Contains(out, "Process/") {
		t.Fatal(out)
	}
}

func TestVirtualContainerViews(t *testing.T) {
	f := newRelationFixture(t, "testdata/virtual.yaml", "apps", "metrics.k8s.io/v1beta1")
	views := "pod/cpu-usage,container/cpu-usage,container/image"
	testutil.CheckRows(t, f.success("", "pods", "--view", views), `NAMESPACE NAME CPU-USAGE IMAGE
demo web 100 mCPU
├── Container app 75 mCPU web:1
└── Init container setup 25 mCPU setup:2`)
	testutil.CheckRows(t, f.success("", "po/web", "--query", "pods -> containers", "--view", views), `NAMESPACE NAME CPU-USAGE IMAGE
demo Pod/web 100 mCPU
├── Container/app 75 mCPU web:1
└── Container/setup 25 mCPU setup:2`)
	const path = "deploy -> pods -> containers"
	testutil.CheckRows(t, f.success("", "pods", "--query", path, "--view", "cpu-usage"), `NAMESPACE NAME CPU-USAGE
demo Deployment/web
└── Pod/web 100 mCPU
├── Container/app 75 mCPU
└── Container/setup 25 mCPU`)
	for _, views := range []string{"cpu-usage,memory-usage", "usage"} {
		testutil.CheckRows(t, f.success("", "pods", "--query", path, "--view", views), `NAMESPACE NAME CPU-USAGE MEMORY-USAGE
demo Deployment/web
└── Pod/web 100 mCPU 72.0 MiB
├── Container/app 75 mCPU 64.0 MiB
└── Container/setup 25 mCPU 8.0 MiB`)
	}
	if f.requested("/proxy/") || f.requested("/secrets") || f.requested("/apis/virtual/") {
		t.Fatal("usage views contacted a service proxy, Secret or virtual API endpoint")
	}
	if reads := f.requestCount("/apis/metrics.k8s.io/v1beta1/namespaces/demo/pods/web"); reads != 5 {
		t.Fatalf("expected one PodMetrics GET per invocation, got %d", reads)
	}
}

func TestConfiguredUnitRangesOnPodAndVirtualContainers(t *testing.T) {
	f := newRelationFixture(t, "testdata/virtual.yaml", "metrics.k8s.io/v1beta1")
	settings := testutil.WriteManifest(t, t.TempDir(), "units.yaml", "ClientConfig", "profile", `units:
  bytes:
    - {from: 0,      unit: KiB, decimals: 1}
    - {from: 64 MiB, unit: MiB, decimals: 2}
    - {from: 72 MiB, unit: MB,  decimals: 3}
`)
	views := "pod/memory-usage,container/memory-usage"
	testutil.CheckRows(t, f.success("", "--config", settings, "pod/web", "--view", views), `NAMESPACE NAME MEMORY-USAGE
demo web 75.497 MB
├── Container app 64.00 MiB
└── Init container setup 8192.0 KiB`)
	testutil.CheckRows(t, f.success("", "--config", settings, "pod/web", "--query", "pods -> containers", "--view", views), `NAMESPACE NAME MEMORY-USAGE
demo Pod/web 75.497 MB
├── Container/app 64.00 MiB
└── Container/setup 8192.0 KiB`)
}

func TestVirtualEnvSourceInBothDirections(t *testing.T) {
	f := newRelationFixture(t, "testdata/virtual.yaml")
	forward := f.success("", "pod/web", "--query", "pods -> containers -> env -> secrets", "--view", "env/source,env/value")
	testutil.CheckRows(t, forward, `NAMESPACE NAME SOURCE VALUE
demo Pod/web
├── Container/app
│ ├── Env/P_KEY literal overridden
│ ├── Env/P_USER Secret/auth#USER alice
│ │ └── Secret/auth
│ └── Env/LOG ConfigMap/config#level info
└── Container/setup
└── Env/P_USER literal init`)
	want := `NAMESPACE NAME
demo Secret/auth
└── Env/P_USER
└── Container/app
└── Pod/web`
	for _, anchor := range []string{"pod/web", "secret/auth"} {
		testutil.CheckRows(t, f.success("", anchor, "--query", "secrets <- env <- containers <- pods"), want)
	}
	testutil.CheckRows(t, f.success("", "configmap/config", "--query", "configmaps <- env <- containers <- pods"), `NAMESPACE NAME
demo ConfigMap/config
└── Env/LOG
└── Container/app
└── Pod/web`)
}

func TestVirtualReverseOwnersAndUnrelatedImports(t *testing.T) {
	original, err := os.ReadFile("testdata/virtual.yaml")
	if err != nil {
		t.Fatal(err)
	}
	file := testutil.WriteFile(t, t.TempDir(), "owners.yaml", string(original)+`
  - apiVersion: v1
    kind: Pod
    metadata: {name: another, namespace: demo, uid: another-id}
    spec:
      containers:
        - name: app
          env: [{name: P_USER, valueFrom: {secretKeyRef: {name: auth, key: USER}}}]
  - apiVersion: v1
    kind: Pod
    metadata: {name: unrelated, namespace: demo}
    spec:
      containers: [{name: app, envFrom: [{secretRef: {name: missing}}]}]
  - apiVersion: v1
    kind: Pod
    metadata: {name: web, namespace: west}
    spec:
      containers:
        - name: app
          env: [{name: P_USER, valueFrom: {secretKeyRef: {name: auth, key: USER}}}]
  - apiVersion: v1
    kind: Secret
    metadata: {name: auth, namespace: west}
    data: {USER: Ym9i}
`)
	f := newRelationFixture(t, file)
	out := f.success("", "secrets", "-A", "--query", "secrets <- env <- containers <- pods", "--view", "env/value")
	testutil.CheckRows(t, out, `NAMESPACE NAME VALUE
demo Secret/auth
├── Env/P_USER alice
│ └── Container/app
│ └── Pod/web
└── Env/P_USER alice
└── Container/app
└── Pod/another
west Secret/auth
└── Env/P_USER bob
└── Container/app
└── Pod/web`)
	if f.requested("/secrets/missing") {
		t.Fatal("reverse lookup read an unrelated import")
	}
}

func TestVirtualViewsMergeAndFollowQueryVisibility(t *testing.T) {
	f := newRelationAPI(t)
	out := f.success("", "pod/db-0", "--view", "pod/resources,pod/env,container/resources,env/source")
	if strings.Count(out, "Container db") != 1 || strings.Count(out, "Env DB_USER") != 1 || !strings.Contains(out, "100 mCPU") {
		t.Fatal(out)
	}
	out = f.success("", "pod/db-0", "--query", "sts -> pods -> containers -> env", "--view", "pod/resources,pod/env,container/resources,env/source")
	if strings.Count(out, "Container/db") != 1 || strings.Count(out, "Env/DB_USER") != 1 ||
		strings.Contains(out, "Container db") || strings.Contains(out, "Env DB_USER") || !strings.Contains(out, "StatefulSet/db") {
		t.Fatal(out)
	}
	out = f.success("", "pod/db-0", "--query", "pods -> env", "--view", "env/source")
	if strings.Contains(out, "Container") || !strings.Contains(out, "Env/DB_USER") {
		t.Fatal(out)
	}
	code, _, msg := f.run("", "pod/db-0", "--query", "pods -> env", "--view", "container/image")
	if code == 0 || !strings.Contains(msg, "visible query kinds") {
		t.Fatal(msg)
	}
}

func TestCustomVirtualKindAndProjectionDiagnostics(t *testing.T) {
	f := newRelationFixture(t, "testdata/virtual.yaml")
	testutil.WriteManifest(t, f.views, "resource/virtual/recipe/resource.yaml", "Resource", "recipe", `resource: {apiVersion: virtual/v1, kind: Recipe}
virtual:
  parent: {apiVersion: v1, kind: Pod}
  scope: container
  name: .image
`)
	testutil.WriteView(t, f.views, "resource/virtual/recipe/image.yaml", "virtual/v1", "Recipe", "image", "columns: [{header: IMAGE, path: .image}]")
	out := f.success("", "po/web", "--view", "container/image,recipe/image")
	for _, name := range []string{"Container app", "Recipe web:1", "Recipe setup:2"} {
		if strings.Count(out, name) != 1 {
			t.Fatalf("missing distinct %q in %s", name, out)
		}
	}
	testutil.WriteView(t, f.views, "resource/virtual/env/size.yaml", "virtual/v1", "Env", "size", "columns: [{header: SIZE, type: bytes, path: .value}]")
	for _, path := range [][]string{nil, {"--query", "secrets <- env <- containers <- pods"}} {
		args := append([]string{"pod/web", "--view", "env/size"}, path...)
		code, _, msg := f.run("", args...)
		if code == 0 || !strings.Contains(msg, "SIZE") || strings.Contains(msg, "overridden") || strings.Contains(msg, "alice") {
			t.Fatalf("unsafe or missing projection diagnostic %q", msg)
		}
	}
}

func TestVirtualOwnerAlternateVersion(t *testing.T) {
	data := testutil.WriteFile(t, t.TempDir(), "api.yaml", `apiVersion: v1
kind: List
items:
  - apiVersion: example.com/v1
    kind: Thing
    metadata: {name: first, namespace: demo, uid: first-id}
    spec: {parts: [{id: chip}]}
`)
	f := newRelationFixture(t, data, "example.com")
	testutil.WriteManifest(t, f.views, "resource/example.com/thing/resource.yaml", "Resource", "thing", `resource: {apiVersion: example.com/v1, kind: Thing}
versions: [v1beta1]
scopes: {parts: {path: '.spec.parts[*]'}}
`)
	testutil.WriteManifest(t, f.views, "resource/virtual/part/resource.yaml", "Resource", "part", `resource: {apiVersion: virtual/v1, kind: Part}
virtual:
  parent: {apiVersion: example.com/v1beta1, kind: Thing}
  scope: parts
  name: .id
`)
	testutil.WriteView(t, f.views, "resource/virtual/part/id.yaml", "virtual/v1", "Part", "id", "columns: [{header: ID, path: .id}]")
	for _, expr := range []string{"things -> parts", "parts <- things"} {
		out := f.success("", "things", "--query", expr, "--view", "part/id")
		if !strings.Contains(out, "Part/chip") || !strings.Contains(out, "Thing/first") {
			t.Fatalf("%q: %s", expr, out)
		}
	}
}

func TestVirtualStatusAndMetricRelations(t *testing.T) {
	f := newAPIFixture(t)
	out := f.success("", "po/web", "--view", "pod/status,container/status")
	if strings.Count(out, "Sidecar proxy") != 1 || strings.Count(out, "RESTARTS") != 1 {
		t.Fatal(out)
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if strings.Contains(line, "Container app") && !slices.Contains(fields, "1") ||
			strings.Contains(line, "Sidecar proxy") && !slices.Contains(fields, "4") {
			t.Fatal(out)
		}
	}
	f = newRelationAPI(t)
	testutil.WriteView(t, f.views, "resource/virtual/container/on-node.yaml", "virtual/v1", "Container", "on-node", `columns:
  - header: LIVE
    target: prometheus
    query:
      relations: [node]
      promql: 'value{pod={{.Resource.metadata.name}},container={{.Row.name}},node={{(index .Relations.node 0).metadata.name}}}'
`)
	testutil.WriteView(t, f.views, "resource/virtual/env/from-source.yaml", "virtual/v1", "Env", "from-source", `columns:
  - header: OBSERVED
    target: prometheus
    query:
      relations: [source]
      promql: 'value{env={{.Row.name}},origin={{(index .Relations.source 0).metadata.name}}}'
`)
	want := map[string]bool{
		`value{pod="db-0",container="db",node="worker-a"}`: true,
		`value{env="DB_USER",origin="db-auth"}`:            true,
		`value{env="LOG_LEVEL",origin="settings"}`:         true,
	}
	calls := useTestPrometheus(t, f, func(expr string) string {
		if !want[expr] {
			t.Errorf("unexpected virtual row context %q", expr)
		}
		return "1"
	})
	f.success("", "pod/db-0", "--view", "container/on-node,env/from-source")
	if calls.Load() != 3 {
		t.Fatalf("expected one expression per selected row, got %d", calls.Load())
	}
}
