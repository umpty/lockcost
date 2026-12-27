package judge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/umpty/lockcost/internal/facts"
	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

// Judge answers for the statements of one migration, each on the tables as the last one left them.
type Judge struct {
	lab   *lab.Lab
	facts *facts.Facts
	// fresh are the tables that the migration made itself, which nobody else uses yet.
	fresh []sqltext.Name
}

// New returns a judge. The facts are nil when production was not asked.
func New(laboratory *lab.Lab, known *facts.Facts) *Judge {
	return &Judge{lab: laboratory, facts: known}
}

// Statement answers for the next statement and then carries it out on the scratch server.
func (j *Judge) Statement(ctx context.Context, statement sqltext.Statement) (Answer, error) {
	answer := Answer{Statement: statement, Verdict: Free}

	if statement.System() {
		answer.Verdict = Unjudged
		answer.Reason = "it names a database of the server itself, so lockcost did not run it"

		return answer, nil
	}

	change := statement.Read()

	var err error

	switch change.Kind { //nolint:exhaustive // all others change a table
	case sqltext.Unknown:
		answer.Verdict = Unjudged
		answer.Reason = "lockcost does not know this kind of statement and did not run it"
	case sqltext.Session:
		err = j.lab.Session(ctx, statement.Text)
	case sqltext.Use:
		err = j.lab.Use(ctx, change.Targets[0].Table)
	case sqltext.Read, sqltext.Transaction, sqltext.Insert:
	case sqltext.Write:
		err = j.write(ctx, &answer, change)
	default:
		err = j.change(ctx, &answer, change)
	}

	if ctx.Err() != nil {
		return answer, fmt.Errorf("judge line %d: %w", statement.Line, ctx.Err())
	}

	if err != nil {
		answer.Verdict = Unjudged
		answer.Reason = statement.Hide(err.Error())
	}

	return answer, nil
}

// subject is a change with the tables around it.
type subject struct {
	change  sqltext.Change
	text    string
	targets []sqltext.Name
	// around are the tables that foreign keys tie to the targets before or after the change.
	around []sqltext.Name
	before map[sqltext.Name]*lab.Shape
	after  map[sqltext.Name]*lab.Shape
	kept   *lab.Snapshot
	// refused is why the server does not take the statement at all.
	refused error
}

func (s *subject) all() []sqltext.Name { return slices.Concat(s.targets, s.around) }

func (j *Judge) change(ctx context.Context, answer *Answer, change sqltext.Change) error {
	about, err := j.look(ctx, answer.Statement, change)
	if err != nil {
		return err
	}

	if about.refused != nil {
		answer.Verdict, answer.Reason = Fails, about.refused.Error()

		return j.lab.Restore(ctx, about.kept, nil) //nolint:wrapcheck // the lab says what it did
	}

	err = j.held(ctx, answer, about)
	if err != nil {
		return err
	}

	if j.used(about.targets) && change.Kind != sqltext.CreateTable {
		err = j.weigh(ctx, answer, about)
		if err != nil {
			return err
		}
	} else if len(answer.Waits) > 0 {
		answer.Verdict = Moment
	}

	err = j.carryOut(ctx, about)
	if err != nil {
		return err
	}

	return j.remember(ctx, about)
}

// carryOut leaves the tables as they are after the statement, without rows.
func (j *Judge) carryOut(ctx context.Context, about *subject) error {
	if err := j.lab.Restore(ctx, about.kept, nil); err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	run, err := j.lab.Run(ctx, about.text, nil)

	return errors.Join(err, run.Refused)
}

// used reports whether one of the tables was there before the migration.
func (j *Judge) used(tables []sqltext.Name) bool {
	return slices.ContainsFunc(tables, func(name sqltext.Name) bool { return !slices.Contains(j.fresh, name) })
}

// remember keeps the names of tables that nobody outside of the migration uses yet.
func (j *Judge) remember(ctx context.Context, about *subject) error {
	if about.change.Kind == sqltext.CreateTable || about.change.Kind == sqltext.CreateView {
		for _, target := range about.change.Targets {
			made, err := j.lab.Find(ctx, target)
			if err != nil {
				return err //nolint:wrapcheck // the lab says what it did
			}

			if made.Exists && !slices.Contains(about.kept.Names(), made.Name) {
				j.fresh = append(j.fresh, made.Name)
			}
		}
	}

	for from, to := range about.change.Renames {
		if at := slices.Index(j.fresh, j.lab.Full(from)); at >= 0 {
			j.fresh[at] = j.lab.Full(to)
		}

		j.facts.Rename(j.lab.Full(from), j.lab.Full(to))
	}

	return nil
}

// look finds the tables that a change is about and tries it once.
func (j *Judge) look(ctx context.Context, statement sqltext.Statement, change sqltext.Change) (*subject, error) {
	about := &subject{
		change: change, text: statement.Text,
		before: map[sqltext.Name]*lab.Shape{}, after: map[sqltext.Name]*lab.Shape{},
	}

	err := j.aim(ctx, about)
	if err != nil {
		return nil, err
	}

	if about.around, err = j.lab.Relatives(ctx, about.targets); err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	if about.kept, err = j.lab.Snapshot(ctx, about.all()); err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	err = j.shapes(ctx, about.targets, about.before)
	if err != nil {
		return nil, err
	}

	run, err := j.lab.Run(ctx, statement.Text, nil)
	if err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	about.refused = run.Refused
	if about.refused == nil {
		err = j.compare(ctx, about)
	}

	return about, err
}

