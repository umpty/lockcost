//go:build prove

package main_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

type proof struct {
	// setup is what happened to the tables in production before, and late what happened after they were counted.
	setup string
	late  string
	// earlier are the statements of the migration in front of the one that is looked at.
	earlier   string
	statement string
	// also are tables besides t that the statement could touch.
	also []string
	// open says that the honest answer is that it is not judged, and unsized that no time can be given.
	open    bool
	unsized bool
	// nine says that the case is for MySQL 9 and later only.
	nine bool
	// there are the tables that production had before the migration. Whatever ties them to others, they are watched.
	there []string
}

// The tables of a case are t, p (a parent) and k (a child), with the number of the case behind it.
func proofs() []proof {
	const child = "ALTER TABLE t ADD CONSTRAINT ft FOREIGN KEY (user_id) REFERENCES p (id)"

	return append(append(chains(), indexes()...), []proof{
		{statement: "ALTER TABLE t ADD COLUMN extra INT"},
		{statement: "ALTER TABLE t ADD COLUMN extra INT NOT NULL DEFAULT 7 AFTER id"},
		{statement: "ALTER TABLE t DROP COLUMN note"},
		{statement: "ALTER TABLE t RENAME COLUMN note TO remark"},
		{statement: "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL"},
		{statement: "ALTER TABLE t MODIFY note VARCHAR(63)"},
		{statement: "ALTER TABLE t MODIFY note VARCHAR(64)"},
		{statement: "ALTER TABLE t MODIFY note VARCHAR(50) NOT NULL"},
		{statement: "ALTER TABLE t MODIFY note VARCHAR(40)"},
		{statement: "ALTER TABLE t MODIFY user_id BIGINT NOT NULL"},
		{statement: "ALTER TABLE t MODIFY state ENUM('new','paid','sent','lost')"},
		{statement: "ALTER TABLE t ALTER COLUMN state SET DEFAULT 'paid'"},
		{statement: "ALTER TABLE t ADD INDEX by_time (created_at)"},
		{statement: "CREATE INDEX by_state ON t (state, created_at)"},
		{statement: "ALTER TABLE t ADD UNIQUE (id, code)"},
		{statement: "DROP INDEX by_user ON t"},
		{statement: "ALTER TABLE t ADD FULLTEXT INDEX words (note)"},
		{setup: "ALTER TABLE t ADD FULLTEXT INDEX words (note)", statement: "ALTER TABLE t ADD COLUMN extra INT"},
		{setup: "ALTER TABLE t ADD FULLTEXT INDEX words (note); ALTER TABLE t DROP INDEX words", statement: "ALTER TABLE t ADD COLUMN extra INT"},
		{statement: "ALTER TABLE t ADD COLUMN double_total DECIMAL(12,2) AS (total * 2) VIRTUAL"},
		{statement: "ALTER TABLE t ADD COLUMN double_total DECIMAL(12,2) AS (total * 2) STORED"},
		{setup: "ALTER TABLE t ADD COLUMN double_total DECIMAL(12,2) AS (total * 2) STORED", statement: "ALTER TABLE t DROP COLUMN double_total"},
		{statement: "ALTER TABLE t CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"},
		{statement: "ALTER TABLE t ENGINE=InnoDB"},
		{statement: "ALTER TABLE t ROW_FORMAT=COMPRESSED"},
		{statement: "ALTER TABLE t DROP PRIMARY KEY, ADD PRIMARY KEY (id, user_id)"},
		{statement: "ALTER TABLE t PARTITION BY HASH (id) PARTITIONS 4"},
		{setup: "ALTER TABLE t DROP INDEX by_code; ALTER TABLE t PARTITION BY HASH (id) PARTITIONS 2", statement: "ALTER TABLE t ADD PARTITION PARTITIONS 2"},
		{setup: "ALTER TABLE t DROP INDEX by_code; ALTER TABLE t PARTITION BY RANGE (id) (PARTITION a VALUES LESS THAN (100000), PARTITION b VALUES LESS THAN MAXVALUE)", statement: "ALTER TABLE t DROP PARTITION a"},
		{setup: "ALTER TABLE t DROP INDEX by_code; ALTER TABLE t PARTITION BY HASH (id) PARTITIONS 2", statement: "ALTER TABLE t ADD COLUMN extra INT"},
		{statement: child, also: []string{"p"}},
		{setup: child, statement: "ALTER TABLE t ADD COLUMN extra INT", also: []string{"p"}},
		{setup: child, statement: "ALTER TABLE t DROP FOREIGN KEY ft", also: []string{"p"}},
		{setup: child, statement: "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL", also: []string{"p"}},
		{setup: "CREATE TABLE k (id INT PRIMARY KEY, t_id INT NOT NULL, FOREIGN KEY (t_id) REFERENCES t (id))", statement: "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL", also: []string{"k"}},
		{setup: "CREATE TABLE k (id INT PRIMARY KEY, t_id INT NOT NULL, FOREIGN KEY (t_id) REFERENCES t (id))", statement: "ALTER TABLE t ADD COLUMN extra INT", also: []string{"k"}},
		{setup: "CREATE TABLE k (id INT PRIMARY KEY, t_id INT NOT NULL, FOREIGN KEY (t_id) REFERENCES t (id) ON DELETE CASCADE)", statement: "ALTER TABLE k ADD COLUMN extra INT", also: []string{"k"}},
		{statement: "CREATE TABLE k (id INT PRIMARY KEY, t_id INT NOT NULL, FOREIGN KEY (t_id) REFERENCES t (id))"},
		{statement: "CREATE TRIGGER g BEFORE INSERT ON t FOR EACH ROW SET NEW.note = 'x'"},
		{setup: "CREATE TRIGGER g BEFORE UPDATE ON t FOR EACH ROW SET NEW.note = 'x'", statement: "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL"},
		{statement: "OPTIMIZE TABLE t"},
		{statement: "RENAME TABLE t TO n"},
		{statement: "TRUNCATE TABLE t"},
		{statement: "DROP TABLE t"},
		{
			setup:     child + " ON DELETE CASCADE; CREATE TABLE n LIKE base; INSERT INTO n SELECT * FROM base",
			statement: "ALTER TABLE n ADD CONSTRAINT v FOREIGN KEY (user_id) REFERENCES t (id) ON DELETE CASCADE", also: []string{"p"},
		},
		{
			setup: "CREATE TABLE o LIKE base; INSERT INTO o SELECT * FROM base WHERE id <= 5000; " +
				"ALTER TABLE p ADD CONSTRAINT c FOREIGN KEY (user_id) REFERENCES o (id) ON DELETE CASCADE; " + child + " ON DELETE CASCADE; " +
				"CREATE TABLE n LIKE base; INSERT INTO n SELECT * FROM base",
			statement: "ALTER TABLE n ADD CONSTRAINT v FOREIGN KEY (user_id) REFERENCES t (id) ON DELETE CASCADE", also: []string{"p"},
		},
		{
			setup: "CREATE TABLE e LIKE base; INSERT INTO e SELECT * FROM base WHERE id <= 5000; CREATE TABLE o LIKE base; INSERT INTO o SELECT * FROM base WHERE id <= 5000; " +
				"ALTER TABLE o ADD CONSTRAINT g FOREIGN KEY (user_id) REFERENCES e (id) ON DELETE CASCADE; " +
				"ALTER TABLE p ADD CONSTRAINT c FOREIGN KEY (user_id) REFERENCES o (id) ON DELETE CASCADE; " + child + " ON DELETE CASCADE; " +
				"CREATE TABLE n LIKE base; INSERT INTO n SELECT * FROM base",
			statement: "ALTER TABLE n ADD CONSTRAINT v FOREIGN KEY (user_id) REFERENCES t (id) ON DELETE CASCADE", also: []string{"p"},
		},
		{
			setup:     child + " ON DELETE CASCADE; CREATE TABLE k (id INT PRIMARY KEY, t_id INT NOT NULL, FOREIGN KEY (t_id) REFERENCES t (id) ON DELETE CASCADE)",
			statement: "DROP TABLE k", also: []string{"p", "k"},
		},
		{
			setup: "CREATE TABLE o LIKE base; INSERT INTO o SELECT * FROM base WHERE id <= 5000; " +
				"ALTER TABLE p ADD CONSTRAINT c FOREIGN KEY (user_id) REFERENCES o (id) ON DELETE CASCADE; " + child + " ON DELETE CASCADE; " +
				"CREATE TABLE k (id INT PRIMARY KEY, t_id INT, FOREIGN KEY (t_id) REFERENCES t (id) ON DELETE SET NULL)",
			statement: "DROP TABLE k", also: []string{"p", "k"},
		},
		{statement: "UPDATE t SET total = total + 1"},
		{statement: "DELETE FROM t WHERE note = 'nothing'"},
	}...)
}

