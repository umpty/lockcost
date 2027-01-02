package judge

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/umpty/lockcost/internal/facts"
	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	orders    = "orders"
	shop      = "shop"
	addColumn = "ALTER TABLE orders ADD x INT"
	addIndex  = "ALTER TABLE orders ADD INDEX (x)"
)

func one(t *testing.T, text string) sqltext.Statement {
	t.Helper()

	read, err := sqltext.One(text, 1, sqltext.Dialect{Version: 80413})
	if err != nil {
		t.Fatal(err)
	}

	return read
}

func judging(known *facts.Facts) *Judge { return New(&lab.Lab{Server: &lab.Server{}}, known) }

// took is a sight of two runs, in which readers and writers stood still this long during the second.
func took(small, large, reads, writes time.Duration) *sight {
	stall := lab.Stall{Table: sqltext.Name{Table: orders}, Reads: reads, Writes: writes}

	return &sight{
		runs: []lab.Run{{Took: small}, {Took: large, Stalls: []lab.Stall{stall}}},
		rows: []int64{1000, 4000}, bytes: []int64{1 << 20, 4 << 20},
	}
}

func TestDecidesByTheWorseOfWordAndSight(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	knows := func(algorithm, lock string) word {
		return word{known: true, clauses: sqltext.Clauses{Algorithm: algorithm, Lock: lock}}
	}

	for name, test := range map[string]struct {
		statement string
		said      word
		seen      *sight
		want      Verdict
		stopped   []string
	}{
		"instant":                        {addColumn, knows(instant, ""), took(5*ms, 6*ms, 0, 0), Moment, nil},
		"instant and it was not tried":   {addColumn, knows(instant, ""), &sight{}, Moment, nil},
		"online":                         {addIndex, knows(inplace, none), took(100*ms, 400*ms, 5*ms, 5*ms), Online, nil},
		"online and it was not tried":    {addIndex, knows(inplace, none), &sight{}, Online, nil},
		"online with a pause at the end": {addIndex, knows(inplace, none), took(50*ms, 200*ms, 120*ms, 120*ms), Online, nil},
		"said to be online and is not":   {addIndex, knows(inplace, none), took(200*ms, 800*ms, 0, 790*ms), WritesWait, []string{orders}},
		"shared":                         {addColumn, knows(byCopy, shared), took(200*ms, 800*ms, 0, 790*ms), WritesWait, []string{orders}},
		"shared and too short to see":    {addColumn, knows(byCopy, shared), took(1*ms, 80*ms, 0, 0), WritesWait, []string{orders}},
		"shared with a pause at the end": {addColumn, knows(byCopy, shared), took(50*ms, 200*ms, 120*ms, 190*ms), WritesWait, []string{orders}},
		"shared and reads stand still":   {addColumn, knows(byCopy, shared), took(200*ms, 800*ms, 790*ms, 790*ms), AllWait, []string{orders}},
		"exclusive":                      {addColumn, knows(byCopy, exclusive), took(200*ms, 800*ms, 0, 0), AllWait, []string{orders}},
		"shared in name only":            {"ALTER TABLE orders DROP INDEX x", knows(inplace, shared), took(5*ms, 6*ms, 0, 0), Moment, nil},
		"no word and seen to lock":       {"TRUNCATE orders", word{}, took(200*ms, 800*ms, 790*ms, 790*ms), AllWait, []string{orders}},
		"no word and it grows":           {"DROP TABLE orders", word{}, took(5*ms, 60*ms, 0, 0), AllWait, []string{orders}},
		"no word and nothing seen":       {"OPTIMIZE TABLE orders", word{}, &sight{}, Unjudged, nil},
		"a rename that was not tried":    {"RENAME TABLE orders TO old", word{}, &sight{}, Moment, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			answer := &Answer{Statement: one(t, test.statement)}
			judging(nil).decide(answer, &subject{}, &test.said, test.seen)

			if answer.Verdict != test.want || !slices.Equal(answer.Stopped, test.stopped) {
				t.Errorf("%s on %q, want %s on %q", answer.Verdict, answer.Stopped, test.want, test.stopped)
			}

			told := slices.ContainsFunc(answer.Notes, func(n Note) bool { return strings.HasPrefix(n.Text, "reads may wait too") })
			if want := name == "no word and it grows"; told != want {
				t.Errorf("a note that reads may wait: %t", told)
			}
		})
	}
}

