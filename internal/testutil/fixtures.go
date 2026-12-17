// Package testutil provides fixtures shared by the CLI and resource tests.
package testutil

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

func WriteFile(t *testing.T, dir, name, contents string) string {
	t.Helper()
	file := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(contents), 0644); err != nil {
		t.Fatal(err)
	}
	return file
}

// Manifest builds a Kubernetes configuration object from its spec for tests.
func Manifest(kind, name, spec string) string {
	spec = strings.Trim(spec, "\r\n")
	if spec == "" {
		spec = "{}"
	}
	return fmt.Sprintf("apiVersion: kubectl-orm.krizi.github.io/v1alpha1\nkind: %s\nmetadata: {name: %q}\nspec:\n  %s\n", kind, name, strings.ReplaceAll(spec, "\n", "\n  "))
}

func WriteManifest(t *testing.T, dir, file, kind, name, spec string) string {
	t.Helper()
	return WriteFile(t, dir, file, Manifest(kind, name, spec))
}

func WriteView(t *testing.T, dir, file, apiVersion, kind, name, body string) string {
	t.Helper()
	id := strings.NewReplacer("/", ".", "*", "global").Replace(strings.ToLower(kind + "." + apiVersion + "." + name))
	spec := fmt.Sprintf("name: %q\nresourceRef: {apiVersion: %q, kind: %q}\n%s", name, apiVersion, kind, strings.TrimLeft(body, "\r\n"))
	return WriteManifest(t, dir, file, "View", id, spec)
}

func CheckRows(t *testing.T, got, want string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	if strings.Join(lines, "\n") != strings.TrimSpace(want) {
		t.Fatalf("got:\n%s\nwant rows:\n%s", got, want)
	}
}

func Object(kind schema.GroupVersionKind, ns, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetGroupVersionKind(kind)
	obj.SetName(name)
	if ns != "" {
		obj.SetNamespace(ns)
	}
	obj.SetUID(types.UID(ns + "/" + name))
	return obj
}

func WriteJSON(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}
