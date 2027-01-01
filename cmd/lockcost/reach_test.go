package main_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/umpty/lockcost/internal/lab"
)

const (
	// follows keeps a copy of orders up to date, which is how a table is swapped while it is in use.
	follows = "CREATE TRIGGER follow AFTER INSERT ON orders FOR EACH ROW INSERT INTO orders_new (customer_id, total, code) VALUES (NEW.customer_id, NEW.total, NEW.code)"
	audits  = "CREATE TABLE audit (id INT AUTO_INCREMENT PRIMARY KEY, note VARCHAR(40));\n" +
		"CREATE TRIGGER noted AFTER UPDATE ON orders FOR EACH ROW INSERT INTO audit (note) VALUES (NEW.code)"
	totals  = "CREATE TABLE totals (id INT PRIMARY KEY, total DECIMAL(10,2) NOT NULL);\nINSERT INTO totals SELECT id, total FROM orders"
	blind   = "nothing behind it can be judged"
	unknown = "not known"
)

func TestFollowsWhatReachesANewTable(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage)
	made.expect(t, known(mysqlVersion, mysqlBuild), []expected{
		{
			"CREATE TABLE orders_new LIKE orders;\n" + follows + ";\nINSERT INTO orders_new SELECT * FROM orders;\nALTER TABLE orders_new MODIFY total DECIMAL(12,3) NOT NULL", //nolint:unqueryvet // as people write it
			waits, "orders orders_new", "",
		},
		{totals + ";\nCREATE OR REPLACE VIEW cheap AS SELECT id, total FROM totals;\nALTER TABLE totals MODIFY total DECIMAL(12,3) NOT NULL", waits, "totals", ""},
		{
			"CREATE TABLE pay (id INT PRIMARY KEY, amount DECIMAL(10,2) NOT NULL, FOREIGN KEY (id) REFERENCES orders (id));\n" +
				"INSERT INTO pay SELECT id, total FROM orders;\nALTER TABLE pay MODIFY amount DECIMAL(12,3) NOT NULL",
			waits, "pay", "",
		},
		{
			"CREATE TABLE pay (id INT PRIMARY KEY, amount DECIMAL(10,2) NOT NULL, FOREIGN KEY (id) REFERENCES orders (id) ON DELETE CASCADE);\n" +
				"INSERT INTO pay SELECT id, total FROM orders;\nALTER TABLE pay MODIFY amount DECIMAL(12,3) NOT NULL",
			waits, "customers orders pay", "of customers and orders only deletes",
		},
		{audits + ";\nUPDATE orders SET total = 1;\nALTER TABLE audit MODIFY note VARCHAR(90)", waits, "audit orders settings", unknown},
		{totals + ";\nALTER TABLE totals MODIFY total DECIMAL(12,3) NOT NULL", free, "", ""},
	})
}

// A procedure or an event that is in the migration can write to a new table at any time, so the table is in use.
func TestFollowsWhatRoutinesAndEventsReach(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	const fresh = "CREATE TABLE audit (id INT AUTO_INCREMENT PRIMARY KEY, note VARCHAR(40));\nINSERT INTO audit (note) SELECT code FROM orders;\n"

	made := produce(t, mysqlImage)
	made.expect(t, known(mysqlVersion, mysqlBuild), []expected{
		{fresh + "ALTER TABLE audit MODIFY note VARCHAR(90)", free, "", ""},
		{fresh + "CREATE PROCEDURE note_it() INSERT INTO audit (note) VALUES ('x');\nALTER TABLE audit MODIFY note VARCHAR(90)", waits, "audit", ""},
		{fresh + "CREATE EVENT nightly ON SCHEDULE EVERY 1 DAY DO INSERT INTO audit (note) VALUES ('x');\nALTER TABLE audit MODIFY note VARCHAR(90)", unjudged, "", "line 3 is also about audit"},
	})
}

func TestJudgesNothingBehindWhatItDidNotRun(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	const add = ";\nALTER TABLE orders ADD COLUMN x INT"

	made := produce(t, mysqlImage)
	made.expect(t, known(mysqlVersion, mysqlBuild), []expected{
		{"SET SESSION old_alter_table = ON" + add, unjudged, "", blind},
		{"SET @s = 'ALTER TABLE orders ADD FULLTEXT (code)';\nPREPARE s FROM @s;\nEXECUTE s" + add, unjudged, "", blind},
		{"CALL fill_audit()" + add, unjudged, "", blind},
		{"LOCK TABLES orders WRITE" + add, unjudged, "", blind},
		{"SELECT nobody_knows(1)" + add, unjudged, "", blind},
		{"SELECT GET_LOCK('migrate', 10)" + add + ";\nSELECT RELEASE_LOCK('migrate')", free, "", ""},
		{"SELECT GET_LOCK('migrate', 10)" + add, moment, "", ""},
		{"INSERT INTO customers (name) VALUES (nobody_knows(1))", unjudged, "", "calls a function"},
	})
}

