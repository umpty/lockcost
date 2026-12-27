package judge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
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
	mostTables  = 8
	mostRows    = 2000000

	// steady is the time that a run may take more on a larger table without counting as growth.
	steady       = 20 * time.Millisecond
	steadyFactor = 1.5
	brief        = 250 * time.Millisecond
	tellable     = 100 * time.Millisecond
	half         = 2
	enough       = 60 * time.Second

	mostGrowth = 0.2
	lowEnd     = 0.4
	highEnd    = 1.5
	disturbed  = 2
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
		if asked.Algorithm != "" && asked.Algorithm != "DEFAULT" && asked.Algorithm != way.Algorithm {
			continue
		}

		if asked.Lock != "" && asked.Lock != "DEFAULT" {
			way.Lock = asked.Lock
		}

		if len(allowed) == 0 || allowed[len(allowed)-1] != way {
			allowed = append(allowed, way)
		}
	}

	return allowed
}

// ask tries the ways on empty tables until the server takes one, and keeps what it said about the others.
func (j *Judge) ask(ctx context.Context, statement sqltext.Statement, about *subject, ways []sqltext.Clauses) (word, error) {
	if err := j.lab.Restore(ctx, about.kept, nil); err != nil {
		return word{}, err //nolint:wrapcheck // the lab says what it did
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

	seen, err := j.measure(ctx, about, said)
	if err != nil && !errors.Is(err, lab.ErrRows) && !errors.Is(err, errRefused) {
		return err
	}

	if err != nil {
		answer.Unmeasured = err.Error()
	}

	if seen.contradicts(said) {
		// The statement as it was written takes another way than the best one, by a setting of the server.
		if said, err = j.ask(ctx, answer.Statement, about, j.ways(sqltext.Clauses{Algorithm: byCopy})); err != nil {
			return err
		}

		said.guard = ""
	}

	decide(answer, said, seen)

	if err := j.doubt(ctx, answer, about); err != nil {
		return err
	}

	j.estimate(answer, about, seen)
	j.note(answer, about, seen)

	return nil
}

// doubt looks at what happens when a table in production refuses INSTANT, which its definition does not show.
func (j *Judge) doubt(ctx context.Context, answer *Answer, about *subject) error {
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
		if j.facts == nil || name.Schema != j.facts.Schema {
			return true
		}

		_, known := j.facts.Tables[name.Table]

		return !known
	})
}

var errRefused = errors.New("the made-up rows were refused")

// sight is what was seen of a statement on tables with rows.
type sight struct {
	runs  []lab.Run
	rows  []int64
	bytes []int64
	// operations and moved are what the disk did in the last run.
	operations int64
	moved      int64
	grown      int64
}

func (s sight) last() lab.Run {
	if len(s.runs) == 0 {
		return lab.Run{}
	}

	return s.runs[len(s.runs)-1]
}

func (s sight) contradicts(said word) bool {
	last := s.last()

	return said.known && (last.Copied > 0 && said.clauses.Algorithm != byCopy || last.Rebuilt && said.clauses.Algorithm == instant)
}

// grows reports whether the time goes up with the size of the table.
func (s sight) grows() bool {
	if len(s.runs) < 2 {
		return len(s.runs) == 1 && s.runs[0].Took > brief
	}

	small, large := s.runs[0].Took, s.runs[len(s.runs)-1].Took

	return large > brief || large > time.Duration(float64(small)*steadyFactor)+steady
}

// measure runs the statement on made-up rows, in two sizes, while others read and write.
func (j *Judge) measure(ctx context.Context, about *subject, said word) (sight, error) {
	var seen sight

	plan := j.plan(about)

	for i, rows := range plan.rows {
		run, bytes, made, err := j.once(ctx, about, plan, rows)
		if err != nil {
			return seen, err
		}

		// Another program on the same machine can stop everything for a moment. A lock does it each time.
		if stood(run, false) > 0 && (!said.known || said.clauses.Lock == none || said.clauses.Algorithm == instant) {
			again, _, _, err := j.once(ctx, about, plan, rows)
			if err != nil {
				return seen, err
			}

			if len(stopped(again, false)) < len(stopped(run, false)) || again.Took < run.Took {
				run = again
			}
		}

		seen.runs, seen.rows, seen.bytes = append(seen.runs, run), append(seen.rows, made), append(seen.bytes, bytes)
		seen.operations, seen.moved, seen.grown = run.Operations, run.Bytes, run.Grown

		still := said.known && said.clauses.Algorithm == instant && run.Took < tellable && !run.Rebuilt && run.Copied == 0
		if i == 0 && still || run.Took > enough {
			break
		}
	}

	return seen, nil
}

