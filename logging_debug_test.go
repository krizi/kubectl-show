package main

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestLoggingDebug(t *testing.T) {
	const file = "testdata/logging-debug.yaml"
	for _, mode := range []string{"offline", "api"} {
		t.Run(mode, func(t *testing.T) {
			f := newRelationFixture(t, file, "logging.banzaicloud.io/v1beta1")
			run := func(args ...string) string {
				t.Helper()
				if mode == "offline" {
					args = append(args, "--offline", "-f", file)
				}
				return f.success("", args...)
			}
			out := run("logging/main", "--view", "debug")
			tree := strings.Join(strings.Fields(out), " ")
			for _, fragment := range []string{
				"Fluentd (inline) Config check OK",
				"FluentbitAgent/collector Collector",
				"ops ├── FluentdConfig/settings Aggregator config candidate",
				"billing ├── Flow/invoices", "shop ├── Flow/web",
				"ClusterOutput/missing Problems: 1", "│ ├── Output/file Local output ref",
				"ops │ └── ClusterOutput/loki Global output ref",
				"ClusterFlow/audit", "SyslogNGFlow/syslog", "SyslogNGOutput/local Local output ref",
				"SyslogNGClusterFlow/system", "SyslogNGClusterOutput/global Global output ref",
				"Output/unused Configured output",
			} {
				if !strings.Contains(tree, fragment) {
					t.Errorf("missing %q:\n%s", fragment, out)
				}
			}
			for _, bad := range []string{"other-ops", "other-collector", "second-audit", "Flow/private", "Flow/unwatched", "logs.example.invalid"} {
				if strings.Contains(out, bad) {
					t.Errorf("unexpected %q:\n%s", bad, out)
				}
			}
			if mode == "api" && (f.requestCount("/namespaces/ops/clusteroutputs?") != 1 || f.requested("/namespaces/outside/flows?")) {
				t.Errorf("expected a shared cluster output LIST and watched namespaces only: %v", f.requests)
			}
			out = run("logging/tenant", "--view", "debug", "--show-relation-names=false")
			if !strings.Contains(out, "ClusterOutput/remote") || !strings.Contains(out, "LoggingRoute/forward") || !strings.Contains(out, "Logging/main") ||
				strings.Contains(out, "RELATION") || strings.Contains(out, "Flow/web") {
				t.Fatal(out)
			}
			out = run("logging/tenant", "--relations", "@error-output", "--view", "name")
			testutil.CheckRows(t, out, `NAMESPACE NAME RELATION
- Logging/tenant
tenant-output └── ClusterOutput/remote Error output ref`)
			out = run("clusteroutput/remote", "-n", "z-extra", "--view", "debug")
			if strings.Contains(out, "Flow/private") || !strings.Contains(out, "stdout") {
				t.Fatalf("same-name output shadowed in this Logging should have no consumers:\n%s", out)
			}
			out = run("clusteroutput/loki", "-n", "ops", "--view", "debug")
			if !strings.Contains(out, "Flow/web") || !strings.Contains(out, "ClusterFlow/audit") || strings.Contains(out, "second-audit") {
				t.Fatal(out)
			}
			if !strings.Contains(out, "Pod/web-0") || !strings.Contains(out, "Pod/ledger") || strings.Contains(out, "Pod/sidecar-only") {
				t.Fatalf("output should lead back through its flows to their selected pods:\n%s", out)
			}
			out = run("clusteroutput/loki", "-n", "ops", "--query", "clusteroutput <- flow <- logging", "--view", "name")
			testutil.CheckRows(t, out, `NAMESPACE NAME
ops ClusterOutput/loki
billing ├── Flow/invoices
- │ └── Logging/main
shop └── Flow/web
- └── Logging/main`)
			out = run("logging/main", "--query", "logging -> fluentbitagent", "--view", "debug")
			if !strings.Contains(out, "FluentbitAgent/collector") || strings.Contains(out, "Flow/web") {
				t.Fatalf("explicit query should set the visible branches:\n%s", out)
			}
			if mode == "offline" && len(f.requests) != 0 {
				t.Fatal(f.requests)
			}
		})
	}
}