// indexes are new indexes on tables that a key ties to another. The tables have a million rows, so that it takes a while.
func indexes() []proof {
	const (
		double = "INSERT INTO t (user_id, total, state, code, note, created_at) SELECT user_id, total, state, CONCAT(code, 'a'), note, created_at FROM t"
		again  = "INSERT INTO t (user_id, total, state, code, note, created_at) SELECT user_id, total, state, CONCAT(code, 'b'), note, created_at FROM t"
		// The key comes before the rows: copying a million rows of a table with a key takes more memory than the server has.
		child   = "ALTER TABLE t ADD CONSTRAINT ft FOREIGN KEY (user_id) REFERENCES p (id); " + double + "; " + again
		parent  = double + "; " + again + "; CREATE TABLE k (id INT PRIMARY KEY, t_id INT NOT NULL, FOREIGN KEY (t_id) REFERENCES t (id))"
		plain   = "ALTER TABLE t ADD INDEX by_total (total)"
		virtual = "ALTER TABLE t ADD COLUMN twice DECIMAL(12,2) AS (total * 2) VIRTUAL, ADD INDEX by_total_twice (twice)"
	)

	return []proof{
		{setup: child, statement: plain, also: []string{"p"}, nine: true},
		{setup: child, statement: virtual, also: []string{"p"}, nine: true},
		{setup: parent, statement: plain, also: []string{"k"}, nine: true},
		{setup: parent, statement: virtual, also: []string{"k"}, nine: true},
	}
}