func TestSeesGrowthByTheDifference(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, test := range map[string]struct {
		small, large time.Duration
		want         bool
	}{
		"only a definition":          {6 * ms, 9 * ms, false},
		"slow and only a definition": {60 * ms, 70 * ms, false},
		"less than twice as long":    {60 * ms, 110 * ms, true},
		"long":                       {260 * ms, 260 * ms, true},
		"a hiccup at the start":      {90 * ms, 10 * ms, false},
	} {
		if got := took(test.small, test.large, 0, 0).grows(); got != test.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

func TestSeesWhenTheServerTakesAnotherWay(t *testing.T) {
	t.Parallel()

	at, copied := word{known: true, clauses: sqltext.Clauses{Algorithm: instant}}, word{known: true, clauses: sqltext.Clauses{Algorithm: byCopy}}

	for name, test := range map[string]struct {
		said word
		run  lab.Run
		want bool
	}{
		"as said":               {at, lab.Run{}, false},
		"copied after all":      {at, lab.Run{Copied: 5}, true},
		"rebuilt after all":     {at, lab.Run{Rebuilt: true}, true},
		"a copy that is one":    {copied, lab.Run{Copied: 5, Rebuilt: true}, false},
		"nothing that was said": {word{}, lab.Run{Copied: 5}, false},
	} {
		seen := &sight{runs: []lab.Run{test.run}}
		if got := seen.contradicts(&test.said); got != test.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

func TestCarriesTheTimeOverToProduction(t *testing.T) {
	t.Parallel()

	name := sqltext.Name{Schema: shop, Table: orders}
	about := &subject{targets: []sqltext.Name{name}, before: map[sqltext.Name]*lab.Shape{name: {}}}
	known := &facts.Facts{Schema: shop, Tables: map[string]facts.Table{orders: {Rows: 4000000, Data: 3 << 30, Indexes: 1 << 30}}}

	answer := &Answer{Verdict: WritesWait, Rewrites: true}
	judging(known).estimate(answer, about, took(300*time.Millisecond, time.Second, 0, 0))

	// A thousand times the rows and the bytes, from the faster run on, and the disk on top of the slower one.
	if answer.Time == nil || answer.Time.Low != 400*time.Second || answer.Time.High < 1500*time.Second || answer.Time.High > 2*time.Hour {
		t.Errorf("time = %+v", answer.Time)
	}

	if answer.Disk != 4<<30 {
		t.Errorf("disk = %d", answer.Disk)
	}

	unknown := &Answer{Verdict: Online}
	judging(nil).estimate(unknown, about, took(300*time.Millisecond, time.Second, 0, 0))

	if unknown.Time != nil || unknown.Unmeasured == "" {
		t.Errorf("without facts = %+v", unknown)
	}
}

func TestShortGrowthCountsOnlyWhenTheTableIsLarge(t *testing.T) {
	t.Parallel()

	name := sqltext.Name{Schema: shop, Table: orders}
	about := &subject{targets: []sqltext.Name{name}, before: map[sqltext.Name]*lab.Shape{name: {}}}

	for scale, want := range map[int64]Verdict{1: Moment, 1000: AllWait} {
		table := facts.Table{Rows: 4000 * scale, Data: 4 << 20 * scale}
		known := &facts.Facts{Schema: shop, Tables: map[string]facts.Table{orders: table}}
		answer := &Answer{Verdict: AllWait, Stopped: []string{orders}}

		judging(known).estimate(answer, about, took(5*time.Millisecond, 60*time.Millisecond, 0, 0))

		if answer.Verdict != want || (answer.Time == nil) != (want == Moment) {
			t.Errorf("%d times as large: %s, %+v", scale, answer.Verdict, answer.Time)
		}
	}
}

func TestSmallTablesAreMeasuredAsTheyAre(t *testing.T) {
	t.Parallel()

	name := sqltext.Name{Schema: shop, Table: orders}
	about := &subject{targets: []sqltext.Name{name}, before: map[sqltext.Name]*lab.Shape{name: {}}}

	for rows, want := range map[int64][]int64{0: {1, 1}, 100: {25, 100}, 1 << 40: {1 << 20, 2000000}} {
		known := &facts.Facts{Schema: shop, Tables: map[string]facts.Table{orders: {Rows: rows, Data: rows * 16}}}
		if got := judging(known).size(about).rows; !slices.Equal(got, want) && rows <= 100 || got[1] > mostRows {
			t.Errorf("%d rows are measured with %d, want %d", rows, got, want)
		}
	}
}

func TestCountsWhatTheDiskHasToDo(t *testing.T) {
	t.Parallel()

	name := sqltext.Name{Schema: shop, Table: orders}
	about := &subject{targets: []sqltext.Name{name}, before: map[sqltext.Name]*lab.Shape{name: {}}}
	known := &facts.Facts{
		Schema: shop, Settings: map[string]string{"innodb_buffer_pool_size": "1073741824"},
		Tables: map[string]facts.Table{orders: {Rows: 4000, Data: 3000 << 20, Indexes: 1000 << 20}},
	}

	// The runs took no time at all, so what is left is reading 3000 MB in pages of 16 KB, 3000 a second, and writing:
	// three times 4000 MB for a copy, and at most what fits in the memory of production for the rest, at 125 MB a second.
	for name, test := range map[string]struct {
		answer Answer
		want   time.Duration
	}{
		"a copy":   {Answer{Verdict: WritesWait, Algorithm: byCopy, Rewrites: true}, 160 * time.Second},
		"an index": {Answer{Verdict: Online, Algorithm: inplace}, 72192 * time.Millisecond},
	} {
		judging(known).estimate(&test.answer, about, took(1, 1, 0, 0))

		if got := test.answer.Time; got == nil || (got.High-test.want).Abs() > 10*time.Millisecond {
			t.Errorf("%s: %+v, want %v", name, got, test.want)
		}
	}
}

func TestWarnsForReplicas(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		known *facts.Facts
		want  bool
	}{
		"not asked":    {nil, true},
		"no replica":   {&facts.Facts{Settings: map[string]string{"log_bin": "OFF"}}, false},
		"a log":        {&facts.Facts{Settings: map[string]string{"log_bin": "ON"}}, true},
		"one connects": {&facts.Facts{Replicas: 1}, true},
	} {
		answer := &Answer{Verdict: Online}
		judging(test.known).note(answer, &subject{})

		if got := slices.ContainsFunc(answer.Notes, func(n Note) bool { return n.Code == "replicas" }); got != test.want {
			t.Errorf("%s: %+v", name, answer.Notes)
		}
	}
}

func TestDoesNotUseOldStatistics(t *testing.T) {
	t.Parallel()

	name := sqltext.Name{Schema: shop, Table: orders}
	about := &subject{targets: []sqltext.Name{name}, before: map[sqltext.Name]*lab.Shape{name: {}}}
	known := &facts.Facts{Schema: shop, Tables: map[string]facts.Table{orders: {Rows: 0, Data: 16384, File: 1 << 30}}}
	answer := &Answer{Verdict: WritesWait, Algorithm: byCopy, Rewrites: true}

	judging(known).estimate(answer, about, took(time.Second, time.Second, 0, 0))

	if answer.Time != nil || !answer.Finding(time.Hour) || !strings.Contains(answer.Unmeasured, "ANALYZE TABLE") {
		t.Errorf("%+v", answer)
	}

	if small, _ := judging(known).small([]sqltext.Name{name}); small {
		t.Error("a table with old statistics counts as small")
	}
}

const relative = "parent"

func TestNamesTheTablesOfWhichRowsWereHeld(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	parent := sqltext.Name{Table: relative}
	seen := took(200*ms, 800*ms, 0, 790*ms)
	seen.runs[1].Held, seen.runs[1].LockedUp = []sqltext.Name{parent, {Table: "elsewhere"}}, true

	about := &subject{targets: []sqltext.Name{{Table: orders}}, around: []sqltext.Name{parent}}
	answer := &Answer{Statement: one(t, addColumn)}
	judging(nil).decide(answer, about, &word{clauses: sqltext.Clauses{Algorithm: byCopy, Lock: shared}, known: true}, seen)

	if want := []string{orders, relative}; !slices.Equal(answer.Stopped, want) {
		t.Errorf("stopped %q, want %q", answer.Stopped, want)
	}

	told := slices.IndexFunc(answer.Notes, func(n Note) bool {
		return strings.HasPrefix(n.Text, "reads may wait too: this change and edits of parent can hold each other up") && strings.Contains(n.Text, "50 s (the default, it was not asked)") && strings.Contains(n.Text, "one of the two fails with error 1205: this change, or the edit")
	})
	if answer.Verdict != AllWait || answer.Lockup != 50*time.Second || told < 0 {
		t.Errorf("%s, %v, %+v", answer.Verdict, answer.Lockup, answer.Notes)
	}
}

// The sessions that lockcost puts next to a change can hold it up for longer than it works.
func TestTakesTheLowestTimeFromTheRunThatNothingHeldUp(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	seen := took(2000*ms, 8000*ms, 0, 0)
	size := &sizing{}
	size.real.Rows = 4000
	held := seen.fastest(size)

	seen.quiet = &trial{run: lab.Run{Took: 100 * ms}, rows: 4000, bytes: 4 << 20}
	if got := seen.fastest(size); got > 0.11 || held < 4*got {
		t.Errorf("%v s with a quiet run, %v s without", got, held)
	}
}

func TestSaysNothingOfALockupThatWasNotSeen(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	parent := sqltext.Name{Table: relative}
	seen := took(200*ms, 800*ms, 0, 790*ms)
	seen.runs[1].Held = []sqltext.Name{parent}

	about := &subject{targets: []sqltext.Name{{Table: orders}}, around: []sqltext.Name{parent}}
	answer := &Answer{Statement: one(t, addColumn)}
	judging(nil).decide(answer, about, &word{clauses: sqltext.Clauses{Algorithm: byCopy, Lock: shared}, known: true}, seen)

	if want := []string{orders, relative}; !slices.Equal(answer.Stopped, want) || answer.Verdict != WritesWait || answer.Lockup != 0 || len(answer.Notes) > 1 {
		t.Errorf("%s on %q, %v, %+v", answer.Verdict, answer.Stopped, answer.Lockup, answer.Notes)
	}
}

func TestAnswersForAChangeThatTheServerEndedInADeadlock(t *testing.T) {
	t.Parallel()

	about := &subject{targets: []sqltext.Name{{Table: orders}}, added: []sqltext.Name{{Table: relative}}}
	answer := &Answer{Statement: one(t, addColumn)}
	judging(nil).deadlocked(answer, about)

	told := slices.ContainsFunc(answer.Notes, func(n Note) bool {
		return n.Code == "deadlock" && strings.HasPrefix(n.Text, "reads may wait too: the scratch server gave this change up because of edits of")
	})
	if answer.Verdict != WritesWait || !slices.Equal(answer.Stopped, []string{orders, relative}) || !told || !strings.Contains(answer.Unmeasured, "gave the change up") {
		t.Errorf("%s on %q, %q, %+v", answer.Verdict, answer.Stopped, answer.Unmeasured, answer.Notes)
	}
}

func TestSaysThatANewKeyCanFailBeforeMySQL8(t *testing.T) {
	t.Parallel()

	added := []sqltext.Name{{Table: relative}}

	for name, test := range map[string]struct {
		dialect sqltext.Dialect
		added   []sqltext.Name
		verdict Verdict
		told    bool
	}{
		"5.7":            {sqltext.Dialect{Version: 50744}, added, WritesWait, true},
		"5.7, reads too": {sqltext.Dialect{Version: 50744}, added, AllWait, true},
		"5.7, no key":    {sqltext.Dialect{Version: 50744}, nil, WritesWait, false},
		"5.7, a moment":  {sqltext.Dialect{Version: 50744}, added, Moment, false},
		"8.0":            {sqltext.Dialect{Version: 80046}, added, WritesWait, false},
		"MariaDB":        {sqltext.Dialect{Version: 100629, MariaDB: true}, added, WritesWait, false},
	} {
		judge := judging(nil)
		judge.lab.Dialect = test.dialect
		answer := &Answer{Verdict: test.verdict}
		judge.mayFail(answer, &subject{added: test.added})

		if told := len(answer.Notes) == 1 && strings.Contains(answer.Notes[0].Text, "error 1025"); told != test.told {
			t.Errorf("%s: %+v", name, answer.Notes)
		}
	}
}

func TestKeepsTheTwoSizesOfACopyApart(t *testing.T) {
	t.Parallel()

	nine := judging(nil)
	nine.lab.Dialect = sqltext.Dialect{Version: 90704}

	for _, rows := range [][]int64{{419430, 1677721}, {25000, 100000}, {100000, 200000}, {1, 4}, {12000, 48000}, {104857, 419430}} {
		for _, copied := range []bool{true, false} {
			chosen := &sizing{rows: slices.Clone(rows)}
			nine.keyed(&subject{copied: copied, around: []sqltext.Name{{Table: relative}}}, chosen)

			if !copied && !slices.Equal(chosen.rows, rows) {
				t.Errorf("%v without a copy became %v", rows, chosen.rows)
			}

			if chosen.rows[1] <= chosen.rows[0] || copied && chosen.rows[1] > keyedRows {
				t.Errorf("%v, copied %t, became %v", rows, copied, chosen.rows)
			}
		}
	}
}

func TestTakesNoTimeFromWhatHeldTheChangeUp(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	size := &sizing{}
	size.real.Rows = 4000

	seen := took(2000*ms, 40000*ms, 0, 0)
	seen.quiet = &trial{run: lab.Run{Took: 900 * ms}, rows: 4000, bytes: 4 << 20}

	if own, _, _ := seen.own(); own != 900*ms {
		t.Errorf("the change itself takes %v", own)
	}

	// The run that gave up on an edit has almost nothing left after the wait was taken off.
	seen = took(5*ms, 8000*ms, 0, 0)
	seen.runs[0].Lockup = 50 * time.Second

	if low := seen.fastest(size); low < 7.9 {
		t.Errorf("the lowest time is %v s", low)
	}
}
