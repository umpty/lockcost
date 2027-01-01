package lab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	betweenBeats = time.Millisecond
	patient      = 3600
)

// Stall is the longest time that another session waited for a table while a statement ran.
type Stall struct {
	Table  sqltext.Name
	Reads  time.Duration
	Writes time.Duration
}

// Run is what one statement did.
type Run struct {
	Took   time.Duration
	Stalls []Stall
	// Copied is how many rows went through the server one by one.
	Copied int64
	// Rebuilt says that the table was written anew.
	Rebuilt bool
	// Operations and Bytes are what the server read and wrote on its disk.
	Operations int64
	Bytes      int64
	// Held are the tables of which rows the statement kept locked, as the server told while it ran.
	Held []sqltext.Name
	// LockedUp says that the statement and a write of somebody else waited for each other.
	LockedUp bool
	// Lockup is how long the statement waited for a write of somebody else that waited for it, which the server ends after
	// innodb_lock_wait_timeout. It is not in Took, because it does not grow with the table.
	Lockup time.Duration
	// Grown is how much larger the table is on disk.
	Grown int64
	// Refused is the error of the server when it did not take the statement.
	Refused error
}

// Run runs a statement as it was written. Meanwhile other sessions read and write the watched tables.
func (l *Lab) Run(ctx context.Context, statement string, watched []sqltext.Name) (Run, error) {
	read, err := l.permit(ctx, statement)
	if err != nil {
		return Run{}, err
	}

	before, err := l.identities(ctx)
	if err != nil {
		return Run{}, err
	}

	// Once is enough to see that an edit of a parent and the statement wait for each other, and each time costs as long as the
	// server lets the edit wait. Later runs leave edits and deletes of those parents out.
	beats, err := l.listen(ctx, watched, l.spared(statement, read, watched))
	if err != nil {
		return Run{}, err
	}

	operations, bytes, err := l.disk(ctx)
	if err != nil {
		beats.end()

		return Run{}, err
	}

	run := Run{}
	started := time.Now()

	holding := &rowLocks{stop: func() {}}
	if len(watched) > 0 {
		holding = l.holdsRows(ctx, watched)
	}

	copied, refused := l.carry(ctx, read)

	ended := time.Now()

	run.Held, run.LockedUp = holding.end()

	beats.end()

	if ctx.Err() != nil {
		return run, fmt.Errorf("run %s: %w", Short(statement), ctx.Err())
	}

	err = l.seal(ctx)
	if err != nil {
		return run, err
	}

	run.Took, run.Copied, run.Refused = ended.Sub(started), copied, refused
	run.Stalls = beats.stalls(started, ended)
	run.Lockup = l.lockup(ctx, &run)
	l.remember(statement, &run)

	operationsAfter, bytesAfter, err := l.disk(ctx)
	if err != nil {
		return run, err
	}

	run.Operations, run.Bytes = operationsAfter-operations, bytesAfter-bytes

	after, err := l.identities(ctx)
	if err != nil {
		return run, err
	}

	run.Rebuilt = rebuilt(before, after)

	return run, nil
}

// spared lists the tables of which no rows are deleted or edited next to a statement. A drop does not go through rows,
// and it would only wait for such a delete and all that it takes with it further down.
func (l *Lab) spared(statement string, read sqltext.Statement, watched []sqltext.Name) []sqltext.Name {
	if read.Read().Kind != sqltext.DropTable {
		return l.lockups[statement]
	}

	spared := make([]sqltext.Name, 0, len(watched))
	for _, table := range watched {
		spared = append(spared, l.Same(table))
	}

	return spared
}

// remember keeps what was seen of a lockup for the later runs of a statement, which no longer set the stage for it.
func (l *Lab) remember(statement string, run *Run) {
	if run.LockedUp {
		l.lockups[statement] = run.Held
	} else if held, known := l.lockups[statement]; known {
		run.LockedUp, run.Held = true, held
	}
}

// lockup takes the wait that the server ended by its limit off the time of a statement that held rows of other tables.
func (l *Lab) lockup(ctx context.Context, run *Run) time.Duration {
	if !run.LockedUp {
		return 0
	}

	var seconds int64
	if err := l.pool.QueryRowContext(ctx, "SELECT @@innodb_lock_wait_timeout").Scan(&seconds); err != nil {
		return 0
	}

	limit := time.Duration(seconds) * time.Second
	if run.Took < limit {
		return 0
	}

	run.Took -= limit

	return limit
}

