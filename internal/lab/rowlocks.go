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
)

// rowLocks watches which tables the statement holds rows of while it runs, other than by waiting. A copy of a table with
// a key keeps rows of the parent locked, on some versions and not on others, and the server can tell which.
type rowLocks struct {
	stop  context.CancelFunc
	group sync.WaitGroup
	lock  sync.Mutex
	held  []sqltext.Name
}

// holdsRows starts to look at the rows that the session that migrates holds. It does nothing where the server cannot tell.
func (l *Lab) holdsRows(ctx context.Context) *rowLocks {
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

			names, err := l.names(ctx, `SELECT DISTINCT locks.object_schema, locks.object_name FROM performance_schema.data_locks locks
				JOIN performance_schema.threads threads ON threads.thread_id = locks.thread_id
				WHERE locks.lock_type = 'RECORD' AND threads.processlist_id = ?`, l.movers)
			if err != nil {
				continue
			}

			watching.lock.Lock()
			for _, name := range names {
				if same := l.Same(name); !slices.Contains(watching.held, same) {
					watching.held = append(watching.held, same)
				}
			}
			watching.lock.Unlock()
		}
	})

	return watching
}

// end stops looking and returns the tables of which rows were held.
func (r *rowLocks) end() []sqltext.Name {
	r.stop()
	r.group.Wait()

	return r.held
}
