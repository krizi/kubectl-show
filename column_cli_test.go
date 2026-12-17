package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestSharedUsageViewCanBeOverriddenForOneKind(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteView(t, f.views, "local/pod.yaml", "v1", "Pod", "usage", "columns: [{ref: memory-usage}]")
	show := func(args ...string) string {
		t.Helper()
		return f.success("", append([]string{"--offline", "-f", "testdata/virtual.yaml", "--view", "usage"}, args...)...)
	}
	testutil.CheckRows(t, show("pods"), "NAMESPACE NAME MEMORY-USAGE\ndemo web 72.0 MiB")
	testutil.CheckRows(t, show("node/worker"), "NAME CPU-USAGE MEMORY-USAGE\nworker 1.50 CPU 2.00 GiB")
	testutil.CheckRows(t, show("container/app"), "NAMESPACE NAME CPU-USAGE MEMORY-USAGE\ndemo app 75 mCPU 64.0 MiB")

	out := show("pod/web", "--query", "pod -> (containers, nodes)")
	// Header order follows the Pod override. Each child still contributes its CPU.
	testutil.CheckRows(t, out, `NAMESPACE NAME MEMORY-USAGE CPU-USAGE
demo Pod/web 72.0 MiB
├── Container/app 64.0 MiB 75 mCPU
├── Container/setup 8.0 MiB 25 mCPU
- └── Node/worker 2.00 GiB 1.50 CPU`)
}

func TestRepeatedSelectionFlags(t *testing.T) {
	f := newAPIFixture(t)
	base := []string{"pod/web", "--offline", "-f", "testdata/virtual.yaml"}
	check := func(args ...string) string {
		t.Helper()
		return f.success("", append(base, args...)...)
	}
	want := check("--view", "cpu-usage,memory-usage", "--column", "created,start")
	got := check("--view", " cpu-usage ", "--column", " created ", "--view", "memory-usage,cpu-usage", "--column", "start")
	if got != want || !strings.Contains(strings.Join(strings.Fields(got), " "), "CPU-USAGE MEMORY-USAGE CREATED START") {
		t.Fatalf("repeated selection:\n%s\ncombined:\n%s", got, want)
	}
	for _, flag := range []string{"--view", "--column"} {
		for _, invalid := range []string{"", " ", "cpu-usage,"} {
			code, _, diagnostic := f.run("", append(base, flag, "cpu-usage", flag+"="+invalid)...)
			if code == 0 || !strings.Contains(diagnostic, "empty") || !strings.Contains(diagnostic, flag) {
				t.Errorf("%s=%q: exit %d, %s", flag, invalid, code, diagnostic)
			}
		}
	}
}