func TestLoggingMatchPodRelations(t *testing.T) {
	const file = "testdata/logging-debug.yaml"
	for _, mode := range []string{"api", "offline"} {
		t.Run(mode, func(t *testing.T) {
			f := newRelationFixture(t, file, "logging.banzaicloud.io/v1beta1")
			run := func(args ...string) string {
				t.Helper()
				if mode == "offline" {
					args = append(args, "--offline", "-f", file)
				}
				return f.success("", args...)
			}
			out := run("flow/web", "-n", "shop", "--view", "debug")
			for _, want := range []string{"Pod/web-0", "spec.match[1].select → app, setup, inspect", "[0] exclude", "[2] exclude", "Output/file", "ClusterOutput/loki"} {
				if !strings.Contains(out, want) {
					t.Fatalf("missing %q:\n%s", want, out)
				}
			}
			for _, other := range []string{"Pod/sidecar-only", "Pod/wrong-host", "Pod/missing-tier", "Pod/ledger", "Pod/ignored"} {
				if strings.Contains(out, other) {
					t.Fatalf("unselected %s in:\n%s", other, out)
				}
			}
			if mode == "api" && (f.requestCount("/namespaces/shop/pods?") != 1 || f.requested("/api/v1/pods?")) {
				t.Fatalf("expected one namespace-scoped pod list: %v", f.requests)
			}
			out = run("clusterflow/audit", "-n", "ops", "--view", "debug")
			if strings.Count(out, "Pod/") != 1 || !strings.Contains(out, "Pod/ledger") || !strings.Contains(out, "ClusterOutput/loki") {
				t.Fatal(out)
			}
			if mode == "api" && (f.requested("/api/v1/pods?") || !f.requested("/namespaces/billing/pods?")) {
				t.Fatalf("a cluster flow selecting named namespaces should list pods within those namespaces: %v", f.requests)
			}
			out = run("pod/ledger", "-n", "billing", "--query", "pods <- clusterflow -> clusteroutput", "--view", "name")
			if !strings.Contains(out, "ClusterFlow/audit") || !strings.Contains(out, "ClusterOutput/loki") {
				t.Fatal(out)
			}
			out = run("pod/ignored", "-n", "sandbox", "--query", "pods <- clusterflow", "--view", "name")
			if strings.Contains(out, "ClusterFlow/audit") {
				t.Fatal(out)
			}
			out = run("pod/web-0", "-n", "shop", "--query", "pods <- flow -> outputs", "--show-relation-names", "--view", "name")
			if !strings.Contains(out, "Flow/web") || !strings.Contains(out, "← Log source (spec.match[1].select → app, setup, inspect)") || !strings.Contains(out, "Output/file") {
				t.Fatal(out)
			}
			out = run("pod/sidecar-only", "-n", "shop", "--query", "pods <- flow", "--view", "name")
			if strings.Contains(out, "Flow/web") {
				t.Fatal(out)
			}
			if mode == "offline" && len(f.requests) != 0 {
				t.Fatal(f.requests)
			}
		})
	}
}

func TestLoggingMatchOrderAndDefaults(t *testing.T) {
	f := newAPIFixture(t)
	const objects = `apiVersion: v1
kind: Pod
metadata: {name: producer, namespace: shop, labels: {app: web}}
spec: {containers: [{name: web}, {name: proxy}]}
---
apiVersion: logging.banzaicloud.io/v1beta1
kind: Flow
metadata: {name: sample, namespace: shop}
spec: `
	for _, tc := range []struct {
		spec   string
		reason string // empty when no container is selected
	}{
		{"{}", "implicit select"},
		{"{match: []}", ""},
		{"{match: [{exclude: {labels: {app: db}}}]}", ""},
		{"{match: [{exclude: {}}, {select: {}}]}", ""},
		{"{match: [{select: {}}, {exclude: {}}]}", "spec.match[0].select"},
		{"{match: [{select: {container_names: [proxy]}}, {exclude: {}}, {select: {}}]}", "spec.match[0].select → proxy"},
		{"{match: [{exclude: {container_names: [web]}}, {select: {}}]}", "spec.match[1].select → proxy"},
		{"{match: [{select: {container_names: [web]}}, {select: {}}]}", "spec.match[0].select → web) | Log source (spec.match[1].select → proxy"},
		{"{selectors: {app: web}}", "spec.selectors"},
		{"{selectors: {tier: front}}", ""},
		{"{includeLabelInRouter: false, match: [{select: {}}]}", ""},
		{"{flowLabel: custom, match: [{select: {}}]}", ""},
		{"{flowLabel: custom, includeLabelInRouter: true, match: [{select: {}}]}", "spec.match[0].select"},
	} {
		out := f.success(objects+tc.spec, "flow/sample", "--offline", "-f", "-", "--relations", "@source-pods", "--view", "name")
		wantPods := 0
		if tc.reason != "" {
			wantPods = 1
		}
		if strings.Count(out, "Pod/producer") != wantPods || !strings.Contains(out, tc.reason) {
			t.Errorf("%s:\n%s", tc.spec, out)
		}
	}
}