// opened is the server as the program uses it, with the tables of the family.
func (p *production) opened(t *testing.T) *lab.Lab {
	t.Helper()

	server, err := lab.Open(t.Context(), &lab.Options{Server: "mysql://root@" + p.address, Password: "lab", Progress: func(string) {}})
	check(t, err)
	t.Cleanup(func() {
		_ = server.Close(context.WithoutCancel(t.Context())) //nolint:errcheck // each test looks at what is left
	})

	laboratory, err := lab.Prepare(t.Context(), server, "lockcost_scratch", nil)
	check(t, err)
	check(t, laboratory.Load(t.Context(), family))

	return laboratory
}

func (p *production) run(t *testing.T, statements ...string) {
	t.Helper()

	for _, statement := range statements {
		if _, err := p.db.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// Somebody loads a dump into the database of a run, which drops the tables and makes them again under the same names.
func TestTellsATableFromAnotherWithItsName(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage)

	out, code := made.slowly(t, func(*exec.Cmd) {
		made.run(t, "DROP TABLE IF EXISTS lockcost_scratch.settings", "CREATE TABLE lockcost_scratch.settings (id INT PRIMARY KEY, precious INT)",
			"INSERT INTO lockcost_scratch.settings VALUES (1, 1), (2, 2)")
	})

	remedy := "DROP DATABASE `lockcost_scratch`; DROP DATABASE `lockcost`;"
	if code != 3 || !strings.Contains(out, "left alone: the database lockcost_scratch, because it holds the table settings") || !strings.Contains(out, remedy) {
		t.Fatalf("exit %d: %s", code, out)
	}

	if rows := made.count(t, "SELECT COUNT(*) FROM lockcost_scratch.settings WHERE precious > 0"); rows != 2 {
		t.Errorf("%d rows are left", rows)
	}

	// The next run still knows whose database that is, and what it says works.
	_, problems, code := program(t, []string{password}, checks, serverOption, "mysql://root@"+made.address, save(t, t.TempDir(), "m.sql", "DROP TABLE t;\n"))
	if code != 3 || !strings.Contains(problems, "an earlier lockcost left") || !strings.Contains(problems, "`lockcost_scratch`") {
		t.Errorf("exit %d: %s", code, problems)
	}

	made.run(t, strings.Split(strings.TrimSuffix(remedy, ";"), ";")...)
	leavesWhatIsThere(t, made)
}

// leavesWhatIsThere makes each kind of thing that a run does not make, and sees that the database stays with it.
func leavesWhatIsThere(t *testing.T, made *production) {
	t.Helper()

	for name, statement := range map[string]string{
		"the procedure helper": "CREATE PROCEDURE lockcost_scratch.helper() SELECT 1",
		"the event nightly":    "CREATE EVENT lockcost_scratch.nightly ON SCHEDULE EVERY 1 DAY DO SELECT 1",
		"the view busy_view":   "CREATE VIEW lockcost_scratch.busy_view AS SELECT 1",
		"the trigger other":    "CREATE TRIGGER lockcost_scratch.other BEFORE INSERT ON lockcost_scratch.arch FOR EACH ROW SET NEW.note = 'x'",
	} {
		laboratory := made.opened(t)
		made.run(t, statement)

		if err := laboratory.Close(t.Context()); err == nil || !strings.Contains(err.Error(), "because it holds "+name) {
			t.Errorf("%s: %v", name, err)
		}

		made.run(t, "DROP DATABASE lockcost_scratch", "DROP DATABASE lockcost")
	}
}

func TestChecksEachThingBeforeItDropsIt(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage)

	for name, test := range map[string][]string{
		"table": {"DROP TABLE lockcost_scratch.arch", "CREATE TABLE lockcost_scratch.arch (id INT)"},
		"view":  {"CREATE OR REPLACE VIEW lockcost_scratch.cheap AS SELECT 7 AS mine"},
	} {
		laboratory := made.opened(t)
		tables, err := laboratory.Tables(t.Context())
		check(t, err)

		kept, err := laboratory.Snapshot(t.Context(), tables)
		check(t, err)
		made.run(t, test...)

		if err := laboratory.Restore(t.Context(), kept, nil); err == nil || !strings.Contains(err.Error(), "somebody else uses this server") {
			t.Errorf("%s: %v", name, err)
		}

		if made.count(t, "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'lockcost_scratch' AND (table_name = 'cheap' AND column_name = 'mine' OR table_name = 'arch')") == 0 {
			t.Errorf("the %s of somebody else is gone", name)
		}

		if err := laboratory.Close(t.Context()); err == nil {
			t.Errorf("the %s is dropped with the database", name)
		}

		made.run(t, "DROP DATABASE lockcost_scratch", "DROP DATABASE lockcost")
	}

	made.run(t, "CREATE DATABASE colleague", "CREATE TABLE colleague.work (id INT)")
	made.run(t, "DROP DATABASE colleague")

	laboratory := made.opened(t)
	made.run(t, "CREATE DATABASE colleague", "CREATE TABLE colleague.work (id INT)")

	if _, err := laboratory.Run(t.Context(), "DROP TABLE colleague.work", nil); err == nil || made.count(t, "SELECT COUNT(*) FROM colleague.work") != 0 {
		t.Errorf("a statement about the database of somebody else ran: %v", err)
	}

	check(t, laboratory.Close(t.Context()))
}

