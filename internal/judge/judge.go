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
	state

	lab   *lab.Lab
	facts *facts.Facts
}

// New returns a judge. The facts are nil when production was not asked.
func New(laboratory *lab.Lab, known *facts.Facts) *Judge {
	return &Judge{lab: laboratory, facts: known, inserts: map[string]Answer{}}
}

// Statement answers for the next statement and then carries it out on the scratch server.
func (j *Judge) Statement(ctx context.Context, statement sqltext.Statement) (Answer, error) {
	answer := Answer{Statement: statement, Verdict: Free}

	if err := j.begin(ctx); err != nil {
		return answer, err
	}

	j.lab.Forget()

	err := j.draw(ctx)
	if err == nil {
		err = j.answer(ctx, &answer)
	}

	if ctx.Err() != nil {
		return answer, fmt.Errorf("judge line %d: %w", statement.Line, ctx.Err())
	}

	// Somebody else came to the server. There is nothing to be found out there any more, and much to be broken.
	if errors.Is(err, lab.ErrForeign) {
		return answer, fmt.Errorf("line %d: %w", statement.Line, err)
	}

	if err != nil {
		err = j.lab.Memory(ctx, err)
		answer = Answer{Statement: statement, Verdict: Unjudged, Reason: statement.Hide(err.Error())}
	}

	return answer, nil
}

func (j *Judge) answer(ctx context.Context, answer *Answer) error {
	statement := answer.Statement
	change := statement.Read()

	if statement.System() {
		return errSystem
	}

	if err := j.doubted(statement); err != nil {
		j.doubts = append(j.doubts, statement)
		j.unseen(statement)

		return err
	}

	switch change.Kind { //nolint:exhaustive // all others are about one table after the other
	case sqltext.Unknown:
		if statement.Alters() {
			j.doubts = append(j.doubts, statement)
		}

		j.unseen(statement)

		return errors.Join(errKind, j.functions(ctx, statement))
	case sqltext.Insert:
		return j.insert(ctx, answer, &change)
	case sqltext.Write:
		return j.write(ctx, answer, &change)
	case sqltext.Session, sqltext.Use, sqltext.Read, sqltext.Transaction, sqltext.Routine:
		return j.aside(ctx, statement, &change)
	default:
		return j.change(ctx, answer, &change)
	}
}

// unseen remembers a statement that is not carried out here and does more than change the tables that it names.
func (j *Judge) unseen(statement sqltext.Statement) {
	switch {
	case statement.Unlocks():
		j.locked = nil
	case statement.Locks():
		j.locked = &statement
	case statement.Blinds():
		j.blind = &statement
	case statement.Schedules():
		j.events = append(j.events, statement)
	}
}

// aside carries out what touches no table but can matter for the statements behind it.
func (j *Judge) aside(ctx context.Context, statement sqltext.Statement, change *sqltext.Change) error {
	switch change.Kind { //nolint:exhaustive // a query and a transaction leave nothing behind
	case sqltext.Session:
		err := j.lab.Session(ctx, statement.Text)
		if err != nil {
			j.blind = &statement
		}

		return err //nolint:wrapcheck // the server says it
	case sqltext.Read:
		return j.functions(ctx, statement)
	case sqltext.Use:
		return j.use(ctx, statement, change.Targets[0].Table)
	case sqltext.Routine:
		clear(j.inserts)

		return j.lab.Routine(ctx, statement) //nolint:wrapcheck // the server says it
	default:
		return nil
	}
}

var (
	errSystem = errors.New("it names a database of the server itself, so lockcost did not run it")
	errKind   = errors.New("lockcost does not know this kind of statement and did not run it")
	errAbsent = errors.New("it is about nothing that is known, because no --schema was given")
)

func (j *Judge) use(ctx context.Context, statement sqltext.Statement, schema string) error {
	if err := j.lab.Use(ctx, schema); err != nil {
		j.lost = &statement

		return err //nolint:wrapcheck // the server says it
	}

	j.lost = nil

	return nil
}

