package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestSavedViewCommandsUseOneCatalog(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))
	catalog := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", catalog)
	testutil.WriteManifest(t, catalog, "counts.yaml", "View", "pod-count", "query: SELECT count(*) AS total FROM Pod p")
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "pod.yaml", "apiVersion: v1\nkind: Pod\nmetadata: {name: demo}\n")
	policy := testutil.WriteFile(t, dir, "check-policy.yaml", "provides: []\n")
	for _, command := range []string{"view", "views"} {
		code, out, diag := runCLI("", command)
		if code != 0 || !slices.Equal(strings.Fields(out), []string{"container-images", "events", "pod-count", "pod-placement", "secret-refs"}) {
			t.Fatalf("%s: %d %s%s", command, code, out, diag)
		}
		code, out, diag = runCLI("", command, "--show-columns")
		if code != 0 || !strings.Contains(out, "sourceKind, source, relation, field") || !strings.Contains(out, "total") || len(strings.Split(strings.TrimSpace(out), "\n")) != 6 {
			t.Fatalf("columns: %d %s%s", code, out, diag)
		}
		code, out, diag = runCLI("", command, "describe", "pod-count", "-f", dir, "--policy", policy)
		if code != 0 || !strings.Contains(out, "SELECT count(*) AS total FROM Pod p") || !strings.Contains(out, "COLUMNS") {
			t.Fatalf("description: %d %s%s", code, out, diag)
		}
		code, out, diag = runCLI("", command, "pod-count", "-f", dir, "--policy", policy)
		if code != 0 || strings.Join(strings.Fields(out), " ") != "total 1" {
			t.Fatalf("running %s: %d %s%s", command, code, out, diag)
		}
	}
	for _, flag := range []string{"--layout", "--view"} {
		code, _, diag := runCLI("", "pods", flag, "pod-placement", "--offline", "-f", "testdata/query.yaml")
		if code == 0 || !strings.Contains(diag, "kubectl orm view pod-placement") {
			t.Fatalf("saved query as a layout via %s: %d %s", flag, code, diag)
		}
	}
}

func TestSecretRefsCompactAndPublishedColumns(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const path = "testdata/orm-external-secret.yaml"
	code, compact, diag := runCLI("", "views", "secret-refs", "-f", path)
	if code != 0 || !strings.Contains(compact, "Deployment/shop/api") || !strings.Contains(compact, "Secret/shop/db-login[password]") || !strings.Contains(compact, "OK") {
		t.Fatalf("compact: %d %s%s", code, compact, diag)
	}
	for _, line := range strings.Split(compact, "\n") {
		if len(line) > 80 {
			t.Fatalf("fixture exceeds 80 columns: %s", line)
		}
	}
	code, full, diag := runCLI("", "view", "secret-refs", "--flat", "-f", path)
	if code != 0 || !strings.Contains(full, ".spec.template.spec.containers[0]") || !strings.Contains(full, "derived from ExternalSecret") || !strings.Contains(full, path) {
		t.Fatalf("published columns: %d %s%s", code, full, diag)
	}
	code, empty, diag := runCLI("", "view", "events", "-f", path)
	if code != 0 || empty != "No events in scope.\n" {
		t.Fatalf("empty: %d %s%s", code, empty, diag)
	}
}

func TestSecretRefsDisplaysReadableRowsOnForbidden(t *testing.T) {
	newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1":
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","kind":"Pod","namespaced":true,"verbs":["list","get"]},{"name":"secrets","kind":"Secret","namespaced":true,"verbs":["get"]}]}`)
		case "/api/v1/namespaces/demo/pods":
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","items":[{"apiVersion":"v1","kind":"Pod","metadata":{"name":"reader","namespace":"demo"},"spec":{"imagePullSecrets":[{"name":"login"},{"name":"restricted"}]}}]}`)
		case "/api/v1/namespaces/demo/secrets/login":
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"login","namespace":"demo"}}`)
		case "/apis/apps/v1/namespaces/demo/deployments", "/api/v1/namespaces/demo/secrets/restricted":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`)
		default:
			serveFixtureObjects(w, r)
		}
	})
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	code, out, diag := runCLI("", "view", "secret-refs")
	if code == 0 || !strings.Contains(diag, "cannot list Deployment") || !strings.Contains(diag, "cannot read Secret/demo/restricted") {
		t.Fatalf("expected incomplete coverage: %d %s%s", code, out, diag)
	}
	lines := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{"Pod/demo/reader Secret/demo/login OK", "Pod/demo/reader Secret/demo/restricted UNCHECKED"} {
		if !strings.Contains(lines, want) {
			t.Fatalf("partial rows: %s", out)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var frame, warnings strings.Builder
	writer := ormTestWriter(func(p []byte) (int, error) {
		n, err := frame.Write(p)
		if strings.Contains(frame.String(), "Secret/demo/login") {
			cancel()
		}
		return n, err
	})
	code = execute(ctx, []string{"watch", "FROM views.secret-refs", "--interval", "5ms"}, strings.NewReader(""), writer, &warnings)
	if code != 0 || !strings.Contains(frame.String(), "Secret/demo/login") || !strings.Contains(warnings.String(), "cannot list Deployment") {
		t.Fatalf("partial watch: %d %s%s", code, frame.String(), warnings.String())
	}
}
