package main_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	insertsArchive  = "INSERT INTO archive SELECT * FROM orders" //nolint:unqueryvet // as people write it
	insertsSettings = "INSERT INTO settings SELECT id, code FROM orders"
)

const family = `CREATE TABLE customers (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(40) NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE orders (id INT AUTO_INCREMENT PRIMARY KEY, customer_id INT NOT NULL, total DECIMAL(10,2) NOT NULL, code VARCHAR(20) NOT NULL,
  ` + "`vat%`" + ` INT, created_at DATETIME, UNIQUE KEY by_code (code), KEY by_customer (customer_id),
  CONSTRAINT buyer FOREIGN KEY (customer_id) REFERENCES customers (id) ON DELETE CASCADE) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE archive (id INT AUTO_INCREMENT PRIMARY KEY, customer_id INT NOT NULL, total DECIMAL(10,2) NOT NULL, code VARCHAR(20) NOT NULL,
  ` + "`vat%`" + ` INT, created_at DATETIME) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE settings (id INT PRIMARY KEY, value VARCHAR(20)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE parted (id INT PRIMARY KEY, note VARCHAR(100)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 PARTITION BY RANGE (id) (PARTITION early VALUES LESS THAN (5000000), PARTITION late VALUES LESS THAN MAXVALUE);
CREATE TABLE arch (id INT PRIMARY KEY, note VARCHAR(100)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE VIEW cheap AS SELECT id, total FROM orders WHERE total < 5;
DELIMITER ;;
CREATE TRIGGER touched AFTER UPDATE ON settings FOR EACH ROW BEGIN UPDATE orders SET total = total + 1; END;;
CREATE FUNCTION busy(a INT) RETURNS INT DETERMINISTIC RETURN a + 1;;
DELIMITER ;
`

// known writes facts in which orders is large and customers has 20 rows.
func known(version, build string, more ...string) string {
	lines := make([]string, 0, len(more)+32)
	lines = append(lines,
		fmt.Sprintf(`{"lockcost": 1, "version": %q, "build": %q, "schema": "shop"}`, version, build),
		`{"variable": "innodb_buffer_pool_size", "value": "134217728"}`)

	for name, columns := range map[string]int{"customers": 2, "orders": 6, "archive": 6, "settings": 2, "parted": 2, "arch": 2} {
		rows, bytes := 200000, 24<<20

		switch name {
		case "customers", "settings":
			rows, bytes = 20, 16384
		case "parted", "arch":
			rows, bytes = 9000000, 1<<30
		}

		lines = append(lines,
			fmt.Sprintf(`{"table": %q, "type": "BASE TABLE", "engine": "InnoDB", "format": "Dynamic", "rows": %d, "data": %d, "indexes": 0, "free": 0}`, name, rows, bytes),
			fmt.Sprintf(`{"stored": %q, "columns": %d}`, name, columns), fmt.Sprintf(`{"space": "shop/%s", "size": %d}`, name, bytes))
	}

	return strings.Join(slices.Concat(lines, more, []string{`{"end": 1}`}), "\n") + "\n"
}

// judged asks about a migration on a server that runs already, and returns the last answer and the exit code.
func (p *production) judged(t *testing.T, facts, migration string) (last answered, code int) {
	t.Helper()

	statements, code := p.all(t, facts, migration)

	return statements[len(statements)-1], code
}

func (p *production) all(t *testing.T, facts, migration string) (statements []answered, code int) {
	t.Helper()

	directory := t.TempDir()

	out, problems, code := program(t, []string{password}, checks, "--json", serverOption, "mysql://root@"+p.address, factsOption,
		save(t, directory, "facts.json", facts), schemaOption, save(t, directory, "schema.sql", family), save(t, directory, "migration.sql", migration))

	var document answers

	if err := json.Unmarshal([]byte(out), &document); err != nil || len(document.Statements) == 0 {
		t.Fatalf("%s: exit %d: %s", migration, code, problems)
	}

	return document.Statements, code
}

// stands is for a change that is too short here to see whether readers stand still as well.
const stands = "wait"

