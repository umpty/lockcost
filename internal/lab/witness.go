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
	// edits change rows that others refer to and leave their keys alone. That has a session of its own, because a change of
	// the other table can keep it waiting for as long as the server lets it, while the server keeps that table open for it.
	edits []removal
}

type removal struct {
	query string
	// column is the one that others refer to, quoted.
	column string
	value  any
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
	if err != nil {
		return nil, err
	}

	for _, row := range made.removes {
		query, err := l.edit(ctx, table, row.column)
		if err != nil {
			return nil, err
		}

		if query != "" {
			made.edits = append(made.edits, removal{query: query, value: row.value})
		}
	}

	return made, nil
}

// writable lists the columns that a statement can give a value, quoted.
func (l *Lab) writable(ctx context.Context, table sqltext.Name) ([]string, error) {
	names, err := l.strings(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema = ? AND table_name = ?
		AND (extra NOT LIKE '%GENERATED%' OR extra LIKE '%DEFAULT_GENERATED%') ORDER BY ordinal_position`, table.Schema, table.Table)
	for i, name := range names {
		names[i] = sqltext.Quote(name)
	}

	return names, err
}

// edit changes a row as a program does: it leaves the column that others refer to alone, which the server locks less for.
// It is empty when there is no other column.
func (l *Lab) edit(ctx context.Context, table sqltext.Name, refers string) (string, error) {
	columns, err := l.writable(ctx, table)
	if err != nil {
		return "", err
	}

	var sets []string

	for _, column := range columns {
		if column != refers {
			sets = append(sets, column+" = "+column)
		}
	}

	if len(sets) == 0 {
		return "", nil
	}

	return "UPDATE " + table.String() + " SET " + strings.Join(sets, ", ") + " WHERE " + refers + " = ?", nil
}

// changes are writes of all kinds that find no row. The server locks every table that they could reach anyway.
func (l *Lab) changes(ctx context.Context, table sqltext.Name) ([]string, error) {
	columns, err := l.writable(ctx, table)
	if err != nil || len(columns) == 0 {
		return nil, err
	}

	sets := make([]string, 0, len(columns))
	for _, column := range columns {
		sets = append(sets, column+" = "+column)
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

		made := removal{query: "DELETE FROM " + table.String() + " WHERE " + sqltext.Quote(parent) + " = ?", column: sqltext.Quote(parent)}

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

// act does everything once.
func (w *witness) act(ctx context.Context, session *sql.Conn) error {
	for _, step := range w.steps {
		if err := touch(ctx, session, step); err != nil && !passes(err) {
			return err
		}
	}

	for _, row := range w.removes {
		if err := each(ctx, session, "START TRANSACTION"); err != nil {
			return err
		}

		_, err := session.ExecContext(ctx, row.query, row.value)

		// That others refer to the row is a good answer: the server looked.
		if rolled := each(ctx, session, "ROLLBACK"); rolled != nil {
			return rolled
		}

		if gone(err) {
			return err //nolint:wrapcheck // only whether there is one matters
		}
	}

	return nil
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
