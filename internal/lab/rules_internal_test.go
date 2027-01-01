package lab

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	shop      = "shop"
	kindTable = "table"
	viewCheap = "cheap"
)

func TestWarnsForRowsThatAChangeCanRefuse(t *testing.T) {
	t.Parallel()

	table := sqltext.Name{Schema: shop, Table: "orders"}
	code, note := *columnOf("varchar", "varchar(20)", 20, 0, 0), *columnOf("varchar", "varchar(20)", 20, 0, 0)
	code.name, note.name, note.nullable = "code", "note", true

	before := &Shape{columns: []column{code, note}}
	before.index("by_code", "code", 0)

	after := func(change func(columns []column, shape *Shape)) *Shape {
		shape := &Shape{columns: []column{code, note}}
		change(shape.columns, shape)

		return shape
	}

	for name, test := range map[string]struct {
		after   *Shape
		renamed map[string]string
		want    []string
	}{
		"nothing": {after(func(_ []column, s *Shape) { s.index("by_code", "code", 0) }), nil, nil},
		"another name": {after(func(c []column, s *Shape) {
			c[0].name = "sku"
			s.index("by_code", "sku", 0)
		}), map[string]string{"sku": "code"}, nil},
		"unique and part of a text": {after(func(_ []column, s *Shape) {
			s.index("by_code", "code", 0)
			s.index("both", "code", 0)
			s.index("both", "note", 5)
		}), nil, []string{"doubles"}},
		"an expression": {after(func(_ []column, s *Shape) { s.index("odd", "", 0) }), nil, nil},
		"shorter and never empty": {
			after(func(c []column, _ *Shape) { c[1].nullable, c[1].length, c[1].full = false, 5, "varchar(5)" }), nil,
			[]string{"nulls", "values"},
		},
		"shorter under another name": {
			after(func(c []column, _ *Shape) { c[1].name, c[1].length, c[1].full = "remark", 5, "varchar(5)" }),
			map[string]string{"remark": "note"},
			[]string{"values"},
		},
	} {
		refusals := before.Refusals(test.after, table, test.renamed)
		got := make([]string, 0, len(refusals))

		for _, refusal := range refusals {
			got = append(got, refusal.Code)
		}

		if !slices.Equal(got, test.want) {
			t.Errorf("%s: %q, want %q", name, got, test.want)
		}
	}
}