// rebuilt reports whether a table was written anew. Its number changes then, also when it gets another name in the same
// statement. Tables that only change places keep theirs.
func rebuilt(before, after map[string]int64) bool {
	left, came := map[int64]bool{}, map[int64]bool{}

	for _, id := range before {
		left[id] = true
	}

	for _, id := range after {
		if !left[id] {
			came[id] = true
		}

		delete(left, id)
	}

	return len(left) > 0 && len(came) > 0
}

// permit reads a statement and refuses one that could reach what does not belong to this run.
func (l *Lab) permit(ctx context.Context, statement string) (sqltext.Statement, error) {
	read, err := sqltext.One(statement, 1, l.Dialect)
	if err != nil {
		return read, err //nolint:wrapcheck // it says what is wrong with the statement
	}

	if err := l.allowed(ctx, read); err != nil {
		return read, err
	}

	return read, l.guard(ctx, read.Mentions)
}

// move runs a statement of which only the effect matters.
func (l *Lab) move(ctx context.Context, statement string) error {
	read, err := l.permit(ctx, statement)
	if err != nil {
		return err
	}

	_, err = l.carry(ctx, read)

	return errors.Join(err, l.seal(ctx))
}

// carry runs a statement in the session that migrates and returns how many rows went through the server.
func (l *Lab) carry(ctx context.Context, read sqltext.Statement) (int64, error) {
	statement := read.Patient()

	if read.Read().Kind == sqltext.Optimize {
		return 0, l.maintain(ctx, statement)
	}

	result, err := l.mover.ExecContext(ctx, statement)
	if err != nil {
		return 0, err //nolint:wrapcheck // the caller reads the number of the error
	}

	return result.RowsAffected() //nolint:wrapcheck // it cannot fail with this driver
}

var errMaintain = errors.New("the server could not do it")

