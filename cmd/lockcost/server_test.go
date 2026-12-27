package main_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const shop = `CREATE TABLE customers (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(40) NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE orders (id INT AUTO_INCREMENT PRIMARY KEY, customer_id INT NOT NULL, total DECIMAL(10,2) NOT NULL, state ENUM('new','paid'),
  note VARCHAR(50), created_at DATETIME, body TEXT, paid TINYINT(1), size DOUBLE, day DATE, KEY by_customer (customer_id),
  CONSTRAINT buyer FOREIGN KEY (customer_id) REFERENCES customers (id)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE posts (id INT AUTO_INCREMENT PRIMARY KEY, title VARCHAR(60)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TRIGGER stamp BEFORE UPDATE ON orders FOR EACH ROW SET NEW.note = 'changed';
INSERT INTO customers VALUES (1, 'left out');
`

// facts are those of a server with one large table, one small, and one that had a full text index once.
func facts(version, build string, internal int) string {
	return fmt.Sprintf(`{"lockcost": 1, "version": %q, "build": %q, "schema": "shop"}
{"variable": "innodb_buffer_pool_size", "value": "134217728"}
{"variable": "innodb_online_alter_log_max_size", "value": "134217728"}
{"variable": "log_bin", "value": "ON"}
{"variable": "sql_mode", "value": "STRICT_TRANS_TABLES"}
{"table": "customers", "type": "BASE TABLE", "engine": "InnoDB", "format": "Dynamic", "rows": 900, "data": 65536, "indexes": 0}
{"table": "orders", "type": "BASE TABLE", "engine": "InnoDB", "format": "Dynamic", "rows": 9000000, "data": 1610612736, "indexes": 268435456}
{"table": "posts", "type": "BASE TABLE", "engine": "InnoDB", "format": "Dynamic", "rows": 50000, "data": 5242880, "indexes": 0}
{"stored": "customers", "columns": 2}
{"stored": "orders", "columns": 10}
{"stored": "posts", "columns": 2}
{"inside": "shop/customers", "columns": 5, "versions": 0}
{"inside": "shop/orders", "columns": 13, "versions": 0}
{"inside": "shop/posts", "columns": %d, "versions": 0}
{"transactions": 1, "oldest": 40}
{"replicas": 1}
{"end": 1}
`, version, build, internal)
}

const change = `SET SESSION lock_wait_timeout = 5;
ALTER TABLE orders ADD COLUMN extra INT;
ALTER TABLE orders MODIFY total DECIMAL(12,3) NOT NULL;
ALTER TABLE orders ADD INDEX by_time (created_at);
ALTER TABLE posts ADD COLUMN extra INT;
OPTIMIZE TABLE posts;
CREATE TABLE fresh (id INT PRIMARY KEY);
INSERT INTO fresh VALUES (1);
UPDATE orders SET size = 1;
UPDATE customers SET name = 'x' WHERE id = 1;
ALTER TABLE missing ADD COLUMN x INT;
GRANT SELECT ON shop.* TO nobody;
RENAME TABLE posts TO articles;
DROP TABLE articles;
`

// needsDocker skips a test where no Linux container can run. A worker with Linux always has to run it.
func needsDocker(t *testing.T) {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "docker", "version", "--format", "{{.Server.Os}}").Output()
	if err == nil && strings.TrimSpace(string(out)) == "linux" {
		return
	}

	if os.Getenv("CI") != "" && runtime.GOOS == "linux" {
		t.Fatalf("docker is not there: %v", err)
	}

	t.Skip("no Linux containers here")
}

