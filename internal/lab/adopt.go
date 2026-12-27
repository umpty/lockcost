package lab

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/umpty/lockcost/internal/sqltext"
)

// Adopt gives the session that migrates the settings of production, and returns those that decide about locks and
// could not be had. It asks the server what is in force instead of trusting that a setting was taken.
func (l *Lab) Adopt(ctx context.Context, settings map[string]string) ([]string, error) {
	// The rest is about the speed or about databases that a migration makes.
	decide := []string{
		"alter_algorithm", "explicit_defaults_for_timestamp", "foreign_key_checks", "innodb_autoinc_lock_mode", "innodb_default_row_format",
		"innodb_file_per_table", "innodb_instant_alter_column_allowed", "innodb_page_size", "innodb_strict_mode",
		"lower_case_table_names", "old_alter_table", "old_mode", "sql_mode", "transaction_isolation",
	}

	var different []string

	for _, name := range decide {
		wanted, known := settings[name]
		if !known {
			continue
		}

		set := "SET SESSION " + name + " = '" + strings.ReplaceAll(wanted, "'", "''") + "'"
		if name == "transaction_isolation" {
			set = "SET SESSION TRANSACTION ISOLATION LEVEL " + strings.ReplaceAll(wanted, "-", " ")
		}

		// Many can only be set at the start of a server. What counts is what is in force afterwards.
		_, refused := l.mover.ExecContext(ctx, set)

		var got string

		err := l.mover.QueryRowContext(ctx, "SELECT @@"+name).Scan(&got)
		if err != nil && name == "transaction_isolation" {
			err = l.mover.QueryRowContext(ctx, "SELECT @@tx_isolation").Scan(&got)
		}

		if ctx.Err() != nil {
			return nil, ctx.Err() //nolint:wrapcheck // the caller knows its own context
		}

		if err != nil || !sameSetting(got, wanted) {
			different = append(different, fmt.Sprintf("%s is %s there and %s here", name, orNothing(wanted), orNothing(got)))
		}

		_ = refused //nolint:errcheck // see above
	}

	return different, nil
}

func orNothing(value string) string {
	if value == "" {
		return "empty"
	}

	return value
}

// sameSetting compares values as a server writes them: 1 for ON, and lists in any order.
func sameSetting(one, other string) bool {
	plain := func(value string) []string {
		parts := strings.Split(strings.ToUpper(value), ",")
		for i, part := range parts {
			switch part {
			case "1":
				parts[i] = "ON"
			case "0":
				parts[i] = "OFF"
			}
		}

		slices.Sort(parts)

		return parts
	}

	return slices.Equal(plain(one), plain(other))
}

// GivesNumbersAlone reports whether a table of the server hands out numbers to one statement at a time, so that a
// long INSERT holds up every other one.
func (l *Lab) GivesNumbersAlone(ctx context.Context, table sqltext.Name) (bool, error) {
	const interleaved = "2"

	mode, err := l.strings(ctx, "SELECT @@innodb_autoinc_lock_mode")
	if err != nil || slices.Equal(mode, []string{interleaved}) {
		return false, err
	}

	counting, err := l.strings(ctx, `SELECT column_name FROM information_schema.columns
		WHERE table_schema = ? AND table_name = ? AND extra LIKE '%auto_increment%'`, table.Schema, table.Table)

	return len(counting) > 0, err
}

// Views returns the query of each view.
func (l *Lab) Views(ctx context.Context) (map[sqltext.Name]string, error) { return l.views(ctx) }

// Routines lists the functions and procedures, which can change any table.
func (l *Lab) Routines(ctx context.Context) ([]string, error) {
	var found []string

	for _, schema := range l.schemas {
		names, err := l.strings(ctx, "SELECT routine_name FROM information_schema.routines WHERE routine_schema = ? ORDER BY routine_name", schema)
		if err != nil {
			return nil, err
		}

		found = append(found, names...)
	}

	return found, nil
}

// Routine makes or removes a procedure or a function. Without its database, DROP FUNCTION could remove one that was
// installed on the server for everybody.
func (l *Lab) Routine(ctx context.Context, statement sqltext.Statement) error {
	word, name, drops := statement.Dropped()
	if !drops {
		_, err := l.move(ctx, statement.Text)

		return err
	}

	_, err := l.move(ctx, "DROP "+word+" IF EXISTS "+l.Full(name).String())

	return err
}

// Follows lists the tables in which the server changes rows by itself when rows of this one change.
func (l *Lab) Follows(ctx context.Context, table sqltext.Name, updates, deletes bool) ([]sqltext.Name, error) {
	return l.names(ctx, `SELECT DISTINCT constraint_schema, table_name FROM information_schema.referential_constraints
		WHERE unique_constraint_schema = ? AND referenced_table_name = ?
		AND (? AND delete_rule IN ('CASCADE', 'SET NULL') OR ? AND update_rule IN ('CASCADE', 'SET NULL')) ORDER BY 1, 2`,
		table.Schema, table.Table, deletes, updates)
}

// Triggers returns what the triggers of a table do when rows are inserted, updated or deleted.
func (l *Lab) Triggers(ctx context.Context, table sqltext.Name, inserts, updates, deletes bool) ([]string, error) {
	return l.strings(ctx, `SELECT action_statement FROM information_schema.triggers WHERE event_object_schema = ? AND event_object_table = ?
		AND (? AND event_manipulation = 'INSERT' OR ? AND event_manipulation = 'UPDATE' OR ? AND event_manipulation = 'DELETE')`,
		table.Schema, table.Table, inserts, updates, deletes)
}

// Try runs a write without rows to work on and takes it back. It returns what the server refused.
func (l *Lab) Try(ctx context.Context, statement string) (refused, err error) {
	read, err := sqltext.One(statement, 1, l.Dialect)
	if err != nil {
		return err, nil
	}

	if err := l.allowed(ctx, read); err != nil {
		return nil, err
	}

	if err := each(ctx, l.mover, "START TRANSACTION"); err != nil {
		return nil, err
	}

	_, refused = l.mover.ExecContext(ctx, statement)

	return refused, errors.Join(ctx.Err(), each(context.WithoutCancel(ctx), l.mover, "ROLLBACK"))
}

// Copied is the table that stands for the one that CREATE TABLE ... SELECT makes.
func Copied() sqltext.Name { return sqltext.Name{Schema: helperSchema, Table: "copied"} }

// Copy makes the stand-in with the columns of the query, while the tables have no rows.
func (l *Lab) Copy(ctx context.Context, query string) error {
	copied := Copied()
	l.note(copied)

	if err := each(ctx, l.admin, "DROP TABLE IF EXISTS "+copied.String()); err != nil {
		return err
	}

	_, err := l.move(ctx, "CREATE TABLE "+copied.String()+" AS "+query)

	return err
}
