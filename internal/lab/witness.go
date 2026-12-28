package lab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	noTable     = 1146
	mostParents = 4
	longestRest = 20 * time.Millisecond
)

// witness is what a session does over and over next to a statement.
type witness struct {
	steps []string
	// removes are rows that others refer to. They are deleted and put back, because only then a server looks for those others.
	removes []removal
}

type removal struct {
	query string
	value any
}

// reader reads a row.
func reader(table sqltext.Name) *witness {
	return &witness{steps: []string{everything(table) + " LIMIT 1"}}
}

// writer locks a row, and does each kind of change that a trigger or a key can carry on to another table.
func (l *Lab) writer(ctx context.Context, session *sql.Conn, table sqltext.Name, others []sqltext.Name) (*witness, error) {
	made := &witness{steps: []string{everything(table) + " LIMIT 1 FOR UPDATE"}}

	changes, err := l.changes(ctx, table)
	if err != nil {
		return nil, err
	}

	// A change that does not work now is no witness later.
	for _, change := range changes {
		if touch(ctx, session, change) == nil {
			made.steps = append(made.steps, change)
		}
	}

	made.removes, err = l.removals(ctx, table, others)

	return made, err
}

// changes are writes of all kinds that find no row. The server locks every table that they could reach anyway.
func (l *Lab) changes(ctx context.Context, table sqltext.Name) ([]string, error) {
	names, err := l.strings(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema = ? AND table_name = ?
		AND (extra NOT LIKE '%GENERATED%' OR extra LIKE '%DEFAULT_GENERATED%') ORDER BY ordinal_position`, table.Schema, table.Table)
	if err != nil || len(names) == 0 {
		return nil, err
	}

	columns, sets := make([]string, 0, len(names)), make([]string, 0, len(names))
	for _, name := range names {
		columns, sets = append(columns, sqltext.Quote(name)), append(sets, sqltext.Quote(name)+" = "+sqltext.Quote(name))
	}

	listed := strings.Join(columns, ", ")

	return []string{
		"DELETE FROM " + table.String() + " WHERE 1 = 0",
		"UPDATE " + table.String() + " SET " + strings.Join(sets, ", ") + " WHERE 1 = 0",
		"INSERT INTO " + table.String() + " (" + listed + ") SELECT " + listed + " FROM " + table.String() + " WHERE 1 = 0",
	}, nil
}

// removals finds rows of a table that rows of these others refer to, those with the fewest first.
func (l *Lab) removals(ctx context.Context, table sqltext.Name, others []sqltext.Name) ([]removal, error) {
	// What a trigger does with a deleted row nobody can tell.
	triggers, err := l.Triggers(ctx, table, false, false, true)
	if err != nil || len(triggers) > 0 {
		return nil, err
	}

	var found []removal

	for _, child := range others {
		if len(found) == mostParents {
			break
		}

		column, parent, err := l.link(ctx, child, table)
		if err != nil {
			return nil, err
		}

		if column == "" {
			continue
		}

		made := removal{query: "DELETE FROM " + table.String() + " WHERE " + sqltext.Quote(parent) + " = ?"}

		var times int64

		quoted := sqltext.Quote(column)

		err = l.pool.QueryRowContext(ctx, "SELECT "+quoted+", COUNT(*) FROM "+child.String()+" WHERE "+quoted+" IS NOT NULL GROUP BY "+quoted+" ORDER BY COUNT(*) LIMIT 1").
			Scan(&made.value, &times)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("look for the rows of %s: %w", child, err)
		}

		found = append(found, made)
	}

	return found, nil
}

// link returns the first column of a foreign key and the one that it refers to, or nothing.
func (l *Lab) link(ctx context.Context, child, parent sqltext.Name) (column, refers string, err error) {
	err = l.pool.QueryRowContext(ctx, `SELECT column_name, referenced_column_name FROM information_schema.key_column_usage
		WHERE table_schema = ? AND table_name = ? AND referenced_table_schema = ? AND referenced_table_name = ? ORDER BY constraint_name, ordinal_position LIMIT 1`,
		child.Schema, child.Table, parent.Schema, parent.Table).Scan(&column, &refers)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}

	if err != nil {
		return "", "", fmt.Errorf("read the keys of %s: %w", child, err)
	}

	return column, refers, nil
}

// act does everything once. It says whether the server gave up on a wait, which is a wait that did not end.
func (w *witness) act(ctx context.Context, session *sql.Conn) (gaveUp bool, err error) {
	for _, step := range w.steps {
		err = touch(ctx, session, step)
		if err != nil && !passes(err) {
			return gaveUp, err
		}

		gaveUp = gaveUp || given(err)
	}

	for _, row := range w.removes {
		given, err := remove(ctx, session, row)
		if err != nil {
			return gaveUp, err
		}

		gaveUp = gaveUp || given
	}

	return gaveUp, nil
}

// remove deletes a row that others refer to, and puts it back. That they refer to it is a good answer: the server looked.
func remove(ctx context.Context, session *sql.Conn, row removal) (gaveUp bool, err error) {
	err = each(ctx, session, "START TRANSACTION")
	if err != nil {
		return false, err
	}

	_, err = session.ExecContext(ctx, row.query, row.value)
	if rolled := each(ctx, session, "ROLLBACK"); rolled != nil {
		return false, rolled
	}

	if gone(err) {
		return false, err //nolint:wrapcheck // only whether there is one matters
	}

	return given(err), nil
}

// given reports whether the server stopped waiting for a lock.
func given(err error) bool {
	said, ok := errors.AsType[*mysql.MySQLError](err)

	return ok && said.Number == waitedLong
}

// passes reports whether an error is about this moment and not about the table.
func passes(err error) bool {
	const deadlock = 1213

	said, ok := errors.AsType[*mysql.MySQLError](err)

	return ok && slices.Contains([]uint16{deadlock, waitedLong}, said.Number)
}

func gone(err error) bool {
	said, ok := errors.AsType[*mysql.MySQLError](err)

	return err != nil && (!ok || said.Number == noTable)
}
