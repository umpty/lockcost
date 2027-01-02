package main_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const wide = "/*!40101 SET NAMES utf8mb4 */;\nCREATE DATABASE /*!32312 IF NOT EXISTS*/ `log`;\nUSE `log`;\n" +
	"CREATE TABLE entries (id INT PRIMARY KEY, at DATETIME, words VARCHAR(20), KEY by_time (at));\nUSE shop;\n" +
	"CREATE TABLE `odd ``name` (id INT PRIMARY KEY);\nCREATE TABLE picky (id INT PRIMARY KEY, v INT, CHECK (v = 1 AND v = 2));\nCREATE TABLE old (id INT PRIMARY KEY) ENGINE=MyISAM;\n" + `CREATE TABLE wide (id BIGINT UNSIGNED PRIMARY KEY, w_tiny TINYINT UNSIGNED, w_small SMALLINT, w_medium MEDIUMINT, w_int INT,
  w_float FLOAT, w_double DOUBLE, w_decimal DECIMAL(3,3), w_money DECIMAL(12,2), w_bit BIT(3), w_year YEAR, w_date DATE, w_time TIME, w_datetime DATETIME,
  w_stamp TIMESTAMP NULL, w_char CHAR(3), w_varchar VARCHAR(300), w_binary BINARY(16), w_blob BLOB, w_text TEXT, w_json JSON,
  w_enum ENUM('a','b''c'), w_set SET('x','y'), w_point POINT NOT NULL, w_code CHAR(4) NOT NULL, w_twice INT AS (w_int * 2) VIRTUAL,
  UNIQUE KEY by_code (w_code), UNIQUE KEY by_number (w_medium)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE VIEW listed AS SELECT id FROM wide;
DELIMITER ;;
CREATE TRIGGER shout BEFORE INSERT ON wide FOR EACH ROW BEGIN SET NEW.w_int = 1; SET NEW.w_small = 2; END;;
DELIMITER ;
`

const wideFacts = `{"lockcost": 1, "version": "` + mysqlVersion + `", "build": "` + mysqlBuild + `", "schema": "shop"}
{"variable": "innodb_buffer_pool_size", "value": "134217728"}
{"table": "wide", "type": "BASE TABLE", "engine": "InnoDB", "format": "Compact", "rows": 3000, "data": 4194304, "indexes": 1048576}
{"stored": "wide", "columns": 25}
{"inside": "shop/wide", "columns": 28, "versions": 5}
{"end": 1}
`

func TestKnowsAllTypes(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	steps := []struct{ statement, verdict, note string }{
		{"ALTER TABLE old ADD COLUMN x INT", unjudged, ""},
		{"DELETE FROM old", unjudged, ""},
		{"ALTER TABLE wide ADD COLUMN extra INT", moment, ""},
		{"ALTER TABLE wide MODIFY w_int SMALLINT NOT NULL", waits, "SELECT COUNT(*) FROM `wide` WHERE `w_int` IS NULL"},
		{"ALTER TABLE wide MODIFY w_varchar VARCHAR(10)", waits, "w_varchar goes from varchar(300) to varchar(10)"},
		{"ALTER TABLE wide MODIFY w_enum ENUM('a')", waits, "w_enum goes from"},
		{"ALTER TABLE wide MODIFY w_money DECIMAL(6,2)", waits, "w_money goes from decimal(12,2) to decimal(6,2)"},
		{"ALTER TABLE wide MODIFY w_date VARCHAR(20)", waits, "w_date goes from date to varchar(20)"},
		{"ALTER TABLE wide ADD UNIQUE by_prefix (w_varchar(5), w_datetime)", "", "GROUP BY LEFT(`w_varchar`, 5), `w_datetime` HAVING"},
		{"UPDATE wide SET w_double = 1 WHERE w_year = 1999", moment, "at most about 6000 rows"},
		{"DROP TRIGGER shout", moment, ""},
		{"UPDATE wide SET w_double = 1 WHERE w_year = 1999", moment, "at most about 6000 rows"},
		{"CREATE VIEW again AS SELECT id FROM wide", free, ""},
		{"CREATE VIEW twice AS SELECT id FROM again", free, ""},
		{"CREATE OR REPLACE VIEW listed AS SELECT w_int FROM wide", moment, ""},
		{"DROP VIEW again, twice", free, ""},
		{"DROP VIEW listed", moment, ""},
		{"DELETE FROM log.entries WHERE id = 3", moment, "finds one row by a unique key"},
		{"DELETE FROM log.entries WHERE at = NOW()", unjudged, "put EXPLAIN in front of it"},
		{"DELETE FROM log.entries WHERE at < '2030-01-01'", unjudged, "put EXPLAIN in front of it"},
		{"DELETE FROM log.entries", waits, "reads every row of entries"},
		{"DELETE FROM log.entries WHERE words = 'x'", waits, "reads every row of entries"},
		{"ALTER TABLE `odd ``name` ADD COLUMN x INT", moment, "a table can refuse INSTANT"},
		{"ALTER TABLE picky ADD INDEX by_v (v)", online, ""},
		{"RENAME TABLE wide TO broad", moment, ""},
		{"ALTER TABLE broad MODIFY w_small INT", waits, ""},
	}

	migration := make([]string, 0, len(steps))
	for _, step := range steps {
		migration = append(migration, step.statement)
	}

	directory := t.TempDir()

	out, problems, code := program(t, nil, checks, "--json", "--quiet", factsOption, save(t, directory, "facts.json", wideFacts),
		schemaOption, save(t, directory, "schema.sql", wide), save(t, directory, "migration.sql", strings.Join(migration, ";\n")))
	if code != 1 || problems != "" {
		t.Fatalf("exit %d: %s", code, problems)
	}

	var document answers

	check(t, json.Unmarshal([]byte(out), &document))

	if len(document.Statements) != len(steps) {
		t.Fatalf("%d answers for %d statements", len(document.Statements), len(steps))
	}

	for i, step := range steps {
		answer := &document.Statements[i]
		// An index on this few rows is done at once or almost.
		if step.verdict != "" && answer.Verdict != step.verdict {
			t.Errorf("%s: %s, want %s: %s", step.statement, answer.Verdict, step.verdict, answer.Reason)
		}

		if !slices.ContainsFunc(answer.Notes, func(n noted) bool { return strings.Contains(n.Text+n.SQL, step.note) }) && step.note != "" {
			t.Errorf("%s: no %q in %+v", step.statement, step.note, answer.Notes)
		}
	}
}

