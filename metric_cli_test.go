package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func useTestPrometheus(t *testing.T, f *apiFixture, sample func(string) string) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v1/query" || r.FormValue("time") == "" {
			t.Errorf("unexpected instant query %s", r.URL.Path)
		}
		value := sample(r.FormValue("query"))
		testutil.WriteJSON(w, map[string]any{"status": "success", "data": map[string]any{"resultType": "scalar", "result": []any{123, value}}})
	}))
	t.Cleanup(server.Close)
	testutil.WriteManifest(t, f.views, "target/prometheus.yaml", "Target", "prometheus", fmt.Sprintf("provider: prometheus\nconnection: {mode: direct, endpoint: %s}\n", server.URL))
	return &calls
}

func TestCLICanOverridePodUsageWithPrometheus(t *testing.T) {
	f := newRelationAPI(t)
	testutil.WriteView(t, f.views, "resource/core/pod/cpu-usage.yaml", "v1", "Pod", "cpu-usage", `columns:
  - header: CPU-USAGE
    type: cpu
    target: prometheus
    query:
      promql: 'sum(rate(container_cpu_usage_seconds_total{namespace={{.Resource.metadata.namespace}},pod={{.Resource.metadata.name}}}[5m]))'
`)
	calls := useTestPrometheus(t, f, func(expr string) string {
		if expr != `sum(rate(container_cpu_usage_seconds_total{namespace="demo",pod="db-0"}[5m]))` {
			t.Errorf("unexpected query %q", expr)
		}
		return "0.125"
	})
	f.success("", "layouts", "pods")
	f.success("", "pod/db-0", "--view", "overview")
	if calls.Load() != 0 {
		t.Fatal("inactive metric views contacted Prometheus")
	}
	testutil.CheckRows(t, f.success("", "po/db-0", "--view", "cpu-usage"), `NAMESPACE NAME CPU-USAGE
demo db-0 125 mCPU`)
	testutil.CheckRows(t, f.success("", "pods/db-0", "--query", "sts -> pods", "--view", "overview,cpu-usage"), `NAMESPACE NAME CPU-USAGE
demo StatefulSet/db
└── Pod/db-0 125 mCPU`)
	if calls.Load() != 2 {
		t.Fatalf("got %d Prometheus calls", calls.Load())
	}
}

func TestCLIPrometheusRelationsRowAndSharedQueries(t *testing.T) {
	f := newRelationAPI(t)
	testutil.WriteView(t, f.views, "resource/core/pod/by-container.yaml", "v1", "Pod", "by-container", `columns:
  - header: LIVE
    scope: container
    target: prometheus
    query:
      relations: [node]
      promql: 'value{pod={{.Resource.metadata.name}},container={{.Row.name}}{{with .Relations.node}},node={{(index . 0).metadata.name}}{{end}}}'
  - header: SECOND
    scope: container
    target: prometheus
    query:
      relations: [node]
      promql: 'value{pod={{.Resource.metadata.name}},container={{.Row.name}}{{with .Relations.node}},node={{(index . 0).metadata.name}}{{end}}}'
`)
	calls := useTestPrometheus(t, f, func(expr string) string {
		if expr != `value{pod="db-0",container="db",node="worker-a"}` {
			t.Errorf("wrong matcher: %s", expr)
		}
		return "0"
	})
	testutil.CheckRows(t, f.success("", "pod/db-0", "--view", "by-container"), `NAMESPACE NAME LIVE SECOND
demo db-0
└── Container db 0 0`)
	if calls.Load() != 1 {
		t.Fatalf("identical templates fired %d times", calls.Load())
	}
}

