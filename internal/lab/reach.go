package lab

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	skipsMySQL   = 80001
	skipsMariaDB = 100600
)

// Reach is how much of its tables a write keeps locked.
type Reach struct {
	// Shares is the part of the rows of each table that others cannot lock any more, from 0 to 1.
	Shares map[sqltext.Name]float64
	// Triggers says that more happens than the statement tells.
	Triggers bool
	Refused  error
}

// Reach runs a write in a transaction, looks at the rows that are locked, and takes it back.
func (l *Lab) Reach(ctx context.Context, statement string, tables []sqltext.Name) (Reach, error) {
	reach := Reach{Shares: map[sqltext.Name]float64{}}

	if err := each(ctx, l.mover, "START TRANSACTION"); err != nil {
		return reach, err
	}

	defer func() { _ = each(context.WithoutCancel(ctx), l.mover, "ROLLBACK") }() //nolint:errcheck // the tables are thrown away next

	if _, err := l.mover.ExecContext(ctx, statement); err != nil {
		reach.Refused = err

		return reach, ctx.Err() //nolint:wrapcheck // the caller knows its own context
	}

	for _, table := range tables {
		share, err := l.locked(ctx, table)
		if err != nil {
			return reach, err
		}

		reach.Shares[table] = share

		triggers, err := l.strings(ctx, "SELECT trigger_name FROM information_schema.triggers WHERE event_object_schema = ? AND event_object_table = ?",
			table.Schema, table.Table)
		if err != nil {
			return reach, err
		}

		reach.Triggers = reach.Triggers || len(triggers) > 0
	}

	return reach, nil
}

// locked returns the part of the rows that another session cannot lock.
func (l *Lab) locked(ctx context.Context, table sqltext.Name) (float64, error) {
	var total, held float64

	if err := l.pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table.String()).Scan(&total); err != nil {
		return 0, fmt.Errorf("count %s: %w", table, err)
	}

	if total == 0 {
		return 0, nil
	}

	skips := l.Dialect.Version >= skipsMySQL
	if l.Dialect.MariaDB {
		skips = l.Dialect.Version >= skipsMariaDB
	}

	if skips {
		session, err := l.session(ctx, l.Schema)
		if err != nil {
			return 0, err
		}

		defer session.Close() //nolint:errcheck // the session has nothing left to lose

		var free float64

		err = session.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM "+table.String()+" FOR UPDATE SKIP LOCKED) free").Scan(&free)
		if err != nil {
			return 0, fmt.Errorf("look at the locks of %s: %w", table, err)
		}

		return (total - free) / total, nil
	}

	err := l.pool.QueryRowContext(ctx, "SELECT COALESCE(MAX(trx_rows_locked), 0) FROM information_schema.innodb_trx WHERE trx_mysql_thread_id = ?", l.movers).
		Scan(&held)
	if err != nil {
		return 0, fmt.Errorf("look at the locks of %s: %w", table, err)
	}

	return min(1, held/total), nil
}

// Single reports whether these columns with one value each can only be one row.
func (s *Shape) Single(columns []string) bool {
	return slices.ContainsFunc(s.indexes, func(i index) bool {
		return !slices.ContainsFunc(i.parts, func(part string) bool {
			return !slices.ContainsFunc(columns, func(c string) bool { return strings.EqualFold(c, part) })
		})
	})
}