// accountOfTheReadme returns the statements that the README gives to make the account. The last is for MySQL 8 and later only.
func accountOfTheReadme(t *testing.T) []string {
	t.Helper()

	docs, err := os.ReadFile("../../README.md")
	check(t, err)

	grants := regexp.MustCompile(`GRANT [A-Z_ ,]+ ON \*\.\* TO lockcost;`).FindAllString(string(docs), -1)
	if len(grants) != 2 {
		t.Fatalf("the README gives %d grants", len(grants))
	}

	return []string{"CREATE USER lockcost IDENTIFIED BY 'lab'", strings.TrimSuffix(grants[0], ";"), strings.TrimSuffix(grants[1], ";")}
}

func TestWorksWithTheAccountOfTheReadme(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	for image, flags := range map[string][]string{mysqlImage: nil, "mariadb:11.8.10": {"--performance-schema=ON"}} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()

			made := produce(t, image, flags...)

			account := accountOfTheReadme(t)
			if flags != nil {
				account = account[:2]
			}

			made.run(t, account...)

			directory := t.TempDir()
			schema := save(t, directory, "schema.sql", family)
			migration := save(t, directory, "migration.sql", "ALTER TABLE orders ADD COLUMN x INT;\nUPDATE cheap SET total = 1;\nCREATE TRIGGER g BEFORE INSERT ON arch FOR EACH ROW SET NEW.note = 'x';\n")

			out, problems, code := program(t, []string{password}, checks, "--limit", "1h", serverOption, "mysql://lockcost@"+made.address, schemaOption, schema, migration)
			if code != 1 || !strings.Contains(out, "3 statements, 1 that locks") {
				t.Errorf("exit %d: %s\n%s", code, problems, out)
			}

			if left := made.count(t, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name LIKE 'lockcost%'"); left != 0 {
				t.Errorf("%d databases are left", left)
			}
		})
	}
}

func TestKeepsItsClaim(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage, "--wait-timeout=3")
	laboratory := made.opened(t)

	time.Sleep(6 * time.Second)

	if made.count(t, "SELECT IS_FREE_LOCK('org.umpty.lockcost')") != 0 {
		t.Error("the claim is gone while the run goes on")
	}

	_, err := lab.Open(t.Context(), &lab.Options{Server: "mysql://root@" + made.address, Password: "lab"})
	if err == nil || !strings.Contains(err.Error(), "another lockcost is using this server") {
		t.Errorf("a second run: %v", err)
	}

	afterARestart(t, made, laboratory)
}

