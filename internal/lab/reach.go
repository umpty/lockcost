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

	defer func() {
		_ = each(context.WithoutCancel(ctx), l.mover, "ROLLBACK") //nolint:errcheck // the tables are thrown away next
		_ = l.seal(context.WithoutCancel(ctx))                    //nolint:errcheck // what is not noted is taken for that of somebody else
	}()

	var err error
	if reach.Indexed, err = l.indexed(ctx, statement); err != nil {
		reach.Refused = err

		return reach, ctx.Err() //nolint:wrapcheck // the caller knows its own context
	}

	_, err = l.mover.ExecContext(ctx, statement)
	if err != nil {
		reach.Refused = err

		return reach, ctx.Err() //nolint:wrapcheck // the caller knows its own context
	}

	for _, table := range tables {
		share, err := l.locked(ctx, table)
		if err != nil {
			return reach, err
		}

		reach.Shares[table] = share
	}

	return reach, nil
}

// indexed asks the server whether it sees an index that could find the rows.
func (l *Lab) indexed(ctx context.Context, statement string) (bool, error) {
	explain := "EXPLAIN "
	if !l.Dialect.MariaDB {
		// Since version 9 the usual form is a tree, which does not list the indexes.
		explain += "FORMAT=TRADITIONAL "
	}

	rows, err := l.mover.QueryContext(ctx, explain+statement)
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

		// An answer in another form says nothing, and then an index is possible.
		found = found || at < 0 || values[at].String != ""
	}

	return found, rows.Err() //nolint:wrapcheck // the server says what is wrong with the statement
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

	indexes, err := l.strings(ctx, `SELECT DISTINCT index_name FROM information_schema.statistics
		WHERE table_schema = ? AND table_name = ? AND index_type = 'BTREE' ORDER BY index_name`, table.Schema, table.Table)
	if err != nil {
		return 0, err
	}

	if skips {
		return l.mostLocked(ctx, table, indexes, total)
	}

	err = l.pool.QueryRowContext(ctx, "SELECT COALESCE(MAX(trx_rows_locked), 0) FROM information_schema.innodb_trx WHERE trx_mysql_thread_id = ?", l.movers).
		Scan(&held)
	if err != nil {
		return 0, fmt.Errorf("look at the locks of %s: %w", table, err)
	}

	// These versions only count the locks of all tables together.
	free, err := l.untouched(ctx, table, indexes)
	if err != nil || free {
		return 0, err
	}

	return min(1, held/total), nil
}

// scans are the ways to go through a table. A statement that reads one index locks nothing in the others.
func scans(table sqltext.Name, indexes []string) []string {
	ways := make([]string, 0, len(indexes)+1)
	ways = append(ways, table.String())

	for _, index := range indexes {
		ways = append(ways, table.String()+" FORCE INDEX ("+sqltext.Quote(index)+")")
	}

	return ways
}

// mostLocked returns the largest part of the rows that is locked in one of the indexes.
func (l *Lab) mostLocked(ctx context.Context, table sqltext.Name, indexes []string, total float64) (float64, error) {
	session, err := l.session(ctx, l.Schema)
	if err != nil {
		return 0, err
	}

	defer session.Close() //nolint:errcheck // the session has nothing left to lose

	most, err := l.recorded(ctx, table, total)
	if err != nil {
		return 0, err
	}

	for _, scan := range scans(table, indexes) {
		var free float64

		err := session.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM "+scan+" FOR UPDATE SKIP LOCKED) free").Scan(&free)
		if err != nil {
			return 0, fmt.Errorf("look at the locks of %s: %w", table, err)
		}

		most = max(most, (total-free)/total)
	}

	return most, nil
}

// recorded returns the same from what MySQL itself says about its locks. MariaDB has no such list.
func (l *Lab) recorded(ctx context.Context, table sqltext.Name, total float64) (float64, error) {
	if l.Dialect.MariaDB {
		return 0, nil
	}

	var most float64

	err := l.pool.QueryRowContext(ctx, `SELECT COALESCE(MAX(locks), 0) FROM (
		SELECT COUNT(DISTINCT held.lock_data) AS locks FROM performance_schema.data_locks held
		JOIN performance_schema.threads mover ON mover.thread_id = held.thread_id
		WHERE mover.processlist_id = ? AND held.object_schema = ? AND held.object_name = ? AND held.lock_type = 'RECORD'
		AND held.lock_data <> 'supremum pseudo-record' GROUP BY held.index_name) found`, l.movers, table.Schema, table.Table).Scan(&most)
	if err != nil {
		return 0, fmt.Errorf("look at the locks of %s: %w", table, err)
	}

	return min(1, most/total), nil
}

// untouched reports whether another session can lock every row.
func (l *Lab) untouched(ctx context.Context, table sqltext.Name, indexes []string) (bool, error) {
	session, err := l.session(ctx, l.Schema)
	if err != nil {
		return false, err
	}

	defer session.Close() //nolint:errcheck // the session has nothing left to lose

	err = each(ctx, session, "SET SESSION innodb_lock_wait_timeout = 1")
	if err != nil {
		return false, err
	}

	for _, scan := range scans(table, indexes) {
		err = touch(ctx, session, "SELECT 1 FROM "+scan+" FOR UPDATE")
		if said, ok := errors.AsType[*mysql.MySQLError](err); ok && said.Number == waitedLong {
			return false, each(ctx, session, "ROLLBACK", "SET SESSION innodb_lock_wait_timeout = DEFAULT")
		}

		if err != nil {
			return false, err
		}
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