func TestJudgesAMigration(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	const waits, online, moment = "writes wait", "online", "moment"

	for _, test := range []struct {
		image, version, build string
		// posts is how a table that once had a full text index takes a new column.
		posts string
	}{
		{"mysql:8.4.13", "8.4.13", "MySQL Community Server - GPL", online},
		{"mariadb:11.8.10", "11.8.10-MariaDB-log", "mariadb.org binary distribution", ""},
	} {
		t.Run(test.image, func(t *testing.T) {
			t.Parallel()

			directory := t.TempDir()

			internal := 5
			if test.posts == online {
				internal++
			}

			out, problems, code := program(t, nil, "check", "--json", "--facts", save(t, directory, "facts.json", facts(test.version, test.build, internal)),
				"--schema", save(t, directory, "schema.sql", shop), save(t, directory, "migration.sql", change))
			if code != 1 {
				t.Fatalf("exit %d: %s\n%s", code, problems, out)
			}

			var document struct {
				Server     struct{ Name string }
				Statements []answered
			}

			check(t, json.Unmarshal([]byte(out), &document))

			if document.Server.Name != test.image || !strings.Contains(problems, "starting "+test.image) {
				t.Errorf("server %q: %s", document.Server.Name, problems)
			}

			want := []string{"free", moment, waits, online, test.posts, online, "free", "free", waits, moment, "fails", "not judged", moment, moment}
			if len(document.Statements) != len(want) {
				t.Fatalf("%d answers for %d statements", len(document.Statements), len(want))
			}

			for i, answer := range document.Statements {
				if want[i] != "" && answer.Verdict != want[i] {
					t.Errorf("%s: %s (%s), want %s", answer.SQL, answer.Verdict, answer.Reason, want[i])
				}
			}

			large := document.Statements[2]
			if !slices.Equal(large.Stopped, []string{"orders"}) || !large.Finding || large.Seconds == nil || large.Seconds.High < 10 || large.Guard != "" {
				t.Errorf("a large copy = %+v", large)
			}

			if added := document.Statements[1]; !strings.Contains(added.Guard, "ALGORITHM=INSTANT") || len(added.Waits) == 0 {
				t.Errorf("an instant change = %+v", added)
			}

			nothingLeft(t)
		})
	}
}

// nothingLeft fails when a container of lockcost is still there after it ended.
func nothingLeft(t *testing.T) {
	t.Helper()

	turn.Lock()
	defer turn.Unlock()

	if left := docker(t, nil, "ps", "--all", "--quiet", "--filter", "label=org.umpty.lockcost"); left != "" {
		t.Errorf("containers are left: %s", left)
	}
}

func TestTellsWhyAServerDoesNotStart(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	directory := t.TempDir()
	migration := save(t, directory, "migration.sql", "DROP TABLE t;\n")
	strange := strings.Replace(facts("8.4.13", "MySQL Community Server - GPL", 5), `"sql_mode", "value": "STRICT_TRANS_TABLES"`, `"innodb_page_size", "value": "1000"`, 1)
	started := time.Now()

	_, problems, code := program(t, nil, "check", "--facts", save(t, directory, "facts.json", strange), migration)
	if code != 3 || !strings.Contains(problems, "the scratch server did not start") || !strings.Contains(strings.ToLower(problems), "page") {
		t.Errorf("exit %d: %s", code, problems)
	}

	if took := time.Since(started); took > 4*time.Minute {
		t.Errorf("it took %v to find out", took)
	}

	nothingLeft(t)
}

func TestUsesAServerThatRunsAndLeavesItAsItWas(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, "mysql:8.4.13", "--loose-performance-schema=ON")
	directory := t.TempDir()
	schema, migration := save(t, directory, "schema.sql", shop), save(t, directory, "migration.sql", "ALTER TABLE orders ADD COLUMN extra INT;\n")
	arguments := []string{"check", "--color", "always", "--server", "mysql://root@" + made.address, "--schema", schema, migration}
	databases := func() string {
		return docker(t, nil, "exec", "--env", "MYSQL_PWD=lab", made.name, made.client, "-uroot", "--batch", "-e", "SHOW DATABASES")
	}
	before := databases()

	out, problems, code := program(t, []string{"LOCKCOST_PASSWORD=lab"}, arguments...)
	if code != 0 || !strings.Contains(out, "Production was not asked") || !strings.Contains(out, "a table can refuse INSTANT") {
		t.Errorf("exit %d: %s\n%s", code, out, problems)
	}

	if after := databases(); after != before {
		t.Errorf("databases before:\n%s\nafter:\n%s", before, after)
	}

	_, problems, code = program(t, []string{"LOCKCOST_PASSWORD=wrong"}, arguments...)
	if code != 3 || strings.Contains(problems, "wrong") || !strings.Contains(problems, "Access denied") {
		t.Errorf("a wrong password: exit %d: %s", code, problems)
	}

	made.do(t, "CREATE TABLE precious (id INT)")

	_, problems, code = program(t, []string{"LOCKCOST_PASSWORD=lab"}, arguments...)
	if code != 3 || !strings.Contains(problems, "holds other databases, and a scratch server has to be empty: shop") {
		t.Errorf("a server in use: exit %d: %s", code, problems)
	}
}
