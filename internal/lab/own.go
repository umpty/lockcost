package lab

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"

	"github.com/umpty/lockcost/internal/sqltext"
)

// A server that somebody names can be the wrong one, and others can start to use it at any moment. So nothing on it
// belongs to this run but what it made: each name is noted before it is made, and nothing else is ever dropped.

// What makes a run stop, because somebody else uses the server.
var (
	ErrForeign = errors.New("somebody else uses this server")
	ErrTaken   = errors.New("this database is there already, and lockcost did not make it")
	ErrLeft    = errors.New("left alone")
	ErrBusy    = errors.New("another lockcost is using this server")
	ErrKilled  = errors.New("a lockcost that was killed left its databases here")
	ErrAway    = errors.New("a table with this engine lives on another server, which lockcost never touches")
	ErrReplica = errors.New("other servers follow this one, or it is part of a cluster, so it is no scratch server")
)

var plainWord = regexp.MustCompile("^[a-z0-9_]+$")

const (
	existsAlready = 1007
	claimLock     = "org.umpty.lockcost"
	notes         = helperSchema + ".made"
)

// owned holds what this run made on a server.
type owned struct {
	schemas []string
	tables  map[sqltext.Name]bool
	// lower says that the server does not tell capitals in names apart.
	lower bool
	// instrument is whether the server watched its locks before this run did.
	instrument string
}

func (o *owned) schema(name string) string {
	if o.lower {
		return strings.ToLower(name)
	}

	return name
}

func (o *owned) name(name sqltext.Name) sqltext.Name {
	return sqltext.Name{Schema: o.schema(name.Schema), Table: o.schema(name.Table)}
}

func (o *owned) ownsSchema(name string) bool { return slices.Contains(o.schemas, o.schema(name)) }

func (o *owned) owns(name sqltext.Name) bool {
	return o.ownsSchema(name.Schema) && o.tables[o.name(name)]
}

// note remembers tables and views before they are made.
func (o *owned) note(names ...sqltext.Name) {
	if o.tables == nil {
		o.tables = map[sqltext.Name]bool{}
	}

	for _, name := range names {
		o.tables[o.name(name)] = true
	}
}

// alone refuses a server that holds anything, that others follow, or that another run is using.
func (s *Server) alone(ctx context.Context) error {
	var mode int
	if err := s.pool.QueryRowContext(ctx, "SELECT @@lower_case_table_names").Scan(&mode); err != nil {
		return fmt.Errorf("read a setting: %w", err)
	}

	s.lower = mode != 0

	others, err := s.schemata(ctx)
	if err != nil {
		return err
	}

	if slices.Contains(others, helperSchema) {
		err = s.left(ctx)
	}

	if err != nil {
		return err
	}

	if len(others) > 0 {
		return fmt.Errorf("%w: %s", ErrNotEmpty, strings.Join(others, ", "))
	}

	if s.Own {
		return nil
	}

	return errors.Join(s.unseen(ctx), s.unfollowed(ctx))
}

// unseen refuses a server with databases that the user has no rights on. InnoDB lists the tables of all.
func (s *Server) unseen(ctx context.Context) error {
	inside, err := (&Lab{Server: s}).inside(ctx)
	if err != nil {
		return err
	}

	for _, table := range inside {
		if schema, _, in := strings.Cut(table.name, "/"); in && !sqltext.System(schema) {
			return fmt.Errorf("%w: at least one that this user may not see", ErrNotEmpty)
		}
	}

	return nil
}

// schemata lists the databases that do not belong to the server itself.
func (s *Server) schemata(ctx context.Context) ([]string, error) {
	return s.strings(ctx, `SELECT schema_name FROM information_schema.schemata
		WHERE schema_name NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys') ORDER BY schema_name`)
}

// left tells whether the database of lockcost belongs to a run that goes on or to one that was killed.
func (s *Server) left(ctx context.Context) error {
	made, err := s.strings(ctx, "SELECT name FROM "+notes+" ORDER BY name")
	if err != nil {
		// Without the notes it is a database of somebody else with the same name.
		return nil //nolint:nilerr // it counts as any other database
	}

	free, err := s.strings(ctx, "SELECT IS_FREE_LOCK('"+claimLock+"')")
	if err != nil {
		return err
	}

	if !slices.Equal(free, []string{"1"}) {
		return ErrBusy
	}

	drops := make([]string, 0, len(made)+1)
	for _, schema := range append(made, helperSchema) {
		drops = append(drops, "DROP DATABASE IF EXISTS "+sqltext.Quote(schema)+";")
	}

	return fmt.Errorf("%w. Look whether anybody used them since, and then: %s", ErrKilled, strings.Join(drops, " "))
}

// unfollowed refuses a server whose changes go to others, where the same names can be in use.
func (s *Server) unfollowed(ctx context.Context) error {
	followers, err := s.strings(ctx, "SELECT id FROM information_schema.processlist WHERE command LIKE 'Binlog Dump%'")
	if err != nil {
		return err
	}

	cluster, err := s.strings(ctx, "SELECT variable_value FROM "+s.settings()+" WHERE variable_name = 'wsrep_on' AND variable_value = 'ON'")
	if err != nil {
		return err
	}

	members := []string{}
	if !s.Dialect.MariaDB {
		members, err = s.strings(ctx, "SELECT member_id FROM performance_schema.replication_group_members WHERE member_state <> 'OFFLINE'")
		if err != nil {
			return err
		}
	}

	if len(followers)+len(cluster)+len(members) > 0 {
		return ErrReplica
	}

	return nil
}