// once fills the tables anew and runs the statement on them.
func (j *Judge) once(ctx context.Context, about *subject, plan plan, rows int64) (run lab.Run, bytes, made int64, err error) {
	if err := j.lab.Buffer(ctx, wideBuffer); err != nil {
		return run, 0, 0, err //nolint:wrapcheck // the lab says what it did
	}

	fill := func(ctx context.Context) error {
		made, err = j.rows(ctx, about, plan, rows)

		return err
	}

	if err := j.lab.Restore(ctx, about.kept, fill); err != nil {
		return run, 0, 0, err //nolint:wrapcheck // the lab says what it did
	}

	if bytes, err = j.lab.Size(ctx, plan.table); err != nil {
		return run, 0, 0, err //nolint:wrapcheck // the lab says what it did
	}

	if plan.ratio > 1 {
		if err := j.lab.Buffer(ctx, max(leastBuffer, min(wideBuffer, int64(float64(bytes)/plan.ratio)))); err != nil {
			return run, 0, 0, err //nolint:wrapcheck // the lab says what it did
		}
	}

	run, err = j.lab.Run(ctx, about.text, j.watched(about))
	if err != nil {
		return run, 0, 0, err //nolint:wrapcheck // the lab says what it did
	}

	if run.Refused != nil {
		return run, 0, 0, fmt.Errorf("%w: %s", errRefused, lab.Said(run.Refused))
	}

	after, err := j.lab.Size(ctx, plan.table)
	run.Grown = after - bytes

	return run, bytes, made, err //nolint:wrapcheck // the lab says what it did
}

func (j *Judge) watched(about *subject) []sqltext.Name {
	var watched []sqltext.Name

	for _, name := range about.all() {
		if about.before[name] != nil && len(watched) < mostTables {
			watched = append(watched, name)
		}
	}

	return watched
}

func (j *Judge) rows(ctx context.Context, about *subject, plan plan, rows int64) (int64, error) {
	counts := map[sqltext.Name]int64{}

	for _, name := range about.around {
		if about.before[name] == nil {
			continue
		}

		count := int64(fewRows)
		if len(about.around) <= mostTables {
			count = max(count, min(rows*half, int64(float64(rows)*j.share(name, plan))))
		}

		made, err := j.lab.Fill(ctx, lab.Filling{Table: name, Rows: count, Shape: about.before[name], Shapes: about.before, Parents: counts})
		if err != nil && !errors.Is(err, lab.ErrRows) {
			return 0, err //nolint:wrapcheck // the lab says what it did
		}

		counts[name] = made
	}

	return j.lab.Fill(ctx, lab.Filling{ //nolint:wrapcheck // the lab says what it did
		Table: plan.table, Rows: rows, RowBytes: plan.rowBytes, Shape: about.before[plan.table], After: about.after[plan.table],
		Shapes: about.before, Parents: counts,
	})
}

// share is how many rows another table has for each row of the one that is measured.
func (j *Judge) share(name sqltext.Name, plan plan) float64 {
	if j.facts == nil || plan.real.Rows == 0 {
		return 1.0 / fewRows
	}

	return float64(j.facts.Tables[name.Table].Rows) / float64(plan.real.Rows)
}

func growth(seen sight) float64 {
	if len(seen.runs) < 2 || seen.rows[1] <= seen.rows[0] || seen.runs[0].Took <= 0 {
		return mostGrowth
	}

	exponent := math.Log(float64(seen.runs[1].Took)/float64(seen.runs[0].Took)) / math.Log(float64(seen.rows[1])/float64(seen.rows[0]))

	return max(0, min(mostGrowth, exponent-1))
}

// stopped lists the tables on which a writer, or a reader, stood still for most of a run.
func stopped(run lab.Run, reads bool) []string {
	var tables []string

	for _, stall := range run.Stalls {
		waited := stall.Writes
		if reads {
			waited = stall.Reads
		}

		if run.Took >= tellable && waited*half >= run.Took {
			tables = append(tables, stall.Table.Table)
		}
	}

	return tables
}

func stood(run lab.Run, reads bool) int { return len(stopped(run, reads)) }