// insert answers for rows that are written out in the statement. Only a trigger can make more of them.
func (j *Judge) insert(ctx context.Context, answer *Answer, change *sqltext.Change) error {
	if known, seen := j.inserts[answer.Statement.Prefix()]; seen {
		known.Statement = answer.Statement
		*answer = known

		return nil
	}

	work, err := j.reaches(ctx, answer.Statement, change)
	if err != nil {
		return err
	}

	defer j.blur(work)

	refused, err := j.tried(ctx, answer, work)
	if err != nil {
		return err
	}

	// What depends on the rows of production is not seen on tables without any.
	if refused != nil && lab.Certain(refused) {
		answer.Verdict, answer.Reason = Fails, answer.Statement.Hide(refused.Error())

		return nil
	}

	if err := j.alone(work); err != nil {
		return err
	}

	if len(j.live(work.named)) > 0 {
		answer.Verdict = Moment
	}

	if work.target != nil && j.facts.Bare(*work.target) {
		j.facts.Blur(*work.target)
	}

	j.inserts[answer.Statement.Prefix()] = *answer

	return nil
}

// tried runs a write on the made-up rows. The server may refuse it, and then it says why.
func (j *Judge) tried(ctx context.Context, answer *Answer, work *writing) (refused, err error) {
	refused, err = j.lab.Try(ctx, work.text)
	if err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	if lab.Unheard(refused) {
		j.blind = &answer.Statement

		return nil, errCalls
	}

	return refused, nil //nolint:wrapcheck // the server says why it refused
}

// alone makes sure that a statement reaches nothing large beside the tables that it names.
func (j *Judge) alone(work *writing) error {
	if work.calls {
		return errCalls
	}

	if beyond := j.large(work.reached); len(beyond) > 0 {
		return fmt.Errorf("%w: a trigger also uses %s", errReach, strings.Join(beyond, " and "))
	}

	return nil
}

var (
	errCalls = errors.New("it calls a function or a trigger that calls one, and that can change any table")
	errReach = errors.New("it reaches more than it names")
)

// subject is a change with the tables around it.
type subject struct {
	change  sqltext.Change
	text    string
	targets []sqltext.Name
	// around are the tables that foreign keys tie to the targets before or after the change.
	around []sqltext.Name
	// copied says that the server carries the change out by copying the table.
	copied bool
	// added are the tables that the statement ties to its targets, which were not tied before.
	added []sqltext.Name
	// far are those of them that only a trigger or a cascade leads from. They need no more than a few rows.
	far    []sqltext.Name
	before map[sqltext.Name]*lab.Shape
	after  map[sqltext.Name]*lab.Shape
	kept   *lab.Snapshot
	// present are the targets that were there before the statement.
	present []sqltext.Name
	// renamed holds the old names of columns by their new ones.
	renamed map[string]string
	// sources are the tables that a new one gets its rows from.
	sources []sqltext.Name
	// refused is why the server does not take the statement at all.
	refused error
}

func (s *subject) all() []sqltext.Name { return slices.Concat(s.targets, s.around) }

func (j *Judge) change(ctx context.Context, answer *Answer, change *sqltext.Change) error {
	about, err := j.look(ctx, answer.Statement, change)
	if err != nil {
		return errors.Join(err, j.settle(ctx, answer.Statement, about))
	}

	if about.refused != nil {
		answer.Verdict, answer.Reason = Fails, about.refused.Error()

		return j.lab.Restore(ctx, about.kept, nil) //nolint:wrapcheck // the lab says what it did
	}

	err = j.examine(ctx, answer, about)
	if err != nil {
		return errors.Join(err, j.settle(ctx, answer.Statement, about))
	}

	err = j.carryOut(ctx, about)
	if err != nil {
		j.doubts = append(j.doubts, answer.Statement)

		return err
	}

	return j.remember(ctx, about)
}

// examine finds out what a change that the server takes does to others.
func (j *Judge) examine(ctx context.Context, answer *Answer, about *subject) error {
	creates := about.change.Kind == sqltext.CreateTable || about.change.Kind == sqltext.CreateView

	// With IF EXISTS a server also takes a statement about nothing.
	if !creates && len(about.present) == 0 {
		if !j.lab.Loaded {
			return errAbsent
		}

		answer.Notes = append(answer.Notes, Note{Code: "absent", Text: "there is no such table or trigger in the schema"})

		return nil
	}

	if err := j.held(ctx, answer, about); err != nil {
		return err
	}

	switch {
	case about.change.Copies:
		return j.copies(ctx, answer, about)
	// A table that nobody uses yet can still hold up one that is in use, by a foreign key between the two.
	case !creates && len(j.live(slices.Concat(about.present, about.around))) > 0:
		return j.weigh(ctx, answer, about)
	case len(answer.Waits) > 0:
		answer.Verdict = Moment
	}

	return nil
}

