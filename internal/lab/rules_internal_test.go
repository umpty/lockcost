package lab

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/umpty/lockcost/internal/sqltext"
)

func TestWarnsForRowsThatAChangeCanRefuse(t *testing.T) {
	t.Parallel()

	table := sqltext.Name{Schema: "shop", Table: "orders"}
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

func TestOwnsOnlyWhatItNoted(t *testing.T) {
	t.Parallel()

	name := func(schema, table string) sqltext.Name { return sqltext.Name{Schema: schema, Table: table} }

	mine := &owned{schemas: []string{"shop"}}
	mine.note(name("shop", "orders"), name("other", "orders"))

	for full, want := range map[sqltext.Name]bool{
		name("shop", "orders"): true, name("shop", "Orders"): false, name("Shop", "orders"): false, name("shop", "work"): false, name("other", "orders"): false,
	} {
		if got := mine.owns(full); got != want {
			t.Errorf("%s: %t", full, got)
		}
	}

	mine.lower = true

	if !mine.owns(name("Shop", "Orders")) {
		t.Error("a server that ignores capitals tells them apart")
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

	if err := taken("shop", &mysql.MySQLError{Number: existsAlready}); !errors.Is(err, ErrTaken) {
		t.Errorf("a database that is there: %v", err)
	}

	if err := taken("shop", missing); errors.Is(err, ErrTaken) || !strings.Contains(err.Error(), "shop") {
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