// settings is the table with the settings of the server.
func (s *Server) settings() string {
	if s.Dialect.MariaDB {
		return "information_schema.global_variables"
	}

	return "performance_schema.global_variables"
}

// claim makes the database that says that a run is going on. Making it is what only one can do.
func (s *Server) claim(ctx context.Context) error {
	if _, err := s.pool.ExecContext(ctx, "CREATE DATABASE "+sqltext.Quote(helperSchema)); err != nil {
		return taken(helperSchema, err)
	}

	s.schemas = append(s.schemas, helperSchema)
	s.note(sqltext.Name{Schema: helperSchema, Table: "made"}, sqltext.Name{Schema: helperSchema, Table: "numbers"}, Copied())

	session, err := s.pool.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open a session: %w", err)
	}

	// The lock is there for as long as this session, also when the run is killed.
	s.keeper = session

	var got int
	if err := session.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", claimLock).Scan(&got); err != nil || got != 1 {
		return errors.Join(ErrBusy, err)
	}

	return each(ctx, session, "CREATE TABLE "+notes+" (name VARCHAR(64) PRIMARY KEY) ENGINE=InnoDB")
}

// create makes a database that is not there yet. It is noted before it is made, so that it can be told whose it is.
func (s *Server) create(ctx context.Context, schema string) error {
	if sqltext.System(schema) {
		return ErrSystem
	}

	if s.ownsSchema(schema) {
		return nil
	}

	if _, err := s.keeper.ExecContext(ctx, "INSERT INTO "+notes+" VALUES (?)", schema); err != nil {
		return fmt.Errorf("note the database %s: %w", schema, err)
	}

	made := "CREATE DATABASE " + sqltext.Quote(schema) //nolint:gosec // the name is quoted, and the rest are plain words
	if plainWord.MatchString(s.charset) && plainWord.MatchString(s.collation) {
		made += " CHARACTER SET " + s.charset + " COLLATE " + s.collation
	}

	if _, err := s.keeper.ExecContext(ctx, made); err != nil {
		_, undo := s.keeper.ExecContext(ctx, "DELETE FROM "+notes+" WHERE name = ?", schema)

		return errors.Join(taken(schema, err), undo)
	}

	s.schemas = append(s.schemas, s.schema(schema))

	return nil
}

func taken(schema string, err error) error {
	if said, ok := errors.AsType[*mysql.MySQLError](err); ok && said.Number == existsAlready {
		return fmt.Errorf("%w: %s", ErrTaken, schema)
	}

	return fmt.Errorf("create the database %s: %w", schema, err)
}

// watchLocks switches on what tells who waits for whom, and remembers how it was.
func (s *Server) watchLocks(ctx context.Context) error {
	const which = " WHERE name = 'wait/lock/metadata/sql/mdl'"

	before, err := s.strings(ctx, "SELECT enabled FROM performance_schema.setup_instruments"+which)
	if err != nil {
		return err
	}

	if len(before) != 1 {
		return ErrWatch
	}

	s.instrument = before[0]
	if s.instrument == "YES" {
		return nil
	}

	if _, err := s.pool.ExecContext(ctx, "UPDATE performance_schema.setup_instruments SET enabled = 'YES'"+which); err != nil {
		return fmt.Errorf("watch the locks: %w", err)
	}

	return nil
}

// allowed refuses a statement that names a database of somebody else.
func (s *Server) allowed(ctx context.Context, statement sqltext.Statement) error {
	if statement.System() {
		return ErrSystem
	}

	if statement.Away() {
		return ErrAway
	}

	schemata, err := s.schemata(ctx)
	if err != nil {
		return err
	}

	for _, schema := range schemata {
		if !s.ownsSchema(schema) && statement.Qualifies(schema) {
			return fmt.Errorf("%w: %s", ErrTaken, schema)
		}
	}

	return nil
}

// foreign returns the tables and views in the databases of this run that it did not make.
func (s *Server) foreign(ctx context.Context) ([]string, error) {
	var found []string

	for _, schema := range s.schemas {
		names, err := s.strings(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema = ? ORDER BY table_name", schema)
		if err != nil {
			return nil, err
		}

		for _, name := range names {
			if full := (sqltext.Name{Schema: schema, Table: name}); !s.owns(full) {
				found = append(found, schema+"."+name)
			}
		}
	}

	return found, nil
}

// clean removes the databases that this run made. One that holds something else stays, and is named.
func (s *Server) clean(ctx context.Context) error {
	var problems []error

	if s.instrument != "" && s.instrument != "YES" {
		_, err := s.pool.ExecContext(ctx, "UPDATE performance_schema.setup_instruments SET enabled = ? WHERE name = 'wait/lock/metadata/sql/mdl'", s.instrument)
		problems = append(problems, err)
	}

	strangers, err := s.foreign(ctx)
	if err != nil {
		return errors.Join(append(problems, err)...)
	}

	// The notes go last, so that a run that is killed here can still be recognized.
	for _, schema := range slices.Backward(s.schemas) {
		at := slices.IndexFunc(strangers, func(name string) bool { return strings.HasPrefix(name, schema+".") })
		if at >= 0 {
			problems = append(problems, fmt.Errorf("%w: the database %s, because it holds %s, which lockcost did not make", ErrLeft, schema, strangers[at]))

			continue
		}

		if _, err := s.pool.ExecContext(ctx, "DROP DATABASE "+sqltext.Quote(schema)); err != nil {
			problems = append(problems, fmt.Errorf("remove the database %s: %w", schema, err))
		}
	}

	return errors.Join(problems...)
}