// chains are statements whose answer depends on more than the table they name.
func chains() []proof {
	const (
		split     = "ALTER TABLE t DROP INDEX by_code; ALTER TABLE t PARTITION BY RANGE (id) (PARTITION a VALUES LESS THAN (200000), PARTITION b VALUES LESS THAN MAXVALUE); "
		partner   = "CREATE TABLE e LIKE t; ALTER TABLE e REMOVE PARTITIONING; INSERT INTO e SELECT * FROM t WHERE id < 200000"
		swap      = "CREATE TABLE n LIKE t; INSERT INTO n SELECT * FROM t; RENAME TABLE t TO o, n TO t"
		copying   = "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL"
		children  = "CREATE TABLE c (id INT PRIMARY KEY, p_id INT NOT NULL, FOREIGN KEY (p_id) REFERENCES p (id) ON DELETE CASCADE); INSERT INTO c SELECT id, 1 FROM base"
		few       = "CREATE TABLE n (id INT PRIMARY KEY, code VARCHAR(40)); INSERT INTO n SELECT id, code FROM base WHERE id < 100"
		forgotten = "ALTER TABLE t STATS_AUTO_RECALC = 0; UPDATE mysql.innodb_table_stats SET n_rows = 0, clustered_index_size = 1, sum_of_other_index_sizes = 1 WHERE database_name = 'shop' AND table_name = 't'; FLUSH TABLE t"
	)

	return []proof{
		{statement: "CREATE TABLE n AS SELECT * FROM t"},
		{statement: "CREATE TABLE n (KEY (id)) ENGINE=InnoDB AS (SELECT id, total FROM t)"},
		{setup: "CREATE VIEW v AS SELECT id, total FROM t", statement: "CREATE TABLE n AS SELECT * FROM v"},
		{earlier: "CREATE TABLE n LIKE t", statement: "INSERT INTO n SELECT * FROM t"},
		{setup: few, statement: "INSERT INTO n SELECT id + 1000000, code FROM t", also: []string{"n"}},
		{setup: few, statement: "REPLACE INTO n SELECT id + 1000000, code FROM t", also: []string{"n"}},
		{earlier: swap, statement: copying, also: []string{"o"}},
		{earlier: swap, statement: "ALTER TABLE t ADD COLUMN extra INT", also: []string{"o"}},
		{
			earlier:   "CREATE TABLE n LIKE t; INSERT INTO n SELECT * FROM t",
			statement: "ALTER TABLE n ADD CONSTRAINT ft FOREIGN KEY (user_id) REFERENCES p (id)", also: []string{"p"},
		},
		{earlier: swap, statement: "DROP TABLE o", also: []string{"o"}},
		{setup: split + partner, statement: "ALTER TABLE t EXCHANGE PARTITION a WITH TABLE e", also: []string{"e"}},
		{setup: split + partner, statement: "ALTER TABLE t EXCHANGE PARTITION a WITH TABLE e WITHOUT VALIDATION", also: []string{"e"}},
		{setup: children, statement: "DELETE FROM p WHERE id = 1", also: []string{"p", "c"}, open: true},
		{setup: "CREATE TRIGGER g AFTER UPDATE ON p FOR EACH ROW UPDATE t SET total = total + 1", statement: "UPDATE p SET note = 'x' WHERE id = 1", also: []string{"p"}, open: true},
		{statement: "UPDATE t SET total = 1 WHERE user_id < 3", open: true},
		{statement: "DELETE FROM t WHERE id = 7"},
		{setup: "CREATE VIEW v AS SELECT id, total FROM t", statement: "UPDATE v SET total = total + 1"},
		{late: forgotten, statement: copying, unsized: true},
		{late: forgotten, statement: "ALTER TABLE t ADD COLUMN extra INT"},
		{setup: "ALTER TABLE t ADD COLUMN one INT", statement: "ALTER TABLE t ADD COLUMN extra INT"},
		{earlier: "ALTER TABLE t ADD COLUMN one INT", statement: "ALTER TABLE t ADD COLUMN extra INT"},
		{statement: "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL, RENAME TO n"},
		{statement: "ALTER TABLE t NOWAIT ADD COLUMN extra INT"},
		{statement: "ALTER TABLE t CHANGE code sku VARCHAR(40) NOT NULL"},
		{statement: "DROP TABLE IF EXISTS n"},
		{
			earlier:   "CREATE TABLE n LIKE t; CREATE TRIGGER g AFTER INSERT ON t FOR EACH ROW INSERT INTO n (user_id, total, code) VALUES (NEW.user_id, NEW.total, NEW.code); INSERT INTO n SELECT * FROM t",
			statement: "ALTER TABLE n MODIFY total DECIMAL(12,3) NOT NULL",
		},
		{
			setup:     "CREATE TABLE e (id INT PRIMARY KEY, total DECIMAL(10,2) NOT NULL); INSERT INTO e VALUES (1, 1); CREATE VIEW v AS SELECT id, total FROM e",
			earlier:   "CREATE TABLE n (id INT PRIMARY KEY, total DECIMAL(10,2) NOT NULL); INSERT INTO n SELECT id, total FROM t; CREATE OR REPLACE VIEW v AS SELECT id, total FROM n",
			statement: "ALTER TABLE n MODIFY total DECIMAL(12,3) NOT NULL", also: []string{"n"},
		},
		{
			// The column that nothing uses makes this copy longer, so that the waits on the child are well above half a second. The
			// parent does not wait on MySQL 8, also not with the longer copy, and lockcost has twice named it there all the same.
			earlier:   "CREATE TABLE n (id INT PRIMARY KEY, total DECIMAL(10,2) NOT NULL, pad CHAR(250) NOT NULL DEFAULT 'x', FOREIGN KEY (id) REFERENCES t (id)); INSERT INTO n (id, total) SELECT id, total FROM t",
			statement: "ALTER TABLE n MODIFY total DECIMAL(12,3) NOT NULL",
		},
		{
			earlier:   "CREATE TABLE n (id INT PRIMARY KEY, total DECIMAL(10,2) NOT NULL, FOREIGN KEY (id) REFERENCES t (id) ON DELETE CASCADE); INSERT INTO n SELECT id, total FROM t",
			statement: "ALTER TABLE n MODIFY total DECIMAL(12,3) NOT NULL",
		},
		{
			earlier:   "CREATE TABLE n (id INT AUTO_INCREMENT PRIMARY KEY, note VARCHAR(40)); CREATE TRIGGER g AFTER UPDATE ON t FOR EACH ROW INSERT INTO n (note) VALUES (NEW.code); UPDATE t SET total = 5",
			statement: "ALTER TABLE n MODIFY note VARCHAR(90)", unsized: true,
		},
		{setup: "CREATE TRIGGER g AFTER INSERT ON p FOR EACH ROW INSERT INTO t (user_id, total, code) VALUES (1, 2, NEW.code)", statement: copying, also: []string{"p"}},
		{earlier: "CREATE TABLE n LIKE t; INSERT INTO n SELECT * FROM t", statement: "ALTER TABLE n MODIFY total DECIMAL(12,3) NOT NULL"},
		{statement: "INSERT INTO t (user_id, total, code) VALUES (1, 2, 'three')"},
	}
}

