package ormquery

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
	_ "github.com/ncruces/go-sqlite3/driver"
)

// Engine executes queries against one mapped snapshot. View resolves a saved query in the active catalog.
type Engine struct {
	Snapshot *orm.Snapshot
	View     func(string) (string, error)
}

// Options controls the execution plan and optional hierarchy columns.
type Options struct{ Explain, Hierarchy, Compact bool }

// Result is valid for the duration of the Read callback.
type Result struct {
	Rows       *sql.Rows
	Columns    []string
	Hierarchy  *Hierarchy
	Plan       string
	Incomplete bool
}

func (s *Engine) Columns(ctx context.Context, query Query) ([]string, error) {
	var columns []string
	err := s.Read(ctx, query, Options{}, func(r Result) error {
		columns = r.Columns
		return nil
	})
	return columns, err
}

func (s *Engine) Read(ctx context.Context, query Query, opts Options, visit func(Result) error) error {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r := execution{Snapshot: s.Snapshot, view: s.View, tx: tx, visiting: make(map[string]bool)}
	if opts.Explain {
		r.plan = new(strings.Builder)
	}
	var tree *Hierarchy
	// A field column belongs to its SQL entity even when its unit changes.
	// A template can combine fields from several entities in the same row.
	if opts.Hierarchy {
		tree = &Hierarchy{compact: opts.Compact}
	}
	stmt, err := r.compile(ctx, query, tree)
	if err != nil {
		return err
	}
	if opts.Explain {
		stmt = "EXPLAIN QUERY PLAN " + stmt
	}
	rows, err := tx.QueryContext(ctx, stmt)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	result := Result{Rows: rows, Columns: cols, Hierarchy: tree, Incomplete: len(r.incomplete) != 0}
	if r.plan != nil {
		result.Plan = r.plan.String()
	}
	if err := visit(result); err != nil {
		return err
	}
	if len(r.incomplete) != 0 {
		return &IncompleteSecretReferences{reasons: slices.Sorted(maps.Keys(r.incomplete))}
	}
	return nil
}
