package lab

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	// A short statement is over before a slow look is, so the first looks come quickly.
	quickLooks = 20
	quickEvery = 10 * time.Millisecond
	slowEvery  = 200 * time.Millisecond
	// stuckFor is how long the same wait has to go on before it is no passing wait.
	stuckFor = 2 * time.Second
)

// rowLocks watches which tables the statement holds rows of while it runs, other than by waiting. A copy of a table with
// a key keeps rows of the parent locked, on some versions and not on others, and the server can tell which.
type rowLocks struct {
	stop  context.CancelFunc
	group sync.WaitGroup
	lock  sync.Mutex
	held  []sqltext.Name
	// stuck is when the statement was first seen waiting for a lock for a session that waits for it, and none ended it since.
	stuck    time.Time
	lockedUp bool
}

// holdsRows starts to look at the rows that the session that migrates holds of each of these tables. It does nothing where
// the server cannot tell. Each look asks for one lock of one table, because the list of all of them can hold a million
// rows, and the server builds it with its lock system held.
func (l *Lab) holdsRows(ctx context.Context, tables []sqltext.Name) *rowLocks {
	watching := &rowLocks{stop: func() {}}
	if l.Dialect.MariaDB || l.Dialect.Version < eight {
		return watching
	}

	ctx, watching.stop = context.WithCancel(ctx)

	watching.group.Go(func() {
		for looked := 0; ; looked++ {
			wait := slowEvery
			if looked < quickLooks {
				wait = quickEvery
			}

			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}

			watching.lookForLockup(ctx, l)

			for _, table := range tables {
				if same := l.Same(table); !slices.Contains(watching.held, same) && l.holds(ctx, same) {
					watching.lock.Lock()
					watching.held = append(watching.held, same)
					watching.lock.Unlock()
				}
			}
		}
	})

	return watching
}

// lookForLockup sees whether the statement waits for the table of a session that waits for a row of the statement. The server
// does not call it a deadlock, and it lasts until innodb_lock_wait_timeout.
func (r *rowLocks) lookForLockup(ctx context.Context, l *Lab) {
	var found int

	err := l.pool.QueryRowContext(ctx, `SELECT 1 FROM performance_schema.metadata_locks pending
		JOIN performance_schema.threads mover ON mover.thread_id = pending.owner_thread_id
		WHERE mover.processlist_id = ? AND pending.lock_status = 'PENDING' AND EXISTS (
		SELECT 1 FROM performance_schema.data_lock_waits waits
		JOIN performance_schema.data_locks held ON held.engine_lock_id = waits.blocking_engine_lock_id
		WHERE held.thread_id = mover.thread_id) LIMIT 1`, l.movers).Scan(&found)
	if err != nil || found != 1 {
		r.stuck = time.Time{}

		return
	}

	if r.stuck.IsZero() {
		r.stuck = time.Now()
	}

	if time.Since(r.stuck) >= stuckFor {
		r.lockedUp = true
	}
}

// holds reports whether the session that migrates holds a row of the table now.
func (l *Lab) holds(ctx context.Context, table sqltext.Name) bool {
	var found int

	err := l.pool.QueryRowContext(ctx, `SELECT 1 FROM performance_schema.data_locks locks
		JOIN performance_schema.threads threads ON threads.thread_id = locks.thread_id
		WHERE locks.object_schema = ? AND locks.object_name = ? AND locks.lock_type = 'RECORD' AND threads.processlist_id = ? LIMIT 1`,
		table.Schema, table.Table, l.movers).Scan(&found)

	return err == nil && found == 1
}

// end stops looking and returns the tables of which rows were held, and whether the statement waited as said above.
func (r *rowLocks) end() (held []sqltext.Name, lockedUp bool) {
	r.stop()
	r.group.Wait()

	return r.held, r.lockedUp
}
