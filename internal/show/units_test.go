package show

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"github.com/krizi/kubectl-orm/internal/testutil"
)

func catalogWithRangeYAML(t *testing.T, dir, rules string) (*Catalog, error) {
	t.Helper()
	path := testutil.WriteManifest(t, t.TempDir(), "config.yaml", "ClientConfig", "profile", "units:\n"+rules)
	settings, err := pluginconfig.Load(path)
	if err != nil {
		return nil, err
	}
	return testCatalogWithSettings(dir, true, settings)
}

func TestRangeChoicePrecedesRounding(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteView(t, dir, "resource/quantities.yaml", "*", "*", "quantities", "columns: [{header: MEMORY, path: .memory, type: bytes}, {header: CORES, path: .cpu, type: cpu}]")
	c, err := catalogWithRangeYAML(t, dir, `  bytes:
    - {from: 0, unit: B, decimals: 0}
    - {from: 1 KiB, unit: KiB, decimals: 1}
    - {from: 1 GiB, unit: GiB, decimals: 2}
  cpu:
    - {from: 0, unit: mCPU, decimals: 0}
    - {from: 1 CPU, unit: CPU, decimals: 2}
`)
	if err != nil {
		t.Fatal(err)
	}
	view, err := c.table(nil, []string{"quantities"})
	if err != nil {
		t.Fatal(err)
	}
	input := `{"kind":"List","items":[
{"kind":"Example","metadata":{"name":"zero"},"memory":0,"cpu":"-0.0001"},
{"kind":"Example","metadata":{"name":"below"},"memory":"1023.99","cpu":"999.9m"},
{"kind":"Example","metadata":{"name":"at"},"memory":"1Ki","cpu":"1000m"},
{"kind":"Example","metadata":{"name":"negative"},"memory":"-1536Mi","cpu":"-2500m"}]}`
	var out strings.Builder
	if err := renderFixture(&out, view, input, tableOptions{}); err != nil {
		t.Fatal(err)
	}
	testutil.CheckRows(t, out.String(), `NAMESPACE NAME MEMORY CORES
- zero 0 B 0 mCPU
- below 1024 B 1000 mCPU
- at 1.0 KiB 1.00 CPU
- negative -1.50 GiB -2.50 CPU`)
}

func TestRangeValidationUsesCatalogFamiliesAndExactBounds(t *testing.T) {
	for _, tc := range []struct{ name, rules, diagnostic string }{
		{"missing magnitude lower bound", "  bytes:\n    - unit: B\n      decimals: 0", "from"},
		{"unknown family", "  duration: [{from: 0, unit: B, decimals: 1}]", "duration"},
		{"wrong target family", "  bytes: [{from: 0, unit: CPU, decimals: 1}]", "CPU"},
		{"wrong threshold family", "  bytes: [{from: 0, unit: B, decimals: 0}, {from: 1 CPU, unit: B, decimals: 0}]", "1 CPU"},
		{"nonzero first", "  cpu: [{from: 1, unit: CPU, decimals: 0}]", "zero"},
		{"negative", "  bytes: [{from: -1, unit: B, decimals: 0}]", "from"},
		{"equal normalized bounds", "  cpu: [{from: 0, unit: mCPU, decimals: 0}, {from: 1 CPU, unit: CPU, decimals: 1}, {from: 1000mCPU, unit: CPU, decimals: 2}]", "increasing"},
		{"decreasing", "  bytes: [{from: 0, unit: B, decimals: 0}, {from: 2, unit: B, decimals: 1}, {from: 1, unit: B, decimals: 2}]", "increasing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := catalogWithRangeYAML(t, "", tc.rules)
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("expected diagnostic containing %q, got %v", tc.diagnostic, err)
			}
		})
	}
}

func TestKubernetesSuffixFallback(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"1m", "1/1000"}, {"1E", "1000000000000000000"}, {"1Ei", "1152921504606846976"},
		{"1e3", ""}, {"1E-3", ""}, {"", ""}, {"1bogus", ""},
	} {
		n, ok := kubernetesSuffixAmount(tc.raw)
		if ok != (tc.want != "") || ok && n.RatString() != tc.want {
			t.Errorf("Kubernetes suffix fallback for %q returned %v, %t", tc.raw, n, ok)
		}
	}
}

func TestUnitIDsAreScopedToTheirFamily(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "unit/bytes.yaml", "Unit", "bytes", "types: [{id: block, factor: 4096, label: pages}]")
	testutil.WriteManifest(t, dir, "unit/count.yaml", "Unit", "count", "types: [{id: block, factor: 1, icon: '#'}]")
	c, err := catalogWithRangeYAML(t, dir, `  bytes:
    - {from: 0, unit: KiB, decimals: 1}
    - {from: 2 block, unit: block, decimals: 0}
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ family, raw, want string }{
		{"bytes", "8Ki", "2 pages"},
		{"bytes", "1 block", "4.0 KiB"},
		{"count", "2 block", "# 2 block"},
	} {
		f, err := c.units.formatter(tc.family)
		if err != nil {
			t.Fatal(err)
		}
		got, err := f.formatCell(tc.raw)
		if err != nil || got.value != tc.want {
			t.Errorf("%s formatting %q = %q, %v; want %q", tc.family, tc.raw, got.value, err, tc.want)
		}
	}
}

func TestUnitLabelInheritsFamilyTemplate(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ render, want string }{
		{"", "2 pg"},
		{"render: '{{.Label}}={{.Value}}{{with .Icon}} ({{.}}){{end}}'", "pg=2"},
	} {
		testutil.WriteManifest(t, dir, "unit/bytes.yaml", "Unit", "bytes", tc.render+"\ntypes: [{id: page, factor: 4096, label: pg}]")
		c, err := catalogWithRangeYAML(t, dir, "  bytes: [{from: 0, unit: page, decimals: 0}]")
		if err != nil {
			t.Fatal(err)
		}
		f, err := c.units.formatter("bytes")
		if err != nil {
			t.Fatal(err)
		}
		got, err := f.formatCell("8Ki")
		if err != nil || got.value != tc.want {
			t.Errorf("8Ki in pages = %q, %v; want %q", got.value, err, tc.want)
		}
	}
}