func TestRefusesASchemaOfAnotherServer(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	directory := t.TempDir()
	migration := save(t, directory, "migration.sql", "ALTER TABLE wide ADD COLUMN x INT;\n")
	drifted := strings.Replace(wideFacts, `"columns": 25`, `"columns": 24`, 1)

	out, problems, code := program(t, nil, checks, factsOption, save(t, directory, "facts.json", drifted), schemaOption,
		save(t, directory, "schema.sql", wide), migration)
	if code != 3 || !strings.Contains(out, "the schema is not that of production: it has 24 columns there and 25 in the schema") {
		t.Errorf("exit %d: %s\n%s", code, out, problems)
	}

	_, problems, code = program(t, nil, checks, serverOption, mysqlImage, schemaOption, save(t, directory, "wrong.sql", "\n\nCREATE TABLE a (b NOTHING);\n"), migration)
	if code != 3 || !strings.Contains(problems, "the schema does not load: line 3") {
		t.Errorf("exit %d: %s", code, problems)
	}
}

func TestRemovesItsServerWhenItIsStopped(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == windows {
		t.Skip("Windows has no interrupt to send")
	}

	needsDocker(t)

	binary, err := build()
	check(t, err)

	migration := save(t, t.TempDir(), "migration.sql", "DROP TABLE t;\n")

	func() {
		done := turn.alone()
		defer done()

		var stderr strings.Builder

		command := exec.CommandContext(t.Context(), binary, checks, serverOption, mysqlImage, migration)
		command.Stderr = &stderr
		check(t, command.Start())

		for started := time.Now(); time.Since(started) < time.Minute; time.Sleep(100 * time.Millisecond) {
			if docker(t, "ps", "--quiet", "--filter", "label=org.umpty.lockcost") != "" {
				break
			}
		}

		check(t, command.Process.Signal(os.Interrupt))

		if err := command.Wait(); err == nil || command.ProcessState.ExitCode() != 130 {
			t.Errorf("exit %d: %v", command.ProcessState.ExitCode(), err)
		}

		if stderr := stderr.String(); !strings.HasSuffix(stderr, "lockcost: stopped: interrupt\n") {
			t.Errorf("stderr = %q", stderr)
		}
	}()

	nothingLeft(t)

	// A run that was killed leaves a container that ends by itself. The next run removes it.
	docker(t, "run", "--label", "org.umpty.lockcost", "--entrypoint", "true", mysqlImage)

	if _, problems, code := program(t, nil, checks, serverOption, mysqlImage, migration); code != 1 {
		t.Errorf("exit %d: %s", code, problems)
	}

	nothingLeft(t)
}