func TestViewAndColumnSpecificity(t *testing.T) {
	f := newAPIFixture(t)
	const database = "{apiVersion: db.example/v1, kind: Database}"
	const replica = "{apiVersion: db.example/v1, kind: Replica}"
	const archive = "{apiVersion: db.example/v1, kind: Archive}"
	const pair = "resourceRefs: [" + database + ", " + replica + "]"
	testutil.WriteManifest(t, f.views, "a.yaml", "Column", "database-status",
		"name: status\nresourceRef: "+database+"\ncolumn: {header: DATABASE, path: .spec.value}")
	testutil.WriteManifest(t, f.views, "b.yaml", "View", "shared-status",
		"name: status\n"+pair+"\ncolumns: [{ref: status}, {header: SHARED, path: .metadata.name}]")
	testutil.WriteManifest(t, f.views, "c.yaml", "View", "replica-status",
		"name: status\nresourceRef: "+replica+"\ncolumns: [{header: REPLICA, path: .metadata.name}, {ref: status}]")
	testutil.WriteManifest(t, f.views, "d.yaml", "Column", "pair-status",
		"name: status\n"+pair+"\ncolumn: {header: PAIR, path: .spec.value}")
	testutil.WriteManifest(t, f.views, "database.yaml", "Resource", "database",
		"resource: "+database+"\nrelations: [{id: replica, via: nameRef, path: .spec.replica, to: "+replica+"}]")

	// The later profile supplies a broader column and an equally specific replacement for the pair.
	profile := testutil.WriteFile(t, t.TempDir(), "profile.yaml", strings.Join([]string{
		testutil.Manifest("ClientConfig", "local", "{}"),
		testutil.Manifest("Column", "family-status", "name: status\nresourceRefs: ["+database+", "+replica+", "+archive+"]\ncolumn: {header: FAMILY, path: .spec.value}"),
		testutil.Manifest("Column", "local-pair-status", "name: status\n"+pair+"\ncolumn: {header: LOCAL, path: .spec.value}"),
	}, "---\n"))
	object := func(api, kind string) string {
		return "apiVersion: " + api + "\nkind: " + kind + "\nmetadata: {name: one, namespace: demo}\nspec: {value: online, replica: one}\n"
	}
	check := func() {
		t.Helper()
		for _, tc := range []struct{ api, kind, viewHeaders, viewValues, colHeader, colValue string }{
			{"db.example/v1", "Database", "DATABASE SHARED", "online one", "DATABASE", "online"},
			{"db.example/v1", "Replica", "REPLICA LOCAL", "one online", "LOCAL", "online"},
			{"db.example/v1", "Archive", "FAMILY", "online", "FAMILY", "online"},
			{"db.example/v2", "Database", "STATUS", "Present", "STATUS", "Present"},
		} {
			input := object(tc.api, tc.kind)
			for _, selection := range []struct{ flag, headers, values string }{
				{"--view", tc.viewHeaders, tc.viewValues}, {"--column", tc.colHeader, tc.colValue},
			} {
				out := f.success(input, "--config", profile, "--offline", "-f", "-", selection.flag, "status")
				testutil.CheckRows(t, out, "NAMESPACE NAME "+selection.headers+"\ndemo one "+selection.values)
			}
			if tc.api == "db.example/v1" {
				views := f.success("", "--config", profile, "layouts", tc.kind+".v1.db.example", "--show-columns")
				if !strings.Contains(strings.Join(strings.Fields(views), " "), "status NAMESPACE, NAME, "+strings.ReplaceAll(tc.viewHeaders, " ", ", ")+" status") {
					t.Fatalf("%s views:\n%s", tc.kind, views)
				}
			}
		}
		docs := object("db.example/v1", "Database") + "---\n" + object("db.example/v1", "Replica")
		out := f.success(docs, "--config", profile, "--offline", "-f", "-", "database", "--query", "database -> Replica.v1.db.example", "--view", "status")
		if !strings.Contains(out, "Database/one") || !strings.Contains(out, "Replica/one") ||
			!strings.Contains(strings.Join(strings.Fields(out), " "), "DATABASE SHARED REPLICA LOCAL") {
			t.Fatalf("multi-kind status query:\n%s", out)
		}
	}
	check()
	export := f.success("", "--config", profile, "config", "validate", "-o", "yaml")
	// The export includes the profile. Load it as the sole local layer.
	dir := t.TempDir()
	profile = testutil.WriteFile(t, dir, "export.yaml", export)
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	check()
	// The shared view still declares both targets in the export, so a new exact override wins.
	testutil.WriteManifest(t, dir, "local.yaml", "View", "exact-database-status",
		"name: status\nresourceRef: "+database+"\ncolumns: [{ref: name}]")
	out := f.success(object("db.example/v1", "Database"), "--config", profile, "--offline", "-f", "-", "--view", "status")
	testutil.CheckRows(t, out, "NAME\none")
}

func TestLayeredStatusViewsOnBuiltInResources(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteManifest(t, f.views, "shared.yaml", "View", "team-status",
		"name: status\nresourceRefs: [{apiVersion: v1, kind: ConfigMap}, {apiVersion: v1, kind: Secret}]\ncolumns: [{ref: status}, {header: TEAM, path: .metadata.name}]")
	profile := testutil.WriteFile(t, t.TempDir(), "settings.yaml", testutil.Manifest("ClientConfig", "settings", "{}")+"---\n"+
		testutil.Manifest("View", "project-status", "name: status\nresourceRefs: [{apiVersion: v1, kind: Secret}, {apiVersion: v1, kind: ServiceAccount}]\ncolumns: [{ref: status}, {header: PROJECT, path: .metadata.name}]"))
	check := func() {
		t.Helper()
		for _, tc := range []struct{ resource, headers string }{
			{"cm", "NAMESPACE, NAME, STATUS, TEAM"}, {"secret", "NAMESPACE, NAME, STATUS, PROJECT"}, {"sa", "NAMESPACE, NAME, STATUS, PROJECT"},
			{"ns", "NAME, STATUS"}, {"po", "NAMESPACE, NAME, STATUS, RESTARTS, START"},
		} {
			out := f.success("", "--config", profile, "layouts", tc.resource, "--show-columns")
			if !strings.Contains(strings.Join(strings.Fields(out), " "), "status "+tc.headers+" status") {
				t.Fatalf("%s:\n%s", tc.resource, out)
			}
		}
	}
	check()
	export := f.success("", "--config", profile, "config", "validate", "-o", "yaml")
	dir := t.TempDir()
	profile = testutil.WriteFile(t, dir, "export.yaml", export)
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	check()
}

