package metrics

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krizi/kubectl-orm/internal/metrics/prometheus"
	"k8s.io/client-go/rest"
)

const testScalar = `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"0.25"]}}`

func TestTargetConnections(t *testing.T) {
	secret := &prometheus.ValueRef{SecretKeyRef: &prometheus.SecretKeyRef{Name: "metrics-auth", Key: "token"}}
	job := Pod{Namespace: "monitoring", Image: "registry.example:5000/tools/reader:v1"}
	for _, tc := range []struct {
		name     string
		provider string
		config   Connection
		valid    bool
	}{
		{"aggregated API", "metricsServer", Connection{}, true},
		{"aggregated external endpoint", "metricsServer", Connection{Config: prometheus.Config{Endpoint: "https://example.test"}}, false},
		{"unknown provider", "other", Connection{}, false},
		{"relative endpoint", "prometheus", Connection{Mode: "direct", Config: prometheus.Config{Endpoint: "/api"}}, false},
		{"endpoint credentials", "prometheus", Connection{Mode: "direct", Config: prometheus.Config{Endpoint: "https://user:secret@example.test"}}, false},
		{"endpoint query", "prometheus", Connection{Mode: "direct", Config: prometheus.Config{Endpoint: "https://example.test/?token=x"}}, false},
		{"dot segments in URL", "prometheus", Connection{Mode: "direct", Config: prometheus.Config{Endpoint: "https://example.test/x/%2e%2e/z"}}, false},
		{"external authentication over HTTP", "prometheus", Connection{Mode: "direct", Config: prometheus.Config{Endpoint: "http://example.test", Auth: prometheus.Auth{BearerToken: &prometheus.ValueRef{Env: "TOKEN"}}}}, false},
		{"local secret reference", "prometheus", Connection{Mode: "direct", Config: prometheus.Config{Endpoint: "https://example.test", Auth: prometheus.Auth{BearerToken: secret}}}, false},
		{"ambiguous credential sources", "prometheus", Connection{Mode: "direct", Config: prometheus.Config{Endpoint: "https://example.test", Auth: prometheus.Auth{BearerToken: &prometheus.ValueRef{Env: "TOKEN", File: "token"}}}}, false},
		{"incomplete basic auth", "prometheus", Connection{Mode: "direct", Config: prometheus.Config{Endpoint: "https://example.test", Auth: prometheus.Auth{Username: &prometheus.ValueRef{Env: "USERNAME"}}}}, false},
		{"proxy with path", "prometheus", Connection{Mode: "httpProxy", Config: prometheus.Config{Endpoint: "https://example.test", ProxyURL: "https://proxy.test/path"}}, false},
		{"service port name", "prometheus", Connection{Mode: "serviceProxy", Service: Service{Namespace: "dev", Name: "prometheus", Scheme: "https", Port: "https-web"}}, true},
		{"service numeric port", "prometheus", Connection{Mode: "serviceProxy", Service: Service{Namespace: "dev", Name: "prometheus", Port: "9090"}}, true},
		{"service injection", "prometheus", Connection{Mode: "serviceProxy", Service: Service{Namespace: "dev", Name: "../secrets"}}, false},
		{"service port injection", "prometheus", Connection{Mode: "serviceProxy", Service: Service{Namespace: "dev", Name: "prometheus", Port: "80/proxy"}}, false},
		{"service auth", "prometheus", Connection{Mode: "serviceProxy", Service: Service{Namespace: "dev", Name: "prometheus"}, Config: prometheus.Config{Auth: prometheus.Auth{BearerToken: secret}}}, false},
		{"reader with mounted secret", "prometheus", Connection{Mode: "queryPod", Pod: job, Config: prometheus.Config{Endpoint: "https://prometheus.monitoring.svc", Auth: prometheus.Auth{BearerToken: secret}}}, true},
		{"untagged reader", "prometheus", Connection{Mode: "queryPod", Pod: Pod{Namespace: "dev", Image: "localhost:5000/tools/reader"}, Config: prometheus.Config{Endpoint: "http://prometheus"}}, true},
		{"reader by digest", "prometheus", Connection{Mode: "queryPod", Pod: Pod{Namespace: "dev", Image: "reader@sha256:" + strings.Repeat("a", 64)}, Config: prometheus.Config{Endpoint: "http://prometheus"}}, true},
		{"short SHA-256 digest", "prometheus", Connection{Mode: "queryPod", Pod: Pod{Namespace: "dev", Image: "reader@sha256:" + strings.Repeat("a", 32)}, Config: prometheus.Config{Endpoint: "http://prometheus"}}, false},
		{"reader with local file", "prometheus", Connection{Mode: "queryPod", Pod: job, Config: prometheus.Config{Endpoint: "https://prometheus.monitoring.svc", TLS: prometheus.TLS{CA: &prometheus.ValueRef{File: "/tmp/ca"}}}}, false},
		{"reader image syntax", "prometheus", Connection{Mode: "queryPod", Pod: Pod{Namespace: "dev", Image: "reader:tag --other"}, Config: prometheus.Config{Endpoint: "http://prometheus"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := Target{Provider: tc.provider, Connection: tc.config}
			if err := target.Validate(t.TempDir()); (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
		})
	}
}

func TestEmptyOrOversizeExpressionsBeforePodCreation(t *testing.T) {
	target := Target{Provider: "prometheus", Connection: Connection{Mode: "queryPod", Pod: Pod{Namespace: "dev", Image: "reader"}, Config: prometheus.Config{Endpoint: "http://prometheus"}}}
	empty, err := target.Prometheus(context.Background(), nil, "", []string{"\n", ""}, time.Time{})
	if err != nil || !reflect.DeepEqual(empty, []string{"", ""}) {
		t.Fatalf("empty templates: values=%v error=%v", empty, err)
	}
	_, err = target.Prometheus(context.Background(), nil, "", []string{"first", strings.Repeat("x", prometheus.MaxExpressionBytes+1)}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected local validation before any connection, got %v", err)
	}
}

func serverCA(s *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
}

func TestPrometheusDirectWithRelativeCAAndAuthentication(t *testing.T) {
	at := time.Unix(1700000000, 123456789).UTC()
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != "POST" || r.URL.Path != "/tenant/prom/api/v1/query" || r.URL.RawQuery != "" ||
			r.FormValue("query") != `rate(cpu{namespace="dev"}[5m])` || r.FormValue("time") != at.Format(time.RFC3339Nano) {
			t.Errorf("unexpected Prometheus request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-target-token" {
			if u, p, ok := r.BasicAuth(); !ok || u != "reader" || p != "test-password" {
				t.Error("expected only the configured target credentials")
			}
		}
		fmt.Fprint(w, testScalar)
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), []byte(serverCA(server)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHOW_TEST_TOKEN", "test-target-token")
	t.Setenv("SHOW_TEST_USER", "reader")
	t.Setenv("SHOW_TEST_PASS", "test-password")
	for _, auth := range []prometheus.Auth{
		{BearerToken: &prometheus.ValueRef{Env: "SHOW_TEST_TOKEN"}},
		{Username: &prometheus.ValueRef{Env: "SHOW_TEST_USER"}, Password: &prometheus.ValueRef{Env: "SHOW_TEST_PASS"}},
	} {
		target := Target{Provider: "prometheus", Connection: Connection{Mode: "direct", Config: prometheus.Config{Endpoint: server.URL + "/tenant/prom/", Auth: auth, TLS: prometheus.TLS{CA: &prometheus.ValueRef{File: "ca.pem"}}}}}
		if err := target.Validate(dir); err != nil || target.Connection.TLS.CA.File != filepath.Join(dir, "ca.pem") {
			t.Fatalf("relative CA resolution: %v", err)
		}
		expr := `rate(cpu{namespace="dev"}[5m])`
		values, err := target.Prometheus(context.Background(), &rest.Config{BearerToken: "other-cluster-token"}, "", []string{expr, "", expr}, at)
		if err != nil || !reflect.DeepEqual(values, []string{"0.25", "", "0.25"}) {
			t.Fatalf("values=%v error=%v", values, err)
		}
	}
	if requests.Load() != 2 {
		t.Fatalf("expected two distinct authenticated calls, got %d", requests.Load())
	}
}

func TestPrometheusForwardProxyAndServiceProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.IsAbs() || r.URL.Host != "prometheus.invalid" || r.URL.Path != "/api/v1/query" || r.Method != http.MethodPost ||
			r.FormValue("query") != "up" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected forward-proxy request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, testScalar)
	}))
	defer proxy.Close()
	target := Target{Provider: "prometheus", Connection: Connection{Mode: "httpProxy", Config: prometheus.Config{Endpoint: "http://prometheus.invalid", ProxyURL: proxy.URL}}}
	values, err := target.Prometheus(context.Background(), &rest.Config{BearerToken: "must-stay-in-cluster"}, "", []string{"up"}, time.Now())
	if err != nil || !reflect.DeepEqual(values, []string{"0.25"}) {
		t.Fatalf("forward proxy values=%v error=%v", values, err)
	}

	kube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/cluster/api/v1/namespaces/monitoring/services/https:prom:web/proxy/api/v1/query" ||
			r.URL.Query().Get("query") != "up" || r.Header.Get("Authorization") != "Bearer cluster-user" {
			t.Errorf("unexpected Kubernetes request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, testScalar)
	}))
	defer kube.Close()
	target.Connection = Connection{Mode: "serviceProxy", Service: Service{Namespace: "monitoring", Name: "prom", Port: "web", Scheme: "https"}}
	values, err = target.Prometheus(context.Background(), &rest.Config{Host: kube.URL + "/cluster", BearerToken: "cluster-user"}, "", []string{"up"}, time.Now())
	if err != nil || !reflect.DeepEqual(values, []string{"0.25"}) {
		t.Fatalf("service proxy values=%v error=%v", values, err)
	}
}