// carryOut leaves the tables as they are after the statement, without rows.
func (j *Judge) carryOut(ctx context.Context, about *subject) error {
	if err := j.lab.Restore(ctx, about.kept, nil); err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	run, err := j.lab.Run(ctx, about.text, nil)

	return errors.Join(err, run.Refused)
}

// look finds the tables that a change is about and tries it once.
func (j *Judge) look(ctx context.Context, statement sqltext.Statement, change *sqltext.Change) (*subject, error) {
	about := &subject{
		change: *change, text: statement.Text, renamed: statement.RenamedColumns(),
		before: map[sqltext.Name]*lab.Shape{}, after: map[sqltext.Name]*lab.Shape{},
	}

	err := j.aim(ctx, about)
	if err != nil {
		return about, err
	}

	if about.around, err = j.lab.Relatives(ctx, about.targets); err != nil {
		return about, err //nolint:wrapcheck // the lab says what it did
	}

	err = j.surround(ctx, about, about.targets)
	if err != nil {
		return about, err
	}

	if about.kept, err = j.lab.Snapshot(ctx, about.all()); err != nil {
		return about, err //nolint:wrapcheck // the lab says what it did
	}

	err = j.shapes(ctx, about.targets, about.before)
	if err != nil {
		return about, err
	}

	run, err := j.lab.Run(ctx, statement.Text, nil)
	if err != nil {
		return about, err //nolint:wrapcheck // the lab says what it did
	}

	about.refused = run.Refused
	if about.refused == nil {
		err = j.compare(ctx, about)
	}

	return about, err
}

// surround adds the tables whose changes come to the targets by a trigger or a cascade. They stand still with them.
func (j *Judge) surround(ctx context.Context, about *subject, from []sqltext.Name) error {
	same := make([]sqltext.Name, 0, len(from))
	for _, name := range from {
		same = append(same, j.lab.Same(name))
	}

	for _, name := range j.graph.before(same) {
		found, err := j.lab.Find(ctx, name)
		if err != nil {
			return err //nolint:wrapcheck // the lab says what it did
		}

		if found.Exists && !found.View && !slices.Contains(about.all(), found.Name) {
			about.around, about.far = append(about.around, found.Name), append(about.far, found.Name)
		}
	}

	return nil
}

// aim finds the tables that the statement names, and gives them the state they have in production.
func (j *Judge) aim(ctx context.Context, about *subject) error {
	named := slices.Concat(about.change.Targets, about.change.Others)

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

		if err := j.like(ctx, found); err != nil {
			return err
		}

		if slices.Contains(about.targets, found.Name) {
			continue
		}

		about.targets = append(about.targets, found.Name)

		if found.Exists {
			about.present = append(about.present, found.Name)
		}
	}

	return nil
}

// like gives a table that is there the state that it has in production.
func (j *Judge) like(ctx context.Context, found lab.Found) error {
	if !found.Exists {
		return nil
	}

	if found.View {
		return nil
	}

	if err := errors.Join(j.stored(found), j.lab.Match(ctx, found.Name)); err != nil {
		return fmt.Errorf("%s: %w", found.Name.Table, err)
	}

	return nil
}

var errEngine = errors.New("only tables of InnoDB are judged")

// stored refuses a table of another engine, on the scratch server or in production.
func (j *Judge) stored(found lab.Found) error {
	engines := []string{found.Engine}
	if known, there := j.facts.Table(found.Name); there {
		engines = append(engines, known.Engine)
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
			about.added = append(about.added, relative)
		}
	}

	// What the change ties to a new parent is locked too, so everything that leads to that parent stands still with it.
	err = j.surround(ctx, about, about.added)
	if err != nil {
		return err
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
			_, err := j.lab.Fill(ctx, &lab.Filling{Table: name, Rows: fewRows, Shape: shape, After: about.after[name], Renamed: about.renamed})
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

		if found.Exists && j.isLive(name) {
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
