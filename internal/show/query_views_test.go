package show

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/testutil"
	"github.com/rivo/uniseg"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestLocalRelationViews(t *testing.T) {
	c, err := layoutCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind   string
		view   string
		header string
	}{
		{"certificate.cert-manager.io", "cn", "CN"},
		{"certificate.cert-manager.io", "issuer", "ISSUER"},
		{"pod", "env", "VALUE"},
	} {
		view, err := c.table([]string{tc.kind}, []string{tc.view})
		if err != nil {
			t.Errorf("load %s/%s: %v", tc.kind, tc.view, err)
			continue
		}
		if !slices.Contains(view.headers, tc.header) {
			t.Errorf("%s/%s headers %v, want %s", tc.kind, tc.view, view.headers, tc.header)
		}
	}
}

func TestViewsAtEveryVisibleQueryLevel(t *testing.T) {
	pod := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	cert := schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
	secret := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	plan := queryPlan{
		Kinds: []schema.GroupVersionKind{pod, secret, cert}, Visible: []bool{true, false, true},
		Mappings: map[schema.GroupVersionKind]*meta.RESTMapping{
			pod:  {Resource: pod.GroupVersion().WithResource("pods")},
			cert: {Resource: cert.GroupVersion().WithResource("certificates")},
		},
	}
	dir := t.TempDir()
	testutil.WriteView(t, dir, "resource/owner.yaml", "*", "*", "owner", "columns: [{header: OWNER, path: .metadata.name}]")
	testutil.WriteView(t, dir, "resource/certificate.cert-manager.io/owner.yaml", "cert-manager.io/v1", "Certificate", "owner", "columns: [{header: OWNER, path: .spec.secretName}]")
	c, err := layoutCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	views, err := c.queryViews(&plan, []string{"cn", "owner", "resources", "issuer", "certificates.cert-manager.io/cn"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"EVENT", "KIND", "NAMESPACE", "NAME", "CN", "OWNER", "CPU-REQ", "MEMORY-REQ", "ISSUER"}
	for _, k := range []schema.GroupVersionKind{pod, cert} {
		if !slices.Equal(views[k].headers, want) {
			t.Errorf("%s headers %v, want %v", k.Kind, views[k].headers, want)
		}
	}
	if len(views) != 2 {
		t.Errorf("hidden kind got a view: %v", views)
	}
	for _, name := range []string{"cnn", "secret/overview", "/cn", "pod/overview/extra", "pod/"} {
		if _, err := c.queryViews(&plan, []string{name}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("unexpected error for %s: %v", name, err)
		}
	}
	obj := jsonViewObject(t, `{"apiVersion":"cert-manager.io/v1","kind":"Certificate","metadata":{"name":"crt"},"spec":{"secretName":"tls","commonName":"db.example","issuerRef":{"name":"ca"}}}`)
	for _, ref := range []struct{ kind, want string }{{"", "Issuer/ca"}, {"ClusterIssuer", "ClusterIssuer/ca"}} {
		if ref.kind != "" {
			err := unstructured.SetNestedField(obj.Object, ref.kind, "spec", "issuerRef", "kind")
			if err != nil {
				t.Fatal(err)
			}
		}
		node, err := views[cert].renderNode(context.Background(), obj, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		rows := plainTreeRows(node)
		wantRow := []string{"", "Certificate", "-", "crt", "db.example", "tls", "", "", ref.want}
		if len(rows) != 1 || !slices.Equal(rows[0], wantRow) {
			t.Fatalf("%v, want %v", rows, wantRow)
		}
	}
	views, err = c.queryViews(&plan, []string{"cn"})
	if err != nil {
		t.Fatal(err)
	}
	if views[pod].needsObject() || !views[cert].needsObject() {
		t.Fatal("unexpected full-object requirements")
	}
	views, err = c.queryViews(&plan, []string{"pod/owner"})
	if err != nil || views[pod].needsObject() || views[cert].needsObject() {
		t.Fatalf("qualified metadata-only view: %v, %v", views, err)
	}
	if !orm.MetadataField("{['metadata']['name']}") || orm.MetadataField(".metadataPrivate.k") {
		t.Fatal("metadata detection should also support bracket notation")
	}
}

func TestConfiguredRowsShareThePhysicalParent(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteView(t, dir, "resource/pod/settings.yaml", "v1", "Pod", "settings", `rows:
  - under: container
    label: Setting
    columns: [{header: STORED, path: .value}]
    sources:
      - from: variable
        name: .name
        value: [{path: .value, source: literal}]
`)
	c, err := layoutCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table([]string{"pod"}, []string{"settings", "resources", "pod/settings"})
	if err != nil {
		t.Fatal(err)
	}
	obj := jsonViewObject(t, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app"},"spec":{"initContainers":[
		{"name":"watch","restartPolicy":"Always","env":[{"name":"COLOR","value":"blue"}],"resources":{"requests":{"cpu":"25m"}}}]}}`)
	node, err := v.renderNode(context.Background(), obj, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := plainTreeRows(node)
	if len(rows) != 3 || !slices.Equal(v.headers[4:], []string{"STORED", "CPU-REQ", "MEMORY-REQ"}) ||
		!strings.Contains(rows[1][nameColumn], "Sidecar watch") || rows[1][5] != "25 mCPU" ||
		!strings.Contains(rows[2][nameColumn], "Setting COLOR") || rows[2][4] != "blue" {
		t.Fatalf("headers %v, rows %v", v.headers, rows)
	}
}

func TestQuerySharesMetricAndResourceColumnsByFamily(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteView(t, dir, "resource/core/node/measure.yaml", "v1", "Node", "measure", "columns: [{header: MEASURE, path: .reading, type: cpu}]")
	testutil.WriteView(t, dir, "resource/core/pod/measure.yaml", "v1", "Pod", "measure", "columns: [{header: MEASURE, path: .reading, type: bytes}]")
	testutil.WriteView(t, dir, "resource/virtual/container/measure.yaml", "virtual/v1", "Container", "measure", `units:
  - {id: KiB, unitType: bytes, factor: 1024, orientation: left, label: KiB}
types:
  - {id: observedSize, unitType: bytes, unit: MB}
columns:
  - {header: MEASURE, type: observedSize, target: prometheus, query: {promql: sample_size}}`)
	c, err := layoutCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	node := jsonViewObject(t, `{"apiVersion":"v1","kind":"Node","metadata":{"name":"n"},"reading":"200m"}`)
	pod := jsonViewObject(t, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p","namespace":"demo"},"reading":"1536Mi"}`)
	container := jsonViewObject(t, `{"apiVersion":"virtual/v1","kind":"Container","metadata":{"name":"c","namespace":"demo"}}`)
	plan := queryPlan{Kinds: []schema.GroupVersionKind{node.GroupVersionKind(), pod.GroupVersionKind(), container.GroupVersionKind()}, Visible: []bool{true, true, true}}
	views, err := c.queryViews(&plan, []string{"measure"})
	if err != nil {
		t.Fatal(err)
	}
	for kind, v := range views {
		if !slices.Equal(v.headers[4:], []string{"MEASURE", "MEASURE"}) {
			t.Fatalf("%s should show a CPU column and a shared byte column, got %v", kind, v.headers)
		}
	}
	run := &metricRun{catalog: c, cache: map[metricKey]string{{"prometheus", "sample_size"}: "4096"}}
	reader := &queryReader{metrics: run}
	var roots queryNodes
	nodeRow := roots.add(&queryNode{obj: node, reader: reader})
	podRow := nodeRow.children.add(&queryNode{obj: pod, reader: reader})
	podRow.children.add(&queryNode{obj: container, reader: reader})
	var output strings.Builder
	if err := writeQuery(context.Background(), &output, &roots, views, tableOptions{}, run); err != nil {
		t.Fatal(err)
	}
	testutil.CheckRows(t, output.String(), `NAMESPACE NAME MEASURE MEASURE
- Node/n 200 mCPU
demo └── Pod/p 1.50 GiB
└── Container/c 4.0 KiB`)
	lines := strings.Split(output.String(), "\n")
	podPrefix, _, _ := strings.Cut(lines[2], "1.50 GiB")
	containerPrefix, _, _ := strings.Cut(lines[3], "4.0 KiB")
	if uniseg.StringWidth(podPrefix) != uniseg.StringWidth(containerPrefix) {
		t.Fatalf("expected the deferred KiB metric at the left edge of the shared column:\n%s", output.String())
	}
}

