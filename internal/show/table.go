package show

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/rivo/uniseg"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	eventColumn = iota
	kindColumn
	namespaceColumn
	nameColumn
	rowBatchSize = 128
)

type tableOptions struct {
	noHeaders bool
	showKind  bool
	colors    map[string]string
}

type displayCell struct {
	value     string
	alignment text.Align
	category  string
}

type tableRow []displayCell

func cellAlignment(orientation string) text.Align {
	switch orientation {
	case "right":
		return text.AlignRight
	case "center":
		return text.AlignCenter
	default:
		return text.AlignLeft
	}
}

func missingCell(format *valueFormatter) displayCell {
	cell := displayCell{value: "<none>"}
	if format != nil {
		cell.alignment = cellAlignment(format.orientation)
	}
	return cell
}

type viewKey struct {
	kind     schema.GroupVersionKind
	resource schema.GroupResource
}

type tableOutput struct {
	hideRelationNames bool
	metrics           []metricCell
	out               io.Writer
	reader            *queryReader
	catalog           *Catalog
	names             []displaySelection
	options           tableOptions
	cache             map[viewKey]*tableView
	printer           *tablePrinter
	rows              []tableRow
}

func (o *tableOutput) view(kind schema.GroupVersionKind, resource schema.GroupResource) (*tableView, error) {
	key := viewKey{kind, resource}
	if t := o.cache[key]; t != nil {
		return t, nil
	}
	t, err := o.relationView(kind, resource)
	if err == nil && t == nil {
		t, err = o.catalog.tableSelections(orm.ResourceViewKeys(kind, resource), o.names, kind)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", kind.Kind, err)
	}
	if o.cache == nil {
		o.cache = make(map[viewKey]*tableView)
	}
	o.cache[key] = t
	t.showChildKind = o.options.showKind || t.identity.kind
	return t, nil
}

func (o *tableOutput) object(ctx context.Context, obj *unstructured.Unstructured, resource schema.GroupResource, event string) error {
	view, err := o.view(obj.GroupVersionKind(), resource)
	if err != nil {
		return err
	}
	return o.add(ctx, view, obj, event)
}

func (o *tableOutput) add(ctx context.Context, view *tableView, obj *unstructured.Unstructured, event string) error {
	showKind := o.options.showKind || view.identity.kind
	hideNamespace := !view.identity.showNamespace()
	if o.printer == nil || o.printer.showKind != showKind || o.printer.hideNamespace != hideNamespace ||
		!slices.Equal(view.headers, o.printer.headers) {
		if err := o.flush(ctx); err != nil {
			return err
		}
		o.printer = &tablePrinter{
			headers: view.headers, showKind: showKind, hideNamespace: hideNamespace,
			noHeaders: o.options.noHeaders, colors: o.options.colors,
		}
	}
	var node *treeNode
	var err error
	if view.tree != nil {
		node, err = view.tree.render(ctx, obj, event, o.reader, showKind)
	} else {
		node, err = view.renderNode(ctx, obj, event, o.reader)
	}
	// A non-query listing streams independent root objects. Subsequent roots
	// can reuse API lookups and metric expressions without retaining these rows.
	if o.reader != nil && len(o.reader.VirtualRows) > 0 && o.reader.VirtualRows[obj] == nil {
		o.reader.ReleaseVirtualRows()
	}
	if err != nil {
		return err
	}
	node.appendRows(&o.rows)
	o.metrics = append(o.metrics, node.metrics...)
	if len(o.rows) >= rowBatchSize {
		return o.flush(ctx)
	}
	return nil
}

func (o *tableOutput) flush(ctx context.Context) error {
	if len(o.rows) == 0 {
		return nil
	}
	if len(o.metrics) > 0 {
		cells := o.metrics
		o.metrics = nil
		if err := o.reader.metrics.fill(ctx, cells); err != nil {
			o.rows = nil
			return err
		}
	}
	err := o.printer.write(o.out, o.rows)
	clear(o.rows)
	o.rows = o.rows[:0]
	return err
}

type tablePrinter struct {
	allColumns    bool // SQL projections have an explicit column layout
	colors        map[string]string
	headers       []string
	widths        []int
	showKind      bool
	hideNamespace bool
	noHeaders     bool
	showEvent     bool
	firstKind     string
	mixed         bool
}

func (p *tablePrinter) visible(i int) bool {
	if p.allColumns {
		return true
	}
	switch i {
	case eventColumn:
		return p.showEvent
	case kindColumn:
		return p.showKind || p.mixed
	case namespaceColumn:
		return !p.hideNamespace
	default:
		return true
	}
}

func (p *tablePrinter) write(w io.Writer, rows []tableRow) error {
	newLayout := p.widths == nil
	if newLayout {
		p.widths = make([]int, len(p.headers))
		for i, header := range p.headers {
			p.widths[i] = uniseg.StringWidth(header)
		}
		if !p.allColumns && len(rows) > 0 {
			p.firstKind = rows[0][kindColumn].value
		}
	}
	for _, row := range rows {
		if !p.allColumns {
			if !p.showEvent && row[eventColumn].value != "" {
				p.showEvent, newLayout = true, true
			}
			if !p.mixed && !p.showKind && row[kindColumn].value != "" && row[kindColumn].value != p.firstKind {
				p.mixed, newLayout = true, true
			}
		}
		for i, cell := range row {
			last := i == len(row)-1
			// An untyped last column needs no padding. Track typed values even
			// when left-aligned so subsequent rows can share their right edge.
			if last && cell.alignment == text.AlignDefault {
				continue
			}
			if width := uniseg.StringWidth(cell.value); width > p.widths[i] {
				p.widths[i] = width
				newLayout = newLayout || p.visible(i) && (!last || cell.alignment != text.AlignLeft)
			}
		}
	}
	if newLayout && !p.noHeaders {
		header := make(tableRow, len(p.headers))
		for i, title := range p.headers {
			header[i].value = title
		}
		if err := p.writeRow(w, header); err != nil {
			return err
		}
	}
	for _, row := range rows {
		if err := p.writeRow(w, row); err != nil {
			return err
		}
	}
	return nil
}

func (p *tablePrinter) writeRow(w io.Writer, row tableRow) error {
	last := len(row) - 1
	for last >= 0 && (row[last].value == "" || !p.visible(last)) {
		last--
	}
	var line strings.Builder
	for i := 0; i <= last; i++ {
		if !p.visible(i) {
			continue
		}
		cell := row[i]
		value := cell.value
		if cell.category != "" && p.colors != nil {
			escape, ok := p.colors[cell.category]
			if !ok {
				return fmt.Errorf("column %s: render selected an unknown color category", p.headers[i])
			}
			if escape != "" && value != "" {
				value = escape + value + "\x1b[0m"
			}
		}
		if i == last && (cell.alignment == text.AlignDefault || cell.alignment == text.AlignLeft) {
			line.WriteString(value)
			break
		}
		padding := p.widths[i] - uniseg.StringWidth(cell.value)
		leading := 0
		switch cell.alignment {
		case text.AlignRight:
			leading = padding
		case text.AlignCenter:
			leading = (padding + 1) / 2
		}
		line.WriteString(strings.Repeat(" ", leading))
		line.WriteString(value)
		if i < last {
			line.WriteString(strings.Repeat(" ", padding-leading+2))
		}
	}
	line.WriteByte('\n')
	_, err := io.WriteString(w, line.String())
	return err
}