type expected struct {
	migration string
	verdict   string
	// stopped are the tables that have to be named, and says is a part of the reason, the notes or why there is no time.
	stopped string
	says    string
}

// expect asks about each case on its own.
func (p *production) expect(t *testing.T, facts string, cases []expected) {
	t.Helper()

	for _, test := range cases {
		answer, _ := p.judged(t, facts, test.migration)
		test.compare(t, &answer)
	}
}

// expectTogether asks about cases that do not touch the tables of each other, in one migration.
func (p *production) expectTogether(t *testing.T, facts string, cases []expected) {
	t.Helper()

	migrations := make([]string, 0, len(cases))
	for _, test := range cases {
		migrations = append(migrations, test.migration)
	}

	statements, _ := p.all(t, facts, strings.Join(migrations, ";\n"))
	at := -1

	for _, test := range cases {
		if at += strings.Count(test.migration, ";\n") + 1; at >= len(statements) {
			t.Fatalf("%d answers are too few", len(statements))
		}

		test.compare(t, &statements[at])
	}
}

func (e *expected) compare(t *testing.T, answer *answered) {
	t.Helper()

	stand := e.verdict == stands && strings.HasSuffix(answer.Verdict, " wait")
	if answer.Verdict != e.verdict && !stand {
		t.Errorf("%s: %s (%s), want %s", e.migration, answer.Verdict, answer.Reason, e.verdict)
	}

	stopped := strings.Join(slices.Sorted(slices.Values(answer.Stopped)), " ")
	if (e.verdict == waits || e.verdict == stands) && stopped != e.stopped {
		t.Errorf("%s: %q stand still, want %q", e.migration, stopped, e.stopped)
	}

	texts := append(make([]string, 0, len(answer.Notes)*2+2), answer.Reason, answer.Unmeasured)
	for _, note := range answer.Notes {
		texts = append(texts, note.Text, note.SQL)
	}

	if text := strings.Join(texts, " "); !strings.Contains(text, e.says) {
		t.Errorf("%s: no %q in %q", e.migration, e.says, text)
	}
}

const archiveTable = "archive"

const cascades = "it also changes rows of orders"

const swap = "CREATE TABLE fresh LIKE orders;\nINSERT INTO fresh SELECT * FROM orders;\nRENAME TABLE orders TO old, fresh TO orders;\n" //nolint:unqueryvet // as people write it