func TestConflictingSharedDisplaySelectors(t *testing.T) {
	for _, kind := range []string{"View", "Column"} {
		t.Run(kind, func(t *testing.T) {
			f := newAPIFixture(t)
			definition := "\ncolumns: [{ref: status}]"
			if kind == "Column" {
				definition = "\ncolumn: {header: STATE, path: .spec.state}"
			}
			for _, other := range []string{"ConfigMap", "Secret"} {
				id := strings.ToLower(other)
				testutil.WriteManifest(t, f.views, id+".yaml", kind, id, "name: state\nresourceRefs: [{apiVersion: v1, kind: Pod}, {apiVersion: v1, kind: "+other+"}]"+definition)
			}
			code, _, msg := f.run("", "config", "validate")
			if code == 0 || !strings.Contains(msg, "equal specificity") || !strings.Contains(msg, "configmap.yaml") || !strings.Contains(msg, "secret.yaml") {
				t.Fatal(msg)
			}
		})
	}
}

func TestViewsShowColumns(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteManifest(t, f.views, "fields.yaml", "Column", "env-reading", `name: value
resourceRefs: [{apiVersion: virtual/v1, kind: Env}]
column: {header: READING, path: .value}`)
	testutil.WriteView(t, f.views, "inspection.yaml", "v1", "Pod", "inspection", `columns:
  - {ref: node}
  - {header: INLINE, path: .metadata.name}
  - {ref: node}
rows:
  - virtual: {apiVersion: virtual/v1, kind: Env}
    columns: [{ref: value}, {ref: source}]`)
	details := f.success("", "layouts", "pod", "--show-columns")
	lines := strings.Split(strings.TrimSpace(details), "\n")
	names := strings.Split(strings.TrimSpace(f.success("", "layouts", "pod")), "\n")
	if strings.Join(strings.Fields(lines[0]), " ") != "LAYOUT COLUMNS COLUMN REFS" || len(lines) != len(names)+1 {
		t.Fatal(details)
	}
	rows := make(map[string]string)
	for i, name := range names {
		fields := strings.Fields(lines[i+1])
		if len(fields) == 0 || fields[0] != name {
			t.Fatalf("expected %s at position %d:\n%s", name, i, details)
		}
		rows[name] = lines[i+1]
	}
	rendered := f.success("", "pod/web", "--offline", "-f", "testdata/virtual.yaml", "--view", "inspection")
	header, _, _ := strings.Cut(rendered, "\n")
	headers := strings.Join(strings.Fields(header), ", ")
	testutil.CheckRows(t, rows["inspection"], "inspection "+headers+" node, node, env/value, env/source")
	testutil.CheckRows(t, rows["env"], "env NAMESPACE, NAME, SOURCE, READING env/source, env/value")
	testutil.CheckRows(t, rows["containers"], "containers NAMESPACE, NAME container")
	testutil.CheckRows(t, rows["usage"], "usage NAMESPACE, NAME, CPU-USAGE, MEMORY-USAGE cpu-usage, memory-usage")
	if alias := f.success("", "views-available", "--show-columns", "po/web"); alias != details {
		t.Fatal(alias)
	}
	all := f.success("", "layouts", "--show-columns")
	if !strings.Contains(all, "\npod/inspection ") {
		t.Fatal("missing qualified view in full catalog")
	}
	profile := testutil.WriteManifest(t, t.TempDir(), "settings.yaml", "ClientConfig", "settings", "table: {showKind: true}")
	deploy := f.success("", "layouts", "deploy", "--config", profile, "--show-columns")
	if !strings.Contains(strings.Join(strings.Fields(deploy), " "), "env KIND, NAMESPACE, NAME, SOURCE, VALUE -") {
		t.Fatalf("missing configured KIND or default projected columns:\n%s", deploy)
	}
	testutil.WriteView(t, f.views, "broken.yaml", "v1", "Pod", "zzz", "columns: [{ref: missing-column}]")
	code, out, diagnostic := f.run("", "layouts", "pod", "--show-columns")
	if code == 0 || out != "" || !strings.Contains(diagnostic, "broken.yaml") || !strings.Contains(diagnostic, "missing-column") {
		t.Fatalf("invalid reference: code=%d, output=%q, diagnostic=%q", code, out, diagnostic)
	}
	if len(f.requests) != 0 {
		t.Fatalf("unexpected API requests: %v", f.requests)
	}
}