func TestTellsWhatIsOfSomebodyElse(t *testing.T) {
	t.Parallel()

	orders, work := object{kindTable, shop, "orders"}, object{kindTable, shop, "work"}
	mine := &owned{schemas: []string{shop}, made: map[object]string{orders: "7", {"view", shop, viewCheap}: one}}

	for name, test := range map[string]struct {
		there map[object]string
		want  []object
	}{
		"nothing else":                 {map[object]string{orders: "7"}, nil},
		"another one with its name":    {map[object]string{orders: "8"}, []object{orders}},
		"more":                         {map[object]string{work: "9", orders: "7"}, []object{work}},
		"a table where the view was":   {map[object]string{{kindTable, shop, viewCheap}: one}, []object{{kindTable, shop, viewCheap}}},
		"something that has no number": {map[object]string{work: ""}, []object{work}},
	} {
		if got := mine.strangers(test.there); !slices.Equal(got, test.want) {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestNamesEveryRightThatIsMissing(t *testing.T) {
	t.Parallel()

	if got := lacking([]string{"GRANT ALL PRIVILEGES ON *.* TO `root`@`%` WITH GRANT OPTION"}, "SESSION_VARIABLES_ADMIN"); got != nil {
		t.Errorf("root lacks %q", got)
	}

	some := "GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, PROCESS, REFERENCES, INDEX, ALTER, EXECUTE, CREATE VIEW, SHOW VIEW, CREATE ROUTINE, ALTER ROUTINE, TRIGGER ON *.* TO `a`@`%`"
	if got := lacking([]string{some, "GRANT EVENT ON `shop`.* TO `a`@`%`"}, "SESSION_VARIABLES_ADMIN"); !slices.Equal(got, []string{"SHOW DATABASES", "EVENT", "SUPER", "SESSION_VARIABLES_ADMIN"}) {
		t.Errorf("lacks %q", got)
	}

	if got := lacking([]string{some, "GRANT SUPER ON *.* TO `a`@`%`", "GRANT AUDIT_ADMIN,SESSION_VARIABLES_ADMIN,SHOW_ROUTINE ON *.* TO `a`@`%`"}, "SESSION_VARIABLES_ADMIN"); !slices.Equal(got, []string{"SHOW DATABASES", "EVENT"}) {
		t.Errorf("dynamic rights: %q", got)
	}

	if got := lacking([]string{some}); slices.Contains(got, "SESSION_VARIABLES_ADMIN") || !slices.Contains(got, "SUPER") {
		t.Errorf("MariaDB lacks %q", got)
	}

	if got := lacking([]string{some, "GRANT SUPER, SHOW DATABASES, EVENT, SYSTEM_VARIABLES_ADMIN ON *.* TO `a`@`%`"}, "SESSION_VARIABLES_ADMIN"); len(got) > 0 {
		t.Errorf("lacks %q", got)
	}
}

func TestTellsErrorsOfTheServerApart(t *testing.T) {
	t.Parallel()

	missing := &mysql.MySQLError{Number: 1146, Message: "Table 'a' doesn't exist"}
	double := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry"}
	refused := &mysql.MySQLError{Number: 1846, Message: "ALGORITHM=INSTANT is not supported. Reason: x. Try ALGORITHM=COPY."}

	if !Certain(missing) || Certain(double) || Certain(errors.ErrUnsupported) {
		t.Error("what fails for the rows and what fails anyway are mixed up")
	}

	if got := Said(refused); got != "ALGORITHM=INSTANT is not supported. Reason: x" || Said(errors.ErrUnsupported) != errors.ErrUnsupported.Error() {
		t.Errorf("said %q", got)
	}

	if err := taken(shop, &mysql.MySQLError{Number: existsAlready}); !errors.Is(err, ErrTaken) {
		t.Errorf("a database that is there: %v", err)
	}

	if err := taken(shop, missing); errors.Is(err, ErrTaken) || !strings.Contains(err.Error(), shop) {
		t.Errorf("another error: %v", err)
	}
}

func TestSpreadsTheBytesOfARow(t *testing.T) {
	t.Parallel()

	short, long, id := *columnOf("char", "char(3)", 3, 0, 0), *columnOf("text", "text", 65535, 0, 0), *columnOf("int", "int", 0, 0, 0)
	short.name, long.name, id.name = "short", "long", "id"
	shape := &Shape{columns: []column{long, short, id}}

	if got := (&Filling{Shape: shape, RowBytes: 227}).lengths(); got["short"] != 3 || got["long"] != 200 {
		t.Errorf("a known size: %v", got)
	}

	if got := (&Filling{Shape: shape}).lengths(); got["short"] != 3 || got["long"] != longText {
		t.Errorf("no known size: %v", got)
	}
}

func TestTellsWhenTheServerGaveWayFromOtherErrors(t *testing.T) {
	t.Parallel()

	rename := &mysql.MySQLError{Number: 1025, Message: "Error on rename of './a' to './b' (errno: 183 - Table is being used in foreign key check)"}
	full := &mysql.MySQLError{Number: 1025, Message: "Error on rename of './a' to './b' (errno: 28 - No space left on device)"}

	if !GaveWay(&mysql.MySQLError{Number: 1213}) || !GaveWay(rename) || GaveWay(full) || GaveWay(&mysql.MySQLError{Number: waitedLong}) || GaveWay(nil) {
		t.Error("an error about others is not told from the rest")
	}
}

func TestWaitsForTheTableThatIsStillGoing(t *testing.T) {
	t.Parallel()

	going := &mysql.MySQLError{Number: 1813, Message: "Tablespace '`shop`.`k`' exists."}
	other := &mysql.MySQLError{Number: 1050}

	for name, test := range map[string]struct {
		answers []error
		want    error
		calls   int
	}{
		"there at once":  {[]error{nil}, nil, 1},
		"gone later":     {[]error{going, going, nil}, nil, 3},
		"another reason": {[]error{other, nil}, other, 1},
	} {
		calls := 0
		err := onceGone(t.Context(), func() error {
			calls++

			return test.answers[calls-1]
		})

		if !errors.Is(err, test.want) || calls != test.calls {
			t.Errorf("%s: %v after %d calls", name, err, calls)
		}
	}
}
