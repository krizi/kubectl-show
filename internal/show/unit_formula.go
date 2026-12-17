package show

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"strconv"
	"strings"
)

// Bound both parsing work and the size of every operand before doing arithmetic.
const (
	maxUnitFormulaBytes        = 1024
	maxUnitFormulaNodes        = 128
	maxUnitFormulaDepth        = 32
	maxUnitFormulaLiteralBytes = 256
	maxUnitFormulaExponent     = 1024
	maxUnitFormulaBits         = 4096
)

// A compiled formula contains only rational constants, value, and binary arithmetic.
// Factor is fixed per variant and is folded along with constant expressions.
type unitFormula struct {
	constant    *big.Rat
	op          token.Token
	pos         token.Pos
	left, right *unitFormula
}

func compileUnitFormula(source string, factor *big.Rat) (*unitFormula, error) {
	return parseUnitFormula(source, unitFormulaCompiler{factor: factor})
}

func parseUnitFormula(source string, compiler unitFormulaCompiler) (*unitFormula, error) {
	if len(source) > maxUnitFormulaBytes {
		return nil, fmt.Errorf("unit formula exceeds %d bytes", maxUnitFormulaBytes)
	}
	if strings.Contains(source, "//") || strings.Contains(source, "/*") {
		return nil, fmt.Errorf("comments are not allowed in unit formulas")
	}
	expr, err := parser.ParseExpr(source)
	if err != nil {
		return nil, fmt.Errorf("invalid unit formula: %w", err)
	}
	return compiler.compile(expr, 1)
}

type unitFormulaCompiler struct {
	factor *big.Rat
	// A family's factor is only known when a variant inherits its formula.
	unboundFactor bool
	nodes         int
}

func (c *unitFormulaCompiler) compile(expr ast.Expr, depth int) (*unitFormula, error) {
	c.nodes++
	if c.nodes > maxUnitFormulaNodes || depth > maxUnitFormulaDepth {
		return nil, fmt.Errorf("unit formula is too complex (maximum %d nodes, %d levels)", maxUnitFormulaNodes, maxUnitFormulaDepth)
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return c.compile(e.X, depth+1)
	case *ast.Ident:
		switch e.Name {
		case "value":
			return &unitFormula{op: token.IDENT}, nil
		case "factor":
			if c.unboundFactor {
				return &unitFormula{op: token.IDENT}, nil
			}
			if c.factor == nil {
				return nil, fmt.Errorf("unit formula uses factor but the variant has no factor")
			}
			if !unitFormulaFits(c.factor) {
				return nil, fmt.Errorf("unit formula factor exceeds %d bits", maxUnitFormulaBits)
			}
			return &unitFormula{constant: new(big.Rat).Set(c.factor)}, nil
		default:
			return nil, fmt.Errorf("unknown unit formula variable %q (available: value, factor)", e.Name)
		}
	case *ast.BasicLit:
		return compileUnitFormulaLiteral(e)
	case *ast.UnaryExpr:
		if e.Op != token.ADD && e.Op != token.SUB {
			return nil, fmt.Errorf("unsupported unary operator %s in unit formula", e.Op)
		}
		operand, err := c.compile(e.X, depth+1)
		if err != nil || e.Op == token.ADD {
			return operand, err
		}
		return unitFormulaOperation(token.SUB, e.OpPos, &unitFormula{constant: new(big.Rat)}, operand)
	case *ast.BinaryExpr:
		switch e.Op {
		case token.ADD, token.SUB, token.MUL, token.QUO:
		default:
			return nil, fmt.Errorf("unsupported operator %s in unit formula", e.Op)
		}
		left, err := c.compile(e.X, depth+1)
		if err != nil {
			return nil, err
		}
		right, err := c.compile(e.Y, depth+1)
		if err != nil {
			return nil, err
		}
		return unitFormulaOperation(e.Op, e.OpPos, left, right)
	default:
		return nil, fmt.Errorf("unsupported expression in unit formula at byte %d", expr.Pos())
	}
}

func compileUnitFormulaLiteral(lit *ast.BasicLit) (*unitFormula, error) {
	text := lit.Value
	if (lit.Kind != token.INT && lit.Kind != token.FLOAT) || strings.ContainsAny(text, "_xXoObBpP") {
		return nil, fmt.Errorf("expected a decimal number in unit formula at byte %d", lit.Pos())
	}
	if len(text) > maxUnitFormulaLiteralBytes {
		return nil, fmt.Errorf("unit formula literal exceeds %d bytes", maxUnitFormulaLiteralBytes)
	}
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		exponent, err := strconv.Atoi(text[i+1:])
		if err != nil || exponent < -maxUnitFormulaExponent || exponent > maxUnitFormulaExponent {
			return nil, fmt.Errorf("unit formula exponent must be between -%d and %d", maxUnitFormulaExponent, maxUnitFormulaExponent)
		}
	}
	value, ok := new(big.Rat).SetString(text)
	if !ok || !unitFormulaFits(value) {
		return nil, fmt.Errorf("invalid or oversized decimal in unit formula at byte %d", lit.Pos())
	}
	return &unitFormula{constant: value}, nil
}

func unitFormulaOperation(op token.Token, pos token.Pos, left, right *unitFormula) (*unitFormula, error) {
	if op == token.QUO && right.constant != nil && right.constant.Sign() == 0 {
		return nil, fmt.Errorf("unit formula division by zero at byte %d", pos)
	}
	node := &unitFormula{op: op, pos: pos, left: left, right: right}
	if left.constant == nil || right.constant == nil {
		return node, nil
	}
	result := new(big.Rat)
	if err := node.evaluate(result, nil); err != nil {
		return nil, err
	}
	return &unitFormula{constant: result}, nil
}

func unitFormulaFits(value *big.Rat) bool {
	return value.Num().BitLen() <= maxUnitFormulaBits && value.Denom().BitLen() <= maxUnitFormulaBits
}

func (f *unitFormula) eval(value *big.Rat) (*big.Rat, error) {
	if value == nil {
		return nil, fmt.Errorf("unit formula requires a value")
	}
	if !unitFormulaFits(value) {
		return nil, fmt.Errorf("unit formula input exceeds %d bits", maxUnitFormulaBits)
	}
	result := new(big.Rat)
	if err := f.evaluate(result, value); err != nil {
		return nil, err
	}
	return result, nil
}

func (f *unitFormula) evaluate(result, value *big.Rat) error {
	if f.constant != nil {
		result.Set(f.constant)
		return nil
	}
	if f.op == token.IDENT {
		result.Set(value)
		return nil
	}
	if err := f.left.evaluate(result, value); err != nil {
		return err
	}
	var right big.Rat
	if err := f.right.evaluate(&right, value); err != nil {
		return err
	}
	switch f.op {
	case token.ADD:
		result.Add(result, &right)
	case token.SUB:
		result.Sub(result, &right)
	case token.MUL:
		result.Mul(result, &right)
	case token.QUO:
		if right.Sign() == 0 {
			return fmt.Errorf("unit formula division by zero at byte %d", f.pos)
		}
		result.Quo(result, &right)
	}
	if !unitFormulaFits(result) {
		return fmt.Errorf("unit formula result of %s at byte %d exceeds %d bits", f.op, f.pos, maxUnitFormulaBits)
	}
	return nil
}