func TestNamespaceIdentityColumns(t *testing.T) {
	f := newAPIFixture(t)
	const objects = "apiVersion: v1\nkind: Namespace\nmetadata: {name: demo}\nstatus: {phase: Active}\n---\napiVersion: v1\nkind: Pod\nmetadata: {name: api, namespace: demo}\n"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "NAME\ndemo"},
		{[]string{"--view", "name"}, "NAME\ndemo"},
		{[]string{"--view", "overview", "--show-kind"}, "KIND NAME\nNamespace demo"},
		{[]string{"--view", "name", "--column", "namespace"}, "NAMESPACE NAME\n- demo"},
		{[]string{"--view", "status"}, "NAME STATUS\ndemo Active"},
		{[]string{"--view", "overview,status"}, "NAME STATUS\ndemo Active"},
		{[]string{"--view", "status,overview"}, "NAME STATUS\ndemo Active"},
		{[]string{"--column", "status"}, "NAME STATUS\ndemo Active"},
		{[]string{"--view", "status", "--column", "namespace"}, "NAMESPACE NAME STATUS\n- demo Active"},
		{[]string{"--query", "namespaces", "--view", "overview"}, "NAME\nNamespace/demo"},
		{[]string{"--query", "ns", "--view", "status"}, "NAME STATUS\nNamespace/demo Active"},
		{[]string{"--query", "ns <- pods", "--view", "name"}, "NAMESPACE NAME\n- Namespace/demo\ndemo └── Pod/api"},
		{[]string{"--query", "ns <- pods", "--view", "ns/overview,pod/qos"}, "NAMESPACE NAME QOS\n- Namespace/demo\ndemo └── Pod/api <none>"},
	} {
		out := f.success(objects, append([]string{"ns", "--offline", "-f", "-"}, tc.args...)...)
		testutil.CheckRows(t, out, tc.want)
	}
	rows := strings.Split(strings.TrimSpace(f.success("", "layouts", "namespaces", "--show-columns")), "\n")
	for _, name := range []string{"name", "overview"} {
		if !slices.ContainsFunc(rows, func(row string) bool { return strings.Join(strings.Fields(row), " ") == name+" NAME name" }) {
			t.Fatalf("%s preview:\n%s", name, strings.Join(rows, "\n"))
		}
	}
}

func TestSelectColumnsAndViews(t *testing.T) {
	f := newAPIFixture(t)
	names := strings.Fields(f.success("", "columns", "po"))
	if !slices.Contains(names, "cpu-usage") || !slices.Contains(names, "memory-req") || slices.Contains(names, "hostnames") {
		t.Fatalf("Pod columns: %v", names)
	}
	for _, args := range [][]string{
		{"--view", "pod/cpu-usage", "--column", "container/image,pod/cpu-usage,container/cpu-usage"},
		{"--query", "deploy -> pod -> container", "--column", "cpu-usage,container/image"},
	} {
		out := f.success("", append([]string{"pod/web", "--offline", "-f", "testdata/virtual.yaml"}, args...)...)
		header := strings.Fields(strings.SplitN(out, "\n", 2)[0])
		if !slices.Equal(header, []string{"NAMESPACE", "NAME", "CPU-USAGE", "IMAGE"}) ||
			!strings.Contains(out, "100 mCPU") || !strings.Contains(out, "75 mCPU") || !strings.Contains(out, "web:1") {
			t.Fatalf("%v:\n%s", args, out)
		}
	}
	out := f.success("", "deploy/web", "--offline", "-f", "testdata/virtual.yaml", "--column", "replicas")
	if h := strings.Fields(strings.SplitN(out, "\n", 2)[0]); !slices.Equal(h, []string{"NAMESPACE", "NAME", "REPLICAS"}) {
		t.Fatal(out)
	}
	code, _, diagnostic := f.run("", "pods", "--query", "pods -> containers", "--column", "no-such-column")
	if code == 0 || !strings.Contains(diagnostic, "unknown column") || f.requested("/namespaces/demo/pods") {
		t.Fatalf("invalid column: %s, requests %v", diagnostic, f.requests)
	}
	out = f.success("", "pod/web", "-n", "demo", "--column", "cpu-req,memory-req")
	if !strings.Contains(out, "4 mCPU") || !strings.Contains(out, "256.0 MiB") {
		t.Fatal(out)
	}
}