func TestFollowsTheStateOfTheTables(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage)
	facts := known(mysqlVersion, mysqlBuild)
	made.expectTogether(t, facts, []expected{
		{"CREATE TABLE copied1 AS SELECT * FROM orders", waits, ordersTable, "reads every row"},
		{"CREATE TABLE copied2 (KEY (id)) AS (SELECT o.id, c.name FROM orders o JOIN customers c ON c.id = o.customer_id)", unjudged, "", "an index"},
		{"CREATE TABLE copied3 AS SELECT * FROM cheap", waits, ordersTable, ""},
		{"CREATE TABLE copied4 AS SELECT * FROM settings", moment, "", "at most about 40 rows"},
		{"CREATE TABLE copied5 AS SELECT 1 AS a", free, "", ""},
		{"CREATE TABLE copied6 AS SELECT * FROM orders;\nALTER TABLE copied6 ADD COLUMN x INT", free, "", ""},
		{"CREATE TABLE fresh7 LIKE orders;\nINSERT INTO fresh7 SELECT * FROM orders", waits, ordersTable, "reads every row of orders"},
		{insertsArchive, waits, ordersTable, ""},
		{"INSERT INTO archive (customer_id, total, code) SELECT customer_id, total, code FROM archive", waits, archiveTable, ""},
		{"REPLACE INTO archive SELECT * FROM orders", waits, ordersTable, ""},
		{insertsSettings, waits, ordersTable, ""},
		{"DELETE FROM customers WHERE id = 1", unjudged, "", cascades},
		{"UPDATE customers SET name = 'x' WHERE id = 1", moment, "", ""},
		{"UPDATE settings SET value = 'x' WHERE id = 1", unjudged, "", cascades},
		{"UPDATE cheap SET total = 1", waits, ordersTable, ""},
		{"UPDATE settings SET value = busy(1)", unjudged, "", "calls a function"},
		{"DELETE FROM orders WHERE code = 5", unjudged, "", "made-up rows"},
		{"UPDATE orders SET total = 1 WHERE id = 5 OR total = 7", waits, ordersTable, ""},
		{"DELETE FROM orders WHERE code = '5'", moment, "", "one row"},
		{"INSERT INTO orders (nothing) VALUES (1)", fails, "", "Unknown column"},
		{"INSERT INTO customers (name) VALUES ('a')", moment, "", ""},
		{"INSERT INTO customers (name) VALUES ('b')", moment, "", ""},
		{"UPDATE orders SET nothing = 1", fails, "", "Unknown column"},
		{"CREATE TABLE gone LIKE archive;\nTRUNCATE gone", free, "", ""},
		{"CREATE TABLE away (id INT) ENGINE=FEDERATED CONNECTION='mysql://u@production/shop/orders'", unjudged, "", "lives on another server"},
		{"USE shop;\nUPDATE customers SET name = 'x' WHERE id = 2", moment, "", ""},
		{"DROP TABLE IF EXISTS never", free, "", "there is no such table"},
		{"CREATE PROCEDURE p() SELECT 1;\nDROP PROCEDURE p", free, "", ""},
	})

	made.expectTogether(t, facts, []expected{
		{swap + "ALTER TABLE orders MODIFY total DECIMAL(12,3) NOT NULL", waits, "orders settings", ""}, //nolint:unqueryvet // as people write it
		{"ALTER TABLE old MODIFY total DECIMAL(12,3) NOT NULL", waits, "customers old", "only deletes"},
	})

	made.expectTogether(t, facts, []expected{
		{
			"CREATE TABLE full LIKE archive;\nINSERT INTO full SELECT * FROM archive;\nALTER TABLE full ADD FOREIGN KEY (customer_id) REFERENCES orders (id)",
			waits, "customers orders settings", "",
		},
		{"CREATE TABLE bare LIKE archive;\nALTER TABLE bare ADD FOREIGN KEY (customer_id) REFERENCES orders (id)", moment, "", ""},
		{"ALTER TABLE parted EXCHANGE PARTITION late WITH TABLE arch", unjudged, "", ""},
		{"ALTER TABLE parted EXCHANGE PARTITION early WITH TABLE arch", stands, "arch parted", ""},
		{"ALTER TABLE parted EXCHANGE PARTITION early WITH TABLE arch WITHOUT VALIDATION", moment, "", ""},
		{"DROP TABLE archive;\nCREATE TABLE archive (id INT PRIMARY KEY);\nALTER TABLE archive ADD COLUMN x INT", moment, "", ""},
	})

	made.expect(t, facts, []expected{
		{"RENAME TABLE orders TO x, archive TO orders, x TO archive;\nALTER TABLE archive MODIFY total DECIMAL(12,3) NOT NULL", waits, "archive customers", ""},
		{"CREATE TABLE fresh LIKE orders;\nRENAME TABLE orders TO old, fresh TO orders;\nALTER TABLE orders MODIFY total DECIMAL(12,3) NOT NULL", waits, "orders settings", unknown},
		{"USE nowhere;\nALTER TABLE orders ADD COLUMN x INT", unjudged, "", "line 1 did not work"},
		{"CREATE OR REPLACE TABLE orders (id INT);\nALTER TABLE orders ADD COLUMN x INT", unjudged, "", "line 1 is also about orders"},
	})

	// A new name for a unique column cannot make two rows alike, and a percent sign in a name is only a letter.
	names, _ := made.all(t, facts, "ALTER TABLE orders RENAME COLUMN code TO sku;\nALTER TABLE orders ADD INDEX by_vat (`vat%`)")
	if len(names[0].Notes) != 0 || names[1].Verdict != online && names[1].Verdict != moment || names[1].Unmeasured != "" {
		t.Errorf("columns with another name: %+v", names)
	}
}

