package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func usageMapper(versions ...string) meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, version := range versions {
		gv := schema.GroupVersion{Group: "metrics.k8s.io", Version: version}
		mapper.AddSpecific(gv.WithKind("PodMetrics"), gv.WithResource("pods"), gv.WithResource("pod"), meta.RESTScopeNamespace)
		mapper.AddSpecific(gv.WithKind("NodeMetrics"), gv.WithResource("nodes"), gv.WithResource("node"), meta.RESTScopeRoot)
	}
	return mapper
}

func usageFixture(t *testing.T, mapper meta.RESTMapper, serve http.HandlerFunc) *UsageReader {
	t.Helper()
	server := httptest.NewServer(serve)
	t.Cleanup(server.Close)
	return NewUsageReader(dynamic.NewForConfigOrDie(&rest.Config{Host: server.URL, QPS: -1}), mapper)
}

func TestUsageReaderCachesNamedSamplesAndResets(t *testing.T) {
	podKind := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	pod := testutil.Object(podKind, "app", "web")
	api := schema.GroupVersion{Group: "metrics.k8s.io", Version: "v1beta1"}
	const podPath = "/apis/metrics.k8s.io/v1beta1/namespaces/app/pods/web"
	const otherPodPath = "/apis/metrics.k8s.io/v1beta1/namespaces/other/pods/web"
	const nodePath = "/apis/metrics.k8s.io/v1beta1/nodes/worker"
	calls := map[string]*atomic.Int32{podPath: {}, otherPodPath: {}, nodePath: {}}
	reader := usageFixture(t, usageMapper("v1beta1"), func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		count, ok := calls[path]
		if !ok {
			t.Errorf("unexpected request %s", path)
			http.NotFound(w, r)
			return
		}
		count.Add(1)
		if r.Method != "GET" {
			t.Errorf("method %s", r.Method)
		}
		switch path {
		case podPath, otherPodPath:
			usage := testutil.Object(api.WithKind("PodMetrics"), strings.Split(path, "/")[5], "web")
			usage.Object["containers"] = []any{
				map[string]any{"name": "web", "usage": map[string]any{"cpu": "125000000n", "memory": "1024Ki"}},
				map[string]any{"name": "sidecar", "usage": map[string]any{"cpu": "25m", "memory": "1Mi"}},
			}
			testutil.WriteJSON(w, usage)
		case nodePath:
			usage := testutil.Object(api.WithKind("NodeMetrics"), "", "worker")
			usage.Object["usage"] = map[string]any{"cpu": "3", "memory": "4Gi"}
			testutil.WriteJSON(w, usage)
		}
	})
	read := func(obj *unstructured.Unstructured, container, metric, want string) {
		t.Helper()
		got, err := reader.Read(context.Background(), obj, container, metric)
		if err != nil || got != want {
			t.Errorf("Read(%s, %q, %s) = %q, %v; want %q", obj.GetName(), container, metric, got, err, want)
		}
	}
	read(pod, "", "cpu", "150m")
	read(pod, "", "memory", "2Mi")
	read(pod, "web", "cpu", "125m")
	read(pod, "sidecar", "memory", "1Mi")
	read(pod, "terminated", "memory", "")
	read(testutil.Object(podKind, "other", "web"), "", "cpu", "150m")
	node := testutil.Object(schema.GroupVersionKind{Version: "v1", Kind: "Node"}, "", "worker")
	read(node, "", "cpu", "3")
	read(node, "", "memory", "4Gi")
	for path, count := range calls {
		if got := count.Load(); got != 1 {
			t.Errorf("%s received %d requests", path, got)
		}
	}
	reader.Reset()
	read(pod, "", "memory", "2Mi")
	if got := calls[podPath].Load(); got != 2 {
		t.Fatalf("requests to PodMetrics after reset = %d", got)
	}
}

func TestUsageReaderDistinguishesMissingSamplesFromAPIErrors(t *testing.T) {
	pod := testutil.Object(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, "app", "web")
	for _, tc := range []struct {
		name   string
		status metav1.Status
		absent bool
	}{
		{"no sample", apierrors.NewNotFound(schema.GroupResource{Group: "metrics.k8s.io", Resource: "pods"}, "app/web").ErrStatus, true},
		{"no pod", apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "web").ErrStatus, true},
		{"no Metrics API", metav1.Status{Status: "Failure", Reason: metav1.StatusReasonNotFound, Code: 404}, false},
		{"denied", metav1.Status{Status: "Failure", Reason: metav1.StatusReasonForbidden, Code: 403}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			reader := usageFixture(t, usageMapper("v1beta1", "v1"), func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/apis/metrics.k8s.io/v1/namespaces/app/pods/web" {
					t.Errorf("unexpected metrics endpoint %s", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(int(tc.status.Code))
				status := tc.status
				status.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
				testutil.WriteJSON(w, &status)
			})
			for _, metric := range []string{"cpu", "memory"} {
				got, err := reader.Read(context.Background(), pod, "", metric)
				if got != "" || (err == nil) != tc.absent {
					t.Fatalf("Read() = %q, %v", got, err)
				}
				if tc.status.Code == 403 && !apierrors.IsForbidden(err) {
					t.Fatalf("Read() obscured Forbidden: %v", err)
				}
			}
			if got := calls.Load(); tc.absent && got != 1 {
				t.Errorf("absent sample fetched %d times", got)
			}
		})
	}
}

type countingUsageMapper struct {
	meta.RESTMapper
	calls int
}

func (m *countingUsageMapper) RESTMapping(kind schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	m.calls++
	return m.RESTMapper.RESTMapping(kind, versions...)
}

func TestUsageReaderSelectsServedVersionOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		served []string
		want   string
	}{
		{"stable only", []string{"v1"}, "v1"},
		{"beta only", []string{"v1beta1"}, "v1beta1"},
		{"prefer stable", []string{"v1beta1", "v1"}, "v1"},
		{"not installed", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapper := &countingUsageMapper{RESTMapper: usageMapper(tc.served...)}
			var requests atomic.Int32
			reader := usageFixture(t, mapper, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				api := schema.GroupVersion{Group: "metrics.k8s.io", Version: tc.want}
				name := strings.TrimPrefix(r.URL.Path, "/apis/"+api.String()+"/nodes/")
				if name != "node-1" && name != "node-2" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				nodeMetrics := testutil.Object(api.WithKind("NodeMetrics"), "", name)
				nodeMetrics.Object["usage"] = map[string]any{"cpu": "540m"}
				testutil.WriteJSON(w, nodeMetrics)
			})
			if mapper.calls != 0 || requests.Load() != 0 {
				t.Fatal("unused metrics reader performed discovery or GET")
			}
			for _, name := range []string{"node-1", "node-2", "node-1"} {
				reader.Reset()
				obj := testutil.Object(schema.GroupVersionKind{Version: "v1", Kind: "Node"}, "", name)
				got, err := reader.Read(context.Background(), obj, "", "cpu")
				if tc.want == "" {
					if !meta.IsNoMatchError(err) || requests.Load() != 0 {
						t.Fatalf("unserved API: %q, %v; requests = %d", got, err, requests.Load())
					}
					return
				}
				if err != nil || got != "540m" {
					t.Fatalf("Read(%s) = %q, %v", name, got, err)
				}
			}
			if mapper.calls != 1 || requests.Load() != 3 {
				t.Errorf("discovery calls = %d, GETs = %d", mapper.calls, requests.Load())
			}
		})
	}
}

func TestPodUsageRejectsMalformedDataAndPreservesMissingSamples(t *testing.T) {
	for _, tc := range []struct {
		name string
		data any
		want string
		fail bool
	}{
		{"empty list", []any{}, "", false},
		{"invalid containers", "broken", "", true},
		{"invalid container", []any{"broken"}, "", true},
		{"invalid usage", []any{map[string]any{"name": "a", "usage": "broken"}}, "", true},
		{"invalid quantity", []any{map[string]any{"name": "a", "usage": map[string]any{"cpu": "broken"}}}, "", true},
		{"negative usage", []any{map[string]any{"name": "a", "usage": map[string]any{"cpu": "-3m"}}}, "", true},
		{"zero usage", []any{map[string]any{"name": "a", "usage": map[string]any{"cpu": "0"}}}, "0", false},
		{"incomplete total", []any{
			map[string]any{"name": "a", "usage": map[string]any{"cpu": "10m"}},
			map[string]any{"name": "b", "usage": map[string]any{"memory": "10Mi"}},
		}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := podUsage(map[string]any{"containers": tc.data}, "", "cpu")
			if (err != nil) != tc.fail || got != tc.want {
				t.Errorf("podUsage() = %q, %v", got, err)
			}
		})
	}
}

func TestUsageReaderPagedListAndGetOnlyFallback(t *testing.T) {
	const collection = "/apis/metrics.k8s.io/v1beta1/namespaces/app/pods"
	pod := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	gv := schema.GroupVersion{Group: "metrics.k8s.io", Version: "v1beta1"}
	sample := func(name string) *unstructured.Unstructured {
		obj := testutil.Object(gv.WithKind("PodMetrics"), "app", name)
		obj.Object["containers"] = []any{map[string]any{"name": "app", "usage": map[string]any{"cpu": "3m"}}}
		return obj
	}
	for _, denied := range []bool{false, true} {
		var lists, gets atomic.Int32
		reader := usageFixture(t, usageMapper("v1beta1"), func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case collection:
				lists.Add(1)
				if denied {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					testutil.WriteJSON(w, metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Reason: metav1.StatusReasonForbidden, Code: 403})
					return
				}
				list := &unstructured.UnstructuredList{}
				list.SetGroupVersionKind(gv.WithKind("PodMetricsList"))
				switch r.URL.Query().Get("continue") {
				case "":
					list.SetContinue("next")
					list.Items = []unstructured.Unstructured{*sample("a")}
				case "next":
					list.Items = []unstructured.Unstructured{*sample("b")}
				default:
					t.Errorf("unexpected page: %s", r.URL)
				}
				testutil.WriteJSON(w, list)
			case collection + "/a", collection + "/b":
				gets.Add(1)
				testutil.WriteJSON(w, sample(strings.TrimPrefix(r.URL.Path, collection+"/")))
			default:
				t.Errorf("unexpected request %s", r.URL)
				http.NotFound(w, r)
			}
		})
		objects := []*unstructured.Unstructured{testutil.Object(pod, "app", "a"), testutil.Object(pod, "app", "b")}
		ctx := context.Background()
		if err := reader.Prefetch(ctx, objects[:1]); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if err := reader.Prefetch(ctx, objects[1:]); err != nil {
				t.Fatal(err)
			}
			for _, obj := range objects {
				got, err := reader.Read(ctx, obj, "", "cpu")
				if err != nil || got != "3m" {
					t.Fatalf("read %s = %s, %v", obj.GetName(), got, err)
				}
			}
		}
		wantLists, wantGets := int32(2), int32(0)
		if denied {
			wantLists, wantGets = 1, 2
		}
		if lists.Load() != wantLists || gets.Load() != wantGets {
			t.Errorf("denied=%t, LIST=%d, GET=%d", denied, lists.Load(), gets.Load())
		}
		reader.Reset()
		if err := reader.Prefetch(ctx, objects); err != nil || lists.Load() != 2*wantLists {
			t.Errorf("prefetch after reset: %d lists, err=%v", lists.Load(), err)
		}
	}
}
