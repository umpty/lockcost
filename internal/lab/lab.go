package lab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/umpty/lockcost/internal/sqltext"
)

// What is wrong with a schema.
var (
	ErrSchema = errors.New("the schema does not load")
	ErrSystem = errors.New("it names a database of the server itself: dump only your own databases")
)

// Hidden is what a table carries in production and its CREATE TABLE does not show.
type Hidden struct {
	// RowFormat is the format on disk.
	RowFormat string
	// Versions is how many instant changes the table went through since it was built.
	Versions int
	// DocumentID says that a full text index left its column behind.
	DocumentID bool
	// Stored is the number of columns that take space, or 0 when it is not known.
	Stored int
}

// Lab holds the tables of a migration on a scratch server.
type Lab struct {
	*Server

	admin *sql.Conn
	mover *sql.Conn
	// movers is the connection number of the session that migrates.
	movers int64
	// Schema is the database that names without one are in.
	Schema string
	hidden map[sqltext.Name]Hidden
	// lockups are the statements that were seen to wait for an edit that waits for them, with the tables whose rows they held.
	lockups map[string][]sqltext.Name
	// asked is when InnoDB was last asked who waits for whom.
	asked time.Time
	// numbered is how many rows the table of numbers has.
	numbered int64
	// buffer is what the memory for tables was last set to.
	buffer int64
	// Loaded says that a schema was given.
	Loaded bool
}

// Prepare makes a database on the server and opens the session that migrates.
func Prepare(ctx context.Context, server *Server, schema string, hidden map[sqltext.Name]Hidden) (*Lab, error) {
	lab := &Lab{Server: server, Schema: schema, hidden: hidden, lockups: map[string][]sqltext.Name{}}

	if err := server.create(ctx, schema); err != nil {
		return nil, err
	}

	var err error
	if lab.admin, err = server.session(ctx, schema); err != nil {
		return nil, err
	}

	if lab.mover, err = server.session(ctx, schema); err != nil {
		return nil, err
	}

	if err := lab.mover.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&lab.movers); err != nil {
		return nil, fmt.Errorf("open a session: %w", err)
	}

	var admins int64
	if err := lab.admin.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&admins); err != nil {
		return nil, fmt.Errorf("open a session: %w", err)
	}

	server.sessions = []int64{lab.movers, admins}

	if err := lab.loose(ctx); err != nil {
		return nil, err
	}

	return lab, nil
}

// loose lets the administrating session build what an older server or another mode allowed,
// but not with another engine than the one that is asked for.
func (l *Lab) loose(ctx context.Context) error {
	return each(ctx, l.admin, looseMode, "SET SESSION foreign_key_checks = 0", "SET SESSION unique_checks = 0",
		"SET SESSION innodb_strict_mode = 0")
}

func (s *Server) session(ctx context.Context, schema string) (*sql.Conn, error) {
	session, err := s.pool.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("open a session: %w", err)
	}

	if err := each(ctx, session, "USE "+sqltext.Quote(schema)); err != nil {
		return nil, errors.Join(err, session.Close())
	}

	return session, nil
}

func each(ctx context.Context, session *sql.Conn, statements ...string) error {
	for _, statement := range statements {
		if _, err := session.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%s: %w", Short(statement), err)
		}
	}

	return nil
}

const (
	shortLength = 80
	looseMode   = "SET SESSION sql_mode = 'NO_ENGINE_SUBSTITUTION'"
)

// Short cuts a statement to what fits on a line.
func Short(statement string) string {
	letters := []rune(strings.Join(strings.Fields(statement), " "))
	if len(letters) <= shortLength {
		return string(letters)
	}

	return string(letters[:shortLength-len("...")]) + "..."
}

// Load builds the tables of a dump. Rows in it are left out.
func (l *Lab) Load(ctx context.Context, dump string) error {
	statements, err := sqltext.Split(dump, l.Dialect)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSchema, err)
	}

	for _, statement := range statements {
		if err := l.build(ctx, statement); err != nil {
			return fmt.Errorf("%w: line %d: %w", ErrSchema, statement.Line, err)
		}
	}

	l.Loaded = len(statements) > 0

	if err := l.loose(ctx); err != nil {
		return err
	}

	return errors.Join(l.Use(ctx, l.Schema), each(ctx, l.admin, "USE "+sqltext.Quote(l.Schema)))
}

func (l *Lab) build(ctx context.Context, statement sqltext.Statement) error {
	change := statement.Read()

	if schema, creates := statement.CreatesDatabase(); creates {
		return l.create(ctx, schema)
	}

	if slices.Contains([]sqltext.Kind{sqltext.Insert, sqltext.Write, sqltext.Transaction, sqltext.Read, sqltext.Optimize}, change.Kind) ||
		change.Kind == sqltext.Unknown && !statement.Builds() {
		return nil
	}

	if statement.System() {
		// A dump can hold routines for the administration. No change of a table needs them.
		if change.Kind == sqltext.Routine {
			return nil
		}

		return ErrSystem
	}

	if err := l.allowed(ctx, statement); err != nil {
		return err
	}

	if err := l.guard(ctx, statement.Mentions); err != nil {
		return err
	}

	return errors.Join(each(ctx, l.admin, statement.Text), l.seal(ctx))
}

