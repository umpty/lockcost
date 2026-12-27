package lab

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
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
	// Grown is how much larger the table is on disk.
	Grown int64
	// Refused is the error of the server when it did not take the statement.
	Refused error
}

// Run runs a statement as it was written. Meanwhile other sessions read and write the watched tables.
func (l *Lab) Run(ctx context.Context, statement string, watched []sqltext.Name) (Run, error) {
	before, err := l.identities(ctx)
	if err != nil {
		return Run{}, err
	}

	beats, err := l.listen(ctx, watched)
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

	result, refused := l.mover.ExecContext(ctx, statement)

	ended := time.Now()

	beats.end()

	if ctx.Err() != nil {
		return run, fmt.Errorf("run %s: %w", Short(statement), ctx.Err())
	}

	run.Took, run.Refused = ended.Sub(started), refused
	run.Stalls = beats.stalls(started, ended)

	if refused == nil {
		if run.Copied, err = result.RowsAffected(); err != nil {
			return run, fmt.Errorf("run %s: %w", Short(statement), err)
		}
	}

	operationsAfter, bytesAfter, err := l.disk(ctx)
	if err != nil {
		return run, err
	}

	run.Operations, run.Bytes = operationsAfter-operations, bytesAfter-bytes

	after, err := l.identities(ctx)
	if err != nil {
		return run, err
	}

	for name, id := range before {
		if now, still := after[name]; still && now != id {
			run.Rebuilt = true
		}
	}

	return run, nil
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
		FROM performance_schema.global_status WHERE variable_name LIKE 'Innodb_%'`).Scan(&operations, &bytes)
	if err != nil {
		return 0, 0, fmt.Errorf("read what the disk did: %w", err)
	}

	return operations, bytes, nil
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
func (l *Lab) listen(ctx context.Context, tables []sqltext.Name) (*beats, error) {
	ctx, stop := context.WithCancel(ctx)
	heard := &beats{stop: stop}

	for _, table := range tables {
		for _, writes := range []bool{false, true} {
			query := "SELECT * FROM " + table.String() + " LIMIT 1"
			if writes {
				query += " FOR UPDATE"
			}

			session, err := l.session(ctx, l.Schema)
			if err == nil {
				err = touch(ctx, session, query)
			}

			if err != nil {
				heard.end()

				return nil, fmt.Errorf("watch %s: %w", table, err)
			}

			heard.group.Go(func() {
				defer session.Close() //nolint:errcheck // the session has nothing left to lose

				heard.pulse(ctx, session, query, beat{table: table, writes: writes})
			})
		}
	}

	return heard, nil
}

func (b *beats) pulse(ctx context.Context, session *sql.Conn, query string, about beat) {
	for ctx.Err() == nil {
		about.from = time.Now()
		err := touch(context.WithoutCancel(ctx), session, query)
		about.to = time.Now()

		b.lock.Lock()
		b.slow = append(b.slow, about)
		b.lock.Unlock()

		// The table is gone or renamed. How long that took to find out is kept.
		if err != nil {
			return
		}

		time.Sleep(betweenBeats)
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

// touch runs a query and reads all of its answer.
func touch(ctx context.Context, session *sql.Conn, query string) error {
	rows, err := session.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("%s: %w", Short(query), err)
	}

	for rows.Next() {
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s: %w", Short(query), err)
	}

	return rows.Close() //nolint:wrapcheck // the query went through
}
