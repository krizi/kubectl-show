package show

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/pluginconfig"
)

// Colors belong to cells. Template text and Kubernetes values stay plain until
// the printer has measured the table and escaped any input control characters.
type renderContext struct {
	pluginconfig.Timestamp
	Resource               map[string]any
	Row                    any
	Parent                 map[string]any // object containing the current list
	Collection             string         // field name of that list
	Index                  int            // position within that list
	Value, ID, Label, Icon string
	Amount                 *big.Rat
	category               string
}

func (r *renderContext) Color(category string, value any) string {
	r.category = category
	return fmt.Sprint(value)
}

func (r renderContext) apply(t *template.Template, cell *displayCell) error {
	if t == nil {
		return nil
	}
	var out strings.Builder
	if err := t.Execute(&out, &r); err != nil {
		// Template errors can contain an entire resource or a decoded Secret value.
		return fmt.Errorf("cannot apply %s render", t.Name())
	}
	cell.value = orm.SingleLine(out.String())
	if r.category != "" {
		cell.category = r.category
	}
	return nil
}

// condition selects a Kubernetes condition by type independently of list order.
func condition(conditions any, kind string) map[string]any {
	items, _ := conditions.([]any)
	for _, item := range items {
		c, _ := item.(map[string]any)
		if c["type"] == kind {
			return c
		}
	}
	return nil
}

func parseRender(name, source string, colors map[string]string) (*template.Template, error) {
	functions := template.FuncMap{
		"condition": condition,
		"matches":   regexp.MatchString,
		"field":     func(obj any, path ...string) any { return orm.FieldAt(obj, path) },
		"toJSON": func(v any) (string, error) {
			b, err := json.Marshal(v)
			return string(b), err
		},
		"items": func(values ...any) []any {
			var result []any
			for _, value := range values {
				items, _ := value.([]any)
				result = append(result, items...)
			}
			return result
		},
	}
	render, err := template.New(name).Funcs(functions).Option("missingkey=error").Parse(source)
	if err != nil {
		return nil, fmt.Errorf("%s render: %w", name, err)
	}
	for _, part := range render.Templates() {
		var unknown string
		valid := checkRenderNodes(part.Root, func(node parse.Node) bool {
			command, ok := node.(*parse.CommandNode)
			if !ok || len(command.Args) < 2 {
				return true
			}
			literal, ok := command.Args[1].(*parse.StringNode)
			if !ok {
				return true // Data-dependent categories are checked when the cell is printed.
			}
			if method := command.Args[0].String(); method != ".Color" && method != "$.Color" {
				return true
			}
			unknown = literal.Text
			_, ok = colors[unknown]
			return ok
		})
		if !valid {
			return nil, fmt.Errorf("%s render: unknown color category %q", name, unknown)
		}
	}
	return render, nil
}

func checkRenderNodes(node parse.Node, check func(parse.Node) bool) bool {
	if !check(node) {
		return false
	}
	var branch *parse.BranchNode
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, child := range n.Nodes {
				if !checkRenderNodes(child, check) {
					return false
				}
			}
		}
	case *parse.IfNode:
		branch = &n.BranchNode
	case *parse.RangeNode:
		branch = &n.BranchNode
	case *parse.WithNode:
		branch = &n.BranchNode
	case *parse.ActionNode:
		return checkRenderNodes(n.Pipe, check)
	case *parse.TemplateNode:
		return n.Pipe == nil || checkRenderNodes(n.Pipe, check)
	case *parse.ChainNode:
		return checkRenderNodes(n.Node, check)
	case *parse.PipeNode:
		for _, command := range n.Cmds {
			if !checkRenderNodes(command, check) {
				return false
			}
		}
	case *parse.CommandNode:
		for _, arg := range n.Args {
			if !checkRenderNodes(arg, check) {
				return false
			}
		}
	}
	return branch == nil || checkRenderNodes(branch.Pipe, check) && checkRenderNodes(branch.List, check) && checkRenderNodes(branch.ElseList, check)
}
