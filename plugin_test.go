package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestMain(m *testing.M) {
	// An installed user config must not influence CLI tests on a developer's machine.
	dir, err := os.MkdirTemp("", "kubectl-orm-test-home-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	for _, key := range []string{"AppData", "XDG_CONFIG_HOME", "HOME"} {
		if err := os.Setenv(key, dir); err != nil {
			panic(err)
		}
	}
	m.Run()
}

func runCLI(input string, args ...string) (int, string, string) {
	var out, stderr strings.Builder
	code := execute(context.Background(), args, strings.NewReader(input), &out, &stderr)
	return code, out.String(), stderr.String()
}

var tableTestCatalog = sync.OnceValue(func() fs.FS { return testutil.TableCatalog(bundledViews) })

func runLayoutCLI(input string, args ...string) (int, string, string) {
	var out, stderr strings.Builder
	code := executeWithCatalog(context.Background(), tableTestCatalog(), args, strings.NewReader(input), &out, &stderr)
	return code, out.String(), stderr.String()
}

func userCatalogForTest(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	for _, key := range []string{"AppData", "XDG_CONFIG_HOME", "HOME"} {
		t.Setenv(key, base)
	}
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", "")
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(configDir, "kubectl-orm")
}

func TestDefaultConfigDirectory(t *testing.T) {
	root := userCatalogForTest(t)
	testutil.WriteView(t, root, "loose.yaml", "*", "*", "loose", "columns: [{header: PHASE, path: .status.phase}]")
	list := func(t *testing.T) []string {
		t.Helper()
		code, out, stderr := runCLI("", "layouts", "pod")
		if code != 0 || stderr != "" {
			t.Fatalf("listing views: %d %s", code, stderr)
		}
		return strings.Fields(out)
	}
	if !slices.Contains(list(t), "loose") {
		t.Fatal("a standalone view was missing from the default configuration directory")
	}
	t.Run("explicit flat directory", func(t *testing.T) {
		t.Setenv("KUBECTL_ORM_VIEWS_DIR", root)
		if !slices.Contains(list(t), "loose") {
			t.Fatal("an explicitly configured flat view was missing")
		}
	})
	testutil.WriteFile(t, root, "custom-columns/pod/legacy", "PHASE:.status.phase")
	if slices.Contains(list(t), "legacy") {
		t.Fatal("a legacy view appeared in the default configuration directory")
	}
}

func TestOfflineCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteView(t, dir, "resource/pods/by-plural.yaml", "v1", "Pod", "by-plural", "columns: [{header: PHASE, path: .status.phase}]")
	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}, {"po", "--help"}} {
		code, out, e := runCLI("", args...)
		for _, want := range []string{"kubectl orm RESOURCE", "--view", "--no-headers", "KUBECTL_ORM_VIEWS_DIR"} {
			if code != 0 || !strings.Contains(out, want) {
				t.Fatalf("%v: %s %s", args, out, e)
			}
		}
	}
	for _, args := range [][]string{{"layouts", "--help"}, {"help", "layouts"}, {"views-available", "-h"}} {
		code, out, e := runCLI("", args...)
		if code != 0 || !strings.Contains(out, "kubectl orm layouts [RESOURCE]") {
			t.Fatalf("%v: %s %s", args, out, e)
		}
	}
	for _, arg := range []string{"version", "--version"} {
		code, out, e := runCLI("", arg)
		if code != 0 || out != version+"\n" {
			t.Fatalf("%s: %s %s", arg, out, e)
		}
	}
	_, want, _ := runCLI("", "layouts", "pod")
	for _, alias := range []string{"pod", "pods", "po", "pod/web", "po/web"} {
		code, out, e := runCLI("", "views-available", alias)
		if code != 0 || out != want || !slices.Contains(strings.Fields(out), "by-plural") {
			t.Fatalf("%s: %s %s", alias, out, e)
		}
	}
	for _, args := range [][]string{{"-n", "demo"}, {"po", "--view"}, {"po", "--view="}, {"pod", "--view", "name,"}, {"po", "--no-headers=invalid"}, {"layouts", "pod", "extra"}, {"layouts", "--unknown"}, {"po", "-o", "yaml"}, {"po", "--future-get-option"}} {
		if c, _, e := runCLI("", args...); c == 0 || e == "" {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestCommandFlagScope(t *testing.T) {
	for _, args := range [][]string{
		{"pods", "--raw", "/version"},
		{"pods", "-o", "table"},
		{"pods", "-vw", "name"},
		{"pods", "--server", "https://unused.invalid"},
		{"pods", "--watch-only"},
		{"pods", "--subresource", "scale"},
		{"pods", "-k", "."},
		{"pods", "--chunk-size", "2"},
		{"layouts", "pod", "--context", "unused"},
		{"columns", "pod", "--show-columns"},
		{"config", "--kubeconfig", "missing.yaml"},
		{"relations", "--namespace", "demo"},
		{"version", "--config", "unused.yaml"},
	} {
		code, out, stderr := runCLI("", args...)
		if code == 0 || out != "" || !strings.Contains(stderr, "unknown") {
			t.Errorf("%v: exit %d, output %q, error %q", args, code, out, stderr)
		}
	}
	code, help, stderr := runCLI("", "relations", "--help")
	if code != 0 || !strings.Contains(help, "--context") || !strings.Contains(help, "--kubeconfig") || !strings.Contains(help, "--discover") {
		t.Fatalf("relations help: %s %s", help, stderr)
	}
}
