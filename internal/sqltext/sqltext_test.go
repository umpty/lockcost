package sqltext_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	one      = "SELECT 1"
	two      = "SELECT 2"
	altersA  = "alter table a"
	unknown  = "unknown"
	writes   = "write"
	writesA  = "write a"
	createsA = "create table a"
	copiesA  = "create table a copies"
	guarded  = "ALTER TABLE a ADD b INT, ALGORITHM=X, LOCK=Y"
	addsB    = "ALTER TABLE a ADD b INT"
)

func mysql() sqltext.Dialect { return sqltext.Dialect{Version: 80413} }

func mariadb() sqltext.Dialect { return sqltext.Dialect{Version: 110810, MariaDB: true} }

func split(t *testing.T, script string, dialect sqltext.Dialect) []sqltext.Statement {
	t.Helper()

	statements, err := sqltext.Split(script, dialect)
	if err != nil {
		t.Fatalf("%q: %v", script, err)
	}

	return statements
}

func TestSplitsLikeTheClient(t *testing.T) {
	t.Parallel()

	for script, want := range map[string][]string{
		"":                                   nil,
		" ;; -- nothing\n;":                  nil,
		one:                                  {one},
		"SELECT 1; SELECT 2;":                {one, two},
		"SELECT ';', \"a;\", `b;` ; SET a=1": {"SELECT ';', \"a;\", `b;`", "SET a=1"},
		"SELECT 'it''s;' ; SELECT 'a\\';b'":  {"SELECT 'it''s;'", "SELECT 'a\\';b'"},
		"-- a; b\nSELECT 1 # c;\n;SELECT 2":  {one, two},
		"SELECT 1--1; SELECT 2":              {"SELECT 1--1", two},
		"/* a; */ SELECT /* ; */ 1;":         {"SELECT /* ; */ 1"},
		"DELIMITER //\nCREATE TRIGGER a BEGIN SELECT 1; END//\ndelimiter ;\nSELECT 2;": {
			"CREATE TRIGGER a BEGIN SELECT 1; END", two,
		},
		"DELIMITER $$\nBEGIN; END$$\n":                             {"BEGIN; END"},
		"/*!40101 SET NAMES utf8 */;SELECT '/*'; SELECT 3":         {"/*!40101 SET NAMES utf8 */", "SELECT '/*'", "SELECT 3"},
		"/*!99999 SELECT 9 */; SELECT 1":                           {one},
		"CREATE /*!50017 DEFINER=a */ /*!50003 VIEW v */;SELECT 1": {"CREATE /*!50017 DEFINER=a */ /*!50003 VIEW v */", one},
	} {
		statements := split(t, script, mysql())
		got := make([]string, 0, len(statements))

		for _, statement := range statements {
			got = append(got, statement.Text)
		}

		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%q: got %q, want %q", script, got, want)
		}
	}
}

func TestKnowsTheLineOfAStatement(t *testing.T) {
	t.Parallel()

	statements := split(t, "\n-- a\nSELECT 1;\n\n  SELECT\n2;", mysql())
	if statements[0].Line != 3 || statements[1].Line != 5 {
		t.Errorf("lines %d and %d", statements[0].Line, statements[1].Line)
	}
}

func TestExecutableCommentsDependOnTheServer(t *testing.T) {
	t.Parallel()

	for script, want := range map[string][2]int{
		"/*!80023 SELECT 1 */":  {1, 0},
		"/*!50001 SELECT 1 */":  {1, 1},
		"/*M!100200 SELECT 1*/": {0, 1},
		"/*! SELECT 1 */":       {1, 1},
		"/*!100200 SELECT 1 */": {0, 1},
	} {
		if got := len(split(t, script, mysql())); got != want[0] {
			t.Errorf("%s on MySQL: %d statements", script, got)
		}

		if got := len(split(t, script, mariadb())); got != want[1] {
			t.Errorf("%s on MariaDB: %d statements", script, got)
		}
	}
}

func TestRefusesTextWithoutAnEnd(t *testing.T) {
	t.Parallel()

	for _, script := range []string{"SELECT 'a", "SELECT `a", "SELECT \"a\\\"", "SELECT /* a", "/*!40000 SELECT 1", "SELECT 1;\nSELECT 'b"} {
		if _, err := sqltext.Split(script, mysql()); err == nil {
			t.Errorf("%q was read", script)
		}

		if _, err := sqltext.One(script, 1, mysql()); err == nil {
			t.Errorf("%q was read as one", script)
		}
	}
}