func TestDoesNotTrustOldStatistics(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage)
	stale := strings.Replace(known(mysqlVersion, mysqlBuild), `"orders", "type": "BASE TABLE", "engine": "InnoDB", "format": "Dynamic", "rows": 200000, "data": 25165824`,
		`"orders", "type": "BASE TABLE", "engine": "InnoDB", "format": "Dynamic", "rows": 0, "data": 16384`, 1)

	answer, code := made.judged(t, stale, "ALTER TABLE orders MODIFY total DECIMAL(12,3) NOT NULL")
	if code != 1 || answer.Verdict != waits || answer.Seconds != nil || !strings.Contains(answer.Unmeasured, "Run ANALYZE TABLE") {
		t.Errorf("exit %d: %+v", code, answer)
	}

	made.expect(t, stale, []expected{
		{"ALTER TABLE orders ADD COLUMN x INT", moment, "", ""},
		{"UPDATE orders SET total = 1", waits, ordersTable, ""},
	})
}

func TestHasTheStateAndTheSettingsOfProduction(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage)
	add := "ALTER TABLE orders ADD COLUMN x INT"

	once := known(mysqlVersion, mysqlBuild, `{"inside": "shop/orders", "columns": 9, "versions": 1}`,
		`{"variable": "character_set_server", "value": "latin1"}`, `{"variable": "collation_server", "value": "latin1_german1_ci"}`)
	made.expect(t, once, []expected{{add, moment, "", ""}, {add + ";\nALTER TABLE orders ADD COLUMN y INT", moment, "", ""}})

	// What a session can have it gets, and what it cannot have is refused.
	made.expect(t, known(mysqlVersion, mysqlBuild, `{"variable": "old_alter_table", "value": "ON"}`), []expected{{add, waits, "customers orders settings", "only deletes"}})
	made.expect(t, known(mysqlVersion, mysqlBuild, `{"variable": "tx_isolation", "value": "READ-COMMITTED"}`),
		[]expected{{insertsArchive, online, "", ""}})

	directory := t.TempDir()
	facts := save(t, directory, "facts.json", known(mysqlVersion, mysqlBuild, `{"variable": "innodb_default_row_format", "value": "compact"}`))
	arguments := []string{
		checks, serverOption, "mysql://root@" + made.address, factsOption, facts, schemaOption, save(t, directory, "schema.sql", family),
		save(t, directory, "migration.sql", add),
	}

	_, problems, code := program(t, []string{password}, arguments...)
	if code != 3 || !strings.Contains(problems, "innodb_default_row_format is compact there and dynamic here") {
		t.Errorf("exit %d: %s", code, problems)
	}

	out, _, code := program(t, []string{password}, append(arguments, "--other-version")...)
	if code != 0 || !strings.Contains(out, "OTHER SETTINGS innodb_default_row_format") {
		t.Errorf("exit %d: %s", code, out)
	}
}

// A bulk insert keeps the numbers of its table to itself until it is done, unless the server hands them out in turns.
func TestWaitsForTheNumbersOfOneStatementAtATime(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	facts := known(mysqlVersion, mysqlBuild, `{"variable": "tx_isolation", "value": "READ-COMMITTED"}`)

	for flag, archive := range map[string][2]string{"--innodb-autoinc-lock-mode=1": {waits, "archive"}, "--innodb-autoinc-lock-mode=2": {online, ""}} {
		t.Run(flag, func(t *testing.T) {
			t.Parallel()

			produce(t, mysqlImage, flag).expect(t, facts, []expected{
				{insertsArchive, archive[0], archive[1], ""},
				{insertsSettings, online, "", ""},
			})
		})
	}
}