// Session runs a statement in the session that migrates, such as a setting.
func (l *Lab) Session(ctx context.Context, statement string) error {
	if err := each(ctx, l.mover, statement); err != nil {
		return err
	}

	// On the scratch server only lockcost itself holds the tables, and it lets go when it saw enough.
	return each(ctx, l.mover, "SET SESSION lock_wait_timeout = 3600", "SET SESSION innodb_lock_wait_timeout = 3600", "SET SESSION autocommit = 1")
}

// Use changes the database for names without one.
func (l *Lab) Use(ctx context.Context, schema string) error {
	if err := each(ctx, l.mover, "USE "+sqltext.Quote(schema)); err != nil {
		return err
	}

	l.Schema = schema

	return nil
}

// Full returns the name with its database.
func (l *Lab) Full(name sqltext.Name) sqltext.Name {
	if name.Schema == "" {
		name.Schema = l.Schema
	}

	return name
}

// Same is the name in the form in which two of them can be compared.
func (l *Lab) Same(name sqltext.Name) sqltext.Name { return l.name(l.Full(name)) }

// Tables lists the tables that are there now.
func (l *Lab) Tables(ctx context.Context) ([]sqltext.Name, error) {
	return l.names(ctx, `SELECT table_schema, table_name FROM information_schema.tables
		WHERE table_type LIKE '%BASE TABLE' OR table_type LIKE 'SYSTEM VERSIONED' ORDER BY 1, 2`)
}

// Found is what a name stands for.
type Found struct {
	// Name is how the server spells it.
	Name   sqltext.Name
	View   bool
	Exists bool
	Engine string
}

// Find looks for a table or a view.
func (l *Lab) Find(ctx context.Context, name sqltext.Name) (Found, error) {
	found := Found{Name: l.Full(name)}

	var kind string

	err := l.pool.QueryRowContext(ctx, `SELECT table_schema, table_name, table_type, COALESCE(engine, '') FROM information_schema.tables
		WHERE table_schema = ? AND table_name = ?`, found.Name.Schema, found.Name.Table).Scan(&found.Name.Schema, &found.Name.Table, &kind, &found.Engine)
	if errors.Is(err, sql.ErrNoRows) {
		return found, nil
	}

	if err != nil {
		return found, fmt.Errorf("find %s: %w", found.Name, err)
	}

	found.View, found.Exists = kind == "VIEW", true

	return found, nil
}

// TableOfTrigger returns the table that a trigger belongs to.
func (l *Lab) TableOfTrigger(ctx context.Context, trigger sqltext.Name) ([]sqltext.Name, error) {
	trigger = l.Full(trigger)

	return l.names(ctx, `SELECT event_object_schema, event_object_table FROM information_schema.triggers
		WHERE trigger_schema = ? AND trigger_name = ?`, trigger.Schema, trigger.Table)
}

// Relatives lists the tables that a foreign key ties to one of these, in either direction.
func (l *Lab) Relatives(ctx context.Context, tables []sqltext.Name) ([]sqltext.Name, error) {
	var relatives []sqltext.Name

	for _, table := range tables {
		found, err := l.names(ctx, `SELECT unique_constraint_schema, referenced_table_name FROM information_schema.referential_constraints
			WHERE constraint_schema = ? AND table_name = ? UNION
			SELECT constraint_schema, table_name FROM information_schema.referential_constraints
			WHERE unique_constraint_schema = ? AND referenced_table_name = ?`, table.Schema, table.Table, table.Schema, table.Table)
		if err != nil {
			return nil, err
		}

		for _, relative := range found {
			if !slices.Contains(tables, relative) && !slices.Contains(relatives, relative) {
				relatives = append(relatives, relative)
			}
		}
	}

	return relatives, nil
}

func (l *Lab) names(ctx context.Context, query string, arguments ...any) ([]sqltext.Name, error) {
	rows, err := l.pool.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("ask the scratch server: %w", err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	var names []sqltext.Name

	for rows.Next() {
		var found sqltext.Name
		if err := rows.Scan(&found.Schema, &found.Table); err != nil {
			return nil, fmt.Errorf("ask the scratch server: %w", err)
		}

		if l.ownsSchema(found.Schema) && found.Schema != helperSchema {
			names = append(names, found)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ask the scratch server: %w", err)
	}

	return names, nil
}

// Forget drops what was seen of earlier statements, which the tables are no longer the same for.
func (l *Lab) Forget() { clear(l.lockups) }