func TestReadsWhatAStatementChanges(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]string{
		addsB:                                  altersA,
		"alter table `my db`.`a``b` add b int": "alter table my db.a`b",
		"ALTER ONLINE IGNORE TABLE IF EXISTS a WAIT 5 ADD b INT":            altersA,
		"ALTER TABLE a RENAME TO b, ADD c INT":                              "alter table a > b",
		"ALTER TABLE a ADD c INT, RENAME x.b":                               "alter table a > x.b",
		"ALTER TABLE a RENAME COLUMN b TO c":                                altersA,
		"ALTER TABLE a ADD CONSTRAINT c CHECK (b in (1, RENAME))":           altersA,
		"RENAME TABLE a TO t, b TO a, c TO d":                               "rename table a > t b > a c > d",
		"ALTER TABLE a EXCHANGE PARTITION p WITH TABLE x.b":                 "alter table a + p x.b",
		"ALTER TABLE a CONVERT PARTITION p TO TABLE b":                      "alter table a + p b",
		"ALTER TABLE a CONVERT TABLE b TO PARTITION p VALUES LESS THAN (1)": "alter table a +  b",
		"ALTER TABLE a CONVERT TO CHARACTER SET utf8mb4":                    altersA,
		"CREATE TABLE a (b INT) WITH SYSTEM VERSIONING":                     createsA,
		"CREATE TABLE a LIKE b":                                             createsA,
		"CREATE TABLE a AS TABLE b":                                         copiesA,
		"CREATE TABLE a WITH c AS (SELECT 1) SELECT * FROM c":               copiesA,
		"ALTER DATABASE a CHARACTER SET utf8mb4":                            unknown,
		"ALTER TABLE":                                                       unknown,
		"CREATE UNIQUE INDEX i USING BTREE ON a (b)":                        "create index a",
		"CREATE INDEX IF NOT EXISTS i ON x.a (b)":                           "create index x.a",
		"CREATE TABLE IF NOT EXISTS a (b INT)":                              createsA,
		"CREATE TABLE a AS SELECT 1":                                        copiesA,
		"CREATE OR REPLACE TABLE a (b INT)":                                 unknown,
		"CREATE TEMPORARY TABLE a (b INT)":                                  unknown,
		"CREATE DEFINER=`a`@`b` TRIGGER t BEFORE INSERT ON a FOR EACH":      "create trigger a",
		"CREATE OR REPLACE ALGORITHM=MERGE VIEW v AS SELECT 1":              "create view v",
		"CREATE PROCEDURE p() SELECT 1":                                     "routine p",
		"DROP FUNCTION IF EXISTS x.f":                                       "routine x.f",
		"CREATE FUNCTION f RETURNS INT SONAME 'x'":                          unknown,
		"CREATE":                              unknown,
		"DROP INDEX i ON a":                   "drop index a",
		"DROP TABLE IF EXISTS a, x.b CASCADE": "drop table a x.b",
		"DROP VIEW v, w":                      "drop view v w",
		"DROP TRIGGER IF EXISTS t":            "drop trigger t",
		"DROP DATABASE a":                     unknown,
		"RENAME TABLE a TO b, c WAIT 1 TO d, e NOWAIT TO f": "rename table a > b c > d e > f",
		"RENAME TABLE a":                unknown,
		"RENAME TABLE a TO":             unknown,
		"RENAME TABLE":                  unknown,
		"RENAME USER a TO b":            unknown,
		"TRUNCATE a":                    "truncate a",
		"TRUNCATE TABLE a":              "truncate a",
		"OPTIMIZE LOCAL TABLE a, b":     "optimize a b",
		"INSERT INTO a (b) VALUES (1)":  "insert a",
		"INSERT INTO a SELECT * FROM b": writesA,
		"INSERT INTO a VALUES (1) ON DUPLICATE KEY UPDATE b=1": writesA,
		"REPLACE INTO a VALUES (1)":                            writesA,
		"UPDATE a SET b=1":                                     "write",
		"DELETE FROM a WHERE b=1":                              writes,
		"WITH c AS (SELECT 1) DELETE FROM a":                   writes,
		"WITH c AS (SELECT 1) SELECT * FROM c":                 "read",
		"SET NAMES utf8mb4":                                    "session",
		"SET FOREIGN_KEY_CHECKS=0":                             "session",
		"SET GLOBAL a=1":                                       unknown,
		"SET @@GLOBAL.a=1":                                     unknown,
		"SET a=(SELECT 1)":                                     unknown,
		"SET old_alter_table=1":                                unknown,
		"USE shop":                                             "use shop",
		"BEGIN":                                                "transaction",
		one:                                                    "read",
		"SELECT 1 FOR UPDATE":                                  unknown,
		"SELECT 1 INTO OUTFILE 'a'":                            unknown,
		"LOCK TABLES a WRITE":                                  unknown,
		"CALL p()":                                             unknown,
		"GRANT ALL ON a TO b":                                  unknown,
		"/*!40000 ALTER TABLE `a` DISABLE KEYS */":             altersA,
	} {
		if got := read(t, script); got != want {
			t.Errorf("%s: got %q, want %q", script, got, want)
		}
	}
}

