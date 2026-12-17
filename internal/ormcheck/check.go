// Package ormcheck reports mapped reference findings and determines the CI result.
package ormcheck

import (
	"bufio"
	"context"
	"fmt"
	"io"

	"github.com/krizi/kubectl-orm/internal/orm"
)

// Run writes findings as they are discovered, including those preceding an input error.
func Run(ctx context.Context, snapshot *orm.Snapshot, dst io.Writer) error {
	out := bufio.NewWriter(dst)
	broken, unchecked := 0, 0
	err := snapshot.ValidateReferences(ctx, func(f orm.ReferenceFinding) {
		if f.Target != "" {
			fmt.Fprintf(out, "%s %s %s --%s--> %s %s %s\n", f.Status, f.File, f.Source, f.Relation, f.Target, f.Field, f.Detail)
		} else {
			fmt.Fprintf(out, "%s %s\n", f.Status, f.Detail)
		}
		switch f.Status {
		case "UNCHECKED":
			unchecked++
		case "MISSING", "INVALID", "MISSING KEY":
			broken++
		}
	})
	if err != nil {
		_ = out.Flush()
		return err
	}
	fmt.Fprintf(out, "Checked references: %d broken, %d unchecked\n", broken, unchecked)
	if err := out.Flush(); err != nil {
		return err
	}
	if unchecked > 0 {
		return fmt.Errorf("%d required checks could not be evaluated", unchecked)
	}
	if broken > 0 {
		return orm.ErrBrokenReferences
	}
	return nil
}