const proofTable = `CREATE TABLE %s (id INT AUTO_INCREMENT PRIMARY KEY, user_id INT NOT NULL, total DECIMAL(10,2) NOT NULL,
	state ENUM('new','paid','sent'), code VARCHAR(40) NOT NULL, note VARCHAR(50), created_at DATETIME,
	UNIQUE KEY by_code (code, id), KEY by_user (user_id)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

const (
	// The report tells times in whole seconds, and a slow disk adds a part of one to anything.
	slack       = 0.5
	proofRows   = 250000
	proofParent = 5000
)

func rename(statement string, number int) string {
	names := regexp.MustCompile(`(\b(?:TABLE|EXISTS|ON|REFERENCES|TO|TRIGGER|UPDATE|FROM|INTO|LIKE|VIEW|CONSTRAINT|FOREIGN KEY)|,) (t|p|k|n|g|o|e|c|v|ft)\b`)
	text := names.ReplaceAllString(statement, "${1} ${2}"+strconv.Itoa(number))

	return strings.ReplaceAll(text, "'t'", "'t"+strconv.Itoa(number)+"'")
}

// timed and missed count the times that were given and that were wrong.
var timed, missed, untimed int

// lockedUp says that this server was seen to let a copy and an edit of its parent hold each other up.
var lockedUp bool

func TestProveAnswers(t *testing.T) {
	image := os.Getenv("LOCKCOST_PROVE")
	if image == "" {
		t.Skip("LOCKCOST_PROVE names no image")
	}

	made := produce(t, image)
	made.do(t, "CREATE TABLE control (n INT)", "INSERT INTO control VALUES (0)", "CREATE TABLE digits (d INT)", "INSERT INTO digits VALUES (0),(1),(2),(3),(4),(5),(6),(7),(8),(9)",
		fmt.Sprintf(proofTable, "base"), fmt.Sprintf(`INSERT INTO base SELECT n + 1, 1 + n %% %d, n %% 1000, 1 + n %% 3, LEFT(SHA2(n, 256), 32), LEFT(SHA2(n + 1, 256), 30), '2020-01-01' + INTERVAL n MINUTE
		FROM (SELECT a.d + 10 * b.d + 100 * c.d + 1000 * d.d + 10000 * e.d + 100000 * f.d AS n FROM digits a, digits b, digits c, digits d, digits e, digits f) numbers
		WHERE n < %d ORDER BY n`, proofParent, proofRows))

	// MySQL 9 does that only when the edit comes at the right moment, which a case cannot count on. So it is shown once, on
	// its own, and only then is the note about it believed where no read was seen to stand.
	if strings.Contains(image, "mysql:9.") || strings.Contains(image, "mysql:26.") {
		lockedUp = made.holdsUp(t)
	}

	cases := proofs()
	if !strings.Contains(image, "mysql:9.") && !strings.Contains(image, "mysql:26.") {
		cases = slices.DeleteFunc(cases, func(p proof) bool { return p.nine })
	}

	if only := os.Getenv("LOCKCOST_CASE"); only != "" {
		cases = slices.DeleteFunc(cases, func(p proof) bool { return !strings.Contains(p.statement, only) })
	}

	var migration strings.Builder

	// at is where the answer of each case is among those for the whole migration.
	at, count := make([]int, len(cases)), 0

	for i, one := range cases {
		made.build(t, i, one, true)

		for _, step := range steps(one.earlier, i) {
			migration.WriteString(step + ";\n")

			count++
		}

		migration.WriteString(rename(one.statement, i) + ";\n")

		at[i] = count
		count++
	}

	// The server counts a table again some ten seconds after much of it changed.
	if slices.ContainsFunc(cases, func(one proof) bool { return one.late != "" }) {
		time.Sleep(15 * time.Second)
	}

	for i, one := range cases {
		if late := steps(one.late, i); len(late) > 0 {
			made.do(t, late...)
		}
	}

	answers, facts := made.ask(t, migration.String())

	made.sees(t)

	// Not every server believes statistics that were changed behind its back.
	for i := range cases {
		empty := false

		for line := range strings.Lines(facts) {
			empty = empty || strings.Contains(line, `"table": "t`+strconv.Itoa(i)+`"`) && strings.Contains(line, `"rows": 0`)
		}

		if cases[i].late != "" && !empty {
			t.Logf("t%d still has the right statistics", i)

			cases[i].unsized = false
		}
	}

	if len(answers) != count {
		t.Fatalf("%d answers for %d statements", len(answers), count)
	}

	for i, one := range cases {
		one.there = made.tables(t, i)

		if earlier := steps(one.earlier, i); len(earlier) > 0 {
			made.do(t, earlier...)
		}

		made.guarded(t, i, one, answers[at[i]])
		made.compare(t, i, rename(one.statement, i), one, answers[at[i]])
	}

	t.Logf("%d of %d times were within the range, %d not held against it because the change failed", timed-missed, timed, untimed)

	if missed*20 > timed {
		t.Errorf("more than one time in twenty was outside of the range")
	}
}

func steps(text string, number int) []string {
	return slices.DeleteFunc(strings.Split(rename(text, number), "; "), func(step string) bool { return step == "" })
}

// tables lists those of a case that are there now.
func (p *production) tables(t *testing.T, number int) []string {
	t.Helper()

	rows, err := p.db.QueryContext(t.Context(), "SELECT table_name FROM information_schema.tables WHERE table_schema = 'shop' AND table_type = 'BASE TABLE' AND table_name REGEXP ?",
		"^[a-z]"+strconv.Itoa(number)+"$")
	check(t, err)

	defer rows.Close()

	var found []string

	for rows.Next() {
		var name string

		check(t, rows.Scan(&name))

		found = append(found, name)
	}

	check(t, rows.Err())

	return found
}

// every returns a change of each kind that finds no row, and with it locks what triggers and keys lead to.
func (p *production) every(t *testing.T, table string) []string {
	t.Helper()

	rows, err := p.db.QueryContext(t.Context(), "SELECT column_name FROM information_schema.columns WHERE table_schema = 'shop' AND table_name = ? AND extra NOT LIKE '%GENERATED%' ORDER BY ordinal_position", table)
	check(t, err)

	defer rows.Close()

	var columns, same []string

	for rows.Next() {
		var name string

		check(t, rows.Scan(&name))

		columns, same = append(columns, name), append(same, name+" = "+name)
	}

	check(t, rows.Err())

	listed := strings.Join(columns, ", ")

	return []string{
		"DELETE FROM " + table + " WHERE 1 = 0", "UPDATE " + table + " SET " + strings.Join(same, ", ") + " WHERE 1 = 0",
		"INSERT INTO " + table + " (" + listed + ") SELECT " + listed + " FROM " + table + " WHERE 1 = 0",
	}
}

// editing returns a change that leaves every value as it is, of the row that parent deletes, or nothing.
func (p *production) editing(t *testing.T, table string) string {
	t.Helper()

	gone := p.parent(t, table)
	if gone == "" {
		return ""
	}

	_, row, _ := strings.Cut(gone, " WHERE ")
	key, _, _ := strings.Cut(row, " = ")

	// A program that edits a row leaves its key alone, and the server locks less for that.
	_, sets, _ := strings.Cut(strings.TrimSuffix(p.every(t, table)[1], " WHERE 1 = 0"), " SET ")
	others := slices.DeleteFunc(strings.Split(sets, ", "), func(set string) bool { return strings.HasPrefix(set, key+" = ") })

	if len(others) == 0 {
		return ""
	}

	return "UPDATE " + table + " SET " + strings.Join(others, ", ") + " WHERE " + row
}

// parent returns the deletion of a row that a row of another table refers to, or nothing.
func (p *production) parent(t *testing.T, table string) string {
	t.Helper()

	var child, column, refers string

	err := p.db.QueryRowContext(t.Context(), `SELECT table_name, column_name, referenced_column_name FROM information_schema.key_column_usage
		WHERE table_schema = 'shop' AND referenced_table_name = ? LIMIT 1`, table).Scan(&child, &column, &refers)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}

	check(t, err)

	var value string

	err = p.db.QueryRowContext(t.Context(), "SELECT "+column+" FROM shop."+child+" WHERE "+column+" IS NOT NULL LIMIT 1").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}

	check(t, err)

	return "DELETE FROM " + table + " WHERE " + refers + " = " + value
}

// build makes the tables of a case, with the rows and the history that they have in production.
func (p *production) build(t *testing.T, i int, one proof, filled bool) {
	t.Helper()

	where := ""
	if !filled {
		where = " WHERE id < 10"
	}

	number := strconv.Itoa(i)
	todo := []string{fmt.Sprintf(proofTable, "t"+number), "INSERT INTO t" + number + " SELECT * FROM base" + where}

	if slices.Contains(one.also, "p") {
		todo = append(todo, fmt.Sprintf(proofTable, "p"+number), fmt.Sprintf("INSERT INTO p%d SELECT * FROM base WHERE id <= %d", i, proofParent))
	}

	todo = append(todo, steps(one.setup, i)...)

	if slices.Contains(one.also, "k") {
		rows := proofParent
		if !filled {
			rows = 9
		}

		todo = append(todo, fmt.Sprintf("INSERT INTO k%d SELECT id, id FROM base WHERE id <= %d", i, rows))
	}

	p.do(t, slices.Concat(todo, []string{"ANALYZE TABLE t" + number})...)
}

// guarded tries the form that is printed to be run, on tables with the same history and hardly any rows.
func (p *production) guarded(t *testing.T, i int, one proof, answer answered) {
	t.Helper()

	if answer.Guard == "" {
		return
	}

	const twin = 1000

	p.build(t, i+twin, one, false)

	if earlier := steps(one.earlier, i+twin); len(earlier) > 0 {
		p.do(t, earlier...)
	}

	names := regexp.MustCompile(`\b(t|p|k|n|g|o|e|c|v|ft)` + strconv.Itoa(i) + `\b`)
	if err := p.attempt(t, strings.TrimSuffix(names.ReplaceAllString(answer.Guard, "${1}"+strconv.Itoa(i+twin)), ";")); err != nil {
		t.Errorf("GUARD: the server refuses %s: %v", answer.Guard, err)
	}
}

// ask follows the README: the questions, the dump and the check.
func (p *production) ask(t *testing.T, migration string) (statements []answered, facts string) {
	t.Helper()

	directory := t.TempDir()
	questions, _, _ := program(t, nil, "questions")
	facts = p.answer(t, questions)
	schema := docker(t, "exec", "--env", "MYSQL_PWD=lab", p.name, p.dump, "-uroot", "--no-data", "--skip-lock-tables", "shop")

	for name, content := range map[string]string{"facts.json": facts, "schema.sql": schema, "migration.sql": migration} {
		check(t, os.WriteFile(filepath.Join(directory, name), []byte(content), 0o600))
	}

	out, problems, code := program(t, nil, "check", "--json", "--facts", filepath.Join(directory, "facts.json"), "--schema",
		filepath.Join(directory, "schema.sql"), filepath.Join(directory, "migration.sql"))
	if code != 1 && code != 0 && code != 3 {
		t.Fatalf("exit %d: %s", code, problems)
	}

	var document answers

	if err := json.Unmarshal([]byte(out), &document); err != nil {
		t.Fatalf("%v in %s\n%s", err, out, problems)
	}

	return document.Statements, facts
}

// rest waits until the changed pages of the cases before are on the disk. The times are meant for a server without other work.
func (p *production) rest(t *testing.T) {
	t.Helper()

	counters := "performance_schema.global_status"
	if p.client == "mariadb" {
		counters = "information_schema.global_status"
	}

	_, err := p.db.ExecContext(t.Context(), "SET GLOBAL innodb_max_dirty_pages_pct = 0")
	check(t, err)

	for started := time.Now(); time.Since(started) < time.Minute; time.Sleep(100 * time.Millisecond) {
		var dirty int

		check(t, p.db.QueryRowContext(t.Context(), "SELECT variable_value FROM "+counters+" WHERE variable_name = 'Innodb_buffer_pool_pages_dirty'").Scan(&dirty))

		if dirty < 100 {
			return
		}
	}

	t.Log("production is still writing")
}

// answer gives production the printed questions.
func (p *production) answer(t *testing.T, questions string) string {
	t.Helper()

	command := exec.CommandContext(t.Context(), "docker", "exec", "-i", setting, "MYSQL_PWD=lab", p.name, p.client,
		"-uroot", "--batch", "--raw", "--skip-column-names", "shop")
	command.Stdin = strings.NewReader(questions)

	out, err := command.Output()
	check(t, err)

	return string(out)
}

type seen struct {
	took   time.Duration
	reads  map[string]time.Duration
	writes map[string]time.Duration
	// hiccup is the longest that a session stood still which has nothing to do with the tables, and slow is all of that
	// together. The machine did it, and not a lock.
	hiccup time.Duration
	slow   time.Duration
	// failed is why the statement itself did not work.
	failed error
}

// compare runs the statement in production while others use the tables, and holds the answer against it.
func (p *production) compare(t *testing.T, number int, statement string, one proof, answer answered) {
	t.Helper()

	// Those that the migration made count when a case or the answer says that they are in use by now.
	tables := slices.Clone(one.there)
	for _, also := range one.also {
		tables = append(tables, also+strconv.Itoa(number))
	}

	now := p.tables(t, number)
	tables = slices.DeleteFunc(append(tables, answer.Stopped...), func(table string) bool { return !slices.Contains(now, table) })

	slices.Sort(tables)
	tables = slices.Compact(tables)

	if answer.Verdict == "fails" {
		if err := p.attempt(t, statement); err == nil {
			t.Errorf("%s: said to fail (%s), and it did not", statement, answer.Reason)
		} else {
			t.Logf("%-14s %s: %v", "fails", statement, err)
		}

		return
	}

	if one.open {
		if answer.Verdict != "not judged" {
			t.Errorf("WRONG, it promises too much: %s: %s", statement, answer.Verdict)
		}

		return
	}

	write := changesRows(statement)
	readers, writers := map[string]bool{}, map[string]bool{}

	for _, wait := range answer.Waits {
		writers[wait.Table] = true
		readers[wait.Table] = !wait.WritesOnly
	}

	var free []string

	for _, table := range tables {
		for _, mode := range []struct {
			query    string
			expected bool
		}{
			{"SELECT * FROM " + table + " LIMIT 1", readers[table]},
			{"SELECT * FROM " + table + " LIMIT 1 FOR UPDATE", writers[table]},
		} {
			if mode.expected && !p.blocked(t, statement, mode.query) {
				t.Errorf("%s: does not wait for %s", statement, mode.query)

				return
			}

			if !mode.expected && !write && !strings.Contains(mode.query, "FOR UPDATE") {
				free = append(free, mode.query)
			}
		}
	}

	p.rest(t)

	truth := p.watch(t, statement, tables, free)
	// A change may fail only where the answer says so, and then only with that error.
	mayFail := slices.ContainsFunc(answer.Notes, func(n noted) bool {
		return strings.Contains(n.Text, "one of the two fails with error 1205: this change, or the edit")
	})
	gaveWay := slices.ContainsFunc(answer.Notes, func(n noted) bool {
		return strings.HasPrefix(n.Text, "it can fail while rows that lead to the new key are deleted")
	})
	gaveWay = gaveWay && truth.failed != nil && (strings.Contains(truth.failed.Error(), "Error 1213") ||
		strings.Contains(truth.failed.Error(), "Error 1025") && strings.Contains(truth.failed.Error(), "foreign key check"))

	if truth.failed != nil && !gaveWay && (!mayFail || !strings.Contains(truth.failed.Error(), "Error 1205")) {
		t.Errorf("%s: %v", statement, truth.failed)
	}

	// Where nothing should stand still, a slow disk can stretch the moment at the end. A copy of this table takes longer.
	least := visible + truth.hiccup
	if answer.Algo == "INSTANT" {
		// The server took that word on a twin with the same history, so nothing was copied. It only has to be a moment.
		least = min(visible, 500*time.Millisecond) + truth.hiccup
	}

	// A statement that goes through the rows comes to the one of the witness at any time, so the wait can be a part of it.
	part := time.Duration(2)
	if len(answer.Stopped) > 0 {
		least = 20 * time.Millisecond

		if write {
			part = 6
		}
	}

	stood := func(waits map[string]time.Duration) []string {
		var stopped []string

		for table, waited := range waits {
			if waited > least && waited*part > truth.took {
				stopped = append(stopped, table)
			}
		}

		slices.Sort(stopped)

		return stopped
	}

	reads, writes := stood(truth.reads), stood(truth.writes)
	stopped := append([]string{}, answer.Stopped...)
	slices.Sort(stopped)

	report := fmt.Sprintf("%-22s %s: %v (%s %s), took %v, reads stood on %v, writes on %v, longest write %v, longest hiccup %v", answer.Verdict, statement, answer.Stopped,
		answer.Algo, answer.Lock, truth.took.Round(time.Millisecond), reads, writes, longest(truth.writes).Round(time.Millisecond), truth.hiccup.Round(time.Millisecond))
	if answer.Seconds != nil {
		report += fmt.Sprintf(", said %.2f to %.2f s", answer.Seconds.Low, answer.Seconds.High)
	}

	if answer.Why != "" {
		report += ", because " + answer.Why
	}

	if answer.Unmeasured != "" {
		report += ", not measured " + answer.Unmeasured
	}

	t.Log(report)

	// Nothing can be seen to stand still in so short a time. An answer that says that it is short agrees with that.
	if truth.took < 100*time.Millisecond && strings.HasSuffix(answer.Verdict, " wait") && !answer.Finding {
		return
	}

	switch answer.Verdict {
	case "moment", "free", "online":
		if len(writes) > 0 || len(reads) > 0 {
			t.Errorf("WRONG, it locks: %s", report)
		}

		if answer.Verdict == "moment" && truth.took > time.Second+truth.slow {
			t.Errorf("WRONG, no moment: %s", report)
		}
	case "writes wait":
		if !slices.Equal(stopped, writes) || len(reads) > 0 {
			t.Errorf("DIFFERS: %s", report)
		}
	case "reads and writes wait":
		// A server that cannot say how it changes a table, and was too quick to be watched, agrees with whatever reads did:
		// that is MySQL 5.7, and a statement that is over at once in production too.
		blind := strings.Contains(os.Getenv("LOCKCOST_PROVE"), "mysql:5.7") && !strings.Contains(statement, "EXCHANGE") || truth.took < 100*time.Millisecond
		said := slices.ContainsFunc(answer.Notes, func(n noted) bool {
			return blind && strings.HasPrefix(n.Text, "reads may wait too: this server cannot say how it does it") ||
				lockedUp && strings.HasPrefix(n.Text, "reads may wait too: this change and edits of")
		})
		if len(reads) == 0 && !said {
			t.Errorf("DIFFERS: %s", report)
		}
	default:
		t.Errorf("NO ANSWER: %s: %s", report, answer.Reason)
	}

	if one.unsized && answer.Verdict != "moment" && (answer.Seconds != nil || !answer.Finding && answer.Verdict != "online") {
		t.Errorf("WRONG, it knows a time that nobody can know: %s", report)
	}

	if answer.Seconds == nil {
		return
	}

	// The time of a change that failed says nothing. How often that happens is told.
	if truth.failed != nil {
		untimed++

		return
	}

	timed++

	if truth.took.Seconds() >= answer.Seconds.Low && (truth.took-truth.slow).Seconds() <= answer.Seconds.High+slack {
		return
	}

	missed++

	if (truth.took - truth.slow).Seconds() > 2*answer.Seconds.High+slack {
		t.Errorf("TIME, far from it: %s", report)
	} else {
		t.Logf("TIME: %s", report)
	}
}

func (p *production) attempt(t *testing.T, statement string) error {
	t.Helper()

	session, err := p.db.Conn(t.Context())
	check(t, err)

	defer session.Close()

	for _, before := range []string{"USE shop", "SET SESSION lock_wait_timeout = 1", "SET SESSION innodb_lock_wait_timeout = 1"} {
		_, err := session.ExecContext(t.Context(), before)
		check(t, err)
	}

	if !strings.HasPrefix(statement, "OPTIMIZE") {
		_, err = session.ExecContext(t.Context(), statement)

		// The witnesses hold the table for a moment each, and a statement that does not wait gives up on that.
		for range 200 {
			if err == nil || !strings.Contains(statement, "NOWAIT") || !strings.Contains(err.Error(), "1205") {
				break
			}

			time.Sleep(5 * time.Millisecond)

			_, err = session.ExecContext(t.Context(), statement)
		}

		return err
	}

	rows, err := session.QueryContext(t.Context(), statement)
	check(t, err)

	defer rows.Close()

	for rows.Next() {
		var table, operation, kind, text string

		check(t, rows.Scan(&table, &operation, &kind, &text))

		if strings.EqualFold(kind, "error") {
			return errors.New(text)
		}
	}

	return rows.Err()
}

// blocked reports whether the statement waits for a transaction that ran the query.
func (p *production) blocked(t *testing.T, statement, query string) bool {
	t.Helper()

	defer p.open(t, query)()

	err := p.attempt(t, statement)

	return err != nil && strings.Contains(err.Error(), "Lock wait timeout exceeded")
}

// open starts a transaction with this query and returns what ends it.
func (p *production) open(t *testing.T, query string) func() {
	t.Helper()

	session, err := p.db.Conn(t.Context())
	check(t, err)

	for _, step := range []string{"USE shop", "START TRANSACTION"} {
		_, err := session.ExecContext(t.Context(), step)
		check(t, err)
	}

	check(t, drain(t.Context(), session, query))

	// Changing a parent also locks its children, which reading it for an update does not.
	if table, writes := strings.CutSuffix(strings.TrimPrefix(query, "SELECT * FROM "), " LIMIT 1 FOR UPDATE"); writes {
		for _, step := range p.every(t, table) {
			_, err := session.ExecContext(t.Context(), step)
			check(t, err)
		}
	}

	return func() {
		_, err := session.ExecContext(context.Background(), "ROLLBACK")
		check(t, errors.Join(err, session.Close()))
	}
}

// control writes to a table of its own over and over, and tells how long each time took.
func (p *production) control(t *testing.T, done <-chan struct{}, ready func(), tell func(from, to time.Time)) {
	session, err := p.db.Conn(context.Background())
	check(t, err)

	defer session.Close()

	for first := true; ; first = false {
		from := time.Now()
		_, err := session.ExecContext(context.Background(), "UPDATE shop.control SET n = n + 1")
		check(t, err)
		tell(from, time.Now())

		if first {
			ready()
		}

		select {
		case <-done:
			return
		case <-time.After(time.Millisecond):
		}
	}
}

// visible is how long a wait has to be to be a lock, when nobody says that there is one.
var visible = 500 * time.Millisecond

// sees makes sure that a lock would be noticed here, and learns how long the shortest one that matters takes.
func (p *production) sees(t *testing.T) {
	t.Helper()

	const number = 999

	p.build(t, number, proof{}, true)
	p.rest(t)

	table := "t" + strconv.Itoa(number)
	truth := p.watch(t, "ALTER TABLE "+table+" MODIFY total DECIMAL(12,3) NOT NULL, ALGORITHM=COPY, LOCK=SHARED", []string{table}, nil)
	check(t, truth.failed)
	visible = min(visible, truth.took/2)

	if waited := truth.writes[table]; waited <= visible+truth.hiccup {
		t.Fatalf("a copy of %v held a writer up for %v, next to a hiccup of %v: no lock can be told from this machine", truth.took, waited, truth.hiccup)
	}

	t.Logf("a wait counts as a lock from %v on, on top of the longest hiccup", visible)
}

func longest(waits map[string]time.Duration) (most time.Duration) {
	for _, waited := range waits {
		most = max(most, waited)
	}

	return most
}

func changesRows(statement string) bool {
	return regexp.MustCompile(`^(UPDATE|DELETE|INSERT|REPLACE)| SELECT `).MatchString(statement)
}

// once runs what a witness does and leaves nothing of it behind.
func once(session *sql.Conn, query string) error {
	if !strings.HasPrefix(query, "UPDATE") {
		return drain(context.Background(), session, query)
	}

	for _, step := range []string{"START TRANSACTION", query, "ROLLBACK"} {
		if _, err := session.ExecContext(context.Background(), step); err != nil {
			return err
		}
	}

	return nil
}

// undone makes a change and takes it back. That others refer to the row is an answer too.
func undone(session *sql.Conn, change string) error {
	if _, err := session.ExecContext(context.Background(), "START TRANSACTION"); err != nil {
		return err
	}

	_, changed := session.ExecContext(context.Background(), change)
	if _, err := session.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		return err
	}

	if changed != nil && (strings.Contains(changed.Error(), "1451") || strings.Contains(changed.Error(), "1213")) {
		return nil
	}

	return changed
}

// show writes out which statements wait and which locks are held, a few times while a statement runs.
func (p *production) show(t *testing.T, statement string, done chan struct{}) {
	for range 6 {
		select {
		case <-done:
			return
		case <-time.After(150 * time.Millisecond):
		}

		var lines []string

		for _, query := range []string{
			"SELECT CONCAT(id, ' ', COALESCE(state, ''), ' ', COALESCE(LEFT(info, 90), '')) FROM information_schema.processlist WHERE command <> 'Sleep' AND id <> CONNECTION_ID()",
			"SELECT CONCAT('trx ', trx_mysql_thread_id, ' ', trx_state, ' ', COALESCE(LEFT(trx_query, 60), ''), ' locks ', trx_rows_locked, ' tables ', trx_tables_locked) FROM information_schema.innodb_trx",
			"SELECT CONCAT('waits ', requesting_trx_id, ' for ', blocking_trx_id) FROM information_schema.innodb_lock_waits",
			"SELECT CONCAT('waits ', requesting_engine_transaction_id, ' for ', blocking_engine_transaction_id) FROM performance_schema.data_lock_waits",
		} {
			rows, err := p.db.QueryContext(t.Context(), query)
			if err != nil {
				continue
			}

			for rows.Next() {
				var line string
				if rows.Scan(&line) == nil {
					lines = append(lines, line)
				}
			}

			_ = rows.Close() //nolint:errcheck // nothing to do
		}

		t.Logf("LOCKS next to %s:\n%s", statement, strings.Join(lines, "\n"))
	}
}

func drain(ctx context.Context, session *sql.Conn, query string) error {
	rows, err := session.QueryContext(ctx, query)
	if err != nil {
		return err
	}

	defer rows.Close()

	for rows.Next() {
	}

	return rows.Err()
}

// watch runs the statement next to a reader and a writer on each table, and next to open transactions it does not wait for.
func (p *production) watch(t *testing.T, statement string, tables, free []string) seen {
	t.Helper()

	for _, query := range free {
		defer p.open(t, query)()
	}

	var (
		group  sync.WaitGroup
		lock   sync.Mutex
		truth  = seen{reads: map[string]time.Duration{}, writes: map[string]time.Duration{}}
		done   = make(chan struct{})
		ready  sync.WaitGroup
		starts time.Time
	)

	for _, table := range tables {
		for _, writes := range []bool{false, true} {
			session, err := p.db.Conn(t.Context())
			check(t, err)

			_, err = session.ExecContext(t.Context(), "USE shop")
			check(t, err)

			query := "SELECT * FROM " + table + " LIMIT 1"
			into := truth.reads

			var more []string

			if writes {
				// Through the primary key. MySQL 5.7 locks the index entry of a child twice when its parent is deleted, shared and
				// then exclusive, and a session that queues for that entry in between is ended as one side of a deadlock.
				query, into = "SELECT * FROM "+table+" FORCE INDEX (PRIMARY) LIMIT 1 FOR UPDATE", truth.writes

				// What a trigger or a key leads to only shows next to a change of the definition. A change of rows locks rows.
				if !changesRows(statement) {
					more = p.every(t, table)

					if gone := p.parent(t, table); gone != "" {
						more = append(more, gone)
					}
				}

				// Next to a change of rows only another change shows which index is locked.
				if changesRows(statement) && slices.Contains([]string{"t", "p", "n", "o"}, table[:1]) {
					query = "UPDATE " + table + " SET code = CONCAT(LEFT(code, 30), 'x') WHERE id = 1"
				}
			}

			ready.Add(1)
			group.Go(func() {
				defer session.Close()

				first := true

				for {
					from := time.Now()
					err := once(session, query)
					for _, step := range more {
						if err == nil {
							err = undone(session, step)
						}
					}

					to := time.Now()

					lock.Lock()
					if !starts.IsZero() {
						if from.Before(starts) {
							from = starts
						}

						into[table] = max(into[table], to.Sub(from))
					}
					lock.Unlock()

					if first {
						first = false

						ready.Done()
					}

					// A table that is dropped or renamed is gone for the witness too, and so is a column.
					if err != nil {
						// A session that is on its way to a table while it is dropped can be told that it ran into a deadlock.
						dropped := statement == "DROP TABLE "+table && strings.Contains(err.Error(), "1213")
						if !dropped && !strings.Contains(err.Error(), "1146") && !strings.Contains(err.Error(), "1054") {
							t.Errorf("%s next to %s: %v", query, statement, err)
						}

						return
					}

					select {
					case <-done:
						return
					case <-time.After(time.Millisecond):
					}
				}
			})
		}
	}

	// Beside the others a session edits a parent and leaves its key alone, as a program does.
	for _, table := range tables {
		edit := p.editing(t, table)
		if edit == "" || changesRows(statement) {
			continue
		}

		session, err := p.db.Conn(t.Context())
		check(t, err)

		_, err = session.ExecContext(t.Context(), "USE shop")
		check(t, err)

		ready.Add(1)
		group.Go(func() {
			defer session.Close()

			for first := true; ; first = false {
				from := time.Now()
				// The server gives the wait up after its limit, and a table or a column can be gone.
				_ = undone(session, edit) //nolint:errcheck // only how long it takes matters
				to := time.Now()

				lock.Lock()
				if !starts.IsZero() {
					if from.Before(starts) {
						from = starts
					}

					truth.writes[table] = max(truth.writes[table], to.Sub(from))
				}
				lock.Unlock()

				if first {
					ready.Done()
				}

				select {
				case <-done:
					return
				case <-time.After(time.Millisecond):
				}
			}
		})
	}

	ready.Add(1)
	group.Go(func() {
		p.control(t, done, ready.Done, func(from, to time.Time) {
			lock.Lock()
			defer lock.Unlock()

			if starts.IsZero() {
				return
			}

			if from.Before(starts) {
				from = starts
			}

			const usual = 50 * time.Millisecond

			took := to.Sub(from)
			truth.hiccup = max(truth.hiccup, took)
			truth.slow += max(0, took-usual)
		})
	})

	ready.Wait()
	lock.Lock()
	starts = time.Now()
	lock.Unlock()

	if os.Getenv("LOCKCOST_LOCKS") != "" {
		group.Go(func() { p.show(t, statement, done) })
	}

	err := p.attempt(t, statement)

	lock.Lock()
	truth.took = time.Since(starts)
	lock.Unlock()
	close(done)
	group.Wait()

	truth.failed = err

	return truth
}

// holdsUp changes a table while somebody edits a row of its parent that the copy holds, and leaves the key of that row
// alone. Reads of the changed table have to stand still until the server gives the edit up.
func (p *production) holdsUp(t *testing.T) bool {
	t.Helper()

	p.do(t, "CREATE TABLE held_parent (id INT PRIMARY KEY, name VARCHAR(20) NOT NULL)",
		"INSERT INTO held_parent SELECT a.d + 10 * b.d + 100 * c.d + 1000 * e.d + 1, 'x' FROM digits a, digits b, digits c, digits e",
		"CREATE TABLE held_child (id INT AUTO_INCREMENT PRIMARY KEY, up INT NOT NULL, total DECIMAL(10,2) NOT NULL, FOREIGN KEY (up) REFERENCES held_parent (id))",
		"INSERT INTO held_child (up, total) SELECT id, 1 FROM held_parent, digits WHERE d < 4",
		"INSERT INTO held_child (up, total) SELECT up, total FROM held_child", "INSERT INTO held_child (up, total) SELECT up, total FROM held_child",
		"INSERT INTO held_child (up, total) SELECT up, total FROM held_child")

	session := func() *sql.Conn {
		opened, err := p.db.Conn(context.Background())
		check(t, err)

		_, err = opened.ExecContext(context.Background(), "USE shop")
		check(t, err)

		return opened
	}
	changer, writer, reader := session(), session(), session()
	changed, edited := make(chan error, 1), make(chan error, 1)

	go func() {
		_, err := changer.ExecContext(context.Background(), "ALTER TABLE held_child MODIFY total DECIMAL(12,3) NOT NULL")
		changed <- err
	}()

	time.Sleep(700 * time.Millisecond)

	go func() {
		_, err := writer.ExecContext(context.Background(), "UPDATE held_parent SET name = 'y' WHERE id = 1")
		edited <- err
	}()

	time.Sleep(400 * time.Millisecond)

	var stood time.Duration

	for done := false; !done; {
		from := time.Now()
		check(t, once(reader, "SELECT * FROM held_child LIMIT 1"))

		stood = max(stood, time.Since(from))

		select {
		case err := <-changed:
			check(t, err)

			done = true
		case <-time.After(20 * time.Millisecond):
		}
	}

	failed := <-edited

	check(t, changer.Close())
	check(t, writer.Close())
	check(t, reader.Close())
	p.do(t, "DROP TABLE held_child", "DROP TABLE held_parent")

	if failed == nil || !strings.Contains(failed.Error(), "Error 1205") || stood < 30*time.Second {
		t.Errorf("no lockup: reads stood %v, the edit said %v", stood, failed)

		return false
	}

	t.Logf("a copy and an edit of its parent held each other up: reads stood %v, the edit failed", stood.Round(time.Second))

	return true
}
