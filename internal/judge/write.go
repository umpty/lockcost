package judge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	sampleRows = 2000
	smallTable = 10000
	// apart keeps the keys of a table that gets rows away from those of the tables they come from.
	apart = 1 << 20
)

// writing is a change of rows with every table that it can reach.
type writing struct {
	text string
	// target is the table that gets the rows of an INSERT.
	target *sqltext.Name
	// rereads says that its rows are also read.
	rereads bool
	// named are the tables of the statement itself, and reached those that keys, triggers and views add.
	named   []sqltext.Name
	reached []sqltext.Name
	// calls says that a function takes part, which can touch any table.
	calls bool
	// finds are the columns that are compared with one value each.
	finds  []string
	shapes map[sqltext.Name]*lab.Shape
	kept   *lab.Snapshot
}

func (w *writing) all() []sqltext.Name { return slices.Concat(w.named, w.reached) }

var errMadeUp = errors.New("the server refused it on made-up rows, which says nothing about those of production")

// write answers for a change of rows, which keeps each row that it read locked until it commits.
func (j *Judge) write(ctx context.Context, answer *Answer, change *sqltext.Change) error {
	work, err := j.reaches(ctx, answer.Statement, change)
	if err != nil {
		return err
	}

	defer j.blur(work)

	refused, err := j.tried(ctx, answer, work)
	if err != nil {
		return err
	}

	if refused != nil {
		answer.Verdict, answer.Reason = Fails, answer.Statement.Hide(refused.Error())

		return nil
	}

	err = j.spread(ctx, answer, work)
	if err != nil {
		if work.target != nil {
			j.facts.Blur(*work.target)
		}

		return errors.Join(err, j.lab.Restore(ctx, work.kept, nil))
	}

	if work.target != nil {
		j.facts.Grow(*work.target, slices.DeleteFunc(slices.Clone(work.named), func(n sqltext.Name) bool { return n == *work.target }))
	}

	return j.lab.Restore(ctx, work.kept, nil) //nolint:wrapcheck // the lab says what it did
}

// reaches finds the tables that a write names and those behind them.
func (j *Judge) reaches(ctx context.Context, statement sqltext.Statement, change *sqltext.Change) (*writing, error) {
	work := &writing{text: statement.Text, finds: statement.Finds(), shapes: map[sqltext.Name]*lab.Shape{}}

	named, err := j.mentioned(ctx, work, statement)
	if err != nil {
		return nil, err
	}

	work.named = named

	if len(change.Targets) > 0 {
		found, err := j.lab.Find(ctx, change.Targets[0])
		if err != nil {
			return nil, err //nolint:wrapcheck // the lab says what it did
		}

		if found.Exists && !found.View {
			work.target, work.rereads = &found.Name, statement.Rereads(found.Name.Table)
		}
	}

	written := work.named
	if work.target != nil {
		written = []sqltext.Name{*work.target}
	}

	inserts, updates, deletes := statement.Writes()
	for _, name := range written {
		if err := j.follow(ctx, work, name, inserts, updates, deletes); err != nil {
			return nil, err
		}
	}

	if err := j.doubtedBehind(work); err != nil {
		return nil, err
	}

	return work, j.prepare(ctx, work)
}

// doubtedBehind refuses a write that changes a table through a trigger or a key, when an earlier statement about it was not carried out.
func (j *Judge) doubtedBehind(work *writing) error {
	for _, doubt := range j.doubts {
		if at := slices.IndexFunc(work.reached, func(n sqltext.Name) bool { return doubt.Mentions(n.Table) }); at >= 0 {
			return fmt.Errorf("%w: line %d is about %s, which this changes too, and was not carried out here", errBefore, doubt.Line, work.reached[at].Table)
		}
	}

	return nil
}

func (j *Judge) prepare(ctx context.Context, work *writing) error {
	for _, name := range work.all() {
		found, err := j.lab.Find(ctx, name)
		if err == nil {
			err = j.stored(found)
		}

		if err != nil {
			return fmt.Errorf("%s: %w", name.Table, err)
		}
	}

	if err := j.shapes(ctx, work.all(), work.shapes); err != nil {
		return err
	}

	var err error

	work.kept, err = j.lab.Snapshot(ctx, work.all())

	return err //nolint:wrapcheck // the lab says what it did
}

// follow adds the tables that change by themselves when rows of this one do.
func (j *Judge) follow(ctx context.Context, work *writing, name sqltext.Name, inserts, updates, deletes bool) error {
	added, err := j.lab.Follows(ctx, name, updates, deletes)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	for _, child := range added {
		if slices.Contains(work.all(), child) {
			continue
		}

		work.reached = append(work.reached, child)

		// The server deletes or changes rows of the child, which can go on from there. It runs no triggers for that.
		err = j.follow(ctx, work, child, false, true, deletes)
		if err != nil {
			return err
		}
	}

	bodies, err := j.lab.Triggers(ctx, name, inserts, updates, deletes)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	for _, body := range bodies {
		read, unread := sqltext.One(body, 1, j.lab.Dialect)
		if unread != nil {
			work.calls = true

			continue
		}

		err = j.pull(ctx, work, read)
		if err != nil {
			return err
		}
	}

	return nil
}

