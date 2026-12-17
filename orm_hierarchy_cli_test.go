package main

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func hierarchyCLI(t *testing.T, input string, args ...string) string {
	t.Helper()
	code, out, diag := runCLI(input, args...)
	if code != 0 || diag != "" {
		t.Fatalf("%v: code=%d\n%s%s", args, code, out, diag)
	}
	return out
}

func TestORMHierarchyProjectedColumns(t *testing.T) {
	const fixture = "testdata/virtual.yaml"
	newRelationFixture(t, fixture, "apps")
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const query = "SELECT p.name AS pod, c.image AS image FROM Pod p JOIN p.containers c ORDER BY c.name"
	queryFile := func(expr string, flags ...string) string {
		return hierarchyCLI(t, "", append([]string{"query", expr, "--offline", "-f", fixture}, flags...)...)
	}
	offline := queryFile(query)
	live := hierarchyCLI(t, "", "query", query, "-n", "demo")
	if live != offline {
		t.Fatalf("live and manifest output differ:\n%s\n%s", live, offline)
	}
	lines := strings.Split(strings.TrimRight(offline, "\n"), "\n")
	want := []string{"RESOURCE pod image", "Pod/demo/web web", "├── Container/demo/app web:1", "└── Container/demo/setup setup:2"}
	if len(lines) != len(want) {
		t.Fatal(offline)
	}
	for i, line := range lines {
		if strings.Join(strings.Fields(line), " ") != want[i] {
			t.Errorf("line %d: %q, want %q", i+1, line, want[i])
		}
	}
	column := func(line, field string) int {
		at := strings.LastIndex(line, field)
		if at < 0 {
			t.Fatalf("missing %q in %q", field, line)
		}
		return utf8.RuneCountInString(line[:at])
	}
	if column(lines[0], "pod") != column(lines[1], "web") || column(lines[0], "image") != column(lines[2], "web:1") || column(lines[0], "image") != column(lines[3], "setup:2") {
		t.Fatalf("selected fields are misaligned:\n%s", offline)
	}
	if got := queryFile("FROM Container c JOIN c.pod p ORDER BY c.name"); got != queryFile("FROM Pod p JOIN p.containers c ORDER BY c.name") {
		t.Fatalf("reverse relationship:\n%s", got)
	}
	const chain = "RESOURCE\nDeployment/demo/web\n└── Pod/demo/web\n    ├── Container/demo/app\n    └── Container/demo/setup\n"
	if got := queryFile("FROM Deployment d JOIN d.managedPods p JOIN p.containers c ORDER BY c.name"); got != chain {
		t.Fatalf("composed relationship:\n%s", got)
	}
	if got := queryFile("FROM Pod p INNER JOIN Deployment d"); got != "RESOURCE\nDeployment/demo/web\n└── Pod/demo/web\n" {
		t.Fatalf("join by kind:\n%s", got)
	}
	if got := strings.Fields(queryFile(query, "--flat")); !slices.Equal(got, strings.Fields("pod image web web:1 web setup:2")) {
		t.Fatalf("--flat: %v", got)
	}
	if got := queryFile("FROM Pod p JOIN p.containers c ORDER BY c.name DESC LIMIT 1"); got != "RESOURCE\nPod/demo/web\n└── Container/demo/setup\n" {
		t.Fatalf("limited rows:\n%s", got)
	}
	if got := queryFile("SELECT p.name AS pod,c.image AS image FROM Pod p JOIN p.containers c WHERE c.name='absent'"); got != "RESOURCE  pod  image\n" {
		t.Fatalf("empty result:\n%s", got)
	}
	code, _, _ := runCLI("", "query", "SELECT c.image FROM Pod p JOIN p.containers c ORDER BY 2", "-f", fixture)
	if code == 0 {
		t.Fatal("ORDER BY accepted an internal column")
	}
}

const hierarchyPods = `apiVersion: v1
kind: List
items:
- apiVersion: v1
  kind: Pod
  metadata: {name: one, labels: {team: dev, tier: frontend}}
  spec:
    containers:
      - {name: app, image: app:1, args: [--debug, --debug]}
      - {name: side, image: side:1}
- {apiVersion: v1, kind: Pod, metadata: {name: two}, spec: {containers: [{name: app, image: app:2}]}}
- {apiVersion: v1, kind: Pod, metadata: {name: pending}}
`