// afterARestart ends a run on a server that went away and came back. Nothing may stay there without a word.
func afterARestart(t *testing.T, made *production, laboratory *lab.Lab) {
	t.Helper()

	docker(t, "restart", made.name)

	address, _, _ := strings.Cut(docker(t, "port", made.name, "3306/tcp"), "\n")

	again, err := sql.Open("mysql", "root:lab@tcp("+address+")/?interpolateParams=true")
	check(t, err)
	t.Cleanup(func() { check(t, again.Close()) })

	for started := time.Now(); time.Since(started) < time.Minute; time.Sleep(time.Second) {
		if again.PingContext(t.Context()) == nil {
			break
		}
	}

	err = laboratory.Close(t.Context())

	var left int

	check(t, again.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name LIKE 'lockcost%'").Scan(&left))

	if left > 0 && (err == nil || !strings.Contains(err.Error(), "DROP DATABASE")) {
		t.Errorf("%d databases are left after a restart, and the message says: %v", left, err)
	}

	if left == 0 && err != nil {
		t.Errorf("everything is gone, and the message says: %v", err)
	}
}

// A write to a parent that a copy of its child holds rows of waits for the copy, and the copy at its end waits for that write:
// the server ends it by its limit of 50 s. The answer says so.
func TestLeavesNoLockUpNextToTheDeleteOfAParent(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	stage <- struct{}{}

	t.Cleanup(func() { <-stage })

	directory := t.TempDir()
	schema := save(t, directory, "schema.sql", "CREATE TABLE p (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(20));\n"+
		"CREATE TABLE t (id INT AUTO_INCREMENT PRIMARY KEY, user_id INT NOT NULL, total DECIMAL(10,2) NOT NULL, KEY (user_id), CONSTRAINT ft FOREIGN KEY (user_id) REFERENCES p (id));\n")
	migration := save(t, directory, "migration.sql", "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL;\n")

	out, problems, code := program(t, nil, checks, "--json", serverOption, "mysql:9.7.4", schemaOption, schema, migration)
	if code != 1 {
		t.Fatalf("exit %d: %s", code, problems)
	}

	var document answers
	check(t, json.Unmarshal([]byte(out), &document))

	told := len(document.Statements) == 1 && slices.ContainsFunc(document.Statements[0].Notes, func(n noted) bool {
		return strings.HasPrefix(n.Text, "reads may wait too: this change and edits of p can hold each other up for as long as innodb_lock_wait_timeout, 50 s")
	})
	if len(document.Statements) != 1 || document.Statements[0].Verdict != "reads and writes wait" || !told ||
		!slices.Equal(slices.Sorted(slices.Values(document.Statements[0].Stopped)), []string{"p", "t"}) {
		t.Errorf("%+v", document.Statements)
	}
}

// The deletes that lockcost makes in a parent go down the whole chain of cascades, and a drop that meets them waits for
// them. In production the drop is done at once, whatever the size of the table.
func TestDropsATableAtTheEndOfAChainInAMoment(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	stage <- struct{}{}

	t.Cleanup(func() { <-stage })

	const key = " INT NOT NULL, FOREIGN KEY (up) REFERENCES "

	directory := t.TempDir()
	schema := save(t, directory, "schema.sql", "CREATE TABLE countries (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(20));\n"+
		"CREATE TABLE users (id INT AUTO_INCREMENT PRIMARY KEY, up"+key+"countries (id));\n"+
		"CREATE TABLE orders (id INT AUTO_INCREMENT PRIMARY KEY, up"+key+"users (id) ON DELETE CASCADE);\n"+
		"CREATE TABLE items (id INT AUTO_INCREMENT PRIMARY KEY, up"+key+"orders (id) ON DELETE CASCADE);\n"+
		"CREATE TABLE returns (id INT AUTO_INCREMENT PRIMARY KEY, up INT, note VARCHAR(40), FOREIGN KEY (up) REFERENCES items (id) ON DELETE SET NULL);\n")
	migration := save(t, directory, "migration.sql", "DROP TABLE returns;\n")

	// Production says how large the tables are, which keeps the made-up ones small.
	var said strings.Builder

	said.WriteString(`{"lockcost": 1, "version": "8.4.13", "build": "MySQL Community Server - GPL", "schema": "shop"}` + "\n")

	for _, table := range []string{"countries", "users", "orders", "items", "returns"} {
		said.WriteString(`{"table": "` + table + `", "type": "BASE TABLE", "engine": "InnoDB", "format": "Dynamic", "rows": 60000, "data": 6291456, "indexes": 2097152}` + "\n")
	}

	said.WriteString(`{"end": 1}` + "\n")

	facts := save(t, directory, "facts.json", said.String())

	out, problems, code := program(t, nil, checks, "--json", serverOption, mysqlImage, factsOption, facts, schemaOption, schema, migration)

	var document answers
	check(t, json.Unmarshal([]byte(out), &document))

	if code != 0 || len(document.Statements) != 1 || document.Statements[0].Verdict != moment {
		t.Errorf("exit %d: %s\n%+v", code, problems, document.Statements)
	}
}