func read(t *testing.T, script string) string {
	t.Helper()

	change := split(t, script, mysql())[0].Read()

	return summary(&change)
}

func summary(change *sqltext.Change) string {
	parts := []string{string(change.Kind)}

	for i, target := range change.Targets {
		parts = append(parts, plain(target))

		if i < len(change.Renames) {
			parts = append(parts, ">", plain(change.Renames[i].To))
		}
	}

	for _, other := range change.Others {
		parts = append(parts, "+", change.Partition, plain(other))
	}

	if change.Copies {
		parts = append(parts, "copies")
	}

	return strings.Join(parts, " ")
}

func plain(name sqltext.Name) string {
	if name.Schema != "" {
		return name.Schema + "." + name.Table
	}

	return name.Table
}

func TestPutsTheClausesWhereTheServerTakesThem(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]string{
		addsB + " -- why":                                                guarded,
		"ALTER TABLE a ADD b INT, ALGORITHM=COPY":                        guarded,
		"ALTER TABLE a ALGORITHM INPLACE, LOCK = NONE, ADD b INT":        guarded,
		"ALTER TABLE a ADD lock INT, DROP algorithm":                     "ALTER TABLE a ADD lock INT, DROP algorithm, ALGORITHM=X, LOCK=Y",
		"ALTER TABLE a ADD PARTITION (PARTITION b VALUES LESS THAN (1))": "ALTER TABLE a ALGORITHM=X, LOCK=Y, ADD PARTITION (PARTITION b VALUES LESS THAN (1))",
		"ALTER TABLE a REMOVE PARTITIONING":                              "ALTER TABLE a ALGORITHM=X, LOCK=Y REMOVE PARTITIONING",
		"ALTER TABLE a ADD c INT PARTITION BY HASH(c)":                   "ALTER TABLE a ADD c INT, ALGORITHM=X, LOCK=Y PARTITION BY HASH(c)",
		"ALTER TABLE a PARTITION BY KEY ALGORITHM=2 (c)":                 "ALTER TABLE a ALGORITHM=X, LOCK=Y PARTITION BY KEY ALGORITHM=2 (c)",
		"ALTER TABLE a":                     "ALTER TABLE a ALGORITHM=X, LOCK=Y",
		"CREATE INDEX i ON a (b) LOCK=NONE": "CREATE INDEX i ON a (b) ALGORITHM=X LOCK=Y",
		"DROP INDEX `i;` ON x.a":            "ALTER TABLE `x`.`a` DROP INDEX `i;`, ALGORITHM=X, LOCK=Y",
		"DROP INDEX IF EXISTS i ON a":       "ALTER TABLE `a` DROP INDEX IF EXISTS i, ALGORITHM=X, LOCK=Y",
		"OPTIMIZE TABLE x.a":                "ALTER TABLE `x`.`a` FORCE, ALGORITHM=X, LOCK=Y",
		"OPTIMIZE TABLE a, b":               "",
		"OPTIMIZE LOCAL TABLE a":            "",
		"TRUNCATE a":                        "",
	} {
		got, _ := split(t, script, mysql())[0].Guard(sqltext.Clauses{Algorithm: "X", Lock: "Y"})
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", script, got, want)
		}
	}
}

func TestSeesTheClausesThatAreAsked(t *testing.T) {
	t.Parallel()

	asked := split(t, "ALTER TABLE a ADD b INT, algorithm = inplace, LOCK none", mysql())[0].Asked()
	if asked.String() != "ALGORITHM=INPLACE, LOCK=NONE" {
		t.Errorf("got %s", asked)
	}

	if !split(t, "UPDATE a, `b` SET c=1", mysql())[0].Mentions("B") {
		t.Error("b is not seen")
	}
}