func TestOverlappingColumnsRespectViewLocalUnitStyles(t *testing.T) {
	dir := t.TempDir()
	for view, label := range map[string]string{"first": "one", "second": "two", "same": "one"} {
		testutil.WriteView(t, dir, "resource/"+view+".yaml", "*", "*", view, `units:
  - {id: MiB, unitType: bytes, factor: 1048576, label: `+label+`}
columns:
  - {header: SIZE, path: .size, type: bytes}`)
	}
	c, err := layoutCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table(nil, []string{"first", "second", "same"})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := renderFixture(&out, v, `{"kind":"Sample","size":"1Mi"}`, tableOptions{}); err != nil {
		t.Fatal(err)
	}
	testutil.CheckRows(t, out.String(), "NAMESPACE NAME SIZE SIZE\n- - 1.0 one 1.0 two")
}

func TestViewRejectsUnknownPrepare(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteView(t, dir, "resource/pod/old-env.yaml", "v1", "Pod", "old-env", "prepare: podEnv\ncolumns: [{header: SOURCE, path: .source}]")
	c, err := layoutCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.table([]string{"pod"}, []string{"old-env"})
	if err == nil || !strings.Contains(err.Error(), "old-env") || !strings.Contains(err.Error(), "prepare") {
		t.Fatalf("missing migration diagnostic: %v", err)
	}
}

