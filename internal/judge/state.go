package judge

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

// state is what the statements so far did to the tables, as far as the scratch server cannot tell.
type state struct {
	// fresh are the tables that the migration made and that nobody else uses yet.
	fresh []sqltext.Name
	// lived are the names that others use, also while no table has them.
	lived []sqltext.Name
	begun bool
	// doubts are statements that were not carried out, so that what they name is not like in production.
	doubts []sqltext.Statement
	// lost is the USE that failed, after which it is not known what a name without a database means.
	lost *sqltext.Statement
	// blind is a statement that could have changed anything and was not carried out, and locked one that keeps others from
	// whole tables until it is taken back.
	blind  *sqltext.Statement
	locked *sqltext.Statement
	// events are what the server does by itself from now on.
	events []sqltext.Statement
	// graph tells what leads to which table.
	graph *graph
	// inserts are the beginnings of INSERT statements that the server took.
	inserts map[string]Answer
}

func (j *Judge) begin(ctx context.Context) error {
	if j.begun {
		return nil
	}

	tables, err := j.lab.Tables(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	views, err := j.lab.Views(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	for _, name := range tables {
		j.lived = append(j.lived, j.lab.Same(name))
	}

	for name := range views {
		j.lived = append(j.lived, j.lab.Same(name))
	}

	j.begun = true

	return nil
}

// isFresh reports whether nobody can wait for a table: the migration made it, and nothing in use leads to it.
func (j *Judge) isFresh(name sqltext.Name) bool {
	same := j.lab.Same(name)

	return slices.Contains(j.fresh, same) && (j.graph == nil || !j.graph.reached[same])
}

func (j *Judge) isLive(name sqltext.Name) bool { return !j.isFresh(name) }

func (j *Judge) live(names []sqltext.Name) []sqltext.Name {
	return slices.DeleteFunc(slices.Clone(names), j.isFresh)
}

// doubt explains why a statement cannot be judged after what came before it.
func (j *Judge) doubted(statement sqltext.Statement) error {
	change := statement.Read()
	aside := slices.Contains([]sqltext.Kind{sqltext.Use, sqltext.Session, sqltext.Transaction, sqltext.Read}, change.Kind)

	for _, unseen := range []*sqltext.Statement{j.blind, j.locked} {
		if unseen != nil && !aside && !statement.Unlocks() {
			return fmt.Errorf("%w: line %d can change or lock anything and was not carried out here, so nothing behind it can be judged", errBefore, unseen.Line)
		}
	}

	if j.lost != nil && !aside {
		return fmt.Errorf("%w: line %d did not work, so it is not known which database this is about", errBefore, j.lost.Line)
	}

	for _, doubt := range j.doubts {
		if name, shared := j.shares(doubt, statement, &change); shared {
			return fmt.Errorf("%w: line %d is also about %s and was not carried out here", errBefore, doubt.Line, name)
		}
	}

	return nil
}

// shares looks for a table that both statements are about.
func (j *Judge) shares(doubt, statement sqltext.Statement, change *sqltext.Change) (string, bool) {
	for _, name := range slices.Concat(change.Targets, change.Others) {
		if doubt.Mentions(name.Table) {
			return name.Table, true
		}
	}

	if change.Kind != sqltext.Write && change.Kind != sqltext.Insert && change.Kind != sqltext.CreateTable {
		return "", false
	}

	// A write names its tables anywhere in it.
	for _, name := range slices.Concat(j.lived, j.fresh) {
		if statement.Mentions(name.Table) && doubt.Mentions(name.Table) {
			return name.Table, true
		}
	}

	made := doubt.Creates()
	if at := slices.IndexFunc(made, statement.Mentions); at >= 0 {
		return made[at], true
	}

	return "", false
}

var errBefore = errors.New("an earlier statement decides this")

// remember brings the state up to date after a change was carried out.
func (j *Judge) remember(ctx context.Context, about *subject) error {
	change := about.change
	clear(j.inserts)

	switch change.Kind { //nolint:exhaustive // the others leave the same tables with the same rows
	case sqltext.CreateTable, sqltext.CreateView:
		if err := j.made(ctx, about); err != nil {
			return err
		}
	case sqltext.DropTable, sqltext.DropView:
		for _, target := range change.Targets {
			j.forget(j.lab.Full(target))
		}
	case sqltext.Truncate:
		j.facts.Empty(j.lab.Full(change.Targets[0]))
	}

	// What is exchanged or split off takes rows along that nobody counted.
	for _, other := range change.Others {
		j.facts.Empty(j.lab.Full(other))
		j.facts.Blur(j.lab.Full(other))
	}

	for _, rename := range change.Renames {
		j.rename(j.lab.Full(rename.From), j.lab.Full(rename.To))
	}

	return nil
}

func (j *Judge) made(ctx context.Context, about *subject) error {
	for _, target := range about.change.Targets {
		found, err := j.lab.Find(ctx, target)
		if err != nil {
			return err //nolint:wrapcheck // the lab says what it did
		}

		if !found.Exists || slices.ContainsFunc(about.kept.Names(), func(n sqltext.Name) bool { return j.lab.Same(n) == j.lab.Same(found.Name) }) {
			continue
		}

		// A name that programs use already belongs to them again as soon as it is back.
		if name := j.lab.Same(found.Name); !slices.Contains(j.lived, name) && !slices.Contains(j.fresh, name) {
			j.fresh = append(j.fresh, name)
		}

		j.facts.Empty(j.lab.Full(target))

		if about.change.Copies {
			j.facts.Grow(j.lab.Full(target), about.sources)
		}
	}

	return nil
}

func (j *Judge) forget(name sqltext.Name) {
	same := j.lab.Same(name)
	j.fresh = slices.DeleteFunc(j.fresh, func(n sqltext.Name) bool { return n == same })
	j.facts.Forget(name)
}

// rename follows one table to its new name, in the order of the statement.
func (j *Judge) rename(from, to sqltext.Name) {
	unused := j.isFresh(from)
	j.fresh = slices.DeleteFunc(j.fresh, func(n sqltext.Name) bool { return n == j.lab.Same(from) })
	j.facts.Rename(from, to)

	target := j.lab.Same(to)

	switch {
	case !unused:
		if !slices.Contains(j.lived, target) {
			j.lived = append(j.lived, target)
		}
	case !slices.Contains(j.lived, target):
		j.fresh = append(j.fresh, target)
	case j.facts.Bare(to):
		// It takes the place of a table that is in use, so it was filled, and this file does not say how.
		j.facts.Blur(to)
	}
}

// settle carries a change out after it could not be judged, so that the next statements find the right tables.
func (j *Judge) settle(ctx context.Context, statement sqltext.Statement, about *subject) error {
	if about != nil && about.kept != nil && about.refused == nil {
		if err := j.carryOut(ctx, about); err == nil {
			return j.remember(ctx, about)
		} else if errors.Is(err, lab.ErrForeign) {
			return err
		}
	}

	j.doubts = append(j.doubts, statement)

	return nil
}