func TestCLIStorageUsageFollowsBoundClaim(t *testing.T) {
	f := newRelationFixture(t, "testdata/grouped-topology.yaml", "networking.k8s.io", "rbac.authorization.k8s.io")
	calls := useTestPrometheus(t, f, func(expr string) string {
		if expr != `max(kubelet_volume_stats_used_bytes{namespace="west",persistentvolumeclaim="data"})` {
			t.Errorf("wrong claim query %q", expr)
		}
		return "5368709120"
	})
	testutil.CheckRows(t, f.success("", "pv/west-volume", "--query", "pv -> pvc", "--view", "storage-usage"), `NAMESPACE NAME STORAGE-USAGE
- PersistentVolume/west-volume 5.00 GiB
west └── PersistentVolumeClaim/data 5.00 GiB`)
	testutil.CheckRows(t, f.success("", "pv/old-volume", "--view", "storage-usage"), `NAME STORAGE-USAGE
old-volume <none>`)
	if calls.Load() != 1 {
		t.Fatalf("expected one request shared across the PV and PVC, got %d", calls.Load())
	}
}

func TestCLIStorageUsageUnbound(t *testing.T) {
	f := newRelationAPI(t)
	testutil.CheckRows(t, f.success("", "pv/disk-unused", "--view", "storage-usage"), `NAME STORAGE-USAGE
disk-unused <none>`)
	if f.requested("/proxy/") {
		t.Fatal("unbound PV contacted the metric target")
	}
}

func TestCLIMetricRelationResolvesInstalledKind(t *testing.T) {
	f := newCatalogDiscoveryFixture(t)
	testutil.WriteView(t, f.views, "resource/autoscaling/horizontalpodautoscaler/observed.yaml", "autoscaling/v2", "HorizontalPodAutoscaler", "observed", `columns:
  - header: OBSERVED
    target: prometheus
    query:
      relations: [scale-target]
      promql: '{{with index .Relations "scale-target"}}observed{name={{(index . 0).metadata.name}}}{{end}}'
`)
	calls := useTestPrometheus(t, f, func(expr string) string {
		if expr != `observed{name="ink"}` {
			t.Errorf("wrong custom resource %q", expr)
		}
		return "7"
	})
	for _, extra := range [][]string{nil, {"--query", "hpa"}} {
		args := append([]string{"hpa/books", "--view", "observed"}, extra...)
		out := f.success("", args...)
		if !strings.HasSuffix(strings.TrimSpace(out), "7") {
			t.Errorf("missing metric in %s", out)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("expected a metric query on both entry points")
	}
}

func TestCLIMetricsAPIUsesOneSampleForPod(t *testing.T) {
	var reads atomic.Int32
	f := newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis":
			fmt.Fprint(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"metrics.k8s.io","versions":[{"groupVersion":"metrics.k8s.io/v1beta1","version":"v1beta1"}],"preferredVersion":{"groupVersion":"metrics.k8s.io/v1beta1","version":"v1beta1"}}]}`)
		case "/apis/metrics.k8s.io/v1beta1":
			fmt.Fprint(w, `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"metrics.k8s.io/v1beta1","resources":[{"name":"pods","kind":"PodMetrics","namespaced":true,"verbs":["get","list"]}]}`)
		case "/apis/metrics.k8s.io/v1beta1/namespaces/demo/pods/web":
			reads.Add(1)
			fmt.Fprint(w, `{"apiVersion":"metrics.k8s.io/v1beta1","kind":"PodMetrics","metadata":{"namespace":"demo","name":"web"},"containers":[{"name":"proxy","usage":{"cpu":"5m","memory":"10Mi"}},{"name":"app","usage":{"cpu":"20m","memory":"60Mi"}}]}`)
		default:
			serveFixtureObjects(w, r)
		}
	})
	testutil.CheckRows(t, f.success("", "pod/web", "--view", "usage"), `NAMESPACE NAME CPU-USAGE MEMORY-USAGE
demo web 25 mCPU 70.0 MiB`)
	testutil.CheckRows(t, f.success("", "pod/web", "--view", "container-usage"), `NAMESPACE NAME CPU-USAGE MEMORY-USAGE
