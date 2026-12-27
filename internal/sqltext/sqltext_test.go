package sqltext_test

import (
	"strings"
	"testing"

	"github.com/umpty/lockcost/internal/sqltext"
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
		"SELECT 1":                           {"SELECT 1"},
		"SELECT 1; SELECT 2;":                {"SELECT 1", "SELECT 2"},
		"SELECT ';', \"a;\", `b;` ; SET a=1": {"SELECT ';', \"a;\", `b;`", "SET a=1"},
		"SELECT 'it''s;' ; SELECT 'a\\';b'":  {"SELECT 'it''s;'", "SELECT 'a\\';b'"},
		"-- a; b\nSELECT 1 # c;\n;SELECT 2":  {"SELECT 1", "SELECT 2"},
		"SELECT 1--1; SELECT 2":              {"SELECT 1--1", "SELECT 2"},
		"/* a; */ SELECT /* ; */ 1;":         {"SELECT /* ; */ 1"},
		"DELIMITER //\nCREATE TRIGGER a BEGIN SELECT 1; END//\ndelimiter ;\nSELECT 2;": {
			"CREATE TRIGGER a BEGIN SELECT 1; END", "SELECT 2",
		},
		"DELIMITER $$\nBEGIN; END$$\n":                             {"BEGIN; END"},
		"/*!40101 SET NAMES utf8 */;SELECT '/*'; SELECT 3":         {"/*!40101 SET NAMES utf8 */", "SELECT '/*'", "SELECT 3"},
		"/*!99999 SELECT 9 */; SELECT 1":                           {"SELECT 1"},
		"CREATE /*!50017 DEFINER=a */ /*!50003 VIEW v */;SELECT 1": {"CREATE /*!50017 DEFINER=a */ /*!50003 VIEW v */", "SELECT 1"},
	} {
		var got []string
		for _, statement := range split(t, script, mysql()) {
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
		"ALTER TABLE a ADD b INT":                                      "alter table a",
		"alter table `my db`.`a``b` add b int":                         "alter table my db.a`b",
		"ALTER ONLINE IGNORE TABLE IF EXISTS a WAIT 5 ADD b INT":       "alter table a",
		"ALTER TABLE a RENAME TO b, ADD c INT":                         "alter table a > b",
		"ALTER TABLE a ADD c INT, RENAME x.b":                          "alter table a > x.b",
		"ALTER TABLE a RENAME COLUMN b TO c":                           "alter table a",
		"ALTER TABLE a ADD CONSTRAINT c CHECK (b in (1, RENAME))":      "alter table a",
		"ALTER DATABASE a CHARACTER SET utf8mb4":                       "unknown",
		"ALTER TABLE":                                                  "unknown",
		"CREATE UNIQUE INDEX i USING BTREE ON a (b)":                   "create index a",
		"CREATE INDEX IF NOT EXISTS i ON x.a (b)":                      "create index x.a",
		"CREATE TABLE IF NOT EXISTS a (b INT)":                         "create table a",
		"CREATE TABLE a AS SELECT 1":                                   "create table a copies",
		"CREATE OR REPLACE TABLE a (b INT)":                            "unknown",
		"CREATE TEMPORARY TABLE a (b INT)":                             "unknown",
		"CREATE DEFINER=`a`@`b` TRIGGER t BEFORE INSERT ON a FOR EACH": "create trigger a",
		"CREATE OR REPLACE ALGORITHM=MERGE VIEW v AS SELECT 1":         "create view v",
		"CREATE PROCEDURE p() SELECT 1":                                "unknown",
		"CREATE":                                                       "unknown",
		"DROP INDEX i ON a":                                            "drop index a",
		"DROP TABLE IF EXISTS a, x.b CASCADE":                          "drop table a x.b",
		"DROP VIEW v, w":                                               "drop view v w",
		"DROP TRIGGER IF EXISTS t":                                     "drop trigger t",
		"DROP DATABASE a":                                              "unknown",
		"RENAME TABLE a TO b, c WAIT 1 TO d, e NOWAIT TO f":            "rename table a > b c > d e > f",
		"RENAME TABLE a":                                               "unknown",
		"RENAME TABLE a TO":                                            "unknown",
		"RENAME TABLE":                                                 "unknown",
		"RENAME USER a TO b":                                           "unknown",
		"TRUNCATE a":                                                   "truncate a",
		"TRUNCATE TABLE a":                                             "truncate a",
		"OPTIMIZE LOCAL TABLE a, b":                                    "optimize a b",
		"INSERT INTO a (b) VALUES (1)":                                 "insert a",
		"INSERT INTO a SELECT * FROM b":                                "write filtered",
		"INSERT INTO a VALUES (1) ON DUPLICATE KEY UPDATE b=1":         "write filtered",
		"REPLACE INTO a VALUES (1)":                                    "write filtered",
		"UPDATE a SET b=1":                                             "write",
		"DELETE FROM a WHERE b=1":                                      "write filtered",
		"WITH c AS (SELECT 1) DELETE FROM a":                           "write filtered",
		"WITH c AS (SELECT 1) SELECT * FROM c":                         "read",
		"SET NAMES utf8mb4":                                            "session",
		"SET FOREIGN_KEY_CHECKS=0":                                     "session",
		"SET GLOBAL a=1":                                               "unknown",
		"SET @@GLOBAL.a=1":                                             "unknown",
		"SET a=(SELECT 1)":                                             "unknown",
		"SET old_alter_table=1":                                        "unknown",
		"USE shop":                                                     "use shop",
		"BEGIN":                                                        "transaction",
		"SELECT 1":                                                     "read",
		"SELECT 1 FOR UPDATE":                                          "unknown",
		"SELECT 1 INTO OUTFILE 'a'":                                    "unknown",
		"LOCK TABLES a WRITE":                                          "unknown",
		"CALL p()":                                                     "unknown",
		"GRANT ALL ON a TO b":                                          "unknown",
		"/*!40000 ALTER TABLE `a` DISABLE KEYS */":                     "alter table a",
	} {
		change := split(t, script, mysql())[0].Read()

		got := string(change.Kind)
		for _, target := range change.Targets {
			got += " " + plain(target)

			if to, renamed := change.Renames[target]; renamed {
				got += " > " + plain(to)
			}
		}

		if change.Copies {
			got += " copies"
		}

		if change.Filtered {
			got += " filtered"
		}

		if got != want {
			t.Errorf("%s: got %q, want %q", script, got, want)
		}
	}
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
		"ALTER TABLE a ADD b INT -- why":                                 "ALTER TABLE a ADD b INT, ALGORITHM=X, LOCK=Y",
		"ALTER TABLE a ADD b INT, ALGORITHM=COPY":                        "ALTER TABLE a ADD b INT, ALGORITHM=X, LOCK=Y",
		"ALTER TABLE a ALGORITHM INPLACE, LOCK = NONE, ADD b INT":        "ALTER TABLE a ADD b INT, ALGORITHM=X, LOCK=Y",
		"ALTER TABLE a ADD lock INT, DROP algorithm":                     "ALTER TABLE a ADD lock INT, DROP algorithm, ALGORITHM=X, LOCK=Y",
		"ALTER TABLE a ADD PARTITION (PARTITION b VALUES LESS THAN (1))": "ALTER TABLE a ALGORITHM=X, LOCK=Y, ADD PARTITION (PARTITION b VALUES LESS THAN (1))",
		"ALTER TABLE a REMOVE PARTITIONING":                              "ALTER TABLE a ALGORITHM=X, LOCK=Y REMOVE PARTITIONING",
		"ALTER TABLE a ADD c INT PARTITION BY HASH(c)":                   "ALTER TABLE a ADD c INT, ALGORITHM=X, LOCK=Y PARTITION BY HASH(c)",
		"ALTER TABLE a PARTITION BY KEY ALGORITHM=2 (c)":                 "ALTER TABLE a ALGORITHM=X, LOCK=Y PARTITION BY KEY ALGORITHM=2 (c)",
		"ALTER TABLE a":                     "ALTER TABLE a ALGORITHM=X, LOCK=Y",
		"CREATE INDEX i ON a (b) LOCK=NONE": "CREATE INDEX i ON a (b) ALGORITHM=X LOCK=Y",
		"DROP INDEX `i;` ON x.a":            "ALTER TABLE `x`.`a` DROP INDEX `i;`, ALGORITHM=X, LOCK=Y",
		"DROP INDEX IF EXISTS i ON a":       "ALTER TABLE `a` DROP INDEX IF EXISTS i, ALGORITHM=X, LOCK=Y",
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

func FuzzReadsAnyText(f *testing.F) {
	f.Add("ALTER TABLE a ADD b INT, ALGORITHM=COPY; DELIMITER //\nDROP INDEX a ON b //")
	f.Add("/*!50000 RENAME TABLE a TO b */; DROP INDEX")
	f.Add("ALTER TABLE a ALGORITHM=COPY, LOCK=NONE PARTITION BY HASH(a)")

	f.Fuzz(func(t *testing.T, script string) {
		statements, _ := sqltext.Split(script, mariadb())
		for _, statement := range statements {
			statement.Read()
			statement.Asked()

			guarded, can := statement.Guard(sqltext.Clauses{Algorithm: "COPY", Lock: "NONE"})
			if can && !strings.Contains(guarded, "ALGORITHM=COPY") {
				t.Errorf("%q became %q", statement.Text, guarded)
			}
		}
	})
}