// Before 10.6 MariaDB only tells how many rows a statement locked in all tables together.
func TestFindsLocksOnOlderServers(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, "mariadb:10.5.29", "--performance-schema=ON")
	made.expectTogether(t, known("10.5.29-MariaDB", "mariadb.org binary distribution", `{"variable": "tx_isolation", "value": "REPEATABLE-READ"}`), []expected{
		{"UPDATE orders SET total = 1", waits, ordersTable, ""},
		{insertsSettings, waits, ordersTable, ""},
		{"CREATE TABLE fresh LIKE orders;\nINSERT INTO fresh SELECT * FROM orders", waits, ordersTable, ""},
		{"DELETE FROM orders WHERE code = 'x'", moment, "", "one row"},
		{"DELETE FROM customers WHERE id = 1", unjudged, "", cascades},
	})
}

func TestNeedsASchemaToKnowThatNothingIsThere(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage)
	migration := save(t, t.TempDir(), "migration.sql", "DROP TABLE IF EXISTS orders;\n")

	out, problems, code := program(t, []string{password}, checks, "--limit", "1m", serverOption, "mysql://root@"+made.address, migration)
	if code != 3 || !strings.Contains(out, "because no --schema was given") {
		t.Errorf("exit %d: %s\n%s", code, out, problems)
	}

	schema := save(t, t.TempDir(), "schema.sql", "CREATE TABLE a (id INT) ENGINE=SPIDER;\n")

	_, problems, code = program(t, []string{password}, checks, serverOption, "mysql://root@"+made.address, schemaOption, schema, migration)
	if code != 3 || !strings.Contains(problems, "lives on another server") {
		t.Errorf("exit %d: %s", code, problems)
	}

	if left := made.count(t, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name LIKE 'lockcost%'"); left != 0 {
		t.Errorf("%d databases are left", left)
	}
}

func TestDoesNotWaitForItself(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, "mariadb:11.8.10", "--performance-schema=ON")
	made.expect(t, known("11.8.10-MariaDB", "mariadb.org binary distribution"), []expected{
		{"ALTER TABLE orders NOWAIT ADD COLUMN x INT", moment, "", ""},
		{"SET SESSION lock_wait_timeout = 0;\nDROP INDEX by_customer ON archive", fails, "", ""},
		{"SET SESSION lock_wait_timeout = 0;\nDROP TABLE archive WAIT 1", moment, "", ""},
		{"INSERT INTO archive (customer_id, total, code) SELECT customer_id, total, code FROM orders", waits, "archive orders", ""},
	})
}

// slowly starts the program and calls what somebody else does while it carries out its first statement, which takes seconds.
func (p *production) slowly(t *testing.T, during func(command *exec.Cmd)) (out string, code int) {
	t.Helper()

	binary, err := build()
	check(t, err)
	turn.Lock()
	defer turn.Unlock()

	directory := t.TempDir()

	var output strings.Builder

	command := exec.CommandContext(t.Context(), binary, checks, serverOption, "mysql://root@"+p.address, schemaOption, save(t, directory, "schema.sql", family),
		save(t, directory, "migration.sql", strings.Repeat("ALTER TABLE orders MODIFY total DECIMAL(12,3) NOT NULL;\nALTER TABLE orders MODIFY total DECIMAL(10,2) NOT NULL;\n", 3)))
	command.Env = append(os.Environ(), password)
	command.Stdout, command.Stderr = &output, &output
	check(t, command.Start())

	for started := time.Now(); time.Since(started) < time.Minute; time.Sleep(50 * time.Millisecond) {
		var there int

		check(t, p.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM information_schema.processlist WHERE info LIKE 'ALTER TABLE orders MODIFY%'").Scan(&there))

		if there > 0 {
			break
		}
	}

	during(command)

	err = command.Wait()
	if exit := new(exec.ExitError); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}

	return output.String(), command.ProcessState.ExitCode()
}

func (p *production) count(t *testing.T, query string) (found int) {
	t.Helper()

	check(t, p.db.QueryRowContext(t.Context(), query).Scan(&found))

	return found
}

