package metrics

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/krizi/kubectl-orm/internal/metrics/prometheus"
)

var errExpressionTooLong = fmt.Errorf("PromQL expression exceeds %d bytes", prometheus.MaxExpressionBytes)

// Template renders a PromQL expression using the current Kubernetes object,
// the selected table row, and the named relations requested by the column.
type Template struct {
	expr *template.Template
}

func CompileTemplate(source string) (*Template, error) {
	if strings.TrimSpace(source) == "" {
		return nil, errors.New("empty PromQL template")
	}
	t, err := template.New("promql").Funcs(template.FuncMap{"promLiteral": promLiteral}).Parse(source)
	if err != nil {
		return nil, err
	}
	for _, part := range t.Templates() {
		quoteActions(part.Root)
	}
	return &Template{expr: t}, nil
}

// Add an output filter only to printed actions. The Go template engine still
// evaluates variables, conditions and ranges against the original values.
func quoteActions(list *parse.ListNode) {
	if list == nil {
		return
	}
	for _, node := range list.Nodes {
		switch n := node.(type) {
		case *parse.ActionNode:
			if len(n.Pipe.Decl) == 0 {
				n.Pipe.Cmds = append(n.Pipe.Cmds, &parse.CommandNode{
					NodeType: parse.NodeCommand,
					Pos:      n.Pos,
					Args:     []parse.Node{parse.NewIdentifier("promLiteral").SetPos(n.Pos)},
				})
			}
		case *parse.IfNode:
			quoteActions(n.List)
			quoteActions(n.ElseList)
		case *parse.RangeNode:
			quoteActions(n.List)
			quoteActions(n.ElseList)
		case *parse.WithNode:
			quoteActions(n.List)
			quoteActions(n.ElseList)
		}
	}
}

func promLiteral(v any) (string, error) {
	switch value := v.(type) {
	case string:
		if len(value) > prometheus.MaxExpressionBytes-2 {
			return "", errExpressionTooLong
		}
		return strconv.Quote(value), nil
	case int, int32, int64, uint, uint32, uint64, float32, float64:
		return fmt.Sprint(value), nil
	case nil:
		return "", errors.New("missing PromQL template value")
	default:
		return "", fmt.Errorf("cannot use %T as a PromQL literal", value)
	}
}

type expressionBuffer struct {
	text strings.Builder
}

func (b *expressionBuffer) Write(p []byte) (int, error) {
	if len(p) > prometheus.MaxExpressionBytes-b.text.Len() {
		return 0, errExpressionTooLong
	}
	return b.text.Write(p)
}

func (t *Template) Render(resource map[string]any, row any, relations map[string][]map[string]any) (string, error) {
	data := struct {
		Resource  map[string]any
		Row       any
		Relations map[string][]map[string]any
	}{resource, row, relations}
	var out expressionBuffer
	if err := t.expr.Execute(&out, data); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.text.String()), nil
}