// maintain runs OPTIMIZE TABLE, which tells what went wrong in its rows and not as an error.
func (l *Lab) maintain(ctx context.Context, statement string) error {
	rows, err := l.mover.QueryContext(ctx, statement)
	if err != nil {
		return err //nolint:wrapcheck // the caller reads the number of the error
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	var problems []error

	for rows.Next() {
		var table, operation, kind, text string
		if err := rows.Scan(&table, &operation, &kind, &text); err != nil {
			return fmt.Errorf("read what the server did: %w", err)
		}

		if strings.EqualFold(kind, "error") {
			problems = append(problems, fmt.Errorf("%w: %s", errMaintain, text))
		}
	}

	return errors.Join(append(problems, rows.Err())...)
}

// identities returns the number of each table, which changes when it is written anew.
func (l *Lab) identities(ctx context.Context) (map[string]int64, error) {
	all, err := l.inside(ctx)
	if err != nil {
		return nil, err
	}

	identities := map[string]int64{}
	for _, found := range all {
		identities[found.name] = found.id
	}

	return identities, nil
}

func (l *Lab) disk(ctx context.Context) (operations, bytes int64, err error) {
	err = l.pool.QueryRowContext(ctx, `SELECT
		CAST(SUM(IF(variable_name IN ('Innodb_buffer_pool_reads', 'Innodb_buffer_pool_read_ahead', 'Innodb_buffer_pool_pages_flushed'), variable_value, 0)) AS SIGNED),
		CAST(SUM(IF(variable_name IN ('Innodb_data_read', 'Innodb_data_written'), variable_value, 0)) AS SIGNED)
		FROM `+l.counters()+` WHERE variable_name LIKE 'Innodb_%'`).Scan(&operations, &bytes)
	if err != nil {
		return 0, 0, fmt.Errorf("read what the disk did: %w", err)
	}

	return operations, bytes, nil
}

// counters is the table with what the server counts about itself.
func (s *Server) counters() string {
	if s.Dialect.MariaDB {
		return "information_schema.global_status"
	}

	return "performance_schema.global_status"
}

type beat struct {
	table    sqltext.Name
	writes   bool
	from, to time.Time
}

type beats struct {
	stop  context.CancelFunc
	group sync.WaitGroup
	lock  sync.Mutex
	slow  []beat
}

func (b *beats) end() {
	b.stop()
	b.group.Wait()
}

// listen starts a reader and a writer for each table and returns when each got through once.
func (l *Lab) listen(ctx context.Context, tables, spare []sqltext.Name) (*beats, error) {
	ctx, stop := context.WithCancel(ctx)
	heard := &beats{stop: stop}

	for _, table := range tables {
		for _, writes := range []bool{false, true} {
			about := &beat{table: table, writes: writes}

			session, act, err := l.prepared(ctx, about, tables)
			if err != nil {
				heard.end()

				return nil, fmt.Errorf("watch %s: %w", table, err)
			}

			if slices.Contains(spare, l.Same(table)) {
				act.removes, act.edits = nil, nil
			}

			heard.start(ctx, session, act, about)

			if len(act.edits) > 0 {
				if err := l.editing(ctx, heard, about, act.edits); err != nil {
					heard.end()

					return nil, fmt.Errorf("watch %s: %w", table, err)
				}
			}
		}
	}

	return heard, nil
}

// start keeps a witness at work until the statement is done.
func (b *beats) start(ctx context.Context, session *sql.Conn, act *witness, about *beat) {
	mine := *about

	b.group.Go(func() {
		defer session.Close() //nolint:errcheck // the session has nothing left to lose

		b.pulse(ctx, session, act, &mine)
	})
}

// editing adds the session that edits rows of a table that others refer to.
func (l *Lab) editing(ctx context.Context, heard *beats, about *beat, edits []removal) error {
	session, err := l.session(ctx, l.Schema)
	if err != nil {
		return err
	}

	heard.start(ctx, session, &witness{removes: edits}, about)

	return nil
}

// prepared opens a session that did its work once.
func (l *Lab) prepared(ctx context.Context, about *beat, others []sqltext.Name) (*sql.Conn, *witness, error) {
	session, err := l.session(ctx, l.Schema)
	if err != nil {
		return nil, nil, err
	}

	act := reader(about.table)
	if about.writes {
		act, err = l.writer(ctx, session, about.table, others)
	}

	if err == nil {
		err = act.act(ctx, session)
	}

	if err != nil {
		return nil, nil, errors.Join(err, session.Close())
	}

	return session, act, nil
}

func (b *beats) pulse(ctx context.Context, session *sql.Conn, act *witness, about *beat) {
	for ctx.Err() == nil {
		about.from = time.Now()
		err := act.act(context.WithoutCancel(ctx), session)
		about.to = time.Now()

		b.lock.Lock()
		b.slow = append(b.slow, *about)
		b.lock.Unlock()

		// The table is gone or renamed. How long that took to find out is kept.
		if err != nil {
			return
		}

		// Work that takes long is done less often, so that the statement gets its turn.
		select {
		case <-ctx.Done():
		case <-time.After(max(betweenBeats, min(longestRest, about.to.Sub(about.from)))):
		}
	}
}

// stalls returns the longest wait on each table within the time that the statement ran.
func (b *beats) stalls(started, ended time.Time) []Stall {
	var stalls []Stall

	for _, about := range b.slow {
		at := slices.IndexFunc(stalls, func(s Stall) bool { return s.Table == about.table })
		if at < 0 {
			at = len(stalls)
			stalls = append(stalls, Stall{Table: about.table})
		}

		from, to := about.from, about.to
		if from.Before(started) {
			from = started
		}

		if to.After(ended) {
			to = ended
		}

		if about.writes {
			stalls[at].Writes = max(stalls[at].Writes, to.Sub(from))
		} else {
			stalls[at].Reads = max(stalls[at].Reads, to.Sub(from))
		}
	}

	return stalls
}

// everything is the query of a program that reads all columns of a row.
func everything(table sqltext.Name) string {
	return "SELECT * FROM " + table.String() //nolint:unqueryvet // the columns differ for each table
}

// touch runs a query and reads all of its answer.
func touch(ctx context.Context, session *sql.Conn, query string) error {
	rows, err := session.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("%s: %w", Short(query), err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	more := rows.Next()
	for more {
		more = rows.Next()
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s: %w", Short(query), err)
	}

	return nil
}
