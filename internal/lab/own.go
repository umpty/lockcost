package lab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/umpty/lockcost/internal/sqltext"
)

// A server that somebody names can be the wrong one, and others can start to use it at any moment. So nothing on it
// belongs to this run but what it made: each database is noted before it is made, everything in it is told from another
// one with the same name, and nothing else is ever dropped.

const (
	instrumentNote = "instrument:"
	on             = "YES"
)

// What makes a run stop, because somebody else uses the server.
var (
	ErrForeign = errors.New("somebody else uses this server")
	ErrTaken   = errors.New("this database is there already, and lockcost did not make it")
	ErrLeft    = errors.New("left alone")
	ErrBusy    = errors.New("another lockcost is using this server")
	ErrKilled  = errors.New("an earlier lockcost left its databases here")
	ErrAway    = errors.New("a table with this engine lives on another server, which lockcost never touches")
	ErrRights  = errors.New("this account cannot do or see all that is needed")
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
	// made holds what tells each thing that this run made from another one with the same name.
	made map[object]string
	// pending tells the names in a statement that may still run.
	pending func(string) bool
	// sessions are the connection numbers of those that change something.
	sessions []int64
	// lower says that the server does not tell capitals in names apart.
	lower bool
	// instrument is whether the server watched its locks before this run did.
	instrument string
}

// fold is a name in the form in which two of them can be compared.
func (o *owned) fold(name string) string {
	if o.lower {
		return strings.ToLower(name)
	}

	return name
}

func (o *owned) name(name sqltext.Name) sqltext.Name {
	return sqltext.Name{Schema: o.fold(name.Schema), Table: o.fold(name.Table)}
}

func (o *owned) ownsSchema(name string) bool { return slices.Contains(o.schemas, o.fold(name)) }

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
		err = s.left(ctx, others)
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

	if err := s.allowedTo(ctx); err != nil {
		return err
	}

	return errors.Join(s.unseen(ctx), s.unfollowed(ctx))
}

// allowedTo names every right that is missing at once. Without them a database of somebody else could go unnoticed.
func (s *Server) allowedTo(ctx context.Context) error {
	grants, err := s.grants(ctx)
	if err != nil {
		return err
	}

	var variables []string
	if !s.Dialect.MariaDB && s.Dialect.Version >= eight {
		variables = []string{"SESSION_VARIABLES_ADMIN"}
	}

	if missing := lacking(grants, variables...); len(missing) > 0 {
		return fmt.Errorf("%w. It lacks %s ON *.*", ErrRights, strings.Join(missing, ", "))
	}

	return nil
}

// grants tells what the account may do, also through a role that it has taken.
func (s *Server) grants(ctx context.Context) ([]string, error) {
	grants, err := s.strings(ctx, "SHOW GRANTS")
	if err != nil || s.Dialect.MariaDB || s.Dialect.Version < eight {
		return grants, err
	}

	roles, err := s.strings(ctx, "SELECT CURRENT_ROLE()")
	if err != nil {
		return nil, err
	}

	if role := strings.Join(roles, ""); role != "" && role != "NONE" {
		return s.strings(ctx, "SHOW GRANTS FOR CURRENT_USER() USING "+role)
	}

	return grants, nil
}