func TestFindsRowsByOneValueEach(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]string{
		"UPDATE a SET b=1 WHERE id = 5":                  "id",
		"UPDATE a SET b=1 WHERE a.id='x' AND `c`=2":      "id c",
		"DELETE FROM a WHERE id = 5 LIMIT 1":             "id",
		"DELETE FROM a WHERE id = 5 OR id = 6":           "",
		"DELETE FROM a WHERE id = 5 + 1":                 "",
		"DELETE FROM a WHERE id = b":                     "",
		"DELETE FROM a WHERE id > 5":                     "",
		"DELETE FROM a WHERE NOT id = 5":                 "",
		"DELETE FROM a WHERE (id = 5)":                   "",
		"DELETE FROM a WHERE id IN (SELECT 1)":           "",
		"UPDATE a SET b = 1":                             "",
		"DELETE FROM a WHERE id = 5 AND created < NOW()": "id",
	} {
		if got := strings.Join(split(t, script, mysql())[0].Finds(), " "); got != want {
			t.Errorf("%s: got %q, want %q", script, got, want)
		}
	}
}

func TestWritesAStatementOnOneLine(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]string{
		"ALTER  TABLE a -- why\n ADD b INT DEFAULT 'x'": "ALTER TABLE a ADD b INT DEFAULT 'x' true",
		"UPDATE a SET b = 'private'":                    "UPDATE a SET b = '...' true",
		"/*!80000 ALTER TABLE a FORCE */":               "ALTER TABLE a FORCE false",
		"ALTER TABLE a COMMENT 'x\ny'":                  "ALTER TABLE a COMMENT 'x\ny' false",
	} {
		statement := split(t, script, mysql())[0]
		_, same := statement.Runnable()

		if got := statement.OneLine() + " " + strconv.FormatBool(same); got != want {
			t.Errorf("%q: got %q, want %q", script, got, want)
		}
	}
}

func TestKnowsWhatBelongsToASchema(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]string{
		"CREATE DATABASE IF NOT EXISTS `my db`": "my db",
		"CREATE SCHEMA a":                       "a",
		"CREATE DATABASE":                       "",
		"CREATE TABLE a (b INT)":                "",
	} {
		if got, creates := split(t, script, mysql())[0].CreatesDatabase(); got != want || creates != (want != "") {
			t.Errorf("%s: %q", script, got)
		}
	}

	for script, want := range map[string]bool{
		"CREATE PROCEDURE p() SELECT 1": true, "SET a = 1": true, "SET GLOBAL a = 1": false, "SET PASSWORD = 'x'": false, "GRANT ALL ON a TO b": false,
		"CREATE DEFINER=`user`@`%` PROCEDURE p() SELECT 1": true, "ALTER USER a IDENTIFIED BY 'x'": false, "DROP USER a": false,
		"CREATE USER a": false, "CREATE ROLE a": false, "SET PERSIST a = 1": false, "SET @@PERSIST.a = 1": false, "CREATE FUNCTION f RETURNS INT SONAME 'x'": false,
		"ALTER INSTANCE ROTATE INNODB MASTER KEY": false, "DROP TABLESPACE a": false, "CREATE SERVER table FOREIGN DATA WRAPPER mysql": false,
	} {
		if got := split(t, script, mysql())[0].Builds(); got != want {
			t.Errorf("%s: %t", script, got)
		}
	}
}

func TestSeesTheDatabasesOfTheServer(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]bool{
		"DELETE FROM mysql.user":                   true,
		"DROP TABLE `MySQL` . `user`":              true,
		"/*!40000 DROP DATABASE IF EXISTS mysql*/": true,
		"USE `mysql`":                              true,
		"USE mysql":                                true,
		"RENAME TABLE a TO sys.b":                  true,
		"UPDATE a SET b = (SELECT 1 FROM performance_schema.threads)": true,
		"ALTER TABLE a ADD mysql INT":                                 false,
		"UPDATE a SET b = 'mysql.user'":                               false,
		"CREATE VIEW a AS SELECT * FROM mysql.user":                   false,
		"CREATE VIEW sys.a AS SELECT 1":                               true,
		"SELECT COUNT(*) INTO @a FROM information_schema.tables":      false,
		"CREATE DEFINER=`a`@`b` PROCEDURE p() DELETE FROM mysql.user": true,
		"USE mysql2": false,
	} {
		if got := split(t, script, mysql())[0].System(); got != want {
			t.Errorf("%s: %t", script, got)
		}
	}
}

