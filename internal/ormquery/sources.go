package ormquery

import (
	"context"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
)

func (r *execution) skipped(reason string) {
	if r.incomplete == nil {
		r.incomplete = make(map[string]bool)
	}
	r.incomplete[reason] = true
}

type IncompleteSecretReferences struct{ reasons []string }

func (e *IncompleteSecretReferences) Error() string {
	return "incomplete Secret references: " + strings.Join(e.reasons, ", ")
}

// This relation contains only the identities and diagnostics needed to inspect
// a reference. The contents of Secrets never enter the SQL table.
func (r *execution) secretReferenceTable(ctx context.Context, table string) error {
	_, err := r.tx.ExecContext(ctx, "CREATE TABLE "+table+
		"(namespace TEXT, sourceKind TEXT, source TEXT, relation TEXT, field TEXT, secretNamespace TEXT, secret TEXT, key TEXT, status TEXT, origin TEXT, detail TEXT, file TEXT)")
	if err != nil {
		return err
	}
	insert, err := r.tx.PrepareContext(ctx, "INSERT INTO "+table+" VALUES(?,?,?,?,?,?,?,NULLIF(?,''),?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''))")
	if err != nil {
		return err
	}
	defer insert.Close()
	return r.VisitSecretReferences(ctx, r.skipped, func(ref orm.SecretReference) error {
		_, err := insert.ExecContext(ctx, ref.Namespace, ref.SourceKind, ref.Source, ref.Relation, ref.Field, ref.SecretNamespace, ref.Secret, ref.Key, ref.Status, ref.Origin, ref.Detail, ref.File)
		return err
	})
}