demo web
├── Container app 20 mCPU 60.0 MiB
└── Sidecar proxy 5 mCPU 10.0 MiB`)
	if reads.Load() != 2 {
		t.Fatalf("expected one GET per invocation, got %d", reads.Load())
	}
}

func TestCLIReaderPodsSkipQueryPodViews(t *testing.T) {
	f := newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/demo/pods/reader" {
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"demo","name":"reader","labels":{"kubectl-orm.io/metrics-reader":"another-watch"}}}`)
			return
		}
		serveFixtureObjects(w, r)
	})
	testutil.WriteManifest(t, f.views, "target/prometheus.yaml", "Target", "prometheus", `provider: prometheus
connection: {mode: queryPod, endpoint: "http://metrics", pod: {namespace: monitoring, image: "reader:v1"}}`)
	testutil.WriteView(t, f.views, "resource/core/pod/probe.yaml", "v1", "Pod", "probe", "columns: [{header: PROBE, target: prometheus, query: {promql: up}}]")
	testutil.CheckRows(t, f.success("", "pod/reader", "--view", "probe"), `NAMESPACE NAME PROBE
demo reader <none>`)
	if f.requested("/jobs") {
		t.Fatal("queryPod view recursively started a Job for another reader")
	}
}

func TestCLIUsageNeedsMetricsAPI(t *testing.T) {
	f := newRelationAPI(t)
	f.success("", "pod/db-0", "--view", "container/image")
	if f.requested("/apis/metrics.k8s.io/") || f.requested("/proxy/") {
		t.Fatal("an image-only view fetched metrics")
	}
	for _, args := range [][]string{
		{"pod/db-0", "--view", "cpu-usage"},
		{"pod/db-0", "--query", "pods -> containers", "--view", "container/memory-usage"},
	} {
		code, _, msg := f.run("", args...)
		if code == 0 || !strings.Contains(msg, "Kubernetes Metrics API unavailable") || f.requested("/proxy/") {
			t.Fatalf("%v: code %d, diagnostic %q", args, code, msg)
		}
	}
}

func TestCLIResourceUsageAcrossPodAndNode(t *testing.T) {
	f := newRelationFixture(t, "testdata/virtual.yaml", "metrics.k8s.io/v1beta1")
	out := f.success("", "po/web", "--query", "pods -> nodes", "--view", "cpu-usage,memory-usage")
	testutil.CheckRows(t, out, `NAMESPACE NAME CPU-USAGE MEMORY-USAGE
demo Pod/web 100 mCPU 72.0 MiB
- └── Node/worker 1.50 CPU 2.00 GiB`)
	if f.requestCount("/apis/metrics.k8s.io/v1beta1/nodes/worker") != 1 || f.requested("/proxy/") {
		t.Fatal("node columns must use one NodeMetrics sample")
	}
}

func TestCLIUsageListsVisiblePodsOncePerNamespace(t *testing.T) {
	const metricsPath = "/apis/metrics.k8s.io/v1beta1/namespaces/demo/pods"
	var docs strings.Builder
	docs.WriteString("apiVersion: v1\nkind: List\nitems:\n")
	for i := 0; i < 4; i++ {
		fmt.Fprintf(&docs, "  - {apiVersion: v1, kind: Pod, metadata: {namespace: demo, name: p%d}, spec: {containers: [{name: main}]}}\n", i)
		if i < 3 {
			fmt.Fprintf(&docs, "  - {apiVersion: metrics.k8s.io/v1beta1, kind: PodMetrics, metadata: {namespace: demo, name: p%d}, containers: [{name: main, usage: {cpu: %dm, memory: 1Mi}}]}\n", i, i+1)
		}
	}
	file := testutil.WriteFile(t, t.TempDir(), "samples.yaml", docs.String())
	f := newRelationFixture(t, file, "metrics.k8s.io/v1beta1")
	for _, args := range [][]string{
		{"pods", "--view", "usage"},
		{"pods", "--query", "pods -> containers", "--view", "usage"},
	} {
		before := f.requestCount(metricsPath)
		out := f.success("", args...)
		if f.requestCount(metricsPath)-before != 1 || f.requested(metricsPath+"/") || !f.requested(metricsPath+"?limit=500") {
			t.Errorf("expected one metrics LIST for %v: %v", args, f.requests)
		}
		if !strings.Contains(out, "3 mCPU") || !strings.Contains(out, "<none>") || !strings.Contains(out, "p3") {
			t.Fatal(out)
		}
	}
}
