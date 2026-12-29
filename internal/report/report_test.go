package report_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/umpty/lockcost/internal/judge"
	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/report"
	"github.com/umpty/lockcost/internal/sqltext"
)

const table = "orders"

func statement(t *testing.T, text string) sqltext.Statement {
	t.Helper()

	read, err := sqltext.One(text, 3, sqltext.Dialect{Version: 80413})
	if err != nil {
		t.Fatal(err)
	}

	return read
}

func locked(t *testing.T) *report.Report {
	t.Helper()

	orders := sqltext.Name{Schema: "shop", Table: table}

	return &report.Report{
		Server: "mysql:8.4.13", Version: "8.4.13", Production: "8.4.13", Oldest: 3 * time.Minute, Limit: time.Second,
		Answers: []judge.Answer{
			{
				Statement: statement(t, "ALTER TABLE orders MODIFY total BIGINT"), Verdict: judge.WritesWait, Stopped: []string{table},
				Algorithm: "COPY", Lock: "SHARED", Rewrites: true, Why: "Cannot change column type INPLACE", Waits: []lab.Wait{{Table: orders}},
				Time: &judge.Range{Low: 40 * time.Second, High: 10 * time.Minute}, Disk: 5 << 30,
				Measured: []judge.Measurement{{Rows: 1234567, Bytes: 64 << 20, Took: 2 * time.Second}},
				Notes:    []judge.Note{{Code: "values", Text: "fails when a value does not fit", SQL: "SELECT 1"}},
				Guard:    "ALTER TABLE orders MODIFY total BIGINT, ALGORITHM=COPY, LOCK=SHARED",
			},
			{
				Statement: statement(t, "ALTER TABLE orders ADD COLUMN x INT"), Verdict: judge.Moment, Algorithm: "INSTANT",
				Waits: []lab.Wait{{Table: orders, Writes: true}}, Guard: "ALTER TABLE orders ADD COLUMN x INT, ALGORITHM=INSTANT",
			},
			{Statement: statement(t, "ALTER TABLE gone ADD x INT"), Verdict: judge.Fails, Reason: "Table 'shop.gone' doesn't exist"},
			{Statement: statement(t, "GRANT ALL ON *.* TO `a\x1b[31mred`"), Verdict: judge.Unjudged, Reason: "lockcost does not know this kind of statement and did not run it"},
			{Statement: statement(t, "CREATE TABLE fresh (id INT)"), Verdict: judge.Free},
			{Statement: statement(t, "OPTIMIZE TABLE orders"), Verdict: judge.Online, Unmeasured: "because the size is not known"},
			{
				Statement: statement(t, "ALTER TABLE orders FORCE, LOCK=EXCLUSIVE"), Verdict: judge.AllWait, Stopped: []string{table},
				Time: &judge.Range{Low: time.Millisecond, High: 2 * time.Millisecond},
			},
			{
				Statement: statement(t, "ALTER TABLE orders MODIFY total BIGINT"), Verdict: judge.AllWait, Stopped: []string{table},
				Notes: []judge.Note{{Code: "lockup", Text: "reads may wait too: they can hold each other up"}},
			},
		},
	}
}

func TestWritesTheReportForPeople(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	found := locked(t)
	if err := found.Text(&out, false); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"MySQL 8.4.13 on mysql:8.4.13, the version of production\n",
		"1  ALTER TABLE orders MODIFY total BIGINT  line 3\n",
		"LOCKS      writes to orders stand still, reads go on (COPY, the table is written anew)\n",
		"time       40 s to 10 min (here 2 s for 1,234,567 rows, 64 MB)\n",
		"because    Cannot change column type INPLACE\n",
		"waits for  each open transaction that used orders\n",
		"needs      5 GB of free disk until it is done\n",
		"note       fails when a value does not fit\n              SELECT 1\n",
		"ok         done in a moment (INSTANT)\n",
		"waits for  each open transaction that wrote orders\n",
		"run as     ALTER TABLE orders ADD COLUMN x INT, ALGORITHM=INSTANT",
		"FAILS      Table 'shop.gone' doesn't exist\n",
		"NOT KNOWN  lockcost does not know this kind of statement and did not run it\n",
		"ok         locks no table that was there before\n",
		"time       not known, because the size is not known\n",
		"ok         short: reads and writes of orders stand still\n",
		"LOCKS      writes to orders stand still, reads may too\n",
		"A transaction was open for 3 min when production was asked\n",
		"8 statements, 3 that lock for longer than 1s or fail, 1 not judged\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}

	if strings.Contains(out.String(), "ALGORITHM=COPY, LOCK=SHARED") {
		t.Error("it advises to run what locks")
	}
}

func TestPaintsOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	var plain, painted strings.Builder

	if err := errors.Join(locked(t).Text(&plain, false), locked(t).Text(&painted, true)); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(plain.String(), "\x1b") || !strings.Contains(painted.String(), "\x1b[1;31mLOCKS") {
		t.Errorf("plain:\n%s\npainted:\n%s", plain.String(), painted.String())
	}

	if strings.Contains(painted.String(), "\x1b[31mred") {
		t.Error("the text of a migration paints the report")
	}
}

func TestWritesTheReportForPrograms(t *testing.T) {
	t.Parallel()

	var out strings.Builder
	if err := locked(t).JSON(&out); err != nil {
		t.Fatal(err)
	}

	var document map[string]any
	if err := json.Unmarshal([]byte(out.String()), &document); err != nil {
		t.Fatal(err)
	}

	if document["findings"] != 3.0 || document["not_judged"] != 1.0 || document["limit_seconds"] != 1.0 {
		t.Errorf("counts in %s", out.String())
	}

	for _, want := range []string{
		`"verdict": "writes wait"`, `"low": 40`, `"high": 600`, `"oldest_transaction_seconds": 180`, `"writes_only": true`, `"disk_bytes": 5368709120`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %s in\n%s", want, out.String())
		}
	}
}

func TestWritesTimesTheWayPeopleSayThem(t *testing.T) {
	t.Parallel()

	for want, took := range map[string]judge.Range{
		"less than 1 s\n":     {Low: time.Millisecond, High: time.Second / 2},
		"5 s to 80 s\n":       {Low: 5 * time.Second, High: 80 * time.Second},
		"2 min to 89 min\n":   {Low: 2 * time.Minute, High: 89 * time.Minute},
		"2 hours to 3 days\n": {Low: 2 * time.Hour, High: 72 * time.Hour},
	} {
		var out strings.Builder

		found := locked(t)
		found.Answers = found.Answers[:1]
		found.Answers[0].Time, found.Answers[0].Measured = &took, nil

		if err := found.Text(&out, false); err != nil || !strings.Contains(out.String(), "time       "+want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}

func TestShortensALongStatement(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	found := locked(t)
	found.Answers = found.Answers[1:2]
	found.Answers[0].Statement = statement(t, "ALTER TABLE orders ADD COLUMN "+strings.Repeat("x", 200)+" INT")

	if err := found.Text(&out, false); err != nil || !strings.Contains(out.String(), "xxx...  line 3\n") {
		t.Errorf("%v:\n%s", err, out.String())
	}
}

func TestSaysWhichSettingsDiffer(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	found := locked(t)
	found.Production, found.Different = "8.4.12", []string{"sql_mode is ANSI there and empty here"}

	if err := found.Text(&out, false); err != nil || !strings.Contains(out.String(), ". Production has 8.4.12\nOTHER SETTINGS sql_mode is ANSI there and empty here\n") {
		t.Errorf("%v:\n%s", err, out.String())
	}
}

func TestCountsOneAsOne(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	found := locked(t)
	found.Answers = found.Answers[:1]

	if err := found.Text(&out, false); err != nil || !strings.HasSuffix(out.String(), "\n1 statement, 1 that locks for longer than 1s or fails\n") {
		t.Errorf("%v:\n%s", err, out.String())
	}

	out.Reset()

	found.Answers = locked(t).Answers[1:2]
	found.Answers[0].Guard = "ALTER TABLE 'open"

	if err := found.Text(&out, false); err != nil || strings.Contains(out.String(), "run as") ||
		!strings.HasSuffix(out.String(), "\n1 statement, none that locks for longer than 1s\n") {
		t.Errorf("%v:\n%s", err, out.String())
	}
}

func TestSaysWhenProductionWasNotAsked(t *testing.T) {
	t.Parallel()

	var text, document strings.Builder

	found := &report.Report{Server: "db:3306", Version: "11.8.10-MariaDB", Limit: time.Second}
	if err := errors.Join(found.Text(&text, false), found.JSON(&document)); err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(text.String(), "MariaDB 11.8.10 on db:3306. Production was not asked") {
		t.Errorf("text = %s", text.String())
	}

	if !strings.Contains(document.String(), `"production": null`) || !strings.Contains(document.String(), `"statements": []`) {
		t.Errorf("document = %s", document.String())
	}
}

type broken struct{}

func (broken) Write([]byte) (int, error) { return 0, errors.ErrUnsupported }

func TestTellsWhenItCannotWrite(t *testing.T) {
	t.Parallel()

	if err := locked(t).Text(broken{}, false); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("text: %v", err)
	}

	if err := locked(t).JSON(broken{}); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("JSON: %v", err)
	}
}