// aim finds the tables that the statement names, and gives them the state they have in production.
func (j *Judge) aim(ctx context.Context, about *subject) error {
	named := about.change.Targets

	if about.change.Kind == sqltext.DropTrigger {
		tables, err := j.lab.TableOfTrigger(ctx, named[0])
		if err != nil {
			return err //nolint:wrapcheck // the lab says what it did
		}

		named = tables
	}

	for _, target := range named {
		found, err := j.lab.Find(ctx, target)
		if err != nil {
			return err //nolint:wrapcheck // the lab says what it did
		}

		if found.Exists && !found.View {
			err = errors.Join(j.stored(found), j.lab.Match(ctx, found.Name))
			if err != nil {
				return fmt.Errorf("%s: %w", found.Name.Table, err)
			}
		}

		if !slices.Contains(about.targets, found.Name) {
			about.targets = append(about.targets, found.Name)
		}
	}

	return nil
}

var errEngine = errors.New("only tables of InnoDB are judged")

// stored refuses a table of another engine, on the scratch server or in production.
func (j *Judge) stored(found lab.Found) error {
	engines := []string{found.Engine}
	if j.facts != nil && found.Name.Schema == j.facts.Schema {
		engines = append(engines, j.facts.Tables[found.Name.Table].Engine)
	}

	for _, engine := range engines {
		if engine != "" && !strings.EqualFold(engine, "InnoDB") {
			return fmt.Errorf("%w, and this is %s", errEngine, engine)
		}
	}

	return nil
}

func (j *Judge) shapes(ctx context.Context, names []sqltext.Name, into map[sqltext.Name]*lab.Shape) error {
	for _, name := range names {
		found, err := j.lab.Find(ctx, name)
		if err != nil {
			return err //nolint:wrapcheck // the lab says what it did
		}

		if found.View || !found.Exists {
			continue
		}

		shape, err := j.lab.Shape(ctx, name)
		if err != nil {
			return err //nolint:wrapcheck // the lab says what it did
		}

		into[name] = shape
	}

	return nil
}

// compare looks at the tables after the change, takes new relatives in, and puts everything back.
func (j *Judge) compare(ctx context.Context, about *subject) error {
	if err := j.shapes(ctx, about.targets, about.after); err != nil {
		return err
	}

	added, err := j.lab.Relatives(ctx, about.targets)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	err = j.lab.Restore(ctx, about.kept, nil)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	for _, relative := range added {
		if !slices.Contains(about.around, relative) {
			about.around = append(about.around, relative)
		}
	}

	if about.kept, err = j.lab.Snapshot(ctx, about.all()); err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	return j.shapes(ctx, about.around, about.before)
}

const fewRows = 64

// few fills every table with some rows, so that a transaction has one to hold.
func (j *Judge) few(about *subject) func(context.Context) error {
	return func(ctx context.Context) error {
		for name, shape := range about.before {
			// A table that takes no made-up rows is held without one.
			_, err := j.lab.Fill(ctx, &lab.Filling{Table: name, Rows: fewRows, Shape: shape, After: about.after[name]})
			if err != nil && !errors.Is(err, lab.ErrRows) {
				return err //nolint:wrapcheck // the lab says what it did
			}
		}

		return nil
	}
}

// held finds the tables whose open transactions keep the statement waiting.
func (j *Judge) held(ctx context.Context, answer *Answer, about *subject) error {
	var tables []sqltext.Name

	for _, name := range about.all() {
		found, err := j.lab.Find(ctx, name)
		if err != nil {
			return err //nolint:wrapcheck // the lab says what it did
		}

		if found.Exists && !slices.Contains(j.fresh, name) {
			tables = append(tables, name)
		}
	}

	if len(tables) == 0 {
		return nil
	}

	for _, use := range []lab.Use{lab.Reading, lab.Writing} {
		waits, err := j.hold(ctx, about, tables, use)
		if err != nil {
			return err
		}

		for _, wait := range waits {
			if !slices.ContainsFunc(answer.Waits, func(w lab.Wait) bool { return w.Table == wait.Table }) {
				answer.Waits = append(answer.Waits, wait)
			}
		}
	}

	return nil
}

// hold tries it with some rows, and without any when the statement refuses the made-up ones.
func (j *Judge) hold(ctx context.Context, about *subject, tables []sqltext.Name, use lab.Use) ([]lab.Wait, error) {
	var refused error

	for _, fill := range []func(context.Context) error{j.few(about), nil} {
		if err := j.lab.Restore(ctx, about.kept, fill); err != nil {
			return nil, err //nolint:wrapcheck // the lab says what it did
		}

		var (
			waits []lab.Wait
			err   error
		)

		waits, refused, err = j.lab.Holders(ctx, about.text, tables, use)
		if err != nil || refused == nil {
			return waits, err //nolint:wrapcheck // the lab says what it did
		}
	}

	return nil, refused //nolint:wrapcheck // the server says it
}
