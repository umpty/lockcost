package judge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	instant   = "INSTANT"
	nocopy    = "NOCOPY"
	inplace   = "INPLACE"
	byCopy    = "COPY"
	none      = "NONE"
	shared    = "SHARED"
	exclusive = "EXCLUSIVE"

	smallBytes  = 16 << 20
	largeBytes  = 64 << 20
	largerBytes = 128 << 20
	assumedRow  = 160
	wideBuffer  = 256 << 20
	leastBuffer = 8 << 20
	mostTables  = 32
	// eight is MySQL 8.0, which locks the tables that foreign keys tie together by name.
	eight    = 80000
	mostRows = 2000000

	// steady is the time that a run may take more on a table with four times the rows without counting as growth.
	// No disk or memory gets 48 MB through in less, so what stays within it does not go through the table.
	steady   = 20 * time.Millisecond
	repeats  = 3
	brief    = 250 * time.Millisecond
	tellable = 100 * time.Millisecond
	half     = 2
	enough   = 60 * time.Second

	mostGrowth = 0.2
	lowEnd     = 0.4
	highEnd    = 1.5
)

// word is what the server says when it is asked how it would do a statement.
type word struct {
	clauses sqltext.Clauses
	guard   string
	why     string
	known   bool
}

// ways lists the ways to change a table from the best to the worst.
func (j *Judge) ways(asked sqltext.Clauses) []sqltext.Clauses {
	ways := []sqltext.Clauses{{Algorithm: instant}}
	if j.lab.Dialect.MariaDB {
		ways = append(ways, sqltext.Clauses{Algorithm: nocopy, Lock: none}, sqltext.Clauses{Algorithm: nocopy, Lock: shared})
	}

	for _, algorithm := range []string{inplace, byCopy} {
		for _, lock := range []string{none, shared, exclusive} {
			ways = append(ways, sqltext.Clauses{Algorithm: algorithm, Lock: lock})
		}
	}

	var allowed []sqltext.Clauses

	for _, way := range ways {
		if set(asked.Algorithm) && asked.Algorithm != way.Algorithm {
			continue
		}

		if set(asked.Lock) {
			way.Lock = asked.Lock
		}

		if len(allowed) == 0 || allowed[len(allowed)-1] != way {
			allowed = append(allowed, way)
		}
	}

	return allowed
}

// set reports whether a clause leaves the server no choice.
func set(value string) bool { return value != "" && value != "DEFAULT" }

// ask tries the ways on empty tables until the server takes one, and keeps what it said about the others.
func (j *Judge) ask(ctx context.Context, statement sqltext.Statement, about *subject, ways []sqltext.Clauses) (word, error) {
	if err := j.lab.Restore(ctx, about.kept, nil); err != nil {
		return word{}, err //nolint:wrapcheck // the lab says what it did
	}

	// MySQL takes INSTANT for an exchange of partitions, and then reads the whole table under a lock.
	if len(about.change.Others) > 0 {
		return word{}, nil
	}

	var said []string

	for _, way := range ways {
		guarded, can := statement.Guard(way)
		if !can {
			return word{}, nil
		}

		run, err := j.lab.Run(ctx, guarded, nil)
		if err != nil {
			return word{}, err //nolint:wrapcheck // the lab says what it did
		}

		if run.Refused == nil {
			return word{clauses: way, guard: guarded, why: reasons(said), known: true}, nil
		}

		if lab.Misspelled(run.Refused) {
			return word{}, nil
		}

		said = append(said, lab.Said(run.Refused))
	}

	return word{why: reasons(said)}, nil
}

// reasons keeps the first and the last thing that the server said.
func reasons(said []string) string {
	if len(said) == 0 {
		return ""
	}

	if first, last := said[0], said[len(said)-1]; first != last {
		return first + ". " + last
	}

	return said[0]
}

// weigh finds out how the statement works, whom it stops and for how long.
func (j *Judge) weigh(ctx context.Context, answer *Answer, about *subject) error {
	said, err := j.ask(ctx, answer.Statement, about, j.ways(answer.Statement.Asked()))
	if err != nil {
		return err
	}

	about.copied = said.clauses.Algorithm == byCopy

	seen, err := j.measure(ctx, about, &said)
	if errors.Is(err, errDeadlock) {
		j.deadlocked(answer, about)

		return nil
	}

	if err != nil && !errors.Is(err, lab.ErrRows) && !errors.Is(err, errRefused) {
		return err
	}

	if err != nil {
		answer.Unmeasured = err.Error()
	}

	if seen.contradicts(&said) {
		// The statement as it was written takes another way than the best one, by a setting of the server.
		if said, err = j.ask(ctx, answer.Statement, about, j.ways(sqltext.Clauses{Algorithm: byCopy})); err != nil {
			return err
		}

		said.guard = ""
	}

	j.decide(answer, about, &said, seen)

	err = j.refusable(ctx, answer, about)
	if err != nil {
		return err
	}

	j.estimate(answer, about, seen)
	j.note(answer, about)
	j.mayFail(answer, about)

	return nil
}

