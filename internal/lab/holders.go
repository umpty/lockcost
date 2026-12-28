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

// Use is what a session does with a table.
type Use string

// Reading leaves the rows as they are. Writing locks one.
const (
	Reading Use = "reading"
	Writing Use = "writing"
)

type holder struct {
	table   sqltext.Name
	session *sql.Conn
	number  int64
}

// Holders runs a statement while a transaction is open on each of the tables, and ends each one
// when the statement turns out to wait for it.
func (l *Lab) Holders(ctx context.Context, statement string, tables []sqltext.Name, use Use) (waits []Wait, refused, err error) {
	read, err := l.permit(ctx, statement)
	if err != nil {
		return nil, nil, err
	}

	holders, err := l.hold(ctx, tables, use)

	defer func() { err = errors.Join(err, releaseAll(ctx, holders)) }()

	if err != nil {
		return nil, nil, err
	}

	waits, refused, holders, err = l.outlast(ctx, read, holders, use)

	return waits, refused, err
}

// outlast runs the statement and lets go of the tables one after the other, each when the statement waits for it.
func (l *Lab) outlast(ctx context.Context, read sqltext.Statement, holders []holder, use Use) (waits []Wait, refused error, left []holder, err error) { //nolint:revive // the holders that are left have to be released by the caller
	done := make(chan error, 1)

	go func() { done <- l.attempt(ctx, read) }()

	for moved := time.Now(); ; {
		select {
		case refused := <-done:
			return waits, refused, holders, errors.Join(ctx.Err(), l.seal(ctx))
		case <-time.After(poll):
		}

		var released []Wait

		released, holders, err = l.yield(ctx, holders, use)
		if err == nil && len(holders) > 0 && time.Since(moved) > stuckAfter {
			err = ErrStuck
		}

		if err != nil {
			l.interrupt(ctx, done)

			return waits, nil, holders, errors.Join(err, l.seal(context.WithoutCancel(ctx)))
		}

		if len(released) > 0 {
			moved, waits = time.Now(), append(waits, released...)
		}
	}
}

func (l *Lab) attempt(ctx context.Context, read sqltext.Statement) error {
	_, err := l.carry(ctx, read)

	return err
}

func releaseAll(ctx context.Context, holders []holder) error {
	problems := make([]error, 0, len(holders))
	for _, left := range holders {
		problems = append(problems, left.release(ctx))
	}

	return errors.Join(problems...)
}

// yield ends the transactions that the statement waits for now, and returns which those were and which are left.
func (l *Lab) yield(ctx context.Context, holders []holder, use Use) (released []Wait, left []holder, err error) {
	blocking, err := l.blocking(ctx)
	if err != nil {
		return nil, holders, err
	}

	for _, held := range holders {
		if !slices.Contains(blocking, held.number) {
			left = append(left, held)

			continue
		}

		released = append(released, Wait{Table: held.table, Writes: use == Writing})
		err = errors.Join(err, held.release(ctx))
	}

	return released, left, err
}

// hold opens a transaction on each of the tables. A view cannot be held for writing.
func (l *Lab) hold(ctx context.Context, tables []sqltext.Name, use Use) ([]holder, error) {
	var holders []holder

	for _, table := range tables {
		found, err := l.Find(ctx, table)
		if err != nil {
			return holders, err
		}

		if found.View && use == Writing {
			continue
		}

		opened, err := l.open(ctx, table, use)
		if err != nil {
			return holders, err
		}

		holders = append(holders, opened)
	}

	return holders, nil
}

// interrupt ends the statement that runs and waits until it is gone.
func (l *Lab) interrupt(ctx context.Context, done <-chan error) {
	_, _ = l.pool.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("KILL QUERY %d", l.movers)) //nolint:errcheck // it may have ended by itself

	<-done //nolint:errcheck // it is the error of having been stopped
}

// open starts a transaction that read a table, or that also locked a row and was ready to write.
func (l *Lab) open(ctx context.Context, table sqltext.Name, use Use) (holder, error) {
	session, err := l.session(ctx, l.Schema)
	if err != nil {
		return holder{}, err
	}

	opened := holder{table: table, session: session}

	steps := []string{"START TRANSACTION", everything(table) + " LIMIT 1"}

	if use == Writing {
		changes, err := l.changes(ctx, table)
		if err != nil {
			return holder{}, errors.Join(err, session.Close())
		}

		steps = append(append(steps, everything(table)+" LIMIT 1 FOR UPDATE"), changes...)
	}

	for _, step := range steps {
		// A change that a trigger refuses is none that a program makes.
		if err := touch(ctx, session, step); err != nil && (gone(err) || !strings.HasSuffix(step, " WHERE 1 = 0")) {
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
