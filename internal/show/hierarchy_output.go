package show

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"slices"
	"strconv"

	"github.com/krizi/kubectl-orm/internal/ormquery"
)

func writeHierarchy(h *ormquery.Hierarchy, ctx context.Context, w io.Writer, rows *sql.Rows, names []string, terminal *terminalResult, empty string) error {
	visible := len(names) - 2*len(h.Levels)
	if len(h.Columns) > 0 && len(h.Columns) != visible {
		return writeORMRows(w, rows, names[:visible], len(names), terminal, empty)
	}
	columns := h.Columns
	headers := []string{"RESOURCE"}
	if terminal != nil {
		// Selecting a public column preserves its entity/owner placement,
		// even when the terminal layout reorders the SQL projection.
		columns = make([]ormquery.Column, len(terminal.columns))
		for i, col := range terminal.columns {
			index := terminal.inputs[col.Field]
			if len(h.Columns) == 0 {
				columns[i] = ormquery.Column{Level: index} // default projection: one entity label per alias
			} else {
				columns[i] = h.Columns[index]
			}
		}
		headers = append(headers, terminal.headers...)
	} else if len(columns) > 0 {
		headers = append(headers, names[:visible]...)
	}
	forest := &treeNode{row: make(tableRow, len(headers))}
	type branch struct {
		parent *treeNode
		level  int
		key    string
	}
	nodes := map[branch]*treeNode{}
	roles := map[*treeNode]int{}
	child := func(parent *treeNode, level int, key, label string) *treeNode {
		b := branch{parent, level, key}
		if n := nodes[b]; n != nil {
			return n
		}
		n := parent.appendLabel(label)
		n.row[0].value = label
		nodes[b] = n
		roles[n] = level
		return n
	}
	for rows.Next() {
		values, err := ormRowValues(rows, len(names))
		if err != nil {
			return err
		}
		cells, err := terminal.cells(values[:visible])
		if err != nil {
			return err
		}
		rowNodes := make([]*treeNode, len(h.Levels))
		backings := make([]*treeNode, len(h.Levels))
		for _, i := range h.Order {
			key, label := values[visible+2*i], values[visible+2*i+1]
			level := h.Levels[i]
			parent := forest
			if p := level.Parent; p >= 0 && values[visible+2*p] != nil {
				parent = rowNodes[p]
				if level.Relation != "" {
					name := level.Relation
					var absent string
					if key == nil {
						absent = level.AbsentTargets[fmt.Sprint(values[visible+2*p])]
						if absent == "" {
							note := level.EmptyRole
							if note == "" {
								note = "no match"
							}
							name += " (" + note + ")"
						}
					}
					parent = child(parent, i, "", name)
					if absent != "" {
						child(parent, i, "", ormCell(absent))
					}
					if level.ToOne {
						// Display the single reference before alternative targets.
						roles[parent] = i - len(h.Levels)
					}
					// An empty role can still carry a projected reference name.
					rowNodes[i] = parent
				}
			}
			if key == nil { // unmatched side of a LEFT JOIN
				continue
			}
			id := fmt.Sprint(key)
			if parent == forest {
				for _, p := range h.Owners[id] {
					parent = child(parent, -1, p.Key, p.Label)
					backings[i] = parent
				}
			}
			text := ormCell(label)
			if level.CollectionType != "" {
				k := id
				if level.CollectionType == "map" {
					k = strconv.Quote(k)
				}
				descriptor := level.Property + "[" + k + "]"
				if len(columns) == 0 {
					descriptor += " = " + text
				}
				text = descriptor
			} else if level.Qualify {
				text += " [" + level.Alias + "]"
			}
			rowNodes[i] = child(parent, i, id, text)
		}
		for j, col := range columns {
			i := col.Level
			// The SQL source of an unmatched outer join still has a row. Show
			// NULL or its selected fallback there without inventing a child.
			for rowNodes[i] == nil {
				i = h.Levels[i].Source
			}
			n := rowNodes[i]
			if col.OnOwner && backings[col.Level] != nil {
				n = backings[col.Level]
			}
			n.row[j+1] = cells[j]
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(forest.children) == 0 && empty != "" {
		_, err := fmt.Fprintln(w, empty)
		return err
	}
	// Keep siblings from each named join together in query order. SQL order
	// determines the order of entities within a branch and of the roots.
	if len(h.Levels) > 2 {
		for _, n := range nodes {
			slices.SortStableFunc(n.children, func(a, b *treeNode) int { return roles[a] - roles[b] })
		}
	}
	var rendered []tableRow
	for _, root := range forest.children {
		if err := ctx.Err(); err != nil {
			return err
		}
		root.appendRowsAt(&rendered, 0)
	}
	printer := tablePrinter{headers: headers, allColumns: true}
	return printer.write(w, rendered)
}
