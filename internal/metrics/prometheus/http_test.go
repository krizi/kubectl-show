package prometheus

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func serverCA(s *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
}

func TestConcurrentQueriesKeepCellOrderAndShareOneInstant(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ready, last := make(chan struct{}), make(chan struct{})
	var active, total atomic.Int32
	at := time.Unix(123, 456).UTC()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n := active.Add(1); n > maxConcurrentRequests {
			t.Errorf("%d simultaneous requests", n)
		}
		defer active.Add(-1)
		if total.Add(1) == maxConcurrentRequests {
			close(ready)
		}
		query := r.FormValue("query")
		if got := r.FormValue("time"); got != at.Format(time.RFC3339Nano) {
			t.Errorf("evaluation time %q", got)
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		switch query {
		case "1":
			// Complete the first expression after the last one has started.
			select {
			case <-last:
			case <-r.Context().Done():
				return
			}
		case "6":
			close(last)
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"scalar","result":[123,%q]}}`, query)
	}))
	defer s.Close()
	exprs := []string{"1", "2", "3", "4", "5", "6", "", "1"}
	values, err := Evaluate(ctx, exprs, at, Config{Endpoint: s.URL}.Fetch)
	if err != nil || !slices.Equal(values, exprs) || total.Load() != 6 {
		t.Fatalf("values %v, requests %d, error %v", values, total.Load(), err)
	}
}

func TestFailedQueryCancelsSiblingRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	waiting, canceled := make(chan struct{}), make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("query") == "waiting" {
			close(waiting)
			<-r.Context().Done()
			close(canceled)
			return
		}
		select {
		case <-waiting:
			w.WriteHeader(http.StatusForbidden)
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	_, err := Evaluate(ctx, []string{"waiting", "fail"}, time.Now(), Config{Endpoint: s.URL}.Fetch)
	if EncodeReaderFailure(err) != "http:403" || !errors.Is(DecodeReaderFailure("http:403"), promHTTPStatus(403)) {
		t.Fatalf("expected the original HTTP status, got %v", err)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("the other request continued after the error")
	}
}

func TestHTTPSProxyKeepsTargetCredentialsOutOfConnect(t *testing.T) {
	var called atomic.Bool
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		if r.Method != http.MethodConnect || r.Host != "prometheus.invalid:443" || r.Header.Get("Authorization") != "" {
			t.Error("expected a TLS proxy connection without target credentials")
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	t.Setenv("SHOW_TEST_CA", serverCA(proxy))
	t.Setenv("SHOW_TEST_TOKEN", "target-only")
	cfg := Config{Endpoint: "https://prometheus.invalid", Auth: Auth{BearerToken: &ValueRef{Env: "SHOW_TEST_TOKEN"}}, TLS: TLS{CA: &ValueRef{Env: "SHOW_TEST_CA"}}, ProxyURL: proxy.URL}
	if err := cfg.ValidateLocal(""); err != nil {
		t.Fatal(err)
	}
	_, err := Evaluate(context.Background(), []string{"up"}, time.Now(), cfg.Fetch)
	if err == nil || !called.Load() {
		t.Fatalf("expected the configured HTTPS proxy to deny the request, got %v", err)
	}
}

func TestPrometheusSampleCardinality(t *testing.T) {
	const duplicateSeries = `[{"value":[1,"0"]},{"value":[1,"0"]}]`
	for _, tc := range []struct {
		kind, result, want string
		fails              bool
	}{
		{"scalar", `[1,"0"]`, "0", false},
		{"scalar", `[1,"NaN"]`, "", false},
		{"scalar", `[1,"+Inf"]`, "", false},
		{"scalar", `[1,"-Inf"]`, "", false},
		{"vector", `[]`, "", false},
		{"scalar", `[1,"1e-1000000000"]`, "0", false},
		{"vector", `[{"metric":{"pod":"a"},"value":[1,"1e-5"]}]`, "1e-05", false},
		{"vector", duplicateSeries, "", true},
		{"vector", `[{"histogram":[1,{}]}]`, "", true},
		{"scalar", `[1,"sensitive-sample"]`, "", true},
		{"scalar", `[]`, "", true},
		{"matrix", `[]`, "", true},
	} {
		data := fmt.Sprintf(`{"status":"success","data":{"resultType":%q,"result":%s}}`, tc.kind, tc.result)
		got, err := sampleValue([]byte(data))
		if got != tc.want || (err != nil) != tc.fails || err != nil && strings.Contains(err.Error(), "sensitive-sample") {
			t.Errorf("kind=%s result=%s: got=%q err=%v", tc.kind, tc.result, got, err)
		}
		if tc.result == duplicateSeries {
			var count promSeriesCount
			if !errors.As(err, &count) || count != 2 {
				t.Errorf("expected the duplicate series count, got %v", err)
			}
		}
	}
}

func TestPrometheusRedirectionAndResponseLimits(t *testing.T) {
	redirected := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("redirect followed") }))
	defer redirected.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("query") {
		case "redirect":
			http.Redirect(w, r, redirected.URL, http.StatusTemporaryRedirect)
		case "oversize":
			io.WriteString(w, strings.Repeat("z", maxResponseBytes+1))
		case "private-query":
			http.Error(w, "error mentions private-query and secret-content", http.StatusForbidden)
		default:
			t.Error("unexpected network request")
		}
	}))
	defer server.Close()
	t.Setenv("SHOW_TEST_CA", serverCA(server))
	t.Setenv("SHOW_TEST_TOKEN", "keep-at-origin")
	for _, tc := range []struct{ query, diagnostic string }{
		{"redirect", "307"},
		{"oversize", "size limit"},
		{"private-query", "403"},
		{strings.Repeat("x", MaxExpressionBytes+1), "exceeds"},
	} {
		cfg := Config{Endpoint: server.URL, Auth: Auth{BearerToken: &ValueRef{Env: "SHOW_TEST_TOKEN"}}, TLS: TLS{CA: &ValueRef{Env: "SHOW_TEST_CA"}}}
		_, err := Evaluate(context.Background(), []string{tc.query}, time.Now(), cfg.Fetch)
		if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || strings.Contains(err.Error(), "private-query") || strings.Contains(err.Error(), "secret-content") {
			t.Errorf("expected redacted %s diagnostic, got %v", tc.diagnostic, err)
		}
		if tc.query == "private-query" {
			var status promHTTPStatus
			if !errors.As(err, &status) || status != http.StatusForbidden {
				t.Errorf("expected an HTTP status diagnostic, got %v", err)
			}
		}
	}
}