// pull adds the tables that the body of a trigger uses.
func (j *Judge) pull(ctx context.Context, work *writing, body sqltext.Statement) error {
	tables, err := j.mentioned(ctx, work, body)
	if err != nil {
		return err
	}

	inserts, updates, deletes := body.Writes()

	for _, table := range tables {
		if slices.Contains(work.all(), table) {
			continue
		}

		work.reached = append(work.reached, table)

		err = j.follow(ctx, work, table, inserts, updates, deletes)
		if err != nil {
			return err
		}
	}

	return nil
}

// mentioned lists the tables that a statement names, also through views, and notes when it calls a function.
func (j *Judge) mentioned(ctx context.Context, work *writing, statement sqltext.Statement) ([]sqltext.Name, error) {
	there, err := j.lookup(ctx)
	if err != nil {
		return nil, err
	}

	tables, views, routines := there.tables, there.views, there.routines

	var found []sqltext.Name

	texts := []sqltext.Statement{statement}

	for len(texts) > 0 {
		text := texts[0]
		texts = texts[1:]
		called := text.Calls()
		work.calls = work.calls || len(called) > 0 || slices.ContainsFunc(routines, text.Mentions)

		// A procedure that production has and the schema does not can do anything.
		if slices.ContainsFunc(called, func(name string) bool { return !containsFold(routines, name) }) {
			j.blind = &statement
		}

		for _, name := range tables {
			if text.Mentions(name.Table) && !slices.Contains(found, name) {
				found = append(found, name)
			}
		}

		inner, err := j.unfold(text, views)
		if err != nil {
			return nil, err
		}

		texts = append(texts, inner...)
	}

	slices.SortFunc(found, func(a, b sqltext.Name) int { return strings.Compare(a.String(), b.String()) })

	return found, nil
}

// present is what the server has: the tables, the views and the routines.
type present struct {
	tables   []sqltext.Name
	views    map[sqltext.Name]string
	routines []string
}

func (j *Judge) lookup(ctx context.Context) (found present, err error) {
	if found.tables, err = j.lab.Tables(ctx); err != nil {
		return found, err //nolint:wrapcheck // the lab says what it did
	}

	if found.views, err = j.lab.Views(ctx); err != nil {
		return found, err //nolint:wrapcheck // the lab says what it did
	}

	found.routines, err = j.lab.Routines(ctx)

	return found, err //nolint:wrapcheck // the lab says what it did
}

func containsFold(names []string, name string) bool {
	return slices.ContainsFunc(names, func(other string) bool { return strings.EqualFold(other, name) })
}

// unfold returns the queries of the views that a statement names, and takes them out so that each comes once.
func (j *Judge) unfold(text sqltext.Statement, views map[sqltext.Name]string) ([]sqltext.Statement, error) {
	var inner []sqltext.Statement

	for name, query := range views {
		if !text.Mentions(name.Table) {
			continue
		}

		delete(views, name)

		read, err := sqltext.One(query, 1, j.lab.Dialect)
		if err != nil {
			return nil, fmt.Errorf("read the view %s: %w", name.Table, err)
		}

		inner = append(inner, read)
	}

	return inner, nil
}

// sample gives every table some rows. One that the migration made has none in production either.
func (j *Judge) sample(work *writing) func(context.Context) error {
	return func(ctx context.Context) error {
		for _, name := range work.all() {
			filling := &lab.Filling{Table: name, Rows: sampleRows, Shape: work.shapes[name]}

			if work.target != nil && name == *work.target {
				if j.isFresh(name) {
					continue
				}

				filling.Offset = apart
			}

			if _, err := j.lab.Fill(ctx, filling); err != nil {
				return err //nolint:wrapcheck // the lab says what it did
			}
		}

		return nil
	}
}

// spread tells which tables a write goes through as a whole.
func (j *Judge) spread(ctx context.Context, answer *Answer, work *writing) error {
	if len(work.all()) == 0 {
		answer.Verdict = Unjudged
		answer.Reason = "it names no table that is in the schema"

		return nil
	}

	if err := j.lab.Restore(ctx, work.kept, j.sample(work)); err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	reach, err := j.lab.Reach(ctx, work.text, work.all())
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	if reach.Refused != nil {
		return fmt.Errorf("%w: %w", errMadeUp, reach.Refused)
	}

	swept, err := j.heldUp(ctx, work, reach)
	if err != nil {
		return err
	}

	j.conclude(answer, work, reach, swept)

	return nil
}