func TestLoggingMatchUnresolvedExclusion(t *testing.T) {
	f := newAPIFixture(t)
	const objects = `apiVersion: v1
kind: Pod
metadata: {name: producer, namespace: shop}
---
apiVersion: logging.banzaicloud.io/v1beta1
kind: ClusterFlow
metadata: {name: audit, namespace: ops}
spec:
  match:
    - exclude: {namespace_labels: {logs: disabled}}
    - select: {}
`
	code, out, err := f.run(objects, "clusterflow/audit", "--offline", "-f", "-", "--view", "debug")
	if code == 0 || strings.Contains(out, "Pod/producer") || !strings.Contains(err, "spec.match[0].exclude requires labels for Namespace/shop") {
		t.Fatalf("unresolved namespace exclusion: code=%d output=%s error=%s", code, out, err)
	}
	for _, tc := range []struct{ condition, problem string }{
		{"namespaces_regex: ['[']", "spec.match[0].exclude: namespaces_regex contains an unsupported regular expression"},
		{"unknown_field: [a]", "spec.match[0].exclude: unsupported selector field"},
	} {
		input := strings.Replace(objects, "namespace_labels: {logs: disabled}", tc.condition, 1)
		code, out, err := f.run(input, "clusterflow/audit", "--offline", "-f", "-", "--view", "debug")
		if code == 0 || strings.Contains(out, "Pod/producer") || !strings.Contains(err, tc.problem) {
			t.Errorf("unresolved %s: code=%d output=%s error=%s", tc.condition, code, out, err)
		}
	}
}

func TestLocalLoggingOutputOnlyNeedsNamedReads(t *testing.T) {
	f := newRelationFixture(t, "testdata/logging-debug.yaml", "logging.banzaicloud.io/v1beta1")
	out := f.success("", "flow/local", "-n", "outside", "--view", "debug")
	if !strings.Contains(out, "Output/file") || !strings.Contains(out, "nullout") || !strings.Contains(out, "Output/missing") {
		t.Fatal(out)
	}
	if !f.requested("/namespaces/outside/outputs/file") || f.requested("/outputs?") || f.requested("/loggings?") || f.requested("/clusteroutputs?") {
		t.Fatalf("local references should only get the named outputs: %v", f.requests)
	}
}

func TestLoggingDebugOverrideReplacesTree(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteView(t, f.views, "custom.yaml", "logging.banzaicloud.io/v1beta1", "Logging", "debug", "columns: [{ref: control-namespace}]")
	out := f.success("", "logging/main", "--offline", "-f", "testdata/logging-debug.yaml", "--view", "debug")
	if !strings.Contains(out, "ops") || strings.Contains(out, "RELATION") || strings.Contains(out, "Flow/") {
		t.Fatal(out)
	}
}

func TestClusterFlowSnapshotWithoutLogging(t *testing.T) {
	const manifests = `apiVersion: logging.banzaicloud.io/v1beta1
kind: ClusterFlow
metadata: {name: audit, namespace: ops}
spec: {globalOutputRefs: [archive]}
---
apiVersion: logging.banzaicloud.io/v1beta1
kind: ClusterOutput
metadata: {name: archive, namespace: ops}
spec: {s3: {}}
---
apiVersion: logging.banzaicloud.io/v1beta1
kind: ClusterOutput
metadata: {name: archive, namespace: elsewhere}
`
	f := newAPIFixture(t)
	out := f.success(manifests, "clusterflow/audit", "--offline", "-f", "-", "--query", "clusterflow -> clusteroutput", "--view", "name")
	testutil.CheckRows(t, out, `NAMESPACE NAME
ops ClusterFlow/audit
└── ClusterOutput/archive`)
}
