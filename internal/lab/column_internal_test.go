package lab

import (
	"strings"
	"testing"
)

func columnOf(kind, full string, length int64, precision, scale int) *column {
	return &column{name: "c", kind: kind, full: full, length: length, precision: precision, scale: scale}
}

func TestKnowsWhichValuesANewTypeRefuses(t *testing.T) {
	t.Parallel()

	whole, small := columnOf("int", "int", 0, 10, 0), columnOf("smallint", "smallint", 0, 5, 0)
	short, long := columnOf("varchar", "varchar(10)", 10, 0, 0), columnOf("varchar", "varchar(50)", 50, 0, 0)
	json, date := columnOf(kindJSON, "json", 0, 0, 0), columnOf("date", "date", 0, 0, 0)
	price, fine := columnOf(kindDecimal, "decimal(10,2)", 0, 10, 2), columnOf(kindDecimal, "decimal(10,4)", 0, 10, 4)
	few, more := columnOf(kindEnum, "enum('a','b')", 0, 0, 0), columnOf(kindEnum, "enum('a','b','c')", 0, 0, 0)

	for name, test := range map[string]struct {
		from, to *column
		narrows  bool
		// kind is that of the made-up values, which have to fit both.
		kind string
	}{
		"the same":             {whole, whole, false, "int"},
		"a larger number":      {small, whole, false, "smallint"},
		"a smaller number":     {whole, small, true, "smallint"},
		"no sign":              {whole, columnOf("int", "int unsigned", 0, 10, 0), true, "int"},
		"a longer text":        {short, long, false, "varchar"},
		"a shorter text":       {long, short, true, "varchar"},
		"a text to JSON":       {columnOf("text", "text", 65535, 0, 0), json, true, kindJSON},
		"a text to a date":     {long, date, true, "date"},
		"less before the dot":  {price, fine, true, kindDecimal},
		"more choices":         {few, more, false, kindEnum},
		"fewer choices":        {more, few, true, kindEnum},
		"a number to a choice": {whole, few, true, kindEnum},
		"a date to a text":     {date, long, true, "date"},
	} {
		if got := test.from.narrows(test.to); got != test.narrows {
			t.Errorf("%s: narrows is %t", name, got)
		}

		if fitted, length := test.from.fitting(test.to, 20); fitted.kind != test.kind || test.to == short && length != 10 {
			t.Errorf("%s: values of %s with %d letters", name, fitted.kind, length)
		}
	}
}

func TestMakesValuesOfEachType(t *testing.T) {
	t.Parallel()

	plain, unique, ordered := number{n: "n"}, number{n: "n", unique: true}, number{n: "n", ordered: true}

	for name, test := range map[string]struct {
		column *column
		from   number
		want   string
	}{
		"a counted key":      {columnOf(kindInteger, "bigint", 0, 0, 0), ordered, "(n MOD 9223372036854775807)"},
		"a small unique one": {columnOf("tinyint", "tinyint unsigned", 0, 0, 0), unique, "(n MOD 256)"},
		"a large unique one": {columnOf("int", "int unsigned", 0, 0, 0), unique, "((n * 48271) MOD 2147483647)"},
		"a short unique one": {columnOf("char", "char(4)", 4, 0, 0), unique, "LEFT(CONV(n, 10, 36), 4)"},
		"a long text":        {columnOf("text", "text", 65535, 0, 0), plain, "RPAD(SHA2("},
		"only a fraction":    {columnOf(kindDecimal, "decimal(2,2)", 0, 2, 2), plain, "MOD 100) / 100)"},
		"an address":         {columnOf("inet6", "inet6", 0, 0, 0), plain, "CONCAT('::', INET_NTOA("},
		"another address":    {columnOf("inet4", "inet4", 0, 0, 0), plain, "INET_NTOA("},
		"an identifier":      {columnOf("uuid", "uuid", 0, 0, 0), plain, "UUID()"},
		"a shape":            {columnOf("polygon", "polygon", 0, 0, 0), plain, "POLYGON(("},
		"nothing known":      {&column{name: "c", kind: "vector", full: "vector(3)", nullable: true}, plain, "NULL"},
	} {
		if got, err := test.column.value(test.from, 200); test.column.length == 4 {
			got, err = test.column.value(test.from, 4)
			if err != nil || got != test.want {
				t.Errorf("%s: %s, %v", name, got, err)
			}
		} else if err != nil || !strings.Contains(got, test.want) {
			t.Errorf("%s: %s, %v, want %s", name, got, err, test.want)
		}
	}

	if _, err := columnOf("vector", "vector(3)", 0, 0, 0).value(plain, 1); err == nil {
		t.Error("a type that is not known and cannot be NULL gets a value")
	}
}

func TestComparesSettingsAsTheServerMeansThem(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		one, other string
		want       bool
	}{
		{"1", "ON", true}, {"OFF", "0", true}, {"ON", "OFF", false}, {"A,B", "b,a", true}, {"A", "A,B", false}, {"", "", true},
	} {
		if got := sameSetting(test.one, test.other); got != test.want {
			t.Errorf("%q and %q: %t", test.one, test.other, got)
		}
	}
}

func TestSeesATableThatWasWrittenAnew(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		after map[string]int64
		want  bool
	}{
		"nothing":           {map[string]int64{"a": 1, "b": 2}, false},
		"rebuilt":           {map[string]int64{"a": 3, "b": 2}, true},
		"rebuilt and moved": {map[string]int64{"c": 3, "b": 2}, true},
		"moved":             {map[string]int64{"c": 1, "b": 2}, false},
		"exchanged":         {map[string]int64{"a": 2, "b": 1}, false},
		"dropped":           {map[string]int64{"b": 2}, false},
		"made":              {map[string]int64{"a": 1, "b": 2, "c": 3}, false},
	} {
		if got := rebuilt(map[string]int64{"a": 1, "b": 2}, test.after); got != test.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

func TestReadsWhatDockerComplainsAbout(t *testing.T) {
	t.Parallel()

	said := "Unable to find image\ndocker: Error response from daemon: manifest unknown\n\nRun 'docker run --help' for more information\n"
	if got := complaint(said); got != "docker: Error response from daemon: manifest unknown" {
		t.Errorf("got %q", got)
	}
}