func TestORMHierarchyBranchesAndSQLRows(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	query := func(expr string, flags ...string) string {
		return hierarchyCLI(t, hierarchyPods, append([]string{"query", expr, "-f", "-"}, flags...)...)
	}
	const branches = "FROM Pod p JOIN p.containers c JOIN p.labels l WHERE p.name='one' ORDER BY c.name, l.key"
	const want = "RESOURCE\nPod/default/one\n├── Container/default/app\n├── Container/default/side\n├── labels[\"team\"] = dev\n└── labels[\"tier\"] = frontend\n"
	if got := query(branches); got != want {
		t.Fatalf("sibling branches:\n%s", got)
	}
	const outer = "SELECT p.name,coalesce(c.image,'empty') AS image FROM Pod p LEFT JOIN p.containers c ORDER BY p.name,c.name"
	got := query(outer)
	for _, line := range []string{"Pod/default/one one", "├── Container/default/app app:1", "└── Container/default/side side:1", "Pod/default/two two", "└── Container/default/app app:2", "Pod/default/pending pending empty"} {
		if !strings.Contains(strings.Join(strings.Fields(got), " "), line) {
			t.Errorf("missing %q in:\n%s", line, got)
		}
	}
	if strings.Count(got, "Container/default/app") != 2 || strings.Count(got, "Pod/default/pending") != 1 {
		t.Fatal(got)
	}
	if got := query("FROM Pod p JOIN p.containers c JOIN c.args a"); got != "RESOURCE\nPod/default/one\n└── Container/default/app\n    ├── args[0] = --debug\n    └── args[1] = --debug\n" {
		t.Fatalf("repeated collection values:\n%s", got)
	}
	if got := query("SELECT p.name parent, max(length(c.name),1) chars FROM Pod p JOIN p.containers c"); !strings.HasPrefix(got, "RESOURCE") || !strings.Contains(got, "chars") {
		t.Fatalf("aliased scalar expression:\n%s", got)
	}
	for _, expr := range []string{
		"SELECT count(*) AS total FROM Pod p JOIN p.containers c",
		"SELECT p.name,count(*) AS total FROM Pod p JOIN p.containers c GROUP BY p.name ORDER BY p.name",
		"SELECT max(length(c.name)) FROM Pod p JOIN p.containers c",
		"SELECT DISTINCT c.name FROM Pod p JOIN p.containers c ORDER BY c.name",
		"SELECT row_number() OVER (ORDER BY c.name) AS n FROM Pod p JOIN p.containers c",
		"SELECT *, c.image FROM Pod p JOIN p.containers c ORDER BY p.name,c.name",
		"FROM Pod p JOIN p.containers a JOIN p.containers b WHERE a.name=b.name ORDER BY p.name,a.name",
		"FROM Pod p JOIN p.containers a JOIN p.containers b ORDER BY p.name,a.name,b.name LIMIT 3",
		"SELECT c.name || l.key AS pair FROM Pod p JOIN p.containers c JOIN p.labels l ORDER BY pair",
	} {
		if got, want := query(expr), query(expr, "--flat"); strings.HasPrefix(got, "RESOURCE") || got != want {
			t.Errorf("%s:\n%s\nwant SQL rows:\n%s", expr, got, want)
		}
	}
}

func TestORMHierarchyViewsAndVirtualOwners(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "images.yaml", "View", "pod-images", "query: SELECT p.name AS pod,c.image AS image FROM Pod p JOIN p.containers c ORDER BY p.name,c.name")
	run := func(args ...string) string {
		return hierarchyCLI(t, hierarchyPods, append(args, "--offline", "-f", "-")...)
	}
	view := run("view", "pod-images")
	if !strings.HasPrefix(view, "RESOURCE") || view != run("query", "FROM views.pod-images") {
		t.Fatalf("saved view:\n%s", view)
	}
	if got := strings.Fields(run("query", "SELECT count(*) AS total FROM views.pod-images")); !slices.Equal(got, []string{"total", "3"}) {
		t.Fatalf("composed view: %v", got)
	}
	if got := strings.Fields(run("query", "SELECT v.image FROM views.pod-images v WHERE v.pod='two'")); !slices.Equal(got, []string{"image", "app:2"}) {
		t.Fatalf("filtered view: %v", got)
	}
	if got := run("view", "pod-images", "--flat"); strings.HasPrefix(got, "RESOURCE") || !strings.Contains(got, "app:2") {
		t.Fatal(got)
	}
	images := run("view", "container-images")
	if strings.Count(images, "Pod/default/one") != 1 || strings.Count(images, "Container/default/app") != 2 || !strings.Contains(images, "Pod/default/two") {
		t.Fatalf("virtual owners:\n%s", images)
	}
	const templates = `apiVersion: v1
kind: List
items:
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: one}, spec: {template: {spec: {containers: [{name: app, image: one:1}]}}}}
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: two}, spec: {template: {spec: {containers: [{name: app, image: two:2}]}}}}
`
	owners := hierarchyCLI(t, templates, "query", "SELECT c.parentName,c.image,p.name FROM Container c LEFT JOIN c.pod p ORDER BY c.parentName", "-f", "-")
	if strings.Count(owners, "Container/default/app") != 2 || !strings.Contains(owners, "Deployment/default/one") || !strings.Contains(owners, "Deployment/default/two") || strings.Contains(owners, "Pod/") {
		t.Fatalf("template containers without a joined Pod:\n%s", owners)
	}
}
