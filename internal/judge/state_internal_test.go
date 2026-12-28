package judge

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/umpty/lockcost/internal/facts"
	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

func named(table string) sqltext.Name { return sqltext.Name{Schema: shop, Table: table} }

// large is what is known of a shop with two large tables and a small one.
func large() *facts.Facts {
	return &facts.Facts{Schema: shop, Tables: map[string]facts.Table{
		orders: {Rows: 1000000, Data: 1 << 30}, "lines": {Rows: 1000000, Data: 1 << 30}, "settings": {Rows: 20, Data: 16384},
	}}
}

func TestConcludesOnlyWhatIsCertainAboutAWrite(t *testing.T) {
	t.Parallel()

	fresh := named("fresh")

	for name, test := range map[string]struct {
		work    writing
		indexed bool
		swept   []string
		want    Verdict
		says    string
	}{
		"every row":                {writing{named: []sqltext.Name{named(orders)}}, false, []string{orders}, WritesWait, "reads every row of orders"},
		"an index":                 {writing{named: []sqltext.Name{named(orders)}}, true, []string{orders}, Unjudged, "EXPLAIN"},
		"few by an index":          {writing{named: []sqltext.Name{named(orders)}, shapes: map[sqltext.Name]*lab.Shape{named(orders): {}}}, true, nil, Unjudged, "EXPLAIN"},
		"a small table":            {writing{named: []sqltext.Name{named("settings")}}, false, []string{"settings"}, Moment, "at most about 40 rows"},
		"a small one and children": {writing{named: []sqltext.Name{named("settings")}, reached: []sqltext.Name{named("lines")}}, true, nil, Unjudged, "also changes rows of lines"},
		"a function":               {writing{named: []sqltext.Name{named("settings")}, calls: true}, false, nil, Unjudged, "calls a function"},
		"only new tables":          {writing{named: []sqltext.Name{fresh}}, false, nil, Free, ""},
		"a copy without locks":     {writing{named: []sqltext.Name{named(orders), fresh}, target: &fresh}, false, nil, Online, ""},
	} {
		by := judging(large())
		by.fresh = []sqltext.Name{fresh}
		answer := &Answer{Statement: one(t, "UPDATE orders SET total = 1")}

		by.conclude(answer, &test.work, lab.Reach{Indexed: test.indexed}, test.swept)

		texts := append(make([]string, 0, len(answer.Notes)+1), answer.Reason)
		for _, note := range answer.Notes {
			texts = append(texts, note.Text)
		}

		text := strings.Join(texts, " ")

		if answer.Verdict != test.want || !strings.Contains(text, test.says) || (test.want == WritesWait) != (len(answer.Stopped) > 0) {
			t.Errorf("%s: %s, %q, %q", name, answer.Verdict, answer.Stopped, text)
		}
	}
}

func TestCountsLockedRowsOfTablesInUse(t *testing.T) {
	t.Parallel()

	by := judging(large())
	by.fresh = []sqltext.Name{named("fresh")}
	reach := lab.Reach{Shares: map[sqltext.Name]float64{named(orders): 0.6, named("lines"): 0.4, named("fresh"): 1}}

	if got := by.swept(reach); !slices.Equal(got, []string{orders}) {
		t.Errorf("got %q", got)
	}

	if got := by.large([]sqltext.Name{named("settings"), named("lines"), named("fresh"), named("nobody knows")}); !slices.Equal(got, []string{"lines", "nobody knows"}) {
		t.Errorf("large are %q", got)
	}
}

