package pluginconfig

import (
	"github.com/krizi/kubectl-orm/internal/testutil"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestLoadStrictConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "project.yaml")
	for _, tc := range []struct{ input, diagnostic string }{
		{"tabel: {}", "tabel"},
		{"table: {noHeadres: true}", "noHeadres"},
		{"relations: {discover: \"yes\"}", "true or false"},
		{"table: {showKind: 1}", "true or false"},
		{"table: {noHeaders: null}", "null"},
		{"time: {preferred: soon}", "preferred"},
		{"time: {absolute: ''}", "absolute"},
		{"time: {relative: false}", "relative"},
		{"time: {relative: '{{if}}'}", "time.relative"},
		{"views: {default: null}", "null"},
		{"catalog: {paths: [null]}", "string"},
		{"catalog: {paths: ./extra}", "list"},
		{"catalog: {paths: [' ']}", "string"},
		{"views: {default: [123]}", "string"},
		{"views: {default: []}", "at least one"},
		{"views: {default: [pod/name]}", "unqualified"},
		{"views: {byResource: {pv: [size]}}", "group/lowercase-kind"},
		{"views: {byResource: {core/Pod: [name]}}", "core/Pod"},
		{"views: {byResource: {apps/deployment: []}}", "apps/deployment"},
		{"units: {bytes: []}", "bytes"},
		{"units: {'': [{from: 0, unit: B, decimals: 0}]}", "family"},
		{"units: {bytes: [{from: false, unit: B, decimals: 0}]}", "from"},
		{"units: {bytes: [{from: '', unit: B, decimals: 0}]}", "from"},
		{"units: {bytes: [{from: 0, decimals: 0}]}", "unit"},
		{"units: {bytes: [{from: 0, unit: 1, decimals: 0}]}", "unit"},
		{"units: {bytes: [{from: 0, unit: B}]}", "decimals"},
		{"units: {bytes: [{from: 0, unit: B, decimals: -1}]}", "decimals"},
		{"units: {bytes: [{from: 0, unit: B, decimals: 19}]}", "decimals"},
		{"units: {bytes: [{from: 0, unit: B, decimals: 1.2}]}", "decimals"},
		{"units: {bytes: [{from: 0, unit: B, decimals: '2'}]}", "decimals"},
		{"units: {bytes: [{from: 0, unit: B, decimals: 0, colour: red}]}", "colour"},
		{"units: {bytes: [{from: 0, from: 1, unit: B, decimals: 0}]}", "already set"},
		{"table: {}\ntable: {}", "already set"},
		{"[overview]", "spec object"},
		{"null", "spec object"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if err := os.WriteFile(file, []byte(testutil.Manifest("ClientConfig", "profile", tc.input)), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(file)
			if err == nil || !strings.Contains(err.Error(), file) || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Errorf("got %v, want filename and %q", err, tc.diagnostic)
			}
		})
	}
}

func TestLoadUnitRanges(t *testing.T) {
	cfg, err := decode([]byte(`units:
  bytes:
    - &base {from: 0, unit: B, decimals: 0}
    - {<<: *base, from: 1 GiB, unit: GiB, decimals: 2}
  widgets:
    - {from: 0.0, unit: piece, decimals: 18}
    - {from: 9007199254740993, unit: crate, decimals: 1}
`))
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := []UnitRange{{From: "0", Unit: "B"}, {From: "1 GiB", Unit: "GiB", Decimals: 2}}
	wantWidgets := []UnitRange{{From: "0.0", Unit: "piece", Decimals: 18}, {From: "9007199254740993", Unit: "crate", Decimals: 1}}
	if !slices.Equal(cfg.Units["bytes"], wantBytes) || !slices.Equal(cfg.Units["widgets"], wantWidgets) || len(cfg.Units) != 2 {
		t.Errorf("profile ranges = %#v", cfg.Units)
	}
}

func TestUnitRangeTextRejectsControls(t *testing.T) {
	for _, tc := range []struct{ field, input string }{
		{"family", `units: {"by\ntes": [{from: 0, unit: B, decimals: 0}]}`},
		{"from", `units: {bytes: [{from: "1\tKiB", unit: KiB, decimals: 1}]}`},
		{"unit", `units: {bytes: [{from: 0, unit: "B\x1b[31m", decimals: 0}]}`},
		{"unit", `units: {cpu: [{from: 0, unit: "m\u009bCPU", decimals: 0}]}`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			_, err := decode([]byte(tc.input))
			if err == nil {
				t.Fatal("accepted a control character")
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.field) || !strings.Contains(msg, "control character") || strings.ContainsFunc(msg, unicode.IsControl) {
				t.Errorf("expected a printable diagnostic for %s, got %q", tc.field, msg)
			}
		})
	}
}

func TestConfigPathsAndGroupKinds(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "settings.yaml")
	data := `catalog: {paths: [../shared, ./team]}
views:
  default: &fallback [name]
  byResource:
    core/pod: [status, resources]
    apps/deployment: *fallback
    example.org/deployment: [cost]
`
	if err := os.WriteFile(file, []byte(testutil.Manifest("ClientConfig", "profile", data)), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(config.Catalog.Paths, []string{filepath.Join(base, "../shared"), filepath.Join(base, "team")}) {
		t.Errorf("catalog.paths = %v", config.Catalog.Paths)
	}
	for _, tc := range []struct {
		group, kind string
		want        []string
	}{
		{"", "Pod", []string{"status", "resources"}},
		{"apps", "Deployment", []string{"name"}},
		{"example.org", "Deployment", []string{"cost"}},
		{"", "Service", []string{"name"}},
	} {
		kind := schema.GroupKind{Group: tc.group, Kind: tc.kind}
		if got := config.Views.ForKind(kind); !slices.Equal(got, tc.want) {
			t.Errorf("default for %s = %v, want %v", kind, got, tc.want)
		}
	}
}