// refusable looks at what happens when a table in production refuses INSTANT, which its definition does not show.
func (j *Judge) refusable(ctx context.Context, answer *Answer, about *subject) error {
	if answer.Verdict != Moment || answer.Algorithm != instant || answer.Statement.Asked().Algorithm == instant || j.known(about.targets) {
		return nil
	}

	others := slices.DeleteFunc(j.ways(answer.Statement.Asked()), func(way sqltext.Clauses) bool { return way.Algorithm == instant })

	worst, err := j.ask(ctx, answer.Statement, about, others)
	if err != nil {
		return err
	}

	if !worst.known {
		return nil
	}

	answer.Notes = append(answer.Notes, Note{
		Code: "instant",
		Text: "a table can refuse INSTANT for reasons that its definition does not show, and --facts does. Then it is " + worst.clauses.String() +
			" and takes long",
	})

	if worst.clauses.Lock != none {
		answer.Verdict, answer.Reason = Unjudged, "INSTANT here, but not on every table with this definition, and then writes stand still"
	}

	return nil
}

func (j *Judge) known(tables []sqltext.Name) bool {
	return !slices.ContainsFunc(tables, func(name sqltext.Name) bool {
		_, known := j.facts.Table(name)

		return !known
	})
}

var (
	errRefused  = errors.New("the made-up rows were refused")
	errDeadlock = errors.New("the server gave the change up because of others")
)

// sight is what was seen of a statement on tables with rows.
type sight struct {
	runs  []lab.Run
	rows  []int64
	bytes []int64
	// operations and moved are what the disk did in the last run.
	operations int64
	moved      int64
	grown      int64
	// quiet is a run that nobody else was in the way of.
	quiet *trial
}

func (s *sight) last() *lab.Run {
	if len(s.runs) == 0 {
		return &lab.Run{}
	}

	return &s.runs[len(s.runs)-1]
}

func (s *sight) contradicts(said *word) bool {
	last := s.last()

	return said.known && (last.Copied > 0 && said.clauses.Algorithm != byCopy || last.Rebuilt && said.clauses.Algorithm == instant)
}

// grows reports whether the time goes up with the size of the table.
func (s *sight) grows() bool {
	if len(s.runs) <= 1 {
		return len(s.runs) == 1 && s.runs[0].Took > brief
	}

	small, large := s.runs[0].Took, s.runs[len(s.runs)-1].Took

	return large > brief || large-small > steady
}

// measure runs the statement on made-up rows, in two sizes, while others read and write.
func (j *Judge) measure(ctx context.Context, about *subject, said *word) (*sight, error) {
	seen := &sight{}
	size := j.size(about)

	for _, rows := range size.rows {
		once, err := j.once(ctx, about, size, rows, watched(about))
		if err != nil {
			return seen, err
		}

		// Another program on the same machine can stop everything for a moment. A lock does it each time.
		if len(stopped(&once.run, lab.Writing, said.least(lab.Writing))) > 0 && !said.locks() {
			again, err := j.once(ctx, about, size, rows, watched(about))
			if err != nil {
				return seen, err
			}

			if len(stopped(&again.run, lab.Writing, said.least(lab.Writing))) < len(stopped(&once.run, lab.Writing, said.least(lab.Writing))) || again.run.Took < once.run.Took {
				once = again
			}
		}

		seen.add(once)

		if once.run.Took > enough || said.still(&once.run) {
			break
		}
	}

	return seen, j.again(ctx, about, size, seen)
}

// again repeats what needs a second look after the runs in both sizes.
func (j *Judge) again(ctx context.Context, about *subject, size *sizing, seen *sight) error {
	if err := j.confirm(ctx, about, size, seen); err != nil {
		return err
	}

	return j.alonely(ctx, about, size, seen)
}

// alonely runs the change once more with nobody next to it, when foreign keys tie other tables to it. There the sessions of
// lockcost that edit those tables hold the change up for longer than it works, and that would be carried over to production
// as the time that it takes at least.
func (j *Judge) alonely(ctx context.Context, about *subject, size *sizing, seen *sight) error {
	if len(about.around) == 0 || len(seen.runs) == 0 {
		return nil
	}

	quiet, err := j.once(ctx, about, size, size.rows[len(size.rows)-1], nil)
	if errors.Is(err, errRefused) || errors.Is(err, errDeadlock) || errors.Is(err, lab.ErrRows) {
		return nil
	}

	seen.quiet = quiet

	return err
}

