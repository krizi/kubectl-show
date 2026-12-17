package show

import (
	"math/big"
	"strings"
	"testing"
)

func TestUnitFormulaExactArithmetic(t *testing.T) {
	for _, tc := range []struct {
		expr, input, want string
	}{
		{"value * 9 / 5 + 32", "1/3", "163/5"},
		{"(value - 32) * 5 / 9", "-40", "-40"},
		{"value / factor", "1536", "3/2"},
		{"value * factor", "-3/2", "-1536"},
		{"value + 0.1 + .2 - 3E-1", "9007199254740993", "9007199254740993"},
		{"-(-value) + +2.5e+2 / 5.", "-1/7", "349/7"},
		{"value / 3 / 2 - 7 - 1", "60", "2"},
		{"value * value + 1 / 3", "2/3", "7/9"},
		{"1e-1000 * 1e1000", "0", "1"},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			f, err := compileUnitFormula(tc.expr, big.NewRat(1024, 1))
			if err != nil {
				t.Fatal(err)
			}
			input, ok := new(big.Rat).SetString(tc.input)
			if !ok {
				t.Fatal("invalid test input")
			}
			got, err := f.eval(input)
			if err != nil {
				t.Fatal(err)
			}
			if got.RatString() != tc.want {
				t.Errorf("%s with value %s = %s, want %s", tc.expr, tc.input, got.RatString(), tc.want)
			}
		})
	}
}

func TestUnitFormulaOwnsItsConstantsAndResult(t *testing.T) {
	for _, tc := range []struct{ expr, want string }{
		{"value", "3"}, {"factor", "5"}, {"value * (factor + 2) / 3", "7"},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			input, factor := big.NewRat(3, 1), big.NewRat(5, 1)
			f, err := compileUnitFormula(tc.expr, factor)
			if err != nil {
				t.Fatal(err)
			}
			if factor.RatString() != "5" {
				t.Fatalf("compilation changed factor to %s", factor)
			}
			factor.SetInt64(12)
			first, err := f.eval(input)
			if err != nil || first.RatString() != tc.want {
				t.Fatalf("first result %v, err %v, want %s", first, err, tc.want)
			}
			first.SetInt64(50)
			again, err := f.eval(input)
			if err != nil || again.RatString() != tc.want || input.RatString() != "3" {
				t.Fatalf("second result %v, input %v, err %v", again, input, err)
			}
		})
	}
}

func TestUnitFormulaCompileErrors(t *testing.T) {
	manyNodes := "1"
	for range 7 {
		manyNodes = "(" + manyNodes + "+" + manyNodes + ")"
	}
	for _, tc := range []struct{ expr, part string }{
		{"", "invalid unit formula"},
		{"1 +", "invalid unit formula"},
		{"value % 2", "unsupported operator"},
		{"^value", "unsupported unary operator"},
		{"v + value", "unknown unit formula variable"},
		{"fn(value)", "unsupported expression"},
		{"value.Other", "unsupported expression"},
		{"0x10", "decimal"},
		{"0b10", "decimal"},
		{"1_000", "decimal"},
		{"1i", "decimal"},
		{"value /* / 2 */", "comments"},
		{"value // / 2", "comments"},
		{"factor", "no factor"},
		{"value / (1 / 3 - 1 / 3)", "division by zero"},
		{"1e999999999999999999999", "exponent"},
		{"1e-1025", "exponent"},
		{"1e-1024 * 1e-1024", "bits"},
		{strings.Repeat("1", maxUnitFormulaLiteralBytes+1), "literal exceeds"},
		{strings.Repeat(" ", maxUnitFormulaBytes) + "1", "bytes"},
		{strings.Repeat("(", maxUnitFormulaDepth) + "1" + strings.Repeat(")", maxUnitFormulaDepth), "complex"},
		{manyNodes, "complex"},
	} {
		if _, err := compileUnitFormula(tc.expr, nil); err == nil || !strings.Contains(err.Error(), tc.part) {
			t.Errorf("compile %.40q: got %v, want error containing %q", tc.expr, err, tc.part)
		}
	}
	if _, err := compileUnitFormula("value / (factor - 4)", big.NewRat(4, 1)); err == nil || !strings.Contains(err.Error(), "division by zero") {
		t.Errorf("known zero divisor after factor substitution: %v", err)
	}
}

func TestUnitFormulaRuntimeLimitsAndZeroDivisor(t *testing.T) {
	f, err := compileUnitFormula("1 / (value - 2)", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.eval(big.NewRat(2, 1)); err == nil || !strings.Contains(err.Error(), "division by zero at byte 3") {
		t.Errorf("zero divisor: %v", err)
	}
	if got, err := f.eval(big.NewRat(4, 1)); err != nil || got.RatString() != "1/2" {
		t.Fatalf("valid evaluation after zero divisor: %v, %v", got, err)
	}
	if _, err := f.eval(nil); err == nil {
		t.Error("missing input accepted")
	}

	power := new(big.Int).Lsh(big.NewInt(1), maxUnitFormulaBits)
	tooBig := new(big.Rat).SetInt(power)
	if _, err := compileUnitFormula("factor", tooBig); err == nil || !strings.Contains(err.Error(), "factor exceeds") {
		t.Errorf("oversized factor: %v", err)
	}
	if _, err := f.eval(new(big.Rat).Inv(tooBig)); err == nil || !strings.Contains(err.Error(), "input exceeds") {
		t.Errorf("oversized denominator: %v", err)
	}
	f, err = compileUnitFormula("value * value / value", nil)
	if err != nil {
		t.Fatal(err)
	}
	withinLimit := new(big.Rat).SetInt(new(big.Int).Rsh(power, 1))
	if _, err := f.eval(withinLimit); err == nil || !strings.Contains(err.Error(), "result of *") {
		t.Errorf("oversized intermediate: %v", err)
	}
}
