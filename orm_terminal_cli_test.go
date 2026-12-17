package main

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestORMTerminalFormatsCanonicalRows(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "distinct.yaml", "View", "distinct-phases", `query: |
  SELECT DISTINCT p.phase AS phase,p.namespace AS ns FROM Pod p ORDER BY phase DESC,ns LIMIT 2
terminal:
  columns: [{header: PHASE, field: phase}]`)
	testutil.WriteManifest(t, dir, "counts.yaml", "View", "counts", `query: |
  SELECT p.phase AS phase, count(*) AS total FROM Pod p GROUP BY p.phase ORDER BY total DESC,phase
terminal:
  columns: [{header: SUMMARY, format: '{{printf "%s (%d)" .phase .total}}'}]
  empty: No phases.`)
	testutil.WriteManifest(t, dir, "total.yaml", "View", "none", `query: |
  SELECT count(*) AS total FROM Pod p WHERE p.name='absent'
terminal:
  columns: [{header: COUNT, field: total}]
  empty: No rows.`)
	const docs = `apiVersion: v1
kind: List
items:
- {apiVersion: v1, kind: Pod, metadata: {name: one, namespace: a}, status: {phase: Running}}
- {apiVersion: v1, kind: Pod, metadata: {name: two, namespace: a}, status: {phase: Running}}
- {apiVersion: v1, kind: Pod, metadata: {name: three, namespace: b}, status: {phase: Running}}
- {apiVersion: v1, kind: Pod, metadata: {name: wait, namespace: b}, status: {phase: Pending}}
`
	for _, tc := range []struct {
		name, compact, flat string
	}{
		{"distinct-phases", "PHASE\nRunning\nRunning", "phase ns\nRunning a\nRunning b"},
		{"counts", "SUMMARY\nRunning (3)\nPending (1)", "phase total\nRunning 3\nPending 1"},
		{"none", "COUNT\n0", "total\n0"},
	} {
		testutil.CheckRows(t, hierarchyCLI(t, docs, "view", tc.name, "-A", "-f", "-"), tc.compact)
		testutil.CheckRows(t, hierarchyCLI(t, docs, "query", "FROM views."+tc.name, "-A", "-f", "-"), tc.compact)
		testutil.CheckRows(t, hierarchyCLI(t, docs, "view", tc.name, "--flat", "-A", "-f", "-"), tc.flat)
	}
	const noPods = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: config}\n"
	testutil.CheckRows(t, hierarchyCLI(t, noPods, "view", "counts", "-f", "-"), "No phases.")
}

func TestORMTerminalRejectsUnknownPublicColumn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	for _, column := range []string{
		"{header: BAD, field: missing}",
		`{header: BAD, format: '{{if .pod}}{{.missing}}{{end}}'}`,
	} {
		testutil.WriteManifest(t, dir, "broken.yaml", "View", "broken", "query: SELECT p.name AS pod FROM Pod p WHERE p.name='absent'\nterminal:\n  columns: ["+column+"]")
		for _, args := range [][]string{{"config", "validate"}, {"view", "broken", "-f", "testdata/virtual.yaml"}} {
			code, _, diag := runCLI("", args...)
			if code == 0 || !strings.Contains(diag, `unknown result field "missing"`) {
				t.Fatalf("%v: %d %s", args, code, diag)
			}
		}
	}
}

func TestORMTerminalDirectFieldsRetainTreeOwners(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "images.yaml", "View", "owned-images", `query: |
  SELECT c.image AS image,c.parentName AS owner FROM Container c ORDER BY c.name
terminal:
  columns: [{header: OWNER, field: owner}, {header: IMAGE, field: image}]`)
	const pod = `apiVersion: v1
kind: Pod
metadata: {name: frontend}
spec: {containers: [{name: app, image: app:v1}, {name: metrics, image: metrics:v2}]}
`
	testutil.CheckRows(t, hierarchyCLI(t, pod, "view", "owned-images", "-f", "-"), `RESOURCE OWNER IMAGE
Pod/default/frontend frontend
├── Container/default/app app:v1
└── Container/default/metrics metrics:v2`)
}

func TestORMTerminalIncompleteEmptyMeansUnreadable(t *testing.T) {
	f := newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/namespaces/demo/pods", "/apis/apps/v1/namespaces/demo/deployments":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Status","reason":"Forbidden","code":403,"status":"Failure"}`)
		default:
			serveFixtureObjects(w, r)
		}
	})
	code, out, diag := f.run("", "view", "secret-refs")
	if code == 0 || out != "No readable rows in scope.\n" || !strings.Contains(diag, "incomplete Secret references") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, diag)
	}
}
