package lab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	skipsMySQL   = 80001
	skipsMariaDB = 100600
	waitedLong   = 1205
)

// Reach is how much of its tables a write keeps locked.
type Reach struct {
	// Shares is the part of the rows of each table that others cannot lock any more, from 0 to 1.
	Shares map[sqltext.Name]float64
	// Indexed says that an index could find the rows, so that the values in production decide how many it reads.
	Indexed bool
	Refused error
}

// Reach runs a write in a transaction, looks at the rows that are locked, and takes it back.
func (l *Lab) Reach(ctx context.Context, statement string, tables []sqltext.Name) (Reach, error) {
	reach := Reach{Shares: map[sqltext.Name]float64{}}

	if _, err := l.permit(ctx, statement); err != nil {
		return reach, err
	}

	if err := each(ctx, l.mover, "START TRANSACTION"); err != nil {
		return reach, err
	}

	defer func() { _ = each(context.WithoutCancel(ctx), l.mover, "ROLLBACK") }() //nolint:errcheck // the tables are thrown away next

	var err error
	if reach.Indexed, err = l.indexed(ctx, statement); err != nil {
		reach.Refused = err

		return reach, ctx.Err() //nolint:wrapcheck // the caller knows its own context
	}

	if _, err := l.mover.ExecContext(ctx, statement); err != nil {
		reach.Refused = err

		return reach, ctx.Err() //nolint:wrapcheck // the caller knows its own context
	}

	for _, table := range tables {
		share, err := l.locked(ctx, table, len(tables) > 1)
		if err != nil {
			return reach, err
		}

		reach.Shares[table] = share
	}

	return reach, nil
}

// indexed asks the server whether it sees an index that could find the rows.
func (l *Lab) indexed(ctx context.Context, statement string) (bool, error) {
	rows, err := l.mover.QueryContext(ctx, "EXPLAIN "+statement)
	if err != nil {
		return false, err //nolint:wrapcheck // the server says what is wrong with the statement
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	columns, err := rows.Columns()
	if err != nil {
		return false, err //nolint:wrapcheck // it cannot fail while the rows are open
	}

	at := slices.Index(columns, "possible_keys")
	values, into := make([]sql.NullString, len(columns)), make([]any, len(columns))

	for i := range values {
		into[i] = &values[i]
	}

	found := false

	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return false, err //nolint:wrapcheck // text takes any value
		}

		found = found || at >= 0 && values[at].String != ""
	}

	return found, rows.Err() //nolint:wrapcheck // the server says what is wrong with the statement
}

// locked returns the part of the rows that another session cannot lock.
func (l *Lab) locked(ctx context.Context, table sqltext.Name, several bool) (float64, error) {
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

	// These versions only count the locks of all tables together.
	if several {
		free, err := l.untouched(ctx, table)
		if err != nil || free {
			return 0, err
		}
	}

	return min(1, held/total), nil
}

// untouched reports whether another session can lock every row.
func (l *Lab) untouched(ctx context.Context, table sqltext.Name) (bool, error) {
	session, err := l.session(ctx, l.Schema)
	if err != nil {
		return false, err
	}

	defer session.Close() //nolint:errcheck // the session has nothing left to lose

	if err := each(ctx, session, "SET SESSION innodb_lock_wait_timeout = 1"); err != nil {
		return false, err
	}

	err = touch(ctx, session, "SELECT 1 FROM "+table.String()+" FOR UPDATE")
	if said, ok := errors.AsType[*mysql.MySQLError](err); ok && said.Number == waitedLong {
		return false, each(ctx, session, "ROLLBACK", "SET SESSION innodb_lock_wait_timeout = DEFAULT")
	}

	if err != nil {
		return false, err
	}

	return true, each(ctx, session, "SET SESSION innodb_lock_wait_timeout = DEFAULT")
}

// Single reports whether these columns with one value each can only be one row.
func (s *Shape) Single(columns []string) bool {
	return slices.ContainsFunc(s.indexes, func(i index) bool {
		return !slices.ContainsFunc(i.parts, func(part string) bool {
			return !slices.ContainsFunc(columns, func(c string) bool { return strings.EqualFold(c, part) })
		})
	})
}
