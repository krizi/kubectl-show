package main

import (
	"bytes"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

func TestVerboseEnvKeepsSecretResponseBodiesOutOfDiagnostics(t *testing.T) {
	for _, level := range []string{"8", "9", "10"} {
		t.Run(level, func(t *testing.T) {
			state := klog.CaptureState()
			defer state.Restore()
			var logs bytes.Buffer
			klog.LogToStderr(false)
			klog.SetOutput(&logs)
			flags := flag.NewFlagSet("client-go", flag.ContinueOnError)
			klog.InitFlags(flags)
			if err := flags.Set("v", level); err != nil {
				t.Fatal(err)
			}
			f := newRelationAPI(t)
			code, out, stderr := f.run("", "pod/db-0", "--view", "env")
			if code != 0 || !strings.Contains(out, "app-user") {
				t.Fatalf("env command failed: code=%d, stderr=%s", code, stderr)
			}
			klog.Flush()
			for _, unexpected := range []string{"YXBwLXVzZXI=", "ZGVtby1vbmx5", "demo-only"} {
				if strings.Contains(logs.String(), unexpected) || strings.Contains(stderr, unexpected) {
					t.Fatal("diagnostics contain a value from the Secret response")
				}
			}
			if !strings.Contains(logs.String(), "/namespaces/demo/secrets/db-auth") {
				t.Fatal("missing verbose request diagnostics for the retrieved Secret")
			}
		})
	}
}

func TestVerboseClientBinaryResponse(t *testing.T) {
	state := klog.CaptureState()
	defer state.Restore()
	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logs)
	flags := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(flags)
	if err := flags.Set("v", "10"); err != nil {
		t.Fatal(err)
	}
	payload := []byte("\x01binary-canary")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	client := discovery.NewDiscoveryClientForConfigOrDie(&rest.Config{Host: server.URL})
	got, err := client.RESTClient().Get().AbsPath("/synthetic-binary").DoRaw(t.Context())
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("binary fetch failed: %v", err)
	}
	klog.Flush()
	if strings.Contains(logs.String(), "binary-canary") || !strings.Contains(logs.String(), "/synthetic-binary") {
		t.Fatal("expected request diagnostics without a binary body dump")
	}
}
