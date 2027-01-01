package lab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	countsVersions = 80029
	eight          = 80000
	fewestVersions = 2
	// SystemColumns is how many columns InnoDB adds to each table.
	SystemColumns = 3
)

type table struct {
	name     sqltext.Name
	create   string
	triggers [][2]string
	hidden   Hidden
}

// Snapshot is a set of tables without rows, to put back after a statement changed them.
type Snapshot struct {
	tables []table
	others []sqltext.Name
	// views holds the query of every view.
	views map[sqltext.Name]string
}

// Names lists every table and view that was there when the snapshot was taken.
func (s *Snapshot) Names() []sqltext.Name {
	names := slices.Clone(s.others)
	for _, kept := range s.tables {
		names = append(names, kept.name)
	}

	return slices.AppendSeq(names, maps.Keys(s.views))
}

// Snapshot keeps the definition of these tables. Tables that are not there are skipped.
func (l *Lab) Snapshot(ctx context.Context, names []sqltext.Name) (*Snapshot, error) {
	if err := l.intact(ctx); err != nil {
		return nil, err
	}

	all, err := l.Tables(ctx)
	if err != nil {
		return nil, err
	}

	snapshot := &Snapshot{}

	if snapshot.views, err = l.Views(ctx); err != nil {
		return nil, err
	}

	for _, name := range all {
		if !slices.Contains(names, name) {
			snapshot.others = append(snapshot.others, name)

			continue
		}

		kept, err := l.keep(ctx, name)
		if err != nil {
			return nil, err
		}

		snapshot.tables = append(snapshot.tables, kept)
	}

	return snapshot, nil
}

func (l *Lab) keep(ctx context.Context, name sqltext.Name) (table, error) {
	kept := table{name: name}

	var ignored string

	err := l.admin.QueryRowContext(ctx, "SHOW CREATE TABLE "+name.String()).Scan(&ignored, &kept.create)
	if err != nil {
		return kept, fmt.Errorf("read the definition of %s: %w", name, err)
	}

	triggers, err := l.strings(ctx, `SELECT trigger_name FROM information_schema.triggers
		WHERE event_object_schema = ? AND event_object_table = ? ORDER BY action_timing, event_manipulation, action_order`, name.Schema, name.Table)
	if err != nil {
		return kept, err
	}

	kept.triggers = make([][2]string, len(triggers))

	for i, trigger := range triggers {
		kept.triggers[i], err = l.trigger(ctx, sqltext.Name{Schema: name.Schema, Table: trigger})
		if err != nil {
			return kept, err
		}
	}

	kept.hidden, err = l.state(ctx, name)

	return kept, err
}

// trigger returns the mode and the text that a trigger was created with.
func (l *Lab) trigger(ctx context.Context, name sqltext.Name) ([2]string, error) {
	rows, err := l.admin.QueryContext(ctx, "SHOW CREATE TRIGGER "+name.String())
	if err != nil {
		return [2]string{}, fmt.Errorf("read the trigger %s: %w", name, err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	columns, err := rows.Columns()
	if err != nil {
		return [2]string{}, fmt.Errorf("read the trigger %s: %w", name, err)
	}

	values := make([]sql.NullString, len(columns))
	into := make([]any, len(columns))

	for i := range values {
		into[i] = &values[i]
	}

	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return [2]string{}, fmt.Errorf("read the trigger %s: %w", name, err)
		}
	}

	return [2]string{values[1].String, values[2].String}, rows.Err() //nolint:wrapcheck // the caller names the table
}