func TestFollowsNamesInTheOrderOfTheStatement(t *testing.T) {
	t.Parallel()

	by := judging(large())
	by.lived = []sqltext.Name{named(orders), named("lines"), named("settings")}
	by.fresh = []sqltext.Name{named("filled"), named("empty")}
	by.facts.Tables["filled"] = facts.Table{Rows: 1000000, Data: 1 << 30}
	by.facts.Tables["empty"] = facts.Table{}

	by.rename(named(orders), named("old"))
	by.rename(named("filled"), named(orders))

	if !by.isLive(named(orders)) || !by.isLive(named("old")) || by.facts.Tables[orders].Rows != 1000000 || by.facts.Tables["old"].Rows != 1000000 {
		t.Errorf("after a swap: %+v, new are %v", by.facts.Tables, by.fresh)
	}

	by.rename(named("lines"), named("gone"))
	by.rename(named("empty"), named("later"))

	if by.isLive(named("later")) {
		t.Error("another name for a new table makes it a table in use")
	}

	by.rename(named("later"), named("lines"))

	if lines := by.facts.Tables["lines"]; !by.isLive(named("lines")) || !lines.Unknown {
		t.Errorf("an empty table in the place of one in use: %+v", lines)
	}

	by.forget(named("lines"))

	if _, known := by.facts.Table(named("lines")); known {
		t.Error("a dropped table is still known")
	}
}

func TestDoubtsWhatAnEarlierStatementDecides(t *testing.T) {
	t.Parallel()

	by := judging(nil)
	by.lived = []sqltext.Name{named(orders), named("lines")}
	by.doubts = []sqltext.Statement{one(t, "CREATE OR REPLACE TABLE orders (id INT)"), one(t, "CREATE TEMPORARY TABLE picked (id INT)")}

	for text, want := range map[string]bool{
		"ALTER TABLE orders ADD x INT":                         true,
		"ALTER TABLE a EXCHANGE PARTITION p WITH TABLE orders": true,
		"INSERT INTO lines SELECT id FROM picked":              true,
		"CREATE TABLE a AS SELECT id FROM picked":              true,
		"ALTER TABLE lines ADD x INT":                          false,
		"UPDATE lines SET a = 1":                               false,
		"UPDATE lines JOIN orders SET a = 1":                   true,
	} {
		if err := by.doubted(one(t, text)); (err != nil) != want || want && !errors.Is(err, errBefore) {
			t.Errorf("%s: %v", text, err)
		}
	}

	lost := one(t, "USE nowhere")
	by = judging(nil)
	by.lost = &lost

	for text, want := range map[string]bool{"UPDATE a SET b = 1": true, "USE shop": false, "SET NAMES utf8mb4": false, "COMMIT": false} {
		if err := by.doubted(one(t, text)); (err != nil) != want {
			t.Errorf("%s: %v", text, err)
		}
	}
}

func TestTriesTheBestWaysFirst(t *testing.T) {
	t.Parallel()

	by := judging(nil)

	for name, test := range map[string]struct {
		asked   sqltext.Clauses
		mariadb bool
		want    string
	}{
		"MySQL": {sqltext.Clauses{}, false, "ALGORITHM=INSTANT|ALGORITHM=INPLACE, LOCK=NONE|ALGORITHM=INPLACE, LOCK=SHARED|ALGORITHM=INPLACE, LOCK=EXCLUSIVE|" +
			"ALGORITHM=COPY, LOCK=NONE|ALGORITHM=COPY, LOCK=SHARED|ALGORITHM=COPY, LOCK=EXCLUSIVE"},
		"a lock that was asked":        {sqltext.Clauses{Algorithm: inplace, Lock: shared}, false, "ALGORITHM=INPLACE, LOCK=SHARED"},
		"an algorithm of MariaDB":      {sqltext.Clauses{Algorithm: nocopy, Lock: "DEFAULT"}, true, "ALGORITHM=NOCOPY, LOCK=NONE|ALGORITHM=NOCOPY, LOCK=SHARED"},
		"one that MySQL does not have": {sqltext.Clauses{Algorithm: nocopy}, false, ""},
	} {
		by.lab.Dialect.MariaDB = test.mariadb

		ways := by.ways(test.asked)
		got := make([]string, 0, len(ways))

		for _, way := range ways {
			got = append(got, way.String())
		}

		if strings.Join(got, "|") != test.want {
			t.Errorf("%s: %q", name, got)
		}
	}

	if got := reasons([]string{"a", "b", "c"}); got != "a. c" || reasons([]string{"a", "a"}) != "a" || reasons(nil) != "" {
		t.Errorf("reasons: %q", got)
	}
}

const pay = "pay"