func TestHidesTheValuesOfRowsInMessages(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("private ", 20)
	write := split(t, "UPDATE a SET b = 'hunter2', c = '"+long+"', d = ''", mysql())[0]

	for message, want := range map[string]string{
		"Incorrect integer value: 'hunter2' for column 'b'": "Incorrect integer value: '...' for column 'b'",
		"Incorrect value: '" + long[:64] + "' for column":   "Incorrect value: '...",
		"Unknown column 'x'": "Unknown column 'x'",
	} {
		if got := write.Hide(message); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}

	change := split(t, "ALTER TABLE a ADD b INT DEFAULT 'x'", mysql())[0]
	if got := change.Hide("Invalid default value 'x'"); got != "Invalid default value 'x'" {
		t.Errorf("a definition: %q", got)
	}
}

func TestFindsTheQueryOfANewTable(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]string{
		"CREATE TABLE a AS SELECT * FROM b -- why":                      "SELECT * FROM b",
		"CREATE TABLE a (c INT) ENGINE=InnoDB (SELECT 1 AS c)":          "(SELECT 1 AS c)",
		"CREATE TABLE a IGNORE AS WITH x AS (SELECT 1) SELECT * FROM x": "WITH x AS (SELECT 1) SELECT * FROM x",
		"CREATE TABLE IF NOT EXISTS a TABLE b":                          "TABLE b",
		"CREATE TABLE a (b INT)":                                        "",
		"UPDATE a SET b = (SELECT 1)":                                   "",
	} {
		if got, _ := split(t, script, mysql())[0].Query(); got != want {
			t.Errorf("%s: %q, want %q", script, got, want)
		}
	}
}

func TestWaitsAsLongAsItTakes(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]string{
		"ALTER TABLE a NOWAIT ADD b INT":             addsB,
		"ALTER TABLE x.a WAIT 5 ADD nowait INT":      "ALTER TABLE x.a ADD nowait INT",
		"DROP TABLE a, b WAIT 1":                     "DROP TABLE a, b",
		"RENAME TABLE a WAIT 1 TO b, c NOWAIT TO d":  "RENAME TABLE a TO b, c TO d",
		"CREATE INDEX i ON a (b) NOWAIT COMMENT 'x'": "CREATE INDEX i ON a (b) COMMENT 'x'",
		"UPDATE a SET nowait = 1":                    "UPDATE a SET nowait = 1",
	} {
		if got := split(t, script, mariadb())[0].Patient(); got != want {
			t.Errorf("%s: %q, want %q", script, got, want)
		}
	}
}

func TestFollowsColumnsToTheirNewName(t *testing.T) {
	t.Parallel()

	got := split(t, "ALTER TABLE a RENAME COLUMN b TO C, CHANGE COLUMN d e INT, CHANGE f F BIGINT, ADD g INT, MODIFY h INT", mysql())[0].RenamedColumns()
	if len(got) != 2 || got["c"] != "b" || got["e"] != "d" {
		t.Errorf("got %v", got)
	}
}

func TestSaysWhatAWriteDoes(t *testing.T) {
	t.Parallel()

	for script, want := range map[string][3]bool{
		"INSERT INTO a SELECT REPLACE(b, 'x', 'y') FROM c":     {true, false, false},
		"REPLACE INTO a SELECT * FROM b":                       {true, false, true},
		"INSERT INTO a VALUES (1) ON DUPLICATE KEY UPDATE b=1": {true, true, false},
		"DELETE FROM a":    {false, false, true},
		"UPDATE a SET b=1": {false, true, false},
	} {
		inserts, updates, deletes := split(t, script, mysql())[0].Writes()
		if got := [3]bool{inserts, updates, deletes}; got != want {
			t.Errorf("%s: %v", script, got)
		}
	}
}

