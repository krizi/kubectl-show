package show

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestCustomUnitFormulasAndSignedBounds(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "temperature.yaml", "Unit", "temperature", `selectBy: value
default: °C
types:
  - id: °C
    factor: 1
    range:
      to: 32 °F
  - id: °F
    fromBase: value * 9 / 5 + 32
    toBase: (value - 32) * 5 / 9
    range:
      from: 32 °F
      to: 212 °F
`)
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := c.units.formatter("temperature")
	if err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{
		"-40": "-40 °C", "-40 °F": "-40 °C", "0": "32 °F", "20": "68 °F",
		"68 °F": "68 °F", "212 °F": "100 °C", "9007199254740993 °C": "9007199254740993 °C",
	} {
		cell, err := f.formatCell(input)
		if err != nil || cell.value != want {
			t.Errorf("%s: got %q (%v), want %q", input, cell.value, err, want)
		}
	}
}

func TestUnitRangeFallbackAndNamedInput(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "size.yaml", "Unit", "size", `default: raw
types:
  - id: raw
    factor: 1
  - id: squared
    fromBase: value * value
    range:
      from: 2
      to: 4
`)
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := c.units.formatter("size")
	if err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{"1": "1 raw", "2": "4 squared", "3": "9 squared", "4": "4 raw"} {
		cell, err := f.formatCell(input)
		if err != nil || cell.value != want {
			t.Errorf("%s: got %q (%v), want %q", input, cell.value, err, want)
		}
	}
	if _, err := f.formatCell("3 squared"); err == nil || !strings.Contains(err.Error(), "toBase") {
		t.Fatalf("expected inverse conversion diagnostic, got %v", err)
	}
}

func TestUnitCatalogRangeDiagnostics(t *testing.T) {
	for _, tc := range []struct{ name, upper, lower, want string }{
		{"overlap", "11", "10", "overlap"}, {"gap", "9", "10", "gap"},
		{"backwards", "0", "10", "greater"}, {"wrong dimension", "1 KiB", "10", "range.to"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.WriteManifest(t, dir, "duration.yaml", "Unit", "duration", `types:
  - id: s
    factor: 1
    range:
      from: 0
      to: `+tc.upper+`
  - id: min
    factor: 60
    range:
      from: `+tc.lower)
			_, err := testCatalog(dir, true)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "duration") {
				t.Fatalf("expected %q for duration, got %v", tc.want, err)
			}
		})
	}
}

func TestSignedRangeProfileCanStartBelowAllValues(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "level.yaml", "Unit", "level", `selectBy: value
types:
  - id: lower
    factor: 1
    range:
      to: 0
  - id: upper
    factor: 1
    range:
      from: 0
`)
	c, err := catalogWithRangeYAML(t, dir, `  level:
    - to: -1
      unit: lower
      decimals: 0
    - from: -1
      unit: upper
      decimals: 1
`)
	if err != nil {
		t.Fatal(err)
	}
	f, err := c.units.formatter("level")
	if err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{"-2": "-2 lower", "-1": "-1.0 upper"} {
		got, err := f.formatCell(input)
		if err != nil || got.value != want {
			t.Errorf("%s: got %q (%v), want %q", input, got.value, err, want)
		}
	}
}

func TestFamilyFormulasValidatedBeforeFactorSubstitution(t *testing.T) {
	spec := unitFamilySpec{Default: "item", Types: []unitVariant{{ID: "item", FromBase: "value", ToBase: "value"}}}
	spec.FromBase = "value / (factor - 1)"
	if _, err := (unitRegistry{}).withFamily("count", spec); err != nil {
		t.Fatalf("valid formula with an unbound factor: %v", err)
	}
	spec.ToBase = "value / 0"
	if _, err := (unitRegistry{}).withFamily("count", spec); err == nil || !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("invalid family formula hidden by a variant: %v", err)
	}
}

func TestViewPrecisionOverlayKeepsCatalogLabelAndIcon(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "bytes.yaml", "Unit", "bytes", `types:
  - id: MiB
    label: mebibytes
    icon: sym
`)
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	two := 2
	local, err := c.units.extend(definitions{Units: []unitSpec{{unitVariant{ID: "MiB", Decimals: &two}, "bytes"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		registry unitRegistry
		want     string
	}{
		{c.units, "sym 2.0 mebibytes"}, {local, "sym 2.00 mebibytes"},
	} {
		f, err := tc.registry.formatter("bytes")
		if err != nil {
			t.Fatal(err)
		}
		cell, err := f.formatCell("2Mi")
		if err != nil || cell.value != tc.want {
			t.Errorf("got %q (%v), want %q", cell.value, err, tc.want)
		}
	}
}