// chained is a shop in which orders is in use, and what the migration made hangs on it in several ways.
func chained(t *testing.T) *graph {
	t.Helper()

	ways := func() map[sqltext.Name][]sqltext.Name { return map[sqltext.Name][]sqltext.Name{} }
	drawn := &graph{uses: ways(), changes: ways(), keys: ways(), children: ways(), reached: map[sqltext.Name]bool{}}
	all := []sqltext.Name{named(orders), named("audit"), named("totals"), named("daily"), named("recent"), named(pay), named("part"), named("alone"), named("called")}
	dialect := sqltext.Dialect{Version: 80413}

	drawn.trigger(named(orders), &lab.Body{Event: "UPDATE", Text: "BEGIN INSERT INTO audit VALUES (NEW.id); END"}, all, dialect)
	drawn.trigger(named("audit"), &lab.Body{Event: "INSERT", Text: "UPDATE totals SET n = n + 1"}, all, dialect)
	drawn.trigger(named("audit"), &lab.Body{Event: "DELETE", Text: "DELETE FROM daily"}, all, dialect)
	drawn.key(&lab.Key{Child: named(pay), Parent: named(orders)})
	drawn.key(&lab.Key{Child: named("part"), Parent: named(pay), Cascades: true})
	drawn.key(&lab.Key{Child: named("deep"), Parent: named("part"), Cascades: true})

	for name, query := range map[string]string{"recent": "SELECT * FROM daily", "alone": "SELECT * FROM orders"} {
		if err := drawn.view(named(name), query, all, dialect); err != nil {
			t.Fatal(err)
		}
	}

	return drawn
}

func TestFindsWhatIsInUse(t *testing.T) {
	t.Parallel()

	fresh := []sqltext.Name{named("audit"), named("totals"), named("daily"), named(pay), named("part"), named("alone"), named("called")}
	all := append(slices.Clone(fresh), named(orders), named("recent"))
	drawn := chained(t)
	drawn.loose = []sqltext.Name{named("called")}
	drawn.spread(all, fresh)

	for _, name := range all {
		if want := name != named("alone"); drawn.reached[name] != want {
			t.Errorf("%s is in use: %t", name.Table, !want)
		}
	}

	by := judging(large())
	by.fresh, by.graph = fresh, drawn

	if by.isFresh(named("audit")) || !by.isFresh(named("alone")) {
		t.Error("what a trigger leads to counts as unused, or what only reads a table as used")
	}

	drawn = chained(t)
	drawn.open = true
	drawn.spread(all, fresh)

	if !drawn.reached[named("alone")] {
		t.Error("a routine that cannot be read reaches everything")
	}
}

func TestFindsWhoStandsStillToo(t *testing.T) {
	t.Parallel()

	drawn := chained(t)

	for name, want := range map[string][3]string{
		"totals": {"alone audit orders", "audit orders", ""}, pay: {"alone orders part", "", ""}, "part": {"deep pay", "", pay}, "deep": {"part pay", "", "part pay"}, "daily": {"alone audit orders recent", "audit", ""},
	} {
		writers, parents := drawn.held(named(name))
		got := [3]string{}

		for i, names := range [][]sqltext.Name{drawn.before([]sqltext.Name{named(name)}), writers, parents} {
			tables := make([]string, 0, len(names))
			for _, found := range names {
				tables = append(tables, found.Table)
			}

			slices.Sort(tables)
			got[i] = strings.Join(tables, " ")
		}

		if got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

func TestSeesNothingBehindABlindSpot(t *testing.T) {
	t.Parallel()

	by := judging(nil)
	by.unseen(one(t, "LOCK TABLES orders WRITE"))

	add := one(t, addColumn)
	if by.doubted(add) == nil || by.doubted(one(t, "SELECT RELEASE_LOCK('a')")) != nil {
		t.Error("after LOCK TABLES")
	}

	by.unseen(one(t, "UNLOCK TABLES"))

	if err := by.doubted(add); err != nil {
		t.Errorf("after UNLOCK TABLES: %v", err)
	}

	by.unseen(one(t, "CALL a()"))
	by.unseen(one(t, "UNLOCK TABLES"))

	if by.doubted(add) == nil {
		t.Error("after CALL")
	}
}