func TestTellsWhatItCannotSeeThrough(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]bool{
		"SET SESSION old_alter_table = ON": true, "CALL a()": true, "PREPARE s FROM 'x'": true, "EXECUTE s": true, "EXECUTE IMMEDIATE 'x'": true,
		"SET @n = (SELECT 1)": true, "BEGIN NOT ATOMIC UPDATE a SET b = 1; END": true, "LOCK TABLES a WRITE": true, "FLUSH TABLES WITH READ LOCK": true,
		"LOAD DATA INFILE 'x' INTO TABLE a": true, "ANALYZE UPDATE a SET b = 1": true, "START REPLICA": true, "DO sleep(1)": true, "XA START 'x'": true,
		"SET STATEMENT alter_algorithm = 'COPY' FOR ALTER TABLE a ADD b INT": true,
		"SET SESSION lock_wait_timeout = 5":                                  false, "SELECT GET_LOCK('a', 10)": false, "DO RELEASE_LOCK('a')": false, "BEGIN": false, "START TRANSACTION": false,
		"GRANT SELECT ON a TO b": false, "ANALYZE TABLE a": false, "FLUSH TABLES": false, "UNLOCK TABLES": false, addsB: false,
		"CREATE TEMPORARY TABLE a (b INT)": false, "DEALLOCATE PREPARE s": false, "SELECT 1 FOR UPDATE": false,
	} {
		if got := split(t, script, mariadb())[0].Blinds(); got != want {
			t.Errorf("%s: %t", script, got)
		}
	}

	body, err := sqltext.One("BEGIN CALL shop.a(1); IF x THEN CALL b(); END IF; END", 1, mysql())
	if err != nil || strings.Join(body.Calls(), " ") != "a b" || body.Composes() {
		t.Errorf("%v: calls %q", err, body.Calls())
	}

	if event := split(t, "CREATE DEFINER = a@b EVENT e ON SCHEDULE EVERY 1 DAY DO DELETE FROM a", mysql())[0]; !event.Schedules() || !event.Alters() {
		t.Error("an event is not seen")
	}
}

func TestSeesWhichDatabasesAStatementNames(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]bool{
		"DROP TABLE colleague.work":               true,
		"UPDATE a JOIN `Colleague`.b SET a.c = 1": true,
		"USE colleague":                           true,
		"DROP DATABASE IF EXISTS colleague":       true,
		"ALTER TABLE a ADD colleague INT":         false,
		"UPDATE a SET b = 'colleague.work'":       false,
	} {
		if got := split(t, script, mysql())[0].Qualifies("colleague"); got != want {
			t.Errorf("%s: %t", script, got)
		}
	}
}

func TestTakesTheBeginningOfAnInsert(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]string{
		"INSERT INTO a (b) VALUES (1)": "INSERT INTO a (b) ", "INSERT INTO a SET b = 1": "INSERT INTO a ", "REPLACE a": "REPLACE a",
	} {
		if got := split(t, script, mysql())[0].Prefix(); got != want {
			t.Errorf("%s: %q", script, got)
		}
	}
}

func TestSeesTablesOnOtherServers(t *testing.T) {
	t.Parallel()

	for script, want := range map[string]bool{
		"CREATE TABLE a (b INT) ENGINE=FEDERATED CONNECTION='mysql://x'": true,
		"ALTER TABLE a ENGINE Spider":                                    true,
		"CREATE TABLE a (engine INT) ENGINE=InnoDB":                      false,
	} {
		if got := split(t, script, mysql())[0].Away(); got != want {
			t.Errorf("%s: %t", script, got)
		}
	}
}

func TestMatchesTheNameOfAFile(t *testing.T) {
	t.Parallel()

	for file, want := range map[string]bool{
		"my@002dshop/a_1": true, "my@002dshop/a_1#P#p0": true, "my@002dshop/a_12": false, "my@002dshop/xa_1": false, "my-shop/a_1": false,
	} {
		if got := (sqltext.Name{Schema: "my-shop", Table: "a_1"}).FileName().MatchString(file); got != want {
			t.Errorf("%s: %t", file, got)
		}
	}

	if !(sqltext.Name{Schema: "shop", Table: "é"}).FileName().MatchString("shop/@00e9") {
		t.Error("a letter outside of ASCII is not matched")
	}
}

func FuzzReadsAnyText(f *testing.F) {
	f.Add("ALTER TABLE a ADD b INT, ALGORITHM=COPY; DELIMITER //\nDROP INDEX a ON b //")
	f.Add("/*!50000 RENAME TABLE a TO b */; DROP INDEX")
	f.Add("ALTER TABLE a ALGORITHM=COPY, LOCK=NONE PARTITION BY HASH(a)")

	f.Fuzz(func(t *testing.T, script string) {
		statements, err := sqltext.Split(script, mariadb())
		if err != nil {
			return
		}

		for _, statement := range statements {
			statement.Read()
			statement.Asked()

			changed, can := statement.Guard(sqltext.Clauses{Algorithm: "COPY", Lock: "NONE"})
			if can && !strings.Contains(changed, "ALGORITHM=COPY") {
				t.Errorf("%q became %q", statement.Text, changed)
			}
		}
	})
}