func TestComplementaryViewsShareProjectedRows(t *testing.T) {
	dir := t.TempDir()
	group := `rows:
  - label: Setting
    under: container
    mergeBy: name
    sources:
      - from: variable
        name: .name
        value: [{path: .value, source: literal}]
    columns: `
	testutil.WriteView(t, dir, "resource/pod/origin.yaml", "v1", "Pod", "origin", group+"[{header: SOURCE, path: .source}]")
	testutil.WriteView(t, dir, "resource/pod/stored.yaml", "v1", "Pod", "stored", group+"[{header: VALUE, path: .value}]")
	testutil.WriteView(t, dir, "resource/pod/both.yaml", "v1", "Pod", "both", group+"[{header: SOURCE, path: .source}, {header: VALUE, path: .value}]")
	c, err := layoutCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table([]string{"pod"}, []string{"origin", "resources", "stored", "both"})
	if err != nil {
		t.Fatal(err)
	}
	obj := jsonViewObject(t, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app"},"spec":{"containers":[{"name":"web","env":[{"name":"COLOR","value":"blue"}]}]}}`)
	node, err := v.renderNode(context.Background(), obj, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := plainTreeRows(node)
	if !slices.Equal(v.headers[4:], []string{"SOURCE", "CPU-REQ", "MEMORY-REQ", "VALUE"}) ||
		len(rows) != 3 || !strings.Contains(rows[2][nameColumn], "Setting COLOR") || rows[2][4] != "literal" || rows[2][7] != "blue" {
		t.Fatalf("headers %v, rows %v", v.headers, rows)
	}
}

func jsonViewObject(t *testing.T, data string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	if err := json.Unmarshal([]byte(data), obj); err != nil {
		t.Fatal(err)
	}
	return obj
}
