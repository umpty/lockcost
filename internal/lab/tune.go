package lab

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	pageSize     = 16 << 10
	resizeLimit  = 20 * time.Second
	resizeSlack  = 1.3
	syntaxError  = 1064
	unknownWord  = 1800
	unknownWord2 = 1801
)

// Buffer sets how much memory the server has for tables. A server of somebody else keeps its own.
func (l *Lab) Buffer(ctx context.Context, size int64) error {
	if !l.Own || l.buffer == size {
		return nil
	}

	if _, err := l.pool.ExecContext(ctx, fmt.Sprintf("SET GLOBAL innodb_buffer_pool_size = %d", size)); err != nil {
		return fmt.Errorf("set the memory for tables: %w", err)
	}

	for started := time.Now(); time.Since(started) < resizeLimit; time.Sleep(retryEvery) {
		pages, err := l.numbers(ctx, "SELECT CAST(variable_value AS SIGNED) FROM "+l.counters()+" WHERE variable_name = 'Innodb_buffer_pool_pages_total'")
		if err != nil {
			return err
		}

		if len(pages) == 1 && float64(pages[0]*pageSize) < float64(size)*resizeSlack {
			break
		}
	}

	l.buffer = size

	return nil
}

// Misspelled reports whether the server does not know the words that were added to a statement.
func Misspelled(err error) bool {
	said, ok := errors.AsType[*mysql.MySQLError](err)

	return ok && slices.Contains([]uint16{syntaxError, unknownWord, unknownWord2}, said.Number)
}

// Certain reports whether a write fails for its text and the tables, whatever rows there are.
func Certain(err error) bool {
	const unknownDatabase, unknownColumn, wrongCount, unknownTable = 1049, 1054, 1136, 1109

	said, ok := errors.AsType[*mysql.MySQLError](err)

	return ok && slices.Contains([]uint16{syntaxError, unknownDatabase, unknownColumn, wrongCount, noTable, unknownTable}, said.Number)
}

// Unheard reports whether the server does not know a function or a procedure, which production can have.
func Unheard(err error) bool {
	const noRoutine, noFunction = 1305, 1630

	said, ok := errors.AsType[*mysql.MySQLError](err)

	return ok && slices.Contains([]uint16{noRoutine, noFunction}, said.Number)
}

// Said returns the message of the server without its advice.
func Said(err error) string {
	said, ok := errors.AsType[*mysql.MySQLError](err)
	if !ok {
		return err.Error()
	}

	message, _, _ := strings.Cut(said.Message, " Try ")

	return strings.TrimSuffix(message, ".")
}

// Refusal is something in the rows of a table that can make a change fail, with SQL that looks for it.
type Refusal struct {
	Code string
	Text string
	SQL  string
}

// Refusals compares a table before and after a change and tells which rows the new one does not take.
func (s *Shape) Refusals(after *Shape, table sqltext.Name, renamed map[string]string) []Refusal {
	var refusals []Refusal

	for _, added := range after.indexes {
		if slices.ContainsFunc(s.indexes, func(i index) bool { return i.columns == added.under(renamed) }) || slices.Contains(added.parts, "an expression") {
			continue
		}

		refusals = append(refusals, Refusal{
			Code: "doubles",
			Text: "fails at the end when two rows have the same " + strings.ReplaceAll(added.columns, "`", "") + ". This finds them, by reading the whole table",
			SQL: "SELECT " + added.columns + ", COUNT(*) FROM " + sqltext.Quote(table.Table) + " WHERE " + added.filled +
				" GROUP BY " + added.columns + " HAVING COUNT(*) > 1 LIMIT 5",
		})
	}

	for _, now := range after.columns {
		at := slices.IndexFunc(s.columns, func(c column) bool { return strings.EqualFold(c.name, before(renamed, now.name)) })
		if at < 0 {
			continue
		}

		was := &s.columns[at]
		if was.nullable && !now.nullable {
			refusals = append(refusals, Refusal{
				Code: "nulls",
				Text: "fails when " + now.name + " is NULL in a row, or fills in an empty value without strict mode. This counts them",
				SQL:  "SELECT COUNT(*) FROM " + sqltext.Quote(table.Table) + " WHERE " + sqltext.Quote(was.name) + " IS NULL",
			})
		}

		if was.narrows(&now) {
			refusals = append(refusals, Refusal{
				Code: "values",
				Text: now.name + " goes from " + was.full + " to " + now.full + ": fails when a value does not fit, or cuts it without strict mode",
			})
		}
	}

	return refusals
}

// under returns the columns of an index by the names that they had before the change.
func (i *index) under(renamed map[string]string) string {
	columns := i.columns

	for _, part := range i.parts {
		if old := before(renamed, part); old != part {
			columns = strings.ReplaceAll(columns, sqltext.Quote(part), sqltext.Quote(old))
		}
	}

	return columns
}

// GaveUp reports whether the server ended a statement because it had waited for a lock for as long as it may.
func GaveUp(err error) bool {
	said, ok := errors.AsType[*mysql.MySQLError](err)

	return ok && said.Number == waitedLong
}

// GaveWay reports whether the server gave a statement up because of what others did at the same time: a deadlock, or
// before MySQL 8 a rename that found the table in the middle of a check of a foreign key.
func GaveWay(err error) bool {
	const deadlock, renameFailed = 1213, 1025

	said, ok := errors.AsType[*mysql.MySQLError](err)

	return ok && (said.Number == deadlock || said.Number == renameFailed && strings.Contains(said.Message, "foreign key check"))
}
