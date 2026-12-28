package lab

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/umpty/lockcost/internal/sqltext"
)

const isolation = "transaction_isolation"

// Adopt gives the session that migrates the settings of production, and returns those that decide about locks and
// could not be had. It asks the server what is in force instead of trusting that a setting was taken.
func (l *Lab) Adopt(ctx context.Context, settings map[string]string) ([]string, error) {
	// The rest is about the speed or about databases that a migration makes.
	decide := []string{
		"alter_algorithm", "explicit_defaults_for_timestamp", "foreign_key_checks", "innodb_autoinc_lock_mode", "innodb_default_row_format",
		"innodb_file_per_table", "innodb_instant_alter_column_allowed", "innodb_page_size", "innodb_strict_mode",
		"lower_case_table_names", "old_alter_table", "old_mode", "sql_mode", isolation,
	}

	var different []string

	for _, name := range decide {
		wanted, known := settings[name]
		if !known {
			continue
		}

		set := fmt.Sprintf("SET SESSION %s = '%s'", name, strings.ReplaceAll(wanted, "'", "''"))
		if name == isolation {
			set = "SET SESSION TRANSACTION ISOLATION LEVEL " + strings.ReplaceAll(wanted, "-", " ")
		}

		// Many can only be set at the start of a server. What counts is what is in force afterwards.
		_, _ = l.mover.ExecContext(ctx, set) //nolint:errcheck // see above

		var got string

		err := l.mover.QueryRowContext(ctx, "SELECT @@"+name).Scan(&got)
		if err != nil && name == isolation {
			err = l.mover.QueryRowContext(ctx, "SELECT @@tx_isolation").Scan(&got)
		}

		if ctx.Err() != nil {
			return nil, ctx.Err() //nolint:wrapcheck // the caller knows its own context
		}

		if err != nil || !sameSetting(got, wanted) {
			different = append(different, fmt.Sprintf("%s is %s there and %s here", name, orNothing(wanted), orNothing(got)))
		}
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
		return l.move(ctx, statement.Text)
	}

	return l.move(ctx, "DROP "+word+" IF EXISTS "+l.Full(name).String())
}

// Body is what a trigger does when rows of a table change.
type Body struct {
	Table sqltext.Name
	// Event is INSERT, UPDATE or DELETE.
	Event string
	Text  string
}

// Bodies returns those of all triggers.
func (l *Lab) Bodies(ctx context.Context) ([]Body, error) {
	rows, err := l.pool.QueryContext(ctx, "SELECT event_object_schema, event_object_table, event_manipulation, action_statement FROM information_schema.triggers")
	if err != nil {
		return nil, fmt.Errorf("read the triggers: %w", err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	var found []Body

	for rows.Next() {
		var read Body
		if err := rows.Scan(&read.Table.Schema, &read.Table.Table, &read.Event, &read.Text); err != nil {
			return nil, fmt.Errorf("read the triggers: %w", err)
		}

		if l.ownsSchema(read.Table.Schema) {
			found = append(found, read)
		}
	}

	return found, rows.Err() //nolint:wrapcheck // it cannot be about anything else
}

// Steps returns what the functions and procedures do. One that cannot be read is empty.
func (l *Lab) Steps(ctx context.Context) ([]string, error) {
	var found []string

	for _, schema := range l.schemas {
		bodies, err := l.strings(ctx, "SELECT COALESCE(routine_definition, '') FROM information_schema.routines WHERE routine_schema = ?", schema)
		if err != nil {
			return nil, err
		}

		found = append(found, bodies...)
	}

	return found, nil
}

// Key is a foreign key between two tables.
type Key struct {
	Child  sqltext.Name
	Parent sqltext.Name
	// Cascades says that rows of the child change with those of the parent.
	Cascades bool
}

// Keys returns all foreign keys.
func (l *Lab) Keys(ctx context.Context) ([]Key, error) {
	rows, err := l.pool.QueryContext(ctx, `SELECT constraint_schema, table_name, unique_constraint_schema, referenced_table_name,
		delete_rule IN ('CASCADE', 'SET NULL') OR update_rule IN ('CASCADE', 'SET NULL') FROM information_schema.referential_constraints`)
	if err != nil {
		return nil, fmt.Errorf("read the foreign keys: %w", err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	var found []Key

	for rows.Next() {
		var read Key
		if err := rows.Scan(&read.Child.Schema, &read.Child.Table, &read.Parent.Schema, &read.Parent.Table, &read.Cascades); err != nil {
			return nil, fmt.Errorf("read the foreign keys: %w", err)
		}

		if l.ownsSchema(read.Child.Schema) {
			found = append(found, read)
		}
	}

	return found, rows.Err() //nolint:wrapcheck // it cannot be about anything else
}

// Explained asks how a query would be done, which tells when the server does not know a function in it.
func (l *Lab) Explained(ctx context.Context, query string) (refused, err error) {
	if _, err := l.permit(ctx, query); err != nil {
		return nil, err
	}

	_, refused = l.indexed(ctx, query)

	return refused, errors.Join(ctx.Err(), l.seal(ctx))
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
	if _, err := l.permit(ctx, statement); err != nil {
		return nil, err
	}

	if err := each(ctx, l.mover, "START TRANSACTION"); err != nil {
		return nil, err
	}

	_, refused = l.mover.ExecContext(ctx, statement)

	//nolint:wrapcheck // the caller reads the number of the error
	return refused, errors.Join(ctx.Err(), each(context.WithoutCancel(ctx), l.mover, "ROLLBACK"), l.seal(context.WithoutCancel(ctx)))
}

// Copied is the table that stands for the one that CREATE TABLE ... SELECT makes.
func Copied() sqltext.Name { return sqltext.Name{Schema: helperSchema, Table: "copied"} }

// Copy makes the stand-in with the columns of the query, while the tables have no rows.
func (l *Lab) Copy(ctx context.Context, query string) error {
	copied := Copied()

	err := l.own(ctx, copied.Table, func() error { return each(ctx, l.admin, "DROP TABLE IF EXISTS "+copied.String()) })
	if err != nil {
		return err
	}

	return l.move(ctx, "CREATE TABLE "+copied.String()+" AS "+query)
}