func TestLeavesAloneWhatOthersMake(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage)
	run := func(statements ...string) {
		for _, statement := range statements {
			_, err := made.db.ExecContext(t.Context(), statement)
			check(t, err)
		}
	}

	// A database of its own is not even noticed, and is there afterwards.
	out, code := made.slowly(t, func(*exec.Cmd) {
		run("CREATE DATABASE colleague", "CREATE TABLE colleague.work (id INT)", "INSERT INTO colleague.work VALUES (1), (2)", "CREATE VIEW colleague.v AS SELECT 1")
	})
	if rows := made.count(t, "SELECT COUNT(*) FROM colleague.work"); rows != 2 || made.count(t, "SELECT COUNT(*) FROM colleague.v") != 1 || code != 1 {
		t.Fatalf("exit %d, %d rows: %s", code, rows, out)
	}

	if left := made.count(t, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name IN ('lockcost', 'lockcost_scratch')"); left != 0 {
		t.Errorf("%d databases are left", left)
	}

	run("DROP DATABASE colleague")

	// A table in the database of this run ends it, and that database stays.
	out, code = made.slowly(t, func(*exec.Cmd) {
		run("CREATE TABLE lockcost_scratch.work (id INT)", "INSERT INTO lockcost_scratch.work VALUES (1)")
	})
	if code != 3 || !strings.Contains(out, "somebody else uses this server") || !strings.Contains(out, "left alone: the database lockcost_scratch, because it holds the table work") {
		t.Errorf("exit %d: %s", code, out)
	}

	if rows := made.count(t, "SELECT COUNT(*) FROM lockcost_scratch.work"); rows != 1 {
		t.Errorf("%d rows are left", rows)
	}
}

func TestRecognizesWhatAKilledRunLeft(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage)
	migration := save(t, t.TempDir(), "migration.sql", "DROP TABLE t;\n")

	again := func() (string, int) {
		_, problems, code := program(t, []string{password}, checks, serverOption, "mysql://root@"+made.address, migration)

		return problems, code
	}

	made.slowly(t, func(command *exec.Cmd) {
		other := exec.CommandContext(t.Context(), command.Path, checks, serverOption, "mysql://root@"+made.address, migration)
		other.Env = append(os.Environ(), password)

		if out, _ := other.CombinedOutput(); !strings.Contains(string(out), "another lockcost is using this server") { //nolint:errcheck // it has to fail
			t.Errorf("a second run: %s", out)
		}

		check(t, command.Process.Kill())
	})

	time.Sleep(time.Second)

	problems, code := again()
	advice := "DROP DATABASE `lockcost_scratch`; DROP DATABASE `lockcost`;"

	if code != 3 || !strings.Contains(problems, "an earlier lockcost left its databases here") || !strings.Contains(problems, advice) {
		t.Fatalf("exit %d: %s", code, problems)
	}

	for statement := range strings.SplitSeq(strings.TrimSuffix(advice, ";"), ";") {
		_, err := made.db.ExecContext(t.Context(), statement)
		check(t, err)
	}

	if problems, code := again(); code != 1 {
		t.Errorf("after its advice: exit %d: %s", code, problems)
	}
}

