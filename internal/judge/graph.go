package judge

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

// graph tells which tables are touched when others are used, by triggers, views, foreign keys and routines. A table that
// the migration made is only free while nothing in use leads to it.
type graph struct {
	// uses leads from a table or view to those that its triggers or its query name.
	uses map[sqltext.Name][]sqltext.Name
	// changes leads from a table to those in which its triggers or keys change rows.
	changes  map[sqltext.Name][]sqltext.Name
	triggers []firing
	// keys leads from both ends of a foreign key to the other one, and children from a parent to those that change with it.
	keys     map[sqltext.Name][]sqltext.Name
	children map[sqltext.Name][]sqltext.Name
	// loose are the tables that routines and events name, which a program can start at any time.
	loose []sqltext.Name
	// open says that a routine or a trigger puts its statements together itself, and so can reach everything.
	open bool
	// reached are all tables that something in use leads to.
	reached map[sqltext.Name]bool
}

// firing is a trigger that changes rows of other tables.
type firing struct {
	table sqltext.Name
	event string
	// into are the tables, and events what happens to their rows.
	into   []sqltext.Name
	events []string
}

// draw reads the graph as it is before the next statement.
func (j *Judge) draw(ctx context.Context) error {
	made := &graph{
		uses: map[sqltext.Name][]sqltext.Name{}, changes: map[sqltext.Name][]sqltext.Name{},
		keys: map[sqltext.Name][]sqltext.Name{}, children: map[sqltext.Name][]sqltext.Name{}, reached: map[sqltext.Name]bool{},
	}

	tables, err := j.lab.Tables(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	views, err := j.lab.Views(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	all := slices.AppendSeq(slices.Clone(tables), maps.Keys(views))
	for i, name := range all {
		all[i] = j.lab.Same(name)
	}

	for name, query := range views {
		if err := made.view(j.lab.Same(name), query, all, j.lab.Dialect); err != nil {
			return err
		}
	}

	if err := j.tie(ctx, made, all); err != nil {
		return err
	}

	made.spread(all, j.fresh)
	j.graph = made

	// What is in use fills a new table with rows that nobody counted.
	for _, name := range j.fresh {
		if made.reached[name] && j.facts.Bare(name) {
			j.facts.Blur(name)
		}
	}

	return nil
}

func (g *graph) view(name sqltext.Name, query string, all []sqltext.Name, dialect sqltext.Dialect) error {
	read, err := sqltext.One(query, 1, dialect)
	if err != nil {
		return fmt.Errorf("read the view %s: %w", name.Table, err)
	}

	g.uses[name] = mentioned(read, all, name)

	return nil
}

// mentioned lists the tables and views that a text names, whatever database it means.
func mentioned(text sqltext.Statement, all []sqltext.Name, but sqltext.Name) []sqltext.Name {
	return slices.DeleteFunc(slices.Clone(all), func(name sqltext.Name) bool { return name == but || !text.Mentions(name.Table) })
}

// tie adds what triggers, keys, routines and events do.
func (j *Judge) tie(ctx context.Context, made *graph, all []sqltext.Name) error {
	triggers, err := j.lab.Bodies(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	for _, trigger := range triggers {
		made.trigger(j.lab.Same(trigger.Table), &trigger, all, j.lab.Dialect)
	}

	keys, err := j.lab.Keys(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	for _, key := range keys {
		made.key(&lab.Key{Child: j.lab.Same(key.Child), Parent: j.lab.Same(key.Parent), Cascades: key.Cascades})
	}

	return j.tieRoutines(ctx, made, all)
}

// tieRoutines adds what routines and events do. One that cannot be read can do anything.
func (j *Judge) tieRoutines(ctx context.Context, made *graph, all []sqltext.Name) error {
	routines, err := j.lab.Steps(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	for _, routine := range routines {
		read, err := sqltext.One(routine, 1, j.lab.Dialect)
		if err != nil || routine == "" || read.Composes() {
			made.open = true

			continue
		}

		made.loose = append(made.loose, mentioned(read, all, sqltext.Name{})...)
	}

	for _, event := range j.events {
		made.open = made.open || event.Composes()
		made.loose = append(made.loose, mentioned(event, all, sqltext.Name{})...)
	}

	return nil
}

func (g *graph) trigger(table sqltext.Name, body *lab.Body, all []sqltext.Name, dialect sqltext.Dialect) {
	read, err := sqltext.One(body.Text, 1, dialect)
	if err != nil {
		g.open = true

		return
	}

	others := mentioned(read, all, table)
	g.uses[table] = append(g.uses[table], others...)
	made := firing{table: table, event: strings.ToUpper(body.Event), into: others}

	inserts, updates, deletes := read.Writes()
	for event, does := range map[string]bool{"INSERT": inserts, "UPDATE": updates, "DELETE": deletes} {
		if does {
			made.events = append(made.events, event)
		}
	}

	if len(made.events) > 0 {
		g.changes[table] = append(g.changes[table], others...)
		g.triggers = append(g.triggers, made)
	}
}

func (g *graph) key(link *lab.Key) {
	child, parent := link.Child, link.Parent
	if child == parent {
		return
	}

	g.keys[child], g.keys[parent] = append(g.keys[child], parent), append(g.keys[parent], child)

	if link.Cascades {
		g.children[parent] = append(g.children[parent], child)
		g.changes[parent] = append(g.changes[parent], child)
	}
}

// spread finds everything that something in use leads to.
func (g *graph) spread(all, fresh []sqltext.Name) {
	next := slices.Clone(g.loose)

	for _, name := range all {
		if g.open || !slices.Contains(fresh, name) {
			next = append(next, name)
		}
	}

	for len(next) > 0 {
		name := next[0]
		next = next[1:]

		if !g.reached[name] {
			g.reached[name] = true
			next = append(append(next, g.uses[name]...), g.keys[name]...)
		}
	}
}

// before lists the tables whose changes come to one of these, by a trigger, a cascade or a key at the end. Views are left
// out, because who uses one stands still on the table behind it.
func (g *graph) before(names []sqltext.Name) []sqltext.Name {
	if g == nil {
		return nil
	}

	found := slices.Clone(names)

	for _, name := range names {
		found = append(found, g.keys[name]...)
	}

	for at := 0; at < len(found); at++ {
		for _, ways := range []map[sqltext.Name][]sqltext.Name{g.uses, g.changes} {
			found = append(found, leading(ways, found[at], found)...)
		}
	}

	return found[len(names):]
}

// leading lists what leads straight to a table, without those that are known already.
func leading(ways map[sqltext.Name][]sqltext.Name, to sqltext.Name, known []sqltext.Name) []sqltext.Name {
	var found []sqltext.Name

	for from, others := range ways {
		if slices.Contains(others, to) && !slices.Contains(known, from) {
			found = append(found, from)
		}
	}

	slices.SortFunc(found, compareNames)

	return found
}

func compareNames(a, b sqltext.Name) int { return strings.Compare(a.String(), b.String()) }

// held lists the tables of which changes stand still when those of this one do, because a trigger writes to it,
// and its parents that a cascade leads from. A delete that the key only refuses does not wait: the server reads the child for it.
func (g *graph) held(name sqltext.Name) (writers, parents []sqltext.Name) {
	if g == nil {
		return nil, nil
	}

	for _, trigger := range g.firing(name) {
		if !slices.Contains(writers, trigger.table) && trigger.table != name {
			writers = append(writers, trigger.table)
		}
	}

	// A cascade goes on: the parent of a parent changes rows of this table too. What a trigger does after a change that
	// the cascade makes is not followed, because it fires for some changes only.
	known, chain := append(slices.Clone(writers), name), []sqltext.Name{name}
	for at := 0; at < len(chain); at++ {
		for _, parent := range leading(g.children, chain[at], known) {
			parents, known, chain = append(parents, parent), append(known, parent), append(chain, parent)
		}
	}

	return writers, parents
}

// firing lists the triggers that go off one after the other until rows of this table change. Each step goes one trigger
// back, and only to those that do what makes the next one fire.
func (g *graph) firing(name sqltext.Name) []firing {
	next := g.into(name, []string{"INSERT", "UPDATE", "DELETE"})
	for seen := 0; seen < len(next); seen++ {
		for _, earlier := range g.into(next[seen].table, []string{next[seen].event}) {
			if !slices.ContainsFunc(next, func(f firing) bool { return f.table == earlier.table && f.event == earlier.event }) {
				next = append(next, earlier)
			}
		}
	}

	return next
}

// into lists the triggers that do one of these things to rows of a table.
func (g *graph) into(name sqltext.Name, events []string) []firing {
	return slices.DeleteFunc(slices.Clone(g.triggers), func(f firing) bool {
		return !slices.Contains(f.into, name) || !slices.ContainsFunc(events, func(event string) bool { return slices.Contains(f.events, event) })
	})
}

// touches names what the routines can change, which is everything when one of them cannot be read.
func (j *Judge) touches() []sqltext.Name {
	if j.graph == nil {
		return nil
	}

	if !j.graph.open {
		return j.graph.loose
	}

	return slices.Collect(maps.Keys(j.graph.reached))
}

// blur forgets the sizes of tables that a statement changed in a way that nobody can count.
func (j *Judge) blur(work *writing) {
	names := work.reached
	if work.calls {
		names = slices.Concat(names, j.touches())
	}

	for _, name := range names {
		j.facts.Blur(name)
	}
}

// functions judges a query that calls a function, which can do more than read.
func (j *Judge) functions(ctx context.Context, statement sqltext.Statement) error {
	if !statement.Queries() {
		return nil
	}

	routines, err := j.lab.Routines(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	calls := slices.ContainsFunc(routines, statement.Mentions)
	if !calls && statement.Read().Kind == sqltext.Read {
		refused, err := j.lab.Explained(ctx, statement.Text)
		if err != nil {
			return err //nolint:wrapcheck // the lab says what it did
		}

		calls = lab.Unheard(refused)
	}

	if calls {
		j.blind = &statement

		return errCalls
	}

	return nil
}
