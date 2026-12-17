package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"github.com/krizi/kubectl-orm/internal/testutil"
)

const defaultCPUAndTimeRanges = `cpu 0 1 µCPU nCPU 0 0.000000001 value / factor value * factor
cpu 1 µCPU 1 mCPU µCPU 0 0.000001 value / factor value * factor
cpu 1 mCPU 1 CPU mCPU 0 0.001 value / factor value * factor
cpu 1 CPU - CPU 2 1 value / factor value * factor
time 0 60 now auto - value value
time 60 3600 minutes auto - value value
time 3600 - calendar auto - value value`

const defaultColorRows = `

CATEGORY COLOR
error red
fatal bright-red
highlight green
note cyan
warning yellow`

const defaultTimeRows = `

TIME SETTING VALUE
preferred absolute
absolute "2006-01-02T15:04:05.999999999Z07:00"
relative unit ranges`

func TestConfigInitCreatesEmbeddedExample(t *testing.T) {
	want, err := os.ReadFile("config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	userDir := userCatalogForTest(t)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken-kubeconfig", "{"))
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	testutil.WriteFile(t, ".", "config.example.yaml", "unrelated working-directory file")
	target := filepath.Join(userDir, "config.yaml")
	code, out, diagnostic := runCLI("", "config", "init")
	if code != 0 || diagnostic != "" || !strings.Contains(out, target) {
		t.Fatalf("config init: code %d, stdout %q, stderr %q", code, out, diagnostic)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("initialized file differs from config.example.yaml: %v", err)
	}
	settings, err := pluginconfig.Load(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(settings.Units) != 0 {
		t.Fatalf("config init masked the catalog's unit ranges: %v", settings.Units)
	}
	code, out, diagnostic = runCLI("", "config")
	if code != 0 || diagnostic != "" || !strings.Contains(out, target) || !strings.Contains(out, "(identity columns)") {
		t.Fatalf("loading initialized config: code %d, stdout %q, stderr %q", code, out, diagnostic)
	}

	const custom = "# local edits\ninvalid YAML: ["
	testutil.WriteFile(t, userDir, "config.yaml", custom)
	code, out, diagnostic = runCLI("", "config", "init")
	if code == 0 || out != "" || !strings.Contains(diagnostic, target) || !strings.Contains(diagnostic, "already exists") {
		t.Fatalf("reinitializing: code %d, stdout %q, stderr %q", code, out, diagnostic)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != custom {
		t.Fatalf("existing config changed: %v", err)
	}
}

func TestConfigInitExplicitPathAndArgumentHandling(t *testing.T) {
	userDir := userCatalogForTest(t)
	project := t.TempDir()
	t.Chdir(project)
	for _, args := range [][]string{{"config", "init", "--config="}, {"config", "init", "extra"}} {
		if code, _, _ := runCLI("", args...); code == 0 {
			t.Fatalf("accepted %v", args)
		}
	}
	if code, _, stderr := runCLI("", "config", "init", "--help"); code != 0 {
		t.Fatalf("config init --help: %s", stderr)
	}
	relative := filepath.Join("settings", "my project.yaml")
	target := filepath.Join(project, relative)
	code, out, diagnostic := runCLI("", "--config", relative, "config", "init")
	if code != 0 || diagnostic != "" || !strings.Contains(out, target) {
		t.Fatalf("explicit config init: code %d, stdout %q, stderr %q", code, out, diagnostic)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(userDir, "config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("unexpected user config: %v", err)
	}
}

func TestConfigCommandReportsEffectiveSettingsOffline(t *testing.T) {
	userDir := userCatalogForTest(t)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken-kubeconfig", "{"))
	project := t.TempDir()
	settings := testutil.WriteManifest(t, project, "project.yaml", "ClientConfig", "profile", `catalog: {paths: [./shared, "./team catalog"]}
views:
  default: [name, overview]
  byResource:
    example.org/widget: [summary, cost]
    core/persistentvolume: [size]
units:
  bytes:
    - {from: 0, unit: B, decimals: 0}
    - {from: 1 MB, unit: MB, decimals: 3}
relations: {discover: true}
time: {preferred: relative, absolute: '2006/01/02', relative: '{{.Days}} d'}
`)
	for _, path := range []string{userDir, filepath.Join(project, "shared"), filepath.Join(project, "team catalog")} {
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
	}
	native := testutil.WriteManifest(t, userDir, "config.yaml", "ClientConfig", "profile", "views: {default: [name]}")
	run := func(args ...string) string {
		t.Helper()
		code, out, diagnostic := runCLI("", args...)
		if code != 0 || diagnostic != "" {
			t.Fatalf("%v: code %d, stderr %q", args, code, diagnostic)
		}
		return out
	}
	out := run("config")
	if !strings.Contains(out, native) || !strings.Contains(out, "name") {
		t.Fatalf("native settings missing:\n%s", out)
	}
	out = run("--config", settings, "config")
	const unitRows = `

UNIT FAMILY FROM TO UNIT DECIMALS FACTOR FROM BASE TO BASE
bytes 0 1 MB B 0 1 value / factor value * factor
bytes 1 MB - MB 3 1000000 value / factor value * factor
` + defaultCPUAndTimeRanges + defaultColorRows + `

TIME SETTING VALUE
preferred relative
absolute "2006/01/02"
relative "{{.Days}} d"`
	testutil.CheckRows(t, out, "Config file "+settings+`

CATALOG SOURCE PATH STATUS
bundled (embedded) present
user directory `+userDir+` present
catalog.paths `+filepath.Join(project, "shared")+` present
catalog.paths `+filepath.Join(project, "team catalog")+` present

RESOURCE DEFAULT VIEWS
core/persistentvolume size
example.org/widget summary, cost
* (all other resources) name, overview`+unitRows)

	t.Chdir(project)
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", "./shared")
	out = run("config", "--config", "project.yaml")
	testutil.CheckRows(t, out, "Config file "+settings+`

CATALOG SOURCE PATH STATUS
bundled (embedded) present
KUBECTL_ORM_VIEWS_DIR `+filepath.Join(project, "shared")+` present

RESOURCE DEFAULT VIEWS
core/persistentvolume size
example.org/widget summary, cost
* (all other resources) name, overview`+unitRows)
}

func TestConfigCommandWithoutSettingsAndInvalidPaths(t *testing.T) {
	userDir := userCatalogForTest(t)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken-kubeconfig", "{"))
	code, out, diagnostic := runCLI("", "config")
	testutil.CheckRows(t, out, "Config file none (searched "+userDir+")"+`

CATALOG SOURCE PATH STATUS
bundled (embedded) present
user directory `+userDir+` missing

RESOURCE DEFAULT VIEWS
* (all other resources) (identity columns)

UNIT FAMILY FROM TO UNIT DECIMALS FACTOR FROM BASE TO BASE
bytes 0 1 KiB B 0 1 value / factor value * factor
bytes 1 KiB 1 MiB KiB 1 1024 value / factor value * factor
bytes 1 MiB 1 GiB MiB 1 1048576 value / factor value * factor
bytes 1 GiB 1 TiB GiB 2 1073741824 value / factor value * factor
bytes 1 TiB - TiB 2 1099511627776 value / factor value * factor
`+defaultCPUAndTimeRanges+defaultColorRows+defaultTimeRows)
	if code != 0 || diagnostic != "" {
		t.Fatalf("missing optional user settings: code %d, stderr %q", code, diagnostic)
	}
	missing := filepath.Join(userDir, "typo")
	settings := testutil.WriteManifest(t, userDir, "config.yaml", "ClientConfig", "profile", "catalog: {paths: [./typo]}")
	code, out, diagnostic = runCLI("", "config")
	normalized := strings.Join(strings.Fields(out), " ")
	if code != 0 || diagnostic != "" || !strings.Contains(normalized, missing+" missing") || !strings.Contains(out, settings) || !strings.Contains(out, "Unit ranges unverified") {
		t.Fatalf("missing catalog path: code %d, stdout %q, stderr %q", code, out, diagnostic)
	}
	for _, path := range []string{missing, testutil.WriteManifest(t, userDir, "invalid.yaml", "ClientConfig", "profile", "viewz: {}")} {
		code, out, diagnostic := runCLI("", "config", "--config", path)
		if code == 0 || out != "" || !strings.Contains(diagnostic, path) {
			t.Fatalf("invalid settings: code %d, stdout %q, stderr %q", code, out, diagnostic)
		}
	}
}

func TestConfigCommandValidatesUnitsAgainstLocalCatalogs(t *testing.T) {
	userDir := userCatalogForTest(t)
	testutil.WriteManifest(t, userDir, "unit/bytes.yaml", "Unit", "bytes", "types: [{id: page, factor: 4096}]")
	path := testutil.WriteManifest(t, t.TempDir(), "project.yaml", "ClientConfig", "profile", "units: {bytes: [{from: 0, unit: page, decimals: 2}]}")
	code, out, diagnostic := runCLI("", "config", "--config", path)
	if code != 0 || !strings.Contains(out, "page") || diagnostic != "" {
		t.Fatalf("valid user unit: code %d, stdout %q, stderr %q", code, out, diagnostic)
	}
	for _, rule := range []string{"{from: 0, unit: CPU, decimals: 1}", "{from: 1 page, unit: KiB, decimals: 0}"} {
		path := testutil.WriteManifest(t, t.TempDir(), "project.yaml", "ClientConfig", "profile", "units: {bytes: ["+rule+"]}")
		code, _, diagnostic := runCLI("", "config", "--config", path)
		if code == 0 || !strings.Contains(diagnostic, path) || !strings.Contains(diagnostic, "units.bytes") {
			t.Fatalf("invalid range %s: code %d, stderr %q", rule, code, diagnostic)
		}
	}
}
