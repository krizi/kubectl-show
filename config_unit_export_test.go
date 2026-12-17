package main

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestConfigExportUnitOverlaysRoundTrip(t *testing.T) {
	base := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", base)
	testutil.WriteManifest(t, base, "units.yaml", "Unit", "stock", `default: item
selectBy: value
fromBase: value / factor
toBase: value * factor
types:
  - {id: item, factor: 1}
  - {id: pair, factor: 2, range: {from: 0, to: 16}, decimals: 0}
  - {id: tray, factor: 8, label: trays, range: {from: 16, to: 32}, decimals: 2}
  - {id: batch, factor: 16, fromBase: value / factor, toBase: value * factor, range: {from: 32, to: 64}, decimals: 1}`)
	testutil.WriteManifest(t, base, "view.yaml", "View", "stock-count", `query: SELECT p.metadata.annotations.amount AS amount FROM Pod p
terminal:
  columns: [{header: COUNT, field: amount, type: stock}]`)
	profile := testutil.WriteFile(t, t.TempDir(), "profile.yaml", testutil.Manifest("ClientConfig", "profile", "{}")+"---\n"+testutil.Manifest("Unit", "stock", `fromBase: value / factor + 1
types:
  - {id: pair, range: {to: 16}}
  - {id: tray, render: '{{.Value}} {{.Label}}!'}
  - {id: batch, fromBase: value / factor + 2, range: {from: 32}}`))

	assertUnits := func(t *testing.T, flags ...string) {
		t.Helper()
		for _, tc := range []struct {
			amount, want string
			code         int
		}{
			{"-8", "-3 pair", 0},
			{"20", "3.50 trays!", 0},
			{"64", "6.0 batch", 0},
			{"2 tray", "toBase", 1},  // family conversion lost its inverse
			{"2 batch", "toBase", 1}, // variant conversion lost its inverse
		} {
			input := "apiVersion: v1\nkind: Pod\nmetadata: {name: stock, annotations: {amount: '" + tc.amount + "'}}\n"
			code, out, diag := runCLI(input, append([]string{"view", "stock-count", "-f", "-"}, flags...)...)
			if code != tc.code || !strings.Contains(strings.Join(strings.Fields(out+diag), " "), tc.want) {
				t.Fatalf("%s: %d %s%s, want %d %s", tc.amount, code, out, diag, tc.code, tc.want)
			}
		}
	}
	t.Run("layered", func(t *testing.T) { assertUnits(t, "--config", profile) })
	code, bundle, diag := runCLI("", "config", "validate", "--config", profile, "-o", "yaml")
	if code != 0 {
		t.Fatalf("export: %d %s", code, diag)
	}
	exported := t.TempDir()
	testutil.WriteFile(t, exported, "bundle.yaml", bundle)
	t.Run("export with no source catalog", func(t *testing.T) {
		t.Setenv("KUBECTL_ORM_VIEWS_DIR", exported)
		assertUnits(t)
	})
}