func TestStandaloneColumnOverrideAndExport(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteManifest(t, f.views, "measurements/custom.yml", "Column", "pod-cpu-local", `name: cpu-usage
resourceRefs: [{apiVersion: v1, kind: Pod}]
column: {header: CPU-LOCAL, path: .metadata.name}`)
	testutil.WriteView(t, f.views, "teams/reading.yaml", "v1", "Pod", "reading", "columns: [{ref: cpu-usage}, {header: EXTRA, path: .metadata.namespace}]")
	check := func() {
		t.Helper()
		out := f.success("", "pod/web", "--offline", "-f", "testdata/virtual.yaml", "--view", "reading", "--column", "cpu-usage")
		if strings.Count(out, "CPU-LOCAL") != 1 || !strings.Contains(out, "EXTRA") {
			t.Fatal(out)
		}
		out = f.success("", "node/worker", "--offline", "-f", "testdata/virtual.yaml", "--column", "cpu-usage")
		if !strings.Contains(out, "CPU-USAGE") || strings.Contains(out, "CPU-LOCAL") {
			t.Fatal(out)
		}
	}
	check()
	export := f.success("", "config", "validate", "-o", "yaml")
	dir := t.TempDir()
	file := testutil.WriteFile(t, dir, "export.yml", export)
	docs, err := manifest.ReadPath(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	bindings := make(map[string][]string)
	for _, doc := range docs {
		if doc.Kind != manifest.Column {
			continue
		}
		var col struct {
			Name         string
			ResourceRefs []struct{ Kind string }
		}
		if err := json.Unmarshal(doc.Spec, &col); err != nil {
			t.Fatal(err)
		}
		if col.Name == "cpu-usage" {
			for _, ref := range col.ResourceRefs {
				bindings[doc.Name] = append(bindings[doc.Name], ref.Kind)
			}
		}
	}
	shared := bindings["metrics.cpu-usage"]
	slices.Sort(shared)
	if len(bindings) != 2 || !slices.Equal(shared, []string{"Container", "Node", "Pod"}) || !slices.Equal(bindings["pod-cpu-local"], []string{"Pod"}) {
		t.Fatal(bindings)
	}
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	check()
}

func TestColumnValidation(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteView(t, f.views, "missing.yaml", "v1", "Pod", "missing", "columns: [{ref: absent}]")
	if code, _, msg := f.run("", "config", "validate"); code == 0 || !strings.Contains(msg, "missing.yaml") || !strings.Contains(msg, "absent") {
		t.Fatal(msg)
	}
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	const custom = "name: price\nresourceRefs: [{apiVersion: example.com/v1, kind: Sample}]\ncolumn: {header: PRICE, path: .spec.price}"
	testutil.WriteManifest(t, dir, "first.yaml", "Column", "first", custom)
	out := f.success("apiVersion: example.com/v1\nkind: Sample\nmetadata: {name: one}\nspec: {price: 42}", "--offline", "-f", "-", "--column", "price")
	if !strings.Contains(out, "PRICE") || !strings.Contains(out, "42") {
		t.Fatal(out)
	}
	testutil.WriteManifest(t, dir, "second.yaml", "Column", "second", custom)
	if code, _, msg := f.run("", "columns", "sample"); code == 0 || !strings.Contains(msg, "first.yaml") || !strings.Contains(msg, "second.yaml") {
		t.Fatal(msg)
	}
}
