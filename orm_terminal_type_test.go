package main

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestORMTerminalTypesPreservePublishedRows(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "capacity.yaml", "View", "pod-capacity", `query: |
  SELECT p.name AS pod,c.name AS container,c.resources.requests.memory AS requested
  FROM Pod p JOIN p.containers c ORDER BY c.name
terminal:
  columns:
    - {header: MEMORY, field: requested, type: bytes}
    - {header: CONTAINER, field: container}`)
	const input = `apiVersion: v1
kind: Pod
metadata: {name: dispatcher}
spec:
  containers:
    - {name: worker, resources: {requests: {memory: 1536Mi}}}
    - {name: helper}
`
	run := func(args ...string) string {
		t.Helper()
		code, out, diag := runCLI(input, append(args, "-f", "-")...)
		if code != 0 {
			t.Fatalf("%v: %d %s%s", args, code, out, diag)
		}
		return out
	}
	tree := run("view", "pod-capacity")
	if got := run("query", "FROM views.pod-capacity"); tree != got {
		t.Fatalf("query and view display differ:\n%s\n%s", tree, got)
	}
	if !strings.HasPrefix(tree, "RESOURCE") || !strings.Contains(tree, "MEMORY") ||
		strings.Count(tree, "Pod/default/dispatcher") != 1 || !strings.Contains(tree, "Container/default/worker") ||
		!strings.Contains(tree, "1.50 GiB") || !strings.Contains(tree, "<none>") {
		t.Fatalf("typed tree:\n%s", tree)
	}
	testutil.CheckRows(t, run("view", "pod-capacity", "--flat"), "pod container requested\ndispatcher helper <none>\ndispatcher worker 1536Mi")
	testutil.CheckRows(t, run("query", "SELECT container FROM views.pod-capacity WHERE requested='1536Mi'"), "container\nworker")
}

func TestORMEventsTerminalTimestamp(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	profile := testutil.WriteManifest(t, t.TempDir(), "clock.yaml", "ClientConfig", "clock", `time:
  preferred: relative
  absolute: '2006'
  relative: 'processed {{.Time.Format "2006"}}'`)
	const instant = "2001-06-12T11:45:42.001+02:00"
	const published = "2001-06-12T09:45:42.001000000Z"
	const events = `apiVersion: v1
kind: List
items:
  - {apiVersion: events.k8s.io/v1, kind: Event, metadata: {name: first}, eventTime: '` + instant + `', regarding: {kind: Pod, name: app}, reason: Ready}
  - {apiVersion: events.k8s.io/v1, kind: Event, metadata: {name: unknown}, regarding: {kind: Pod, name: app}, reason: Pending}
`
	run := func(args ...string) string {
		t.Helper()
		code, out, diag := runCLI(events, append(args, "--config", profile, "-f", "-")...)
		if code != 0 {
			t.Fatalf("%v: %d %s%s", args, code, out, diag)
		}
		return strings.Join(strings.Fields(out), " ")
	}
	for _, args := range [][]string{{"view", "events"}, {"query", "FROM views.events"}} {
		if out := run(args...); !strings.Contains(out, "processed 2001 Pod/default/app") || !strings.Contains(out, "<none> Pod/default/app") {
			t.Fatalf("timestamp and SQL NULL: %s", out)
		}
		if out := run(append(args, "--time-format", "absolute")...); strings.Contains(out, "processed") || !strings.Contains(out, "2001 Pod/default/app") {
			t.Fatalf("absolute override: %s", out)
		}
		code, _, diag := runCLI(events, append(args, "--time-format", "invalid", "-f", "-")...)
		if code == 0 || !strings.Contains(diag, "--time-format") {
			t.Fatalf("invalid mode: %d %s", code, diag)
		}
	}
	if out := run("view", "events", "--flat", "--time-format", "relative"); !strings.Contains(out, published) || strings.Contains(out, "processed") {
		t.Fatalf("flat view: %s", out)
	}
	if out := run("query", "SELECT time FROM views.events WHERE reason='Ready'", "--time-format", "relative"); out != "time "+published {
		t.Fatalf("published time: %s", out)
	}
	testutil.WriteManifest(t, dir, "time.yaml", "Unit", "time", `types:
  - id: calendar
    render: 'catalog {{.Time.Format "2006"}}'`)
	code, out, diag := runCLI(events, "view", "events", "--time-format", "relative", "-f", "-")
	if code != 0 || !strings.Contains(strings.Join(strings.Fields(out), " "), "catalog 2001 Pod/default/app") {
		t.Fatalf("calendar unit override: %d %s%s", code, out, diag)
	}
}

func TestORMTerminalTypeValidation(t *testing.T) {
	for _, tc := range []struct{ column, want string }{
		{"{header: X, format: '{{.size}}', type: bytes}", "type requires a field"},
		{"{header: X, field: size, type: nonexistent}", "unknown type"},
	} {
		dir := t.TempDir()
		t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
		testutil.WriteManifest(t, dir, "v.yaml", "View", "typed", "query: SELECT p.name AS size FROM Pod p\nterminal:\n  columns: ["+tc.column+"]")
		code, _, diag := runCLI("", "config", "validate")
		if code == 0 || !strings.Contains(diag, tc.want) {
			t.Fatalf("column %s: %d %s", tc.column, code, diag)
		}
	}
}

func TestORMTerminalAlignsQuantityRows(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "sizes.yaml", "View", "sizes", `query: SELECT p.metadata.annotations.size AS amount,p.name AS pod FROM Pod p ORDER BY p.name
terminal:
  columns:
    - {header: SIZE, field: amount, type: bytes}
    - {header: POD, format: '{{.pod}}'}
  empty: No Pods.`)
	const pods = `apiVersion: v1
kind: PodList
items:
  - {metadata: {name: a, annotations: {size: '9'}}}
  - {metadata: {name: b, annotations: {size: '900'}}}
  - {metadata: {name: c}}
`
	for _, tc := range []struct {
		input string
		args  []string
		want  string
	}{
		{pods, nil, "SIZE    POD\n   9 B  a\n 900 B  b\n<none>  c\n"},
		{pods, []string{"--flat"}, "amount  pod\n9       a\n900     b\n<none>  c\n"},
		{"apiVersion: v1\nkind: ConfigMap\nmetadata: {name: settings}\n", nil, "No Pods.\n"},
	} {
		code, out, diag := runCLI(tc.input, append([]string{"view", "sizes", "-f", "-"}, tc.args...)...)
		if code != 0 || out != tc.want {
			t.Fatalf("%v: %d %q %s, want %q", tc.args, code, out, diag, tc.want)
		}
	}
}
