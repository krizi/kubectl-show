package show

import (
	"fmt"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
	"time"
)

// A terminal column can only consume fields of an already computed SQL row.
// Formatting never changes the query's projection, ordering or cardinality.
type viewTerminal struct {
	Columns []terminalColumn `yaml:"columns"`
	Empty   string           `yaml:"empty"`
}

type terminalColumn struct {
	Header    string `yaml:"header"`
	Field     string `yaml:"field"`
	Format    string `yaml:"format"`
	Type      string `yaml:"type"`
	tmpl      *template.Template
	fields    []string
	formatter *valueFormatter
}

func (v *viewTerminal) compile() error {
	if v == nil {
		return nil
	}
	for i := range v.Columns {
		c := &v.Columns[i]
		if strings.TrimSpace(c.Header) == "" || strings.ContainsAny(c.Header, "\r\n\t") || (c.Field == "") == (c.Format == "") {
			return fmt.Errorf("terminal.columns[%d] requires a header and exactly one of field or format", i)
		}
		if c.Format == "" {
			continue
		}
		if c.Type != "" {
			return fmt.Errorf("terminal column %q: type requires a field", c.Header)
		}
		tmpl, err := template.New(c.Header).Option("missingkey=error").Funcs(template.FuncMap{
			"join": terminalJoin, "truncate": terminalTruncate,
		}).Parse(c.Format)
		if err != nil {
			return fmt.Errorf("terminal column %q: %w", c.Header, err)
		}
		// Inspect every branch, including those a particular row never executes.
		if err := c.collectFields(tmpl.Root); err != nil {
			return fmt.Errorf("terminal column %q: %w", c.Header, err)
		}
		c.tmpl = tmpl
	}
	return nil
}

// SQL result fields are scalars. Simple substitutions, pipelines and if/else
// keep the current row as their only context, even for empty result sets.
func (c *terminalColumn) collectFields(node parse.Node) error {
	var children []parse.Node
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			children = n.Nodes
		}
	case *parse.ActionNode:
		children = []parse.Node{n.Pipe}
	case *parse.IfNode:
		children = []parse.Node{n.Pipe, n.List, n.ElseList}
	case *parse.PipeNode:
		if len(n.Decl) != 0 {
			return fmt.Errorf("variable declarations are not supported")
		}
		for _, cmd := range n.Cmds {
			children = append(children, cmd)
		}
	case *parse.CommandNode:
		children = n.Args
	case *parse.FieldNode:
		if len(n.Ident) != 1 {
			return fmt.Errorf("expected a public result field, got %s", n)
		}
		c.fields = append(c.fields, n.Ident[0])
	case *parse.TextNode, *parse.IdentifierNode, *parse.StringNode, *parse.NumberNode, *parse.BoolNode, *parse.NilNode:
	default:
		return fmt.Errorf("unsupported template expression %s", node)
	}
	for _, child := range children {
		if err := c.collectFields(child); err != nil {
			return err
		}
	}
	return nil
}

func terminalJoin(separator string, values ...any) string {
	var parts []string
	for _, value := range values {
		if value != nil && value != "" {
			parts = append(parts, fmt.Sprint(value))
		}
	}
	return strings.Join(parts, separator)
}

func terminalTruncate(limit int, value any) string {
	if value == nil {
		return ormCell(nil)
	}
	text := fmt.Sprint(value)
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return text
}

type terminalResult struct {
	columns []terminalColumn
	inputs  map[string]int
	headers []string
	now     time.Time
}

func (v *viewTerminal) hasTemplates() bool {
	if v != nil {
		for _, col := range v.Columns {
			if col.tmpl != nil {
				return true
			}
		}
	}
	return false
}

func (v *viewTerminal) bind(names []string, units unitRegistry) (*terminalResult, error) {
	if v == nil || len(v.Columns) == 0 {
		return nil, nil
	}
	index := make(map[string]int, len(names))
	for i, name := range names {
		if _, seen := index[name]; seen {
			index[name] = -1
		} else {
			index[name] = i
		}
	}
	p := &terminalResult{columns: slices.Clone(v.Columns), inputs: make(map[string]int), now: time.Now()}
	for i := range p.columns {
		c := &p.columns[i]
		p.headers = append(p.headers, c.Header)
		fields := c.fields
		if c.Field != "" {
			fields = []string{c.Field}
			formatter, err := units.formatter(c.Type)
			if err != nil {
				return nil, fmt.Errorf("terminal column %q: %w", c.Header, err)
			}
			c.formatter = formatter
		}
		for _, field := range fields {
			i, found := index[field]
			if !found {
				return nil, fmt.Errorf("terminal column %q: unknown result field %q (public columns: %s)", c.Header, field, strings.Join(names, ", "))
			}
			if i < 0 {
				return nil, fmt.Errorf("terminal column %q: result field %q is ambiguous; give the query columns distinct aliases", c.Header, field)
			}
			p.inputs[field] = i
		}
	}
	return p, nil
}

func (p *terminalResult) cells(row []any) (tableRow, error) {
	if p == nil {
		cells := make(tableRow, len(row))
		for i, value := range row {
			cells[i].value = ormCell(value)
		}
		return cells, nil
	}
	out := make(tableRow, len(p.columns))
	var fields map[string]any
	for i, col := range p.columns {
		if col.Field != "" {
			value := row[p.inputs[col.Field]]
			if value == nil {
				out[i] = missingCell(col.formatter)
				continue
			}
			if col.formatter == nil {
				out[i].value = ormCell(value)
				continue
			}
			cell, err := col.formatter.formatCellAt(ormValueText(value), p.now)
			if err != nil {
				return nil, fmt.Errorf("terminal column %q: %w", col.Header, err)
			}
			out[i] = cell
			continue
		}
		if fields == nil {
			fields = make(map[string]any, len(p.inputs))
			for name, index := range p.inputs {
				fields[name] = row[index]
			}
		}
		var text strings.Builder
		if err := col.tmpl.Execute(&text, fields); err != nil {
			return nil, fmt.Errorf("terminal column %q: %w", col.Header, err)
		}
		out[i].value = ormCell(text.String())
	}
	return out, nil
}
