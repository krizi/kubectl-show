package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestConfigValidateExportsOriginalObjects(t *testing.T) {
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "invalid-kubeconfig", "{"))
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	root := t.TempDir()
	const body = "columns: [{header: MEMORY, type: bytes, path: .spec.memory}]"
	testutil.WriteView(t, root, "teams/independent.yml", "v1", "Pod", "cost", body)
	file := testutil.WriteManifest(t, root, "settings/client.yaml", "ClientConfig", "team-profile", "views: {byResource: {core/pod: [cost]}}\nunits: {bytes: [{from: 0, unit: B, decimals: 0}, {from: 9007199254740993, unit: GiB, decimals: 3}]}")
	code, out, diagnostic := runCLI("", "config", "validate", root, "--config", file, "-o", "yaml")
	if code != 0 || diagnostic != "" {
		t.Fatalf("exit %d: %s", code, diagnostic)
	}
	docs, err := manifest.ReadPath(testutil.WriteFile(t, t.TempDir(), "export.yaml", out), nil)
	if err != nil || len(docs) != 2 {
		t.Fatalf("export %v: %v", docs, err)
	}
	for _, d := range docs {
		switch d.Kind {
		case manifest.ClientConfig:
			if d.Name != "team-profile" || !bytes.Contains(d.Spec, []byte("9007199254740993")) {
				t.Fatalf("client: %s", d.JSON)
			}
		case manifest.View:
			if !bytes.Contains(d.Spec, []byte(`"name":"cost"`)) {
				t.Fatalf("view: %s", d.JSON)
			}
		default:
			t.Fatal(d.Kind)
		}
	}
	testutil.WriteView(t, root, "teams/independent.yml", "v1", "Pod", "cost", strings.Replace(body, "MEMORY", "42", 1))
	code, out, diagnostic = runCLI("", "config", "validate", root, "--config", file, "-o", "yaml")
	if code == 0 || out != "" || !strings.Contains(diagnostic, "header") || !strings.Contains(diagnostic, "independent.yml") {
		t.Fatalf("exit %d %s %s", code, out, diagnostic)
	}
}

func TestConfigValidateClientAndEmbeddedCatalog(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "bad", "{"))
	file := testutil.WriteManifest(t, t.TempDir(), "empty.yaml", "ClientConfig", "empty", "{}")
	code, out, diagnostic := runCLI("", "--config", file, "config", "validate")
	if code != 0 || !strings.Contains(out, "Validated") || diagnostic != "" {
		t.Fatalf("%d %q %q", code, out, diagnostic)
	}
	for _, bad := range []string{"views: {byResource: {core/pod: []}}", "views: {byResource: {core/pod: [missing-view]}}", "units: {bytes: [{from: 0, unit: CPU, decimals: 3}]}", "units: {bytes: [{from: 0, unit: B, decimals: 30}]}"} {
		file := testutil.WriteManifest(t, t.TempDir(), "invalid.yaml", "ClientConfig", "invalid", bad)
		code, out, diagnostic := runCLI("", "--config", file, "config", "validate", "-o", "yaml")
		if code == 0 || out != "" || !strings.Contains(diagnostic, filepath.Base(file)) {
			t.Fatalf("%d %q %q", code, out, diagnostic)
		}
	}
	legacy := testutil.WriteFile(t, t.TempDir(), "old.yaml", "views: {default: [name]}")
	code, out, diagnostic = runCLI("", "config", "validate", legacy)
	if code == 0 || out != "" || !strings.Contains(diagnostic, "no "+manifest.APIVersion) {
		t.Fatalf("%d %q %q", code, out, diagnostic)
	}
}