// lacking returns which of the needed rights on everything are in none of these grants. SUPER is for triggers and routines
// on a server that keeps a binary log, and MySQL 8 wants SESSION_VARIABLES_ADMIN for the settings of its session (SYSTEM_VARIABLES_ADMIN does too).
func lacking(grants []string, more ...string) []string {
	var given []string

	for _, grant := range grants {
		if rights, _, everywhere := strings.Cut(strings.TrimPrefix(grant, "GRANT "), " ON *.* TO "); everywhere {
			// Static rights are told with a space behind each comma, dynamic ones without.
			for right := range strings.SplitSeq(rights, ",") {
				given = append(given, strings.TrimSpace(right))
			}
		}
	}

	if slices.Contains(given, "ALL PRIVILEGES") {
		return nil
	}

	needed := slices.Concat([]string{
		"SELECT", "INSERT", "UPDATE", "DELETE", "CREATE", "DROP", "PROCESS", "REFERENCES", "INDEX", "ALTER", "SHOW DATABASES", "EXECUTE",
		"CREATE VIEW", "SHOW VIEW", "CREATE ROUTINE", "ALTER ROUTINE", "EVENT", "TRIGGER", "SUPER",
	}, more)

	return slices.DeleteFunc(needed, func(right string) bool {
		return slices.Contains(given, right) || right == "SESSION_VARIABLES_ADMIN" && slices.Contains(given, "SYSTEM_VARIABLES_ADMIN")
	})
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

// left tells what an earlier run could not or did not want to remove. None is going on, because this one has the claim.
func (s *Server) left(ctx context.Context, there []string) error {
	made, err := s.strings(ctx, "SELECT name FROM "+notes+" ORDER BY name")
	if err != nil {
		// Without the notes it is a database of somebody else with the same name.
		return nil //nolint:nilerr // it counts as any other database
	}

	was := ""

	made = slices.DeleteFunc(made, func(name string) bool {
		if value, is := strings.CutPrefix(name, instrumentNote); is {
			was = value

			return true
		}

		return !slices.Contains(there, name)
	})

	return fmt.Errorf("%w. Look whether anybody used them since, and then: %s%s", ErrKilled, drops(append(made, helperSchema)), s.switchedBack(ctx, was))
}

// switchedBack puts the watching of locks back as the run that was killed found it, and says so.
func (s *Server) switchedBack(ctx context.Context, was string) string {
	if was == "" {
		return ""
	}

	// The note can be written by anybody who can write there.
	if was != on && was != "NO" {
		return ""
	}

	now, err := s.strings(ctx, "SELECT enabled FROM performance_schema.setup_instruments WHERE name = 'wait/lock/metadata/sql/mdl'")
	if err != nil || len(now) != 1 || now[0] == was {
		return ""
	}

	if _, err := s.pool.ExecContext(ctx, "UPDATE performance_schema.setup_instruments SET enabled = ? WHERE name = 'wait/lock/metadata/sql/mdl'", was); err != nil {
		return ". The instrument of metadata locks in performance_schema was switched on by that run and is still on: " +
			"UPDATE performance_schema.setup_instruments SET enabled = '" + was + "' WHERE name = 'wait/lock/metadata/sql/mdl';"
	}

	return ". The instrument of metadata locks in performance_schema was switched on by that run, and is " + was + " again"
}

// drops is what removes these databases.
func drops(schemas []string) string {
	lines := make([]string, 0, len(schemas))
	for _, schema := range schemas {
		lines = append(lines, "DROP DATABASE "+sqltext.Quote(schema)+";")
	}

	return strings.Join(lines, " ")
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

// claim takes the lock that says that a run is going on, before anything else. It is there for as long as its session,
// also when the run is killed.
func (s *Server) claim(ctx context.Context) error {
	session, err := s.pool.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open a session: %w", err)
	}

	s.keeper = session

	var got sql.NullInt64
	if err := session.QueryRowContext(ctx, "SELECT GET_LOCK(?, 2)", claimLock).Scan(&got); err != nil || got.Int64 != 1 {
		return errors.Join(ErrBusy, err)
	}

	return nil
}

// settle makes the database that tells the next run whose the others are.
func (s *Server) settle(ctx context.Context) error {
	if _, err := s.keeper.ExecContext(ctx, "CREATE DATABASE "+sqltext.Quote(helperSchema)); err != nil {
		return taken(helperSchema, err)
	}

	s.schemas, s.made = append(s.schemas, helperSchema), map[object]string{}

	return s.own(ctx, "made", func() error {
		return each(ctx, s.keeper, "CREATE TABLE "+notes+" (name VARCHAR(64) PRIMARY KEY) ENGINE=InnoDB")
	})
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

	s.schemas = append(s.schemas, s.fold(schema))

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
	if s.instrument == on {
		return nil
	}

	// A run that is killed cannot switch it off again. The next one reads here how it was.
	if _, err := s.keeper.ExecContext(ctx, "INSERT INTO "+notes+" VALUES (?)", instrumentNote+s.instrument); err != nil {
		return fmt.Errorf("note how the locks were watched: %w", err)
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

const noDatabase = 1008

// clean removes the databases that this run made. One that holds something else stays, with the notes that say whose it is.
func (s *Server) clean(ctx context.Context) error {
	if len(s.schemas) == 0 && s.instrument == "" {
		return nil
	}

	// The next run may start as soon as this one ends.
	defer func() { _ = each(ctx, s.keeper, "DO RELEASE_LOCK('"+claimLock+"')") }() //nolint:errcheck // the end of the session does it too

	err := s.back(ctx)
	if err == nil {
		err = s.halt(ctx)
	}

	if err != nil {
		return fmt.Errorf("%w. What this run made may still be there. Look at it, and then: %s", err, remedy(s.schemas))
	}

	var problems []error

	if s.instrument != "" && s.instrument != on {
		_, err := s.pool.ExecContext(ctx, "UPDATE performance_schema.setup_instruments SET enabled = ? WHERE name = 'wait/lock/metadata/sql/mdl'", s.instrument)
		problems = append(problems, err)
	}

	left, failed := s.sweep(ctx)
	problems = append(problems, failed...)

	if len(left) > 0 {
		problems = append(problems, fmt.Errorf("%w. Look at what is left, and when nobody needs it: %s", ErrLeft, remedy(left)))
	}

	return errors.Join(problems...)
}

// sweep drops the databases of this run, and returns those that stay and why.
func (s *Server) sweep(ctx context.Context) (left []string, problems []error) {
	// The notes go last, and only when no other database is left that they are about.
	for _, schema := range slices.Backward(s.schemas) {
		if schema == helperSchema && len(left) > 0 {
			continue
		}

		if err := s.remove(ctx, schema); err != nil {
			problems, left = append(problems, err), append(left, schema)
		}
	}

	return left, problems
}

// remedy removes these databases and the notes about them.
func remedy(schemas []string) string {
	return drops(append(slices.DeleteFunc(slices.Clone(schemas), func(schema string) bool { return schema == helperSchema }), helperSchema))
}

// back waits a moment for a server that starts again.
func (s *Server) back(ctx context.Context) error {
	for started := time.Now(); ; time.Sleep(retryEvery) {
		err := s.pool.PingContext(ctx)
		if err == nil || time.Since(started) > goneAfter || ctx.Err() != nil {
			return err //nolint:wrapcheck // the caller says what it means
		}
	}
}

// remove drops a database when all that it holds was made by this run.
func (s *Server) remove(ctx context.Context, schema string) error {
	strangers, err := s.foreign(ctx)
	if err != nil {
		return err
	}

	if at := slices.IndexFunc(strangers, func(found object) bool { return found.schema == schema }); at >= 0 {
		return fmt.Errorf("%w: the database %s, because it holds %s, which is not what lockcost made", ErrLeft, schema, strangers[at])
	}

	_, err = s.pool.ExecContext(ctx, "DROP DATABASE "+sqltext.Quote(schema))
	if said, ok := errors.AsType[*mysql.MySQLError](err); err != nil && (!ok || said.Number != noDatabase) {
		return fmt.Errorf("remove the database %s: %w", schema, err)
	}

	if schema != helperSchema {
		if _, err := s.pool.ExecContext(ctx, "DELETE FROM "+notes+" WHERE name = ?", schema); err != nil {
			return fmt.Errorf("forget the database %s: %w", schema, err)
		}
	}

	return nil
}