// confirm repeats a short run that took longer on more rows. Growth is there each time, and a hiccup is not.
func (j *Judge) confirm(ctx context.Context, about *subject, size *sizing, seen *sight) error {
	if err := j.restart(ctx, about, size, seen); err != nil {
		return err
	}

	for range repeats {
		last := seen.last()
		if !seen.grows() || last.Took > brief || last.Rebuilt || last.Copied > 0 {
			return nil
		}

		again, err := j.once(ctx, about, size, size.rows[len(size.rows)-1], watched(about))
		if err != nil {
			return err
		}

		if again.run.Took < last.Took {
			seen.replace(again)
		}
	}

	return nil
}

// locks reports whether the server says that others have to wait.
func (w *word) locks() bool {
	return w.known && w.clauses.Lock != none && w.clauses.Algorithm != instant
}

// least is how long others have to stand still before it counts against what the server says. Every change needs the
// table for itself at its end, for as long as a slow disk takes to write a few pages, and that does not grow with the table.
func (w *word) least(use lab.Use) time.Duration {
	if w.known && (w.clauses.Lock == none || w.clauses.Lock == shared && use == lab.Reading) {
		return brief
	}

	return tellable / half
}

// still reports whether a run confirms that only the definition changed, so that more rows make no difference.
func (w *word) still(run *lab.Run) bool {
	return w.known && w.clauses.Algorithm == instant && run.Took < tellable && !run.Rebuilt && run.Copied == 0
}

// trial is one run with the tables that were made for it.
type trial struct {
	run   lab.Run
	rows  int64
	bytes int64
}

// restart repeats the first run when it took longest, because a hiccup there would hide the growth.
func (j *Judge) restart(ctx context.Context, about *subject, size *sizing, seen *sight) error {
	if len(seen.runs) <= 1 || seen.runs[0].Took <= seen.last().Took {
		return nil
	}

	first, err := j.once(ctx, about, size, size.rows[0], watched(about))
	if err != nil {
		return err
	}

	seen.runs[0].Took = min(seen.runs[0].Took, first.run.Took)

	return nil
}

func (s *sight) replace(once *trial) {
	last := len(s.runs) - 1
	s.runs, s.rows, s.bytes = s.runs[:last], s.rows[:last], s.bytes[:last]
	s.add(once)
}

func (s *sight) add(once *trial) {
	s.runs, s.rows, s.bytes = append(s.runs, once.run), append(s.rows, once.rows), append(s.bytes, once.bytes)
	s.operations, s.moved, s.grown = once.run.Operations, once.run.Bytes, once.run.Grown
}

// refusal says why a run did not work, when that leaves nothing to learn from it.
func refusal(run *lab.Run) error {
	// A change that gave up on a row that an edit holds, which waits for the change, was seen to do what the answer says.
	if run.Refused == nil || lab.GaveUp(run.Refused) && run.LockedUp {
		run.Refused = nil

		return nil
	}

	if lab.GaveWay(run.Refused) {
		return fmt.Errorf("%w: %s", errDeadlock, lab.Said(run.Refused))
	}

	return fmt.Errorf("%w: %s", errRefused, lab.Said(run.Refused))
}

// once fills the tables anew and runs the statement on them.
func (j *Judge) once(ctx context.Context, about *subject, size *sizing, rows int64, beside []sqltext.Name) (*trial, error) {
	made := &trial{}

	err := j.lab.Buffer(ctx, wideBuffer)
	if err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	fill := func(ctx context.Context) error {
		made.rows, err = j.rows(ctx, about, size, rows)

		return err
	}

	err = j.lab.Restore(ctx, about.kept, fill)
	if err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	if made.bytes, err = j.lab.Size(ctx, size.table); err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	if size.ratio > 1 {
		buffer := max(leastBuffer, min(wideBuffer, int64(float64(made.bytes)/size.ratio)))
		err = j.lab.Buffer(ctx, buffer)
		if err != nil {
			return nil, err //nolint:wrapcheck // the lab says what it did
		}
	}

	if made.run, err = j.lab.Run(ctx, about.text, beside); err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	if failed := refusal(&made.run); failed != nil {
		return nil, failed
	}

	after, err := j.lab.Size(ctx, size.table)
	made.run.Grown = after - made.bytes

	return made, err //nolint:wrapcheck // the lab says what it did
}

func watched(about *subject) []sqltext.Name {
	var watched []sqltext.Name

	for _, name := range about.all() {
		if about.before[name] != nil && len(watched) < mostTables {
			watched = append(watched, name)
		}
	}

	return watched
}

