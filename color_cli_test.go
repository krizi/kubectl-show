package main

import (
	"regexp"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestStatusColors(t *testing.T) {
	f := newAPIFixture(t)
	for _, tc := range []struct{ version, kind, fields, code, status string }{
		{"v1", "Pod", "status: {phase: Running, containerStatuses: [{state: {waiting: {reason: CrashLoopBackOff}}}]}", "31", "CrashLoopBackOff"},
		{"v1", "Pod", "status: {phase: Failed, reason: Evicted}", "91", "Evicted"},
		{"v1", "Pod", "status: {phase: Running, conditions: [{type: Ready, status: 'False'}]}", "33", "NotReady"},
		{"apps/v1", "Deployment", "status: {conditions: [{type: Progressing, status: 'False', reason: ProgressDeadlineExceeded}]}", "31", "ProgressDeadlineExceeded"},
		{"apps/v1", "ReplicaSet", "spec: {replicas: 0}\nstatus: {replicas: 0}", "36", "Scaled to zero"},
		{"apps/v1", "StatefulSet", "spec: {replicas: 2}\nstatus: {readyReplicas: 2, currentRevision: old, updateRevision: new}", "33", "Rolling out"},
		{"batch/v1", "Job", "status: {conditions: [{type: Complete, status: 'True'}]}", "32", "Complete"},
		{"batch/v1", "Job", "status: {active: 1, failed: 1}", "32", "Active"},
		{"v1", "Node", "status: {conditions: [{type: Ready, status: 'True'}, {type: DiskPressure, status: 'True', reason: DiskFull}]}", "31", "DiskFull"},
		{"v1", "PersistentVolume", "status: {phase: Released}", "33", "Released"},
		{"v1", "PersistentVolumeClaim", "status: {phase: Bound}", "32", "Bound"},
		{"cert-manager.io/v1", "Certificate", "status: {conditions: [{type: Ready, status: 'False', reason: MissingSecret}]}", "31", "MissingSecret"},
		{"cert-manager.io/v1", "Certificate", "status: {conditions: [{type: Ready, status: 'True'}, {type: Issuing, status: 'True'}]}", "36", "Renewing"},
		{"example.org/v1", "Widget", "status: {conditions: [{type: Ready, status: 'True'}, {type: Failed, status: 'True', reason: Unrecoverable}]}", "91", "Unrecoverable"},
		{"example.org/v1", "Widget", "status: {conditions: [{type: Audit, status: 'False'}]}", "36", "Audit=False"},
		{"example.org/v1", "Widget", "status: idle", "36", "Status reported"},
		{"rbac.authorization.k8s.io/v1", "Role", "", "36", "Present"},
		{"gateway.networking.k8s.io/v1beta1", "Gateway", "status: {conditions: [{type: Programmed, status: 'True'}]}", "32", "Programmed"},
		{"argoproj.io/v1alpha1", "Application", "status: {sync: {status: OutOfSync}, health: {status: Healthy}}", "33", "OutOfSync"},
		{"logging.banzaicloud.io/v1beta1", "Flow", "status: {active: false, problemsCount: 2}", "31", "Problems: 2"},
		{"cilium.io/v2", "CiliumEndpoint", "status: {state: ready}", "32", "ready"},
		{"longhorn.io/v1beta2", "Volume", "status: {robustness: faulted}", "91", "faulted"},
		{"velero.io/v1", "Backup", "status: {phase: PartiallyFailed}", "31", "PartiallyFailed"},
		{"v1", "ConfigMap", "", "36", "Present"},
	} {
		t.Run(tc.kind+"/"+tc.status, func(t *testing.T) {
			input := "apiVersion: " + tc.version + "\nkind: " + tc.kind + "\nmetadata: {name: obj}\n" + tc.fields
			out := f.success(input, "--offline", "-f", "-", "--view", "status", "--color=always")
			if !strings.Contains(out, "\x1b["+tc.code+"m"+tc.status+"\x1b[0m") {
				t.Fatal(out)
			}
		})
	}
	if len(f.requests) != 0 {
		t.Fatalf("offline status contacted the API: %v", f.requests)
	}
}

func TestColorTemplatesAndPlainOutput(t *testing.T) {
	f := newAPIFixture(t)
	cfg := testutil.WriteManifest(t, t.TempDir(), "profile.yaml", "ClientConfig", "profile",
		"colors: {highlight: blue, team: '#2563eb'}")
	testutil.WriteManifest(t, f.views, "pod.yaml", "Resource", "pod",
		"resource: {apiVersion: v1, kind: Pod}\nrender: '{{.Color \"team\" .Resource.metadata.name}}'")
	testutil.WriteManifest(t, f.views, "container.yaml", "Resource", "container",
		"resource: {apiVersion: virtual/v1, kind: Container}\nrender: '{{.Color \"note\" .Resource.metadata.name}}'")
	testutil.WriteManifest(t, f.views, "bytes.yaml", "Unit", "bytes",
		"render: '{{.Color \"highlight\" .Value}} {{.Label}}'")
	testutil.WriteManifest(t, f.views, "cpu.yaml", "Unit", "cpu",
		"types: [{id: mCPU, factor: '0.001', render: '{{.Color \"warning\" .Value}} {{.Label}}'}]")
	testutil.WriteView(t, f.views, "custom.yaml", "v1", "Pod", "custom", `columns:
  - {header: NODE, path: .spec.nodeName, render: '{{.Color "highlight" .Value}}'}
  - {header: IMAGE, path: '.spec.containers[*].image', render: '{{if eq .Row.name "app"}}{{.Color "team" .Value}}{{end}}'}
  - {header: CPU, target: metrics-server, query: {usage: cpu}, type: cpu}
  - {header: MEMORY, target: metrics-server, query: {usage: memory}, type: bytes}
  - {header: MEASURED, target: metrics-server, query: {usage: cpu}, type: cpu, render: '{{.Color "note" .Value}}'}
rows:
  - virtual: {apiVersion: virtual/v1, kind: Env}
    columns: [{header: VALUE, path: .value, render: '{{.Color "highlight" .Value}}'}]`)

	args := []string{"po/web", "--config", cfg, "--offline", "-f", "testdata/virtual.yaml", "--query", "deploy -> pods", "--view", "pod/custom"}
	t.Setenv("NO_COLOR", "1")
	plain := f.success("", append(args, "--no-color")...)
	colored := f.success("", append(args, "--color=always")...)
	for _, want := range []string{
		"\x1b[38;2;37;99;235m└── web\x1b[0m", "\x1b[34mworker\x1b[0m", "\x1b[38;2;37;99;235mweb:1\x1b[0m",
		"\x1b[33m100 mCPU\x1b[0m", "\x1b[34m72.0 MiB\x1b[0m", "\x1b[36m100 mCPU\x1b[0m", "\x1b[34malice\x1b[0m",
	} {
		if !strings.Contains(colored, want) {
			t.Errorf("missing %q in %q", want, colored)
		}
	}
	if stripped := regexp.MustCompile(`\x1b\[[0-9;]+m`).ReplaceAllString(colored, ""); stripped != plain {
		t.Fatalf("color changed text or alignment:\n%q\n%q", stripped, plain)
	}
	for _, flags := range [][]string{nil, {"--color=never"}, {"--color=always", "--no-color"}} {
		if got := f.success("", append(args, flags...)...); got != plain || strings.Contains(got, "\x1b") {
			t.Fatalf("%v: expected plain output, got %q", flags, got)
		}
	}
}

func TestColorValidationAndControlCharacters(t *testing.T) {
	f := newAPIFixture(t)
	for _, entry := range []string{"team: '#12345'", "team: paint", "'bad name': red"} {
		file := testutil.WriteManifest(t, t.TempDir(), "cfg.yaml", "ClientConfig", "settings", "colors: {"+entry+"}")
		if code, _, msg := f.run("", "config", "validate", "--config", file); code == 0 || !strings.Contains(msg, "colors") {
			t.Fatalf("accepted %s: %s", entry, msg)
		}
	}
	testutil.WriteView(t, f.views, "note.yaml", "v1", "Secret", "note",
		`columns: [{header: TEXT, path: .metadata.annotations.text, render: '{{.Color "note" .Value}}'}]`)
	input := "apiVersion: v1\nkind: Secret\nmetadata: {name: s, annotations: {text: \"line\\u001b[31m\\nnext\"}}"
	args := []string{"--offline", "-f", "-", "--view", "note"}
	for _, mode := range []string{"--color=always", "--no-color"} {
		out := f.success(input, append(args, mode)...)
		if strings.Contains(out, "\x1b[31m") || !strings.Contains(out, `\x1b[31m\nnext`) {
			t.Fatalf("unescaped resource text: %q", out)
		}
	}
	if code, _, msg := f.run(input, append(args, "--color=typo")...); code == 0 || !strings.Contains(msg, "--color") {
		t.Fatal(msg)
	}
	path := testutil.WriteView(t, f.views, "note.yaml", "v1", "Secret", "note",
		`columns: [{header: TEXT, render: '{{with .Resource.status}}{{$.Color "unknown" .}}{{end}}'}]`)
	if code, _, msg := f.run("", "config", "validate", path); code == 0 || !strings.Contains(msg, `unknown color category "unknown"`) {
		t.Fatal(msg)
	}
	testutil.WriteView(t, f.views, "note.yaml", "v1", "Secret", "note",
		`columns: [{header: TEXT, render: '{{.Color .Resource.metadata.name "value"}}'}]`)
	if code, _, msg := f.run(input, args...); code == 0 || !strings.Contains(msg, "unknown color category") {
		t.Fatal(msg)
	}
}

func TestColorOnIdentityAndRelationColumns(t *testing.T) {
	f := newRelationAPI(t)
	testutil.WriteView(t, f.views, "cert.yaml", "cert-manager.io/v1", "Certificate", "styled", `columns:
  - {header: NAME, path: .metadata.name, render: '{{.Color "highlight" .Value}}'}
  - {header: OWNER, relation: issuer, render: '{{.Color "note" .Value}}'}`)
	out := f.success("", "cert/db-cert", "--query", "certificates -> secrets", "--view", "cert/styled", "--color=always")
	if strings.Count(out, "NAME ") != 1 || !strings.Contains(out, "\x1b[32mdb-cert\x1b[0m") ||
		!strings.Contains(out, "\x1b[36mClusterIssuer/homelab\x1b[0m") {
		t.Fatal(out)
	}
}