func TestRefusesAServerThatOthersNeed(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, "mariadb:11.8.10", "--performance-schema=ON", "--log-bin", "--server-id=1")
	migration := save(t, t.TempDir(), "migration.sql", "DROP TABLE t;\n")
	refused := func(user, reason string) {
		_, problems, code := program(t, []string{password}, checks, serverOption, "mysql://"+user+"@"+made.address, migration)
		if code != 3 || !strings.Contains(problems, reason) {
			t.Errorf("as %s: exit %d: %s", user, code, problems)
		}
	}

	docker(t, "exec", "--detach", setting, "MYSQL_PWD=lab", made.name, "sh", "-c",
		"exec mariadb-binlog -uroot -h127.0.0.1 --read-from-remote-server --stop-never --raw --result-file=/tmp/x $(basename $(ls /var/lib/mysql/*-bin.0* | head -1))")

	followers := "SELECT COUNT(*) FROM information_schema.processlist WHERE command LIKE 'Binlog Dump%'"
	for started := time.Now(); time.Since(started) < time.Minute; time.Sleep(100 * time.Millisecond) {
		if made.count(t, followers) > 0 {
			break
		}
	}

	refused("root", "other servers follow this one")

	for _, statement := range []string{
		"CREATE DATABASE secret", "CREATE TABLE secret.precious (id INT)", "CREATE USER limited IDENTIFIED BY 'lab'",
		"GRANT PROCESS ON *.* TO limited", "GRANT SELECT, UPDATE ON performance_schema.* TO limited",
	} {
		_, err := made.db.ExecContext(t.Context(), statement)
		check(t, err)
	}

	refused("limited", "this account cannot do or see all that is needed")
	refused("root", "a scratch server has to be empty: secret")

	// What it lacks is told before anything else, but a server that others follow is refused first.
	var follower int

	check(t, made.db.QueryRowContext(t.Context(), "SELECT id FROM information_schema.processlist WHERE command LIKE 'Binlog Dump%'").Scan(&follower))
	made.run(t, fmt.Sprintf("KILL %d", follower))

	// An empty database that the account may not see does not show anywhere, so the account has to see all.
	made.run(t, "DROP TABLE secret.precious")
	refused("limited", "It lacks SELECT, INSERT, UPDATE, DELETE, CREATE")

	// The account of the README can do all that is needed.
	made.run(t, "DROP DATABASE secret")

	made.run(t, accountOfTheReadme(t)[:2]...)

	// Another run is known by its claim before it made anything.
	session, err := made.db.Conn(t.Context())
	check(t, err)

	_, err = session.ExecContext(t.Context(), "DO GET_LOCK('org.umpty.lockcost', 0)")
	check(t, err)
	refused("lockcost", "another lockcost is using this server")
	check(t, session.Close())

	if left := made.count(t, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name LIKE 'lockcost%'"); left != 0 {
		t.Errorf("%d databases are left", left)
	}
}

func TestPutsBackWhatItSwitchedOn(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, "mariadb:11.8.10", "--performance-schema=ON")
	watched := "SELECT COUNT(*) FROM performance_schema.setup_instruments WHERE name = 'wait/lock/metadata/sql/mdl' AND enabled = 'YES'"
	before := made.count(t, watched)

	made.expect(t, known("11.8.10-MariaDB", "mariadb.org binary distribution"), []expected{{"DROP TABLE arch", moment, "", ""}})

	if after := made.count(t, watched); after != before {
		t.Errorf("the server watches its locks: %d before, %d after", before, after)
	}
}

func TestEndsWithTheTerminal(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == windows {
		t.Skip("Windows has no such signal")
	}

	needsDocker(t)

	made := produce(t, mysqlImage)

	_, code := made.slowly(t, func(command *exec.Cmd) {
		check(t, exec.CommandContext(t.Context(), "kill", "-HUP", strconv.Itoa(command.Process.Pid)).Run())
	})
	if code != 129 {
		t.Errorf("exit %d", code)
	}

	if left := made.count(t, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name LIKE 'lockcost%'"); left != 0 {
		t.Errorf("%d databases are left", left)
	}
}

func TestPutsBackTheWatchingOfLocksAfterAKill(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, "mariadb:11.8.10", "--performance-schema=ON")
	migration := save(t, t.TempDir(), "migration.sql", "DROP TABLE t;\n")
	instrument := "SELECT COUNT(*) FROM performance_schema.setup_instruments WHERE name = 'wait/lock/metadata/sql/mdl' AND enabled = 'YES'"

	if made.count(t, instrument) != 0 {
		t.Skip("this server watches the locks already")
	}

	made.slowly(t, func(command *exec.Cmd) { check(t, command.Process.Kill()) })

	if made.count(t, instrument) != 1 {
		t.Fatal("the run that was killed did not switch the watching on")
	}

	_, problems, code := program(t, []string{password}, checks, serverOption, "mysql://root@"+made.address, migration)
	if code != 3 || !strings.Contains(problems, "The instrument of metadata locks in performance_schema was switched on by that run, and is NO again") {
		t.Errorf("exit %d: %s", code, problems)
	}

	if made.count(t, instrument) != 0 {
		t.Error("the watching of locks is still on")
	}
}
