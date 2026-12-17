package show

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/krizi/kubectl-orm/internal/ormquery"
)

func (s *ormSnapshot) queryRows(ctx context.Context, query ormquery.Query, w io.Writer, explain, group bool, layout *viewTerminal) error {
	return s.queries().Read(ctx, query, ormquery.Options{Explain: explain, Hierarchy: group && !layout.hasTemplates(), Compact: layout != nil}, func(result ormquery.Result) error {
		tree, rows, cols := result.Hierarchy, result.Rows, result.Columns
		if explain && w != io.Discard {
			format := "rows"
			if tree != nil && len(tree.Levels) > 0 {
				format = "tree"
			}
			if _, err := fmt.Fprintf(w, "ORM plan\n%sOUTPUT %s\n\nSQLite query plan\n", result.Plan, format); err != nil {
				return err
			}
		}
		width := len(cols)
		if !explain && tree != nil {
			width -= 2 * len(tree.Levels)
		}
		var terminal *terminalResult
		var empty string
		if !explain && layout != nil {
			var err error
			terminal, err = layout.bind(cols[:width], s.catalog.units)
			if err != nil {
				return err
			}
			empty = layout.Empty
			if result.Incomplete {
				empty = "No readable rows in scope."
			}
		}
		if !explain && tree != nil && len(tree.Levels) > 0 {
			return writeHierarchy(tree, ctx, w, rows, cols, terminal, empty)
		}
		return writeORMRows(w, rows, cols, len(cols), terminal, empty)
	})
}

func writeORMRows(w io.Writer, rows *sql.Rows, cols []string, width int, terminal *terminalResult, empty string) error {
	hasRow := rows.Next()
	if !hasRow && empty != "" {
		if err := rows.Err(); err != nil {
			return err
		}
		_, err := fmt.Fprintln(w, empty)
		return err
	}
	var rendered []tableRow
	var raw *tabwriter.Writer
	if terminal == nil {
		raw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		if _, err := fmt.Fprintln(raw, strings.Join(cols, "\t")); err != nil {
			return err
		}
	}
	for ; hasRow; hasRow = rows.Next() {
		values, err := ormRowValues(rows, width)
		if err != nil {
			return err
		}
		if terminal != nil {
			cells, err := terminal.cells(values[:len(cols)])
			if err != nil {
				return err
			}
			rendered = append(rendered, cells)
			continue
		}
		text := make([]string, len(cols))
		for i := range text {
			text[i] = ormCell(values[i])
		}
		if _, err := fmt.Fprintln(raw, strings.Join(text, "\t")); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if terminal != nil {
		printer := tablePrinter{allColumns: true, headers: terminal.headers}
		return printer.write(w, rendered)
	}
	return raw.Flush()
}

func ormRowValues(rows *sql.Rows, width int) ([]any, error) {
	values := make([]any, width)
	ptr := make([]any, width)
	for i := range values {
		ptr[i] = &values[i]
	}
	err := rows.Scan(ptr...)
	return values, err
}

var ormCellEscapes = strings.NewReplacer("\n", `\n`, "\r", `\r`, "\t", `\t`)

func ormCell(v any) string {
	if v == nil {
		return "<none>"
	}
	return ormCellEscapes.Replace(ormValueText(v))
}

func ormValueText(v any) string {
	if instant, ok := v.(time.Time); ok {
		return instant.Format(time.RFC3339Nano)
	}
	return fmt.Sprint(v)
}