func (j *Judge) rows(ctx context.Context, about *subject, size *sizing, rows int64) (int64, error) {
	counts := map[sqltext.Name]int64{size.table: rows}

	// The tables that a key refers to come first, and all others that the statement is about are as large as they should be.
	for _, name := range about.beside(size.table) {
		if about.before[name] == nil || about.change.Partition != "" && !slices.Contains(about.around, name) {
			continue
		}

		count := max(int64(fewRows), min(rows*half, int64(float64(rows)*j.share(name, size))))
		if slices.Contains(about.far, name) {
			count = fewRows
		}

		made, err := j.lab.Fill(ctx, &lab.Filling{
			Table: name, Rows: count, Shape: about.before[name], After: about.after[name], Shapes: about.before, Parents: counts, Renamed: about.renamed,
		})
		if err != nil && !errors.Is(err, lab.ErrRows) {
			return 0, err //nolint:wrapcheck // the lab says what it did
		}

		counts[name] = made
	}

	made, err := j.lab.Fill(ctx, &lab.Filling{
		Table: size.table, Rows: rows, RowBytes: size.rowBytes, Shape: about.before[size.table], After: about.after[size.table],
		Shapes: about.before, Parents: counts, Renamed: about.renamed,
	})
	if err != nil {
		return made, err //nolint:wrapcheck // the lab says what it did
	}

	return made, j.partner(ctx, about)
}

// partner gives the table that is exchanged with a partition rows that belong there.
func (j *Judge) partner(ctx context.Context, about *subject) error {
	if about.change.Partition == "" || len(about.targets) <= 1 || about.before[about.targets[1]] == nil {
		return nil
	}

	made, err := j.lab.Mirror(ctx, about.targets[1], about.targets[0], about.change.Partition)
	if err == nil && made < fewRows {
		err = fmt.Errorf("%w: none belong in the partition %s", lab.ErrRows, about.change.Partition)
	}

	return err
}

// beside lists the other tables of a change, those that keys refer to first.
func (s *subject) beside(table sqltext.Name) []sqltext.Name {
	return slices.DeleteFunc(slices.Concat(s.around, s.targets), func(n sqltext.Name) bool { return n == table })
}

// share is how many rows another table has for each row of the one that is measured.
func (j *Judge) share(name sqltext.Name, size *sizing) float64 {
	table, known := j.facts.Table(name)
	if !known || !table.Sized() || size.real.Rows == 0 {
		return 1.0 / fewRows
	}

	return float64(table.Rows) / float64(size.real.Rows)
}

func growth(seen *sight) float64 {
	if len(seen.runs) <= 1 || seen.rows[1] <= seen.rows[0] || seen.runs[0].Took <= 0 {
		return mostGrowth
	}

	exponent := math.Log(float64(seen.runs[1].Took)/float64(seen.runs[0].Took)) / math.Log(float64(seen.rows[1])/float64(seen.rows[0]))

	return max(0, min(mostGrowth, exponent-1))
}

// stopped lists the tables on which others stood still for most of a run, and for at least this long.
func stopped(run *lab.Run, use lab.Use, least time.Duration) []string {
	var tables []string

	for _, stall := range run.Stalls {
		waited := stall.Writes
		if use == lab.Reading {
			waited = stall.Reads
		}

		if run.Took >= tellable && waited >= least && waited*half >= run.Took {
			tables = append(tables, stall.Table.Table)
		}
	}

	return tables
}

// deadlocked answers for a change that the server ended as the one to give way next to the edits that were going on. It can
// end like that in production, and what it would have held up is what the tables around it say.
func (j *Judge) deadlocked(answer *Answer, about *subject) {
	answer.Verdict, answer.Stopped = WritesWait, nil

	for _, target := range slices.Concat(about.targets, about.added) {
		answer.Stopped = add(answer.Stopped, target.Table)
	}

	j.together(answer, about)
	answer.Unmeasured = "because the server gave the change up next to edits of " + strings.Join(answer.Stopped, " and ") + ", and no time was seen"
	answer.Notes = append(answer.Notes, Note{
		Code: "deadlock",
		Text: "reads may wait too: the scratch server gave this change up because of edits of " +
			strings.Join(answer.Stopped, " and ") + ", and it can fail like that in production. Run it when nobody edits them",
	})
	j.mayFail(answer, about)
}

// mayFail says that a change which adds a foreign key can fail before MySQL 8, where nothing keeps those who edit the
// parents from looking into the table while it gets its new name. Whether that happens is a matter of the moment, so it
// does not wait until it was seen.
func (j *Judge) mayFail(answer *Answer, about *subject) {
	if j.lab.Dialect.MariaDB || j.lab.Dialect.Version >= eight || len(about.added) == 0 || answer.Verdict != WritesWait && answer.Verdict != AllWait {
		return
	}

	answer.Notes = append(answer.Notes, Note{
		Code: "may-fail",
		Text: "it can fail while rows that lead to the new key are deleted or their keys changed, with a deadlock or with error 1025 " +
			"(Table is being used in foreign key check). Run it when nobody does that",
	})
}