// state reads what is hidden in a table of the scratch server itself.
func (l *Lab) state(ctx context.Context, name sqltext.Name) (Hidden, error) {
	var hidden Hidden

	err := l.pool.QueryRowContext(ctx, "SELECT COALESCE(row_format, '') FROM information_schema.tables WHERE table_schema = ? AND table_name = ?",
		name.Schema, name.Table).Scan(&hidden.RowFormat)
	if err != nil {
		return hidden, fmt.Errorf("read the state of %s: %w", name, err)
	}

	inside, err := l.inside(ctx)
	if err != nil {
		return hidden, err
	}

	var columns int

	pattern := name.FileName()

	for _, found := range inside {
		if pattern.MatchString(found.name) {
			hidden.Versions = max(hidden.Versions, found.versions)
			columns = max(columns, found.columns)
		}
	}

	err = l.pool.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = ? AND table_name = ? AND extra NOT LIKE '%VIRTUAL GENERATED%'`, name.Schema, name.Table).Scan(&hidden.Stored)
	if err != nil {
		return hidden, fmt.Errorf("read the state of %s: %w", name, err)
	}

	hidden.DocumentID = columns > hidden.Stored+SystemColumns

	return hidden, nil
}

type inside struct {
	name     string
	id       int64
	columns  int
	versions int
}

// inside lists the tables as InnoDB knows them.
func (l *Lab) inside(ctx context.Context) ([]inside, error) {
	view, versions := "innodb_sys_tables", "0"
	if !l.Dialect.MariaDB && l.Dialect.Version >= eight {
		view = "innodb_tables"
	}

	if !l.Dialect.MariaDB && l.Dialect.Version >= countsVersions {
		versions = "total_row_versions"
	}

	rows, err := l.pool.QueryContext(ctx, "SELECT name, table_id, n_cols, "+versions+" FROM information_schema."+view)
	if err != nil {
		return nil, fmt.Errorf("read the tables of InnoDB: %w", err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	var all []inside

	for rows.Next() {
		var found inside
		if err := rows.Scan(&found.name, &found.id, &found.columns, &found.versions); err != nil {
			return nil, fmt.Errorf("read the tables of InnoDB: %w", err)
		}

		all = append(all, found)
	}

	return all, rows.Err() //nolint:wrapcheck // the caller names the table
}

// Restore puts the tables of a snapshot back and removes what came since. The tables have no rows
// but those that fill gives them, before their triggers are there to see it.
func (l *Lab) Restore(ctx context.Context, snapshot *Snapshot, fill func(context.Context) error) error {
	if err := l.intact(ctx); err != nil {
		return err
	}

	if err := l.clear(ctx, snapshot.others); err != nil {
		return err
	}

	for i := range snapshot.tables {
		if err := l.rebuild(ctx, &snapshot.tables[i]); err != nil {
			return err
		}
	}

	if fill != nil {
		if err := fill(ctx); err != nil {
			return err
		}
	}

	for i := range snapshot.tables {
		if err := l.arm(ctx, &snapshot.tables[i]); err != nil {
			return err
		}
	}

	if err := l.show(ctx, snapshot.views); err != nil {
		return err
	}

	return each(ctx, l.admin, "USE "+sqltext.Quote(l.Schema))
}

// Views returns the query of each view.
func (l *Lab) Views(ctx context.Context) (map[sqltext.Name]string, error) {
	rows, err := l.pool.QueryContext(ctx, `SELECT table_schema, table_name, view_definition FROM information_schema.views`)
	if err != nil {
		return nil, fmt.Errorf("read the views: %w", err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	views := map[sqltext.Name]string{}

	for rows.Next() {
		var (
			name  sqltext.Name
			query string
		)

		if err := rows.Scan(&name.Schema, &name.Table, &query); err != nil {
			return nil, fmt.Errorf("read the views: %w", err)
		}

		if l.ownsSchema(name.Schema) {
			views[name] = query
		}
	}

	return views, rows.Err() //nolint:wrapcheck // it cannot be about anything else
}

// show leaves exactly these views.
func (l *Lab) show(ctx context.Context, views map[sqltext.Name]string) error {
	now, err := l.Views(ctx)
	if err != nil {
		return err
	}

	for name, query := range now {
		if views[name] == query {
			continue
		}

		if err := l.own(ctx, name.Table, func() error { return each(ctx, l.admin, "DROP VIEW "+name.String()) }); err != nil {
			return err
		}
	}

	var missing []sqltext.Name

	for name, query := range views {
		if now[name] != query {
			missing = append(missing, name)
		}
	}

	return l.compose(ctx, missing, views)
}

// compose makes views that can be built on each other, in the order that works.
func (l *Lab) compose(ctx context.Context, missing []sqltext.Name, views map[sqltext.Name]string) error {
	for len(missing) > 0 {
		var (
			left     []sqltext.Name
			problems []error
		)

		for _, name := range missing {
			err := l.own(ctx, name.Table, func() error { return each(ctx, l.admin, "CREATE VIEW "+name.String()+" AS "+views[name]) })
			if errors.Is(err, ErrForeign) {
				return err
			}

			if err != nil {
				left, problems = append(left, name), append(problems, err)
			}
		}

		if len(left) == len(missing) {
			return errors.Join(problems...)
		}

		missing = left
	}

	return nil
}

// clear removes all tables but these.
func (l *Lab) clear(ctx context.Context, others []sqltext.Name) error {
	now, err := l.Tables(ctx)
	if err != nil {
		return err
	}

	for _, name := range now {
		if slices.Contains(others, name) {
			continue
		}

		if err := l.own(ctx, name.Table, func() error { return each(ctx, l.admin, "DROP TABLE "+name.String()) }); err != nil {
			return err
		}
	}

	return nil
}

// arm gives a table its triggers.
func (l *Lab) arm(ctx context.Context, kept *table) error {
	for _, trigger := range kept.triggers {
		read, err := sqltext.One(trigger[1], 1, l.Dialect)
		if err == nil {
			err = l.guard(ctx, read.Mentions)
		}

		if err != nil {
			return err
		}

		mode := "SET SESSION sql_mode = '" + trigger[0] + "'"

		err = errors.Join(each(ctx, l.admin, "USE "+sqltext.Quote(kept.name.Schema), mode, trigger[1], looseMode), l.seal(ctx))
		if err != nil {
			return err
		}
	}

	return nil
}

func (l *Lab) rebuild(ctx context.Context, kept *table) error {
	return l.own(ctx, kept.name.Table, func() error {
		create := func() error { return each(ctx, l.admin, "USE "+sqltext.Quote(kept.name.Schema), kept.create) }
		if err := onceGone(ctx, create); err != nil {
			return err
		}

		return l.hide(ctx, kept.name, kept.hidden)
	})
}

// onceGone repeats making a table for as long as the server still removes the one of that name. Before MySQL 8, a table
// that was dropped while a foreign key was being checked goes a moment later.
func onceGone(ctx context.Context, create func() error) error {
	const tablespaceExists = 1813

	for started := time.Now(); ; time.Sleep(retryEvery) {
		err := create()

		said, ok := errors.AsType[*mysql.MySQLError](err)
		if !ok || said.Number != tablespaceExists || time.Since(started) > goneAfter || ctx.Err() != nil {
			return err
		}
	}
}

// Why a table could not be made like the one in production.
var (
	ErrHidden = errors.New("the state that this table has in production could not be repeated")
	ErrDrift  = errors.New("the schema is not that of production")

	errState = errors.New("the table came out differently")
)

// Match gives a table that was just loaded the state that it has in production.
func (l *Lab) Match(ctx context.Context, name sqltext.Name) error {
	hidden, known := l.hidden[name]
	if !known {
		return nil
	}

	delete(l.hidden, name)

	err := l.own(ctx, name.Table, func() error { return l.hide(ctx, name, hidden) })
	if err != nil && !errors.Is(err, ErrDrift) && !errors.Is(err, ErrForeign) {
		return fmt.Errorf("%w: %w", ErrHidden, err)
	}

	return err
}

func (l *Lab) hide(ctx context.Context, name sqltext.Name, hidden Hidden) error {
	state, err := l.state(ctx, name)
	if err != nil {
		return err
	}

	if hidden.Stored > 0 && hidden.Stored != state.Stored {
		return fmt.Errorf("%w: it has %d columns there and %d in the schema", ErrDrift, hidden.Stored, state.Stored)
	}

	wanted := Hidden{
		RowFormat: state.RowFormat, Stored: state.Stored,
		DocumentID: hidden.DocumentID || state.DocumentID, Versions: max(hidden.Versions, state.Versions),
	}

	if hidden.RowFormat != "" {
		wanted.RowFormat = hidden.RowFormat
	}

	err = l.convert(ctx, name, state, wanted)
	if err != nil {
		return err
	}

	return l.verify(ctx, name, wanted)
}

// convert takes a table from one state to another.
func (l *Lab) convert(ctx context.Context, name sqltext.Name, state, wanted Hidden) error {
	if !strings.EqualFold(wanted.RowFormat, state.RowFormat) {
		if err := each(ctx, l.admin, "ALTER TABLE "+name.String()+" ROW_FORMAT="+wanted.RowFormat); err != nil {
			return err
		}
	}

	if wanted.DocumentID && !state.DocumentID {
		if err := l.leaveDocumentID(ctx, name); err != nil {
			return err
		}
	}

	return l.age(ctx, name, wanted.Versions-state.Versions)
}

// verify reads the state of a table again, because the server can undo one part of it with another.
func (l *Lab) verify(ctx context.Context, name sqltext.Name, wanted Hidden) error {
	made, err := l.state(ctx, name)
	if err != nil {
		return err
	}

	made.RowFormat, wanted.RowFormat = strings.ToLower(made.RowFormat), strings.ToLower(wanted.RowFormat)

	// Every column that is added has to be dropped again, so one version alone cannot be made. Two do the same.
	if wanted.Versions == 1 && made.Versions == fewestVersions {
		made.Versions = 1
	}

	if made != wanted {
		return fmt.Errorf("%w: %+v instead of %+v", errState, made, wanted)
	}

	return nil
}

// leaveDocumentID adds and drops a full text index, which leaves a hidden column behind. Any later rebuild
// removes that column, so in production the text it was made for is still there.
func (l *Lab) leaveDocumentID(ctx context.Context, name sqltext.Name) error {
	texts, err := l.strings(ctx, `SELECT column_name FROM information_schema.columns
		WHERE table_schema = ? AND table_name = ? AND data_type IN ('char', 'varchar', 'tinytext', 'text', 'mediumtext', 'longtext')
		ORDER BY ordinal_position`, name.Schema, name.Table)
	if err != nil {
		return err
	}

	refused := errState

	for _, text := range texts {
		refused = each(ctx, l.admin, "ALTER TABLE "+name.String()+" ADD FULLTEXT INDEX lockcost_text ("+sqltext.Quote(text)+")")
		if refused == nil {
			return each(ctx, l.admin, "ALTER TABLE "+name.String()+" DROP INDEX lockcost_text")
		}
	}

	return refused
}

// age puts a table through as many instant changes as it had in production.
func (l *Lab) age(ctx context.Context, name sqltext.Name, versions int) error {
	if versions <= 0 {
		return nil
	}

	column := func(i int) string { return fmt.Sprintf("COLUMN lockcost_%d", i%fewestVersions) }

	steps := []string{"ADD " + column(0) + " TINYINT"}
	for i := 1; i < versions-1; i++ {
		steps = append(steps, "ADD "+column(i)+" TINYINT, DROP "+column(i-1))
	}

	steps = append(steps, "DROP "+column(max(versions, fewestVersions)))

	for _, step := range steps {
		if err := each(ctx, l.admin, "ALTER TABLE "+name.String()+" "+step+", ALGORITHM=INSTANT"); err != nil {
			return err
		}
	}

	return nil
}