// heldUp lists the tables in use on which others wait: those of which most rows are locked, and the target when it
// hands out its numbers to one statement at a time.
func (j *Judge) heldUp(ctx context.Context, work *writing, reach lab.Reach) ([]string, error) {
	swept := j.swept(reach)
	if work.target == nil {
		return swept, nil
	}

	// The rows that a statement adds are locked too, and nobody else knows them yet.
	if !work.rereads {
		swept = slices.DeleteFunc(swept, func(table string) bool { return table == work.target.Table })
	}

	if j.isFresh(*work.target) || slices.Contains(swept, work.target.Table) {
		return swept, nil
	}

	alone, err := j.lab.GivesNumbersAlone(ctx, *work.target)
	if err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	if alone {
		swept = append(swept, work.target.Table)
	}

	return swept, nil
}

// conclude turns what was seen of a write into a verdict. It is only a moment when nothing speaks against that.
func (j *Judge) conclude(answer *Answer, work *writing, reach lab.Reach, swept []string) {
	small, largest := j.small(work.all())
	beyond := j.large(work.reached)

	switch {
	case work.calls:
		answer.Verdict, answer.Reason = Unjudged, errCalls.Error()
	case len(j.live(work.all())) == 0:
		answer.Verdict = Free
	case small:
		answer.Verdict = Moment
		answer.Notes = append(answer.Notes, Note{Code: "small", Text: fmt.Sprintf("at most about %d rows, which stay locked until it commits", largest)})
	case len(swept) > 0 && !reach.Indexed:
		answer.Verdict, answer.Stopped = WritesWait, swept
		answer.Unmeasured = "because it is not known how many rows it changes in production"
		answer.Notes = append(answer.Notes, Note{
			Code: "rows",
			Text: "reads every row of " + strings.Join(swept, " and ") + " and keeps each one locked until it commits. Do it in parts, by primary key",
		})
	case len(beyond) > 0:
		answer.Verdict = Unjudged
		answer.Reason = "it also changes rows of " + strings.Join(beyond, " and ") +
			", by a foreign key, a trigger or a view, and how many there are in production is not known"
	case len(swept) == 0:
		narrow(answer, work, &reach)
	default:
		depends(answer)
	}
}

// narrow answers for a write that locked few of the made-up rows.
func narrow(answer *Answer, work *writing, reach *lab.Reach) {
	if len(work.named) == 1 && work.shapes[work.named[0]].Single(work.finds) {
		answer.Verdict = Moment
		answer.Notes = append(answer.Notes, Note{Code: "one", Text: "finds one row by a unique key"})

		return
	}

	if reach.Indexed || work.target == nil {
		depends(answer)

		return
	}

	answer.Verdict = Online
	answer.Unmeasured = "because it is not known how many rows it copies in production"
}

func depends(answer *Answer) {
	answer.Verdict = Unjudged
	answer.Reason = "an index can find its rows, and how many there are in production is not known"
	answer.Notes = append(answer.Notes, Note{
		Code: "explain", Text: "put EXPLAIN in front of it and run that in production: it tells how many, and changes nothing",
	})
}

// swept lists the tables in use of which a write locked most rows.
func (j *Judge) swept(reach lab.Reach) []string {
	var tables []string

	for name, share := range reach.Shares {
		if share*half >= 1 && j.isLive(name) {
			tables = append(tables, name.Table)
		}
	}

	slices.Sort(tables)

	return tables
}

// large lists the tables in use that are not known to have few rows.
func (j *Judge) large(tables []sqltext.Name) []string {
	var found []string

	for _, name := range tables {
		if small, _ := j.small([]sqltext.Name{name}); !small {
			found = append(found, name.Table)
		}
	}

	return found
}

// small reports whether all of the tables are known to have few rows, and the most that one can have.
func (j *Judge) small(tables []sqltext.Name) (small bool, most int64) {
	for _, name := range j.live(tables) {
		table, known := j.facts.Table(name)
		if !known || !table.Sized() || table.Rows*half > smallTable {
			return false, 0
		}

		most = max(most, table.Rows*half)
	}

	return true, most
}

// copies answers for a new table that is filled from others. Those are read with a lock on each row, like for INSERT ... SELECT.
func (j *Judge) copies(ctx context.Context, answer *Answer, about *subject) error {
	query, found := answer.Statement.Query()
	if !found {
		return errQuery
	}

	read, err := sqltext.One(query, answer.Statement.Line, j.lab.Dialect)
	if err != nil {
		return fmt.Errorf("%w: %w", errQuery, err)
	}

	work := &writing{shapes: map[sqltext.Name]*lab.Shape{}}
	if work.named, err = j.mentioned(ctx, work, read); err != nil {
		return err
	}

	about.sources = work.named

	// A query without tables reads no rows of anybody.
	if len(work.named) == 0 {
		answer.Verdict = Free

		return nil
	}

	err = j.prepare(ctx, work)
	if err != nil {
		return err
	}

	err = j.lab.Copy(ctx, query)
	if err != nil {
		return fmt.Errorf("%w: %w", errQuery, err)
	}

	copied := lab.Copied()
	work.text, work.target = "INSERT INTO "+copied.String()+" "+query, &copied
	if !j.isFresh(copied) {
		j.fresh = append(j.fresh, j.lab.Same(copied))
	}

	return j.spread(ctx, answer, work)
}

var errQuery = errors.New("the query that fills the table could not be tried on its own")
