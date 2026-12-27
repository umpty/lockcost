package lab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	poll       = 2 * time.Millisecond
	stuckAfter = 60 * time.Second
	renewed    = 150 * time.Millisecond
)

// ErrStuck says that a statement waited for something that could not be found.
var ErrStuck = errors.New("the statement waits and it is not known for what")

// Wait says that a statement does not go on while a transaction is open that used a table.
type Wait struct {
	// Table is what the open transaction used.
	Table sqltext.Name
	// Writes says that it changed or locked a row. A transaction that only read did not hold the statement up.
	Writes bool
}

type holder struct {
	table   sqltext.Name
	session *sql.Conn
	number  int64
}

// Holders runs a statement while a transaction is open on each of the tables, and ends each one
// when the statement turns out to wait for it.
func (l *Lab) Holders(ctx context.Context, statement string, tables []sqltext.Name, writes bool) (waits []Wait, refused, err error) {
	var holders []holder

	defer func() {
		for _, left := range holders {
			err = errors.Join(err, left.release(ctx))
		}
	}()

	for _, table := range tables {
		if _, view, _, err := l.Find(ctx, table); err != nil {
			return nil, nil, err
		} else if view && writes {
			continue
		}

		opened, err := l.hold(ctx, table, writes)
		if err != nil {
			return nil, nil, err
		}

		holders = append(holders, opened)
	}

	done := make(chan error, 1)

	go func() {
		_, err := l.mover.ExecContext(ctx, statement)
		done <- err
	}()

	moved := time.Now()

	for {
		select {
		case refused := <-done:
			return waits, refused, ctx.Err() //nolint:wrapcheck // the caller knows its own context
		case <-time.After(poll):
		}

		blocking, err := l.blocking(ctx)
		if err != nil {
			l.interrupt(ctx, done)

			return waits, nil, err
		}

		for _, number := range blocking {
			at := slices.IndexFunc(holders, func(h holder) bool { return h.number == number })
			if at < 0 {
				continue
			}

			waits = append(waits, Wait{Table: holders[at].table, Writes: writes})
			released := holders[at]
			holders = slices.Delete(holders, at, at+1)
			moved = time.Now()

			if err := released.release(ctx); err != nil {
				l.interrupt(ctx, done)

				return waits, nil, err
			}
		}

		if len(holders) > 0 && time.Since(moved) > stuckAfter {
			l.interrupt(ctx, done)

			return waits, nil, ErrStuck
		}
	}
}

// interrupt ends the statement that runs and waits until it is gone.
func (l *Lab) interrupt(ctx context.Context, done <-chan error) {
	_, _ = l.pool.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("KILL QUERY %d", l.movers)) //nolint:errcheck // it may have ended by itself

	<-done
}

// hold opens a transaction that read a table, or that also locked a row and was ready to write.
func (l *Lab) hold(ctx context.Context, table sqltext.Name, writes bool) (holder, error) {
	session, err := l.session(ctx, l.Schema)
	if err != nil {
		return holder{}, err
	}

	opened := holder{table: table, session: session}

	steps := []string{"START TRANSACTION", "SELECT * FROM " + table.String() + " LIMIT 1"}
	if writes {
		steps = append(steps, "SELECT * FROM "+table.String()+" LIMIT 1 FOR UPDATE", "DELETE FROM "+table.String()+" WHERE 1 = 0")
	}

	for _, step := range steps {
		if err := touch(ctx, session, step); err != nil {
			return holder{}, errors.Join(fmt.Errorf("open a transaction on %s: %w", table, err), session.Close())
		}
	}

	if err := session.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&opened.number); err != nil {
		return holder{}, errors.Join(fmt.Errorf("open a transaction on %s: %w", table, err), session.Close())
	}

	return opened, nil
}

func (h holder) release(ctx context.Context) error {
	return errors.Join(each(context.WithoutCancel(ctx), h.session, "ROLLBACK"), h.session.Close())
}

// blocking lists the sessions that the migrating session waits for, by metadata lock or by row lock.
func (l *Lab) blocking(ctx context.Context) ([]int64, error) {
	numbers, err := l.numbers(ctx, `SELECT DISTINCT holder.processlist_id
		FROM performance_schema.threads mover
		JOIN performance_schema.metadata_locks wanted ON wanted.owner_thread_id = mover.thread_id AND wanted.lock_status = 'PENDING'
		JOIN performance_schema.metadata_locks held ON held.object_type = wanted.object_type
			AND held.object_schema <=> wanted.object_schema AND held.object_name <=> wanted.object_name
			AND held.lock_status = 'GRANTED' AND held.owner_thread_id <> wanted.owner_thread_id
			AND NOT (wanted.lock_type IN ('SHARED_NO_WRITE', 'SHARED_READ_ONLY') AND held.lock_type IN ('SHARED', 'SHARED_HIGH_PRIO', 'SHARED_READ', 'SHARED_READ_ONLY'))
			AND NOT (wanted.lock_type LIKE 'SHARED%' AND wanted.lock_type NOT LIKE 'SHARED_NO%' AND wanted.lock_type <> 'SHARED_READ_ONLY')
		JOIN performance_schema.threads holder ON holder.thread_id = held.owner_thread_id
		WHERE mover.processlist_id = ? AND holder.processlist_id IS NOT NULL`, l.movers)
	if err != nil || len(numbers) > 0 {
		return numbers, err
	}

	if l.Dialect.MariaDB || l.Dialect.Version < eight {
		// InnoDB answers from a copy that it renews only when nobody asked for a tenth of a second.
		if time.Since(l.asked) < renewed {
			return nil, nil
		}

		defer func() { l.asked = time.Now() }()

		return l.numbers(ctx, `SELECT DISTINCT holder.trx_mysql_thread_id FROM information_schema.innodb_lock_waits waits
			JOIN information_schema.innodb_trx mover ON mover.trx_id = waits.requesting_trx_id
			JOIN information_schema.innodb_trx holder ON holder.trx_id = waits.blocking_trx_id
			WHERE mover.trx_mysql_thread_id = ?`, l.movers)
	}

	return l.numbers(ctx, `SELECT DISTINCT holder.processlist_id FROM performance_schema.data_lock_waits waits
		JOIN performance_schema.threads mover ON mover.thread_id = waits.requesting_thread_id
		JOIN performance_schema.threads holder ON holder.thread_id = waits.blocking_thread_id
		WHERE mover.processlist_id = ?`, l.movers)
}

func (l *Lab) numbers(ctx context.Context, query string, arguments ...any) ([]int64, error) {
	rows, err := l.pool.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("look at the locks: %w", err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	var numbers []int64

	for rows.Next() {
		var number int64
		if err := rows.Scan(&number); err != nil {
			return nil, fmt.Errorf("look at the locks: %w", err)
		}

		numbers = append(numbers, number)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("look at the locks: %w", err)
	}

	return numbers, nil
}
