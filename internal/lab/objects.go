package lab

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/umpty/lockcost/internal/sqltext"
)

const goneAfter = 10 * time.Second

// object is something in a database that can belong to somebody.
type object struct {
	kind   string
	schema string
	name   string
}

func (o object) String() string { return "the " + o.kind + " " + o.name }

func compareObjects(a, b object) int {
	return cmp.Or(cmp.Compare(a.schema, b.schema), cmp.Compare(a.kind, b.kind), cmp.Compare(a.name, b.name))
}

// objects lists all that is in the databases of this run, with what tells each from another one of the same name.
func (s *Server) objects(ctx context.Context) (map[object]string, error) {
	found := map[object]string{}

	numbers, err := s.tableNumbers(ctx)
	if err != nil {
		return nil, err
	}

	for _, query := range []string{
		`SELECT CASE WHEN table_type = 'SEQUENCE' THEN 'sequence' ELSE 'table' END, table_schema, table_name, CONCAT(COALESCE(engine, ''), ' ', COALESCE(create_time, ''))
			FROM information_schema.tables WHERE table_type NOT LIKE '%VIEW'`,
		"SELECT 'view', table_schema, table_name, CONCAT(definer, ' ', COALESCE(view_definition, '')) FROM information_schema.views",
		"SELECT 'trigger', trigger_schema, trigger_name, action_statement FROM information_schema.triggers",
		"SELECT LOWER(routine_type), routine_schema, routine_name, CONCAT(created, ' ', COALESCE(routine_definition, '')) FROM information_schema.routines",
		"SELECT 'event', event_schema, event_name, event_definition FROM information_schema.events",
	} {
		err = s.collect(ctx, query, numbers, found)
		if err != nil {
			return nil, err
		}
	}

	return found, nil
}

func (s *Server) collect(ctx context.Context, query string, numbers *tableNumbers, found map[object]string) error {
	rows, err := s.pool.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("look at what is there: %w", err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	for rows.Next() {
		var (
			read object
			mark string
		)

		if err := rows.Scan(&read.kind, &read.schema, &read.name, &mark); err != nil {
			return fmt.Errorf("look at what is there: %w", err)
		}

		if !s.ownsSchema(read.schema) {
			continue
		}

		if read.kind == "table" || read.kind == "sequence" {
			mark = cmp.Or(numbers.of(sqltext.Name{Schema: read.schema, Table: read.name}), mark)
		}

		read.schema, read.name = s.fold(read.schema), s.fold(read.name)
		found[read] = mark
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("look at what is there: %w", err)
	}

	return nil
}

// tableNumbers are those that InnoDB gives a table when it is made, and never again to another one.
type tableNumbers struct {
	all   []inside
	plain map[string][]string
	lower bool
}

func (s *Server) tableNumbers(ctx context.Context) (*tableNumbers, error) {
	all, err := (&Lab{Server: s}).inside(ctx)
	if err != nil {
		return nil, err
	}

	numbers := &tableNumbers{all: all, plain: map[string][]string{}, lower: s.lower}

	for _, found := range all {
		file, _, _ := strings.Cut(strings.Replace(found.name, "#P#", "#p#", 1), "#p#")
		numbers.plain[s.fold(file)] = append(numbers.plain[s.fold(file)], strconv.FormatInt(found.id, 10))
	}

	return numbers, nil
}

// of returns the numbers of a table and its partitions, or nothing for one of another engine.
func (n *tableNumbers) of(name sqltext.Name) string {
	file := name.Schema + "/" + name.Table
	if n.lower {
		file = strings.ToLower(file)
	}

	ids := slices.Clone(n.plain[file])
	if len(ids) == 0 {
		pattern := name.FileName()

		for _, found := range n.all {
			if pattern.MatchString(found.name) {
				ids = append(ids, strconv.FormatInt(found.id, 10))
			}
		}
	}

	slices.Sort(ids)

	return strings.Join(ids, " ")
}

// strangers returns what is there and is not what this run made, also when it has the same name.
func (o *owned) strangers(there map[object]string) []object {
	return slices.SortedFunc(func(yield func(object) bool) {
		for found, mark := range there {
			if made, known := o.made[found]; (!known || made != mark) && !yield(found) {
				return
			}
		}
	}, compareObjects)
}

// foreign looks for anything of somebody else in the databases of this run. Nobody else can reach a server that lockcost
// started itself.
func (s *Server) foreign(ctx context.Context) ([]object, error) {
	if s.Own {
		return nil, nil
	}

	there, err := s.objects(ctx)
	if err != nil {
		return nil, err
	}

	return s.strangers(there), nil
}

func appeared(strangers []object) error {
	return fmt.Errorf("%w: %s is not what lockcost made", ErrForeign, strangers[0])
}

// intact makes sure that nothing in the databases of this run belongs to somebody else.
func (s *Server) intact(ctx context.Context) error {
	strangers, err := s.foreign(ctx)
	if err == nil && len(strangers) > 0 {
		err = appeared(strangers)
	}

	return err
}

// guard is called before a statement of this run that makes, changes or removes something. What it names has to be absent
// or what this run made, so that what is there afterwards belongs to this run.
func (s *Server) guard(ctx context.Context, names func(string) bool) error {
	if s.Own {
		return nil
	}

	strangers, err := s.foreign(ctx)
	if err != nil {
		return err
	}

	strangers = slices.DeleteFunc(strangers, func(found object) bool { return !names(found.name) })
	if len(strangers) > 0 {
		return appeared(strangers)
	}

	s.pending = names

	return nil
}

// seal notes what is there after the statement.
func (s *Server) seal(ctx context.Context) error {
	if s.Own || s.pending == nil {
		return nil
	}

	there, err := s.objects(ctx)
	if err != nil {
		return err
	}

	names := s.pending
	s.pending = nil

	// An event works by itself and this run never makes one.
	for found, mark := range there {
		if names(found.name) && found.kind != "event" {
			s.made[found] = mark
		}
	}

	maps.DeleteFunc(s.made, func(made object, _ string) bool {
		_, still := there[made]

		return !still && names(made.name)
	})

	return nil
}

// own does something to what has this name, for this run.
func (s *Server) own(ctx context.Context, name string, work func() error) error {
	if err := s.guard(ctx, func(other string) bool { return s.fold(other) == s.fold(name) }); err != nil {
		return err
	}

	return errors.Join(work(), s.seal(ctx))
}

// halt ends what still runs for this run after it was interrupted, and notes what that left behind.
func (s *Server) halt(ctx context.Context) error {
	if s.pending == nil {
		return nil
	}

	for _, session := range s.sessions {
		_, _ = s.pool.ExecContext(ctx, fmt.Sprintf("KILL %d", session)) //nolint:errcheck // it may have ended by itself

		for started := time.Now(); time.Since(started) < goneAfter; time.Sleep(retryEvery) {
			left, err := s.strings(ctx, "SELECT id FROM information_schema.processlist WHERE id = ?", session)
			if err != nil {
				return err
			}

			if len(left) == 0 {
				break
			}
		}
	}

	return s.seal(ctx)
}
