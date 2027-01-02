package main_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

const (
	mysqlVersion = "8.4.13"
	mysqlImage   = "mysql:" + mysqlVersion
	mysqlBuild   = "MySQL Community Server - GPL"
	factsOption  = "--facts"
	schemaOption = "--schema"
	windows      = "windows"
	waits        = "writes wait"
	online       = "online"
	moment       = "moment"
	free         = "free"
	unjudged     = "not judged"
	fails        = "fails"
	ordersTable  = "orders"
	password     = "LOCKCOST_PASSWORD=lab"
	setting      = "--env"
	useShop      = "USE shop"
	checks       = "check"
	serverOption = "--server"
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

	// MariaDB copies a table while others write to it, and takes a new column at once on a table that once had
	// a full text index. MySQL does neither.
	for name, test := range map[string]struct {
		facts string
		large string
		posts string
	}{
		mysqlImage:        {facts(mysqlVersion, mysqlBuild, 6), waits, online},
		"mariadb:11.8.10": {facts("11.8.10-MariaDB-log", "mariadb.org binary distribution", 5), online, moment},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			directory := t.TempDir()

			out, problems, code := program(t, nil, checks, "--json", factsOption, save(t, directory, "facts.json", test.facts),
				schemaOption, save(t, directory, "schema.sql", shop), save(t, directory, "migration.sql", change))
			if code != 1 {
				t.Fatalf("exit %d: %s\n%s", code, problems, out)
			}

			var document answers

			check(t, json.Unmarshal([]byte(out), &document))

			if document.Server.Name != name || !strings.Contains(problems, "starting "+name) {
				t.Errorf("server %q: %s", document.Server.Name, problems)
			}

			verdicts := make([]string, 0, len(document.Statements))
			for i := range document.Statements {
				verdicts = append(verdicts, document.Statements[i].Verdict)
			}

			want := []string{free, moment, test.large, online, test.posts, online, free, free, waits, moment, fails, unjudged, moment, moment}
			if !slices.Equal(verdicts, want) {
				t.Fatalf("got  %q\nwant %q", verdicts, want)
			}

			if test.large == waits {
				largeCopy(t, &document.Statements[2])
			}

			if added := &document.Statements[1]; !strings.Contains(added.Guard, "ALGORITHM=INSTANT") || len(added.Waits) == 0 {
				t.Errorf("an instant change = %+v", added)
			}

			nothingLeft(t)
		})
	}
}

// largeCopy checks an answer about a change that copies the large table.
func largeCopy(t *testing.T, answer *answered) {
	t.Helper()

	if !slices.Equal(answer.Stopped, []string{ordersTable}) || !answer.Finding || answer.Guard != "" {
		t.Errorf("a large copy = %+v", answer)
	}

	if answer.Seconds == nil || answer.Seconds.High < 10 || answer.Seconds.Low > answer.Seconds.High {
		t.Errorf("the time of a large copy = %+v", answer.Seconds)
	}
}

// nothingLeft fails when a container of lockcost is still there after it ended.
func nothingLeft(t *testing.T) {
	t.Helper()

	done := turn.alone()
	defer done()

	left := ""

	// Docker can list a container for a moment while it takes it away.
	for started := time.Now(); time.Since(started) < 10*time.Second; time.Sleep(200 * time.Millisecond) {
		left = docker(t, "ps", "--all", "--format", "{{.ID}} {{.Names}} {{.Status}}", "--filter", "label=org.umpty.lockcost")
		if left == "" {
			return
		}
	}

	t.Errorf("containers are left: %s", left)
}

func TestFollowsTheSettingsOfProduction(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	directory := t.TempDir()
	known := strings.Replace(facts(mysqlVersion, mysqlBuild, 5), `{"variable": "log_bin", "value": "ON"}`, `{"variable": "old_alter_table", "value": "ON"}`, 1)

	out, problems, code := program(t, nil, checks, "--json", factsOption, save(t, directory, "facts.json", known), schemaOption,
		save(t, directory, "schema.sql", shop), save(t, directory, "migration.sql", "ALTER TABLE orders ADD INDEX by_time (created_at);\n"))
	if code != 1 {
		t.Fatalf("exit %d: %s", code, problems)
	}

	var document answers

	check(t, json.Unmarshal([]byte(out), &document))

	if answer := &document.Statements[0]; answer.Verdict != waits || answer.Algo != "COPY" {
		t.Errorf("with old_alter_table: %+v", answer)
	}
}

func TestTellsWhyAServerDoesNotStart(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	directory := t.TempDir()
	migration := save(t, directory, "migration.sql", "DROP TABLE t;\n")
	strange := strings.Replace(facts(mysqlVersion, mysqlBuild, 5), "STRICT_TRANS_TABLES", "NO_SUCH_MODE", 1)
	started := time.Now()

	_, problems, code := program(t, nil, checks, factsOption, save(t, directory, "facts.json", strange), migration)
	if code != 3 || !strings.Contains(problems, "the scratch server did not start") || !strings.Contains(problems, "NO_SUCH_MODE") {
		t.Errorf("exit %d: %s", code, problems)
	}

	if took := time.Since(started); took > 4*time.Minute {
		t.Errorf("it took %v to find out", took)
	}

	nothingLeft(t)
}

func TestRefusesAServerThatCannotTell(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	directory := t.TempDir()
	migration := save(t, directory, "migration.sql", "DROP TABLE t;\n")
	older := save(t, directory, "facts.json", facts("8.4.12", mysqlBuild, 5))
	blind := "mysql://root@" + produce(t, "mariadb:11.8.10").address

	for _, test := range []struct {
		arguments []string
		stderr    string
	}{
		{[]string{serverOption, blind, migration}, "start MariaDB with --performance-schema=ON"},
		{[]string{serverOption, mysqlImage, factsOption, older, migration}, "production has 8.4.12, the scratch server 8.4.13"},
		{[]string{serverOption, mysqlImage, save(t, directory, "empty.sql", "-- nothing\n")}, "there is no statement in it"},
		{[]string{serverOption, "mysql:0.0.0", migration}, "the scratch server did not start"},
	} {
		_, problems, code := program(t, []string{password}, slices.Concat([]string{checks}, test.arguments)...)
		if code != 3 || !strings.Contains(problems, test.stderr) {
			t.Errorf("%q: exit %d: %s", test.arguments, code, problems)
		}
	}

	out, problems, code := program(t, nil, checks, "--other-version", serverOption, mysqlImage, factsOption, older, migration)
	if code != 1 || !strings.Contains(out, "FAILS") {
		t.Errorf("--other-version: exit %d: %s\n%s", code, problems, out)
	}

	nothingLeft(t)
}

// Accounts and the tables of the server itself are out of reach for a migration and for a schema.
func TestNeverTouchesTheServerItself(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage, "--loose-performance-schema=ON")
	directory := t.TempDir()
	migration := save(t, directory, "migration.sql", "DROP TABLE t;\n")

	made.do(t, "CREATE USER victim IDENTIFIED BY 'one'", "CREATE TABLE mysql.mine (a INT)", "DROP DATABASE shop")

	accounts := func() string {
		return docker(t, "exec", setting, "MYSQL_PWD=lab", made.name, made.client, "-uroot", "--batch", "-e",
			"SELECT user, authentication_string FROM mysql.user; SHOW TABLES IN mysql; SHOW TABLES IN sys; SELECT @@GLOBAL.max_connections")
	}
	untouched := accounts()

	for _, harm := range []string{
		"DELETE FROM mysql.user WHERE user = 'victim'", "DROP TABLE mysql.mine", "USE mysql;\nDROP TABLE mine", "TRUNCATE `mysql`.mine",
		"DROP USER victim", "ALTER USER victim IDENTIFIED BY 'two'", "SET PERSIST max_connections = 7", "SET GLOBAL max_connections = 7",
		"CREATE DATABASE /*!32312 IF NOT EXISTS*/ `mysql`", "CREATE DATABASE IF NOT EXISTS sys",
		"CREATE EVENT e ON SCHEDULE EVERY 1 SECOND DO DELETE FROM mysql.user WHERE user = 'victim'",
	} {
		file := save(t, directory, "harm.sql", harm+";\n")

		if _, _, exit := program(t, []string{password}, checks, serverOption, "mysql://root@"+made.address, file); exit == 0 {
			t.Errorf("%s: exit 0", harm)
		}

		program(t, []string{password}, checks, serverOption, "mysql://root@"+made.address, schemaOption, file, migration)

		if now := accounts(); now != untouched {
			t.Fatalf("%s changed the server:\n%s\n%s", harm, untouched, now)
		}
	}
}

func TestUsesAServerThatRunsAndLeavesItAsItWas(t *testing.T) {
	t.Parallel()
	needsDocker(t)

	made := produce(t, mysqlImage, "--loose-performance-schema=ON")
	directory := t.TempDir()
	schema, migration := save(t, directory, "schema.sql", shop), save(t, directory, "migration.sql", "ALTER TABLE orders ADD COLUMN extra INT;\n")
	arguments := []string{checks, "--color", "always", serverOption, "mysql://root@" + made.address, schemaOption, schema, migration}
	databases := func() string {
		return docker(t, "exec", setting, "MYSQL_PWD=lab", made.name, made.client, "-uroot", "--batch", "-e", "SHOW DATABASES")
	}
	before := databases()

	out, problems, code := program(t, []string{password}, arguments...)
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

	_, problems, code = program(t, []string{password}, arguments...)
	if code != 3 || !strings.Contains(problems, "holds other databases, and a scratch server has to be empty: shop") {
		t.Errorf("a server in use: exit %d: %s", code, problems)
	}
}

type waiting struct {
	Table      string `json:"table"`
	WritesOnly bool   `json:"writes_only"`
}

type seconds struct {
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

type noted struct {
	Text string `json:"text"`
	SQL  string `json:"sql"`
}

type answered struct {
	Verdict string    `json:"verdict"`
	SQL     string    `json:"sql"`
	Stopped []string  `json:"stopped"`
	Finding bool      `json:"finding"`
	Reason  string    `json:"reason"`
	Why     string    `json:"why"`
	Lock    string    `json:"lock"`
	Algo    string    `json:"algorithm"`
	Guard   string    `json:"guard"`
	Waits   []waiting `json:"waits"`
	Seconds *seconds  `json:"seconds"`
	Notes   []noted   `json:"notes"`

	Unmeasured string `json:"unmeasured"`
}

type named struct {
	Name string `json:"name"`
}

type answers struct {
	Server     named      `json:"server"`
	Statements []answered `json:"statements"`
}

//nolint:gochecknoglobals // all tests share the machine
var stage = make(chan struct{}, servers())

// servers is how many servers that stand for production run at once, next to the scratch server of each. A Mac has
// room for two databases altogether, a worker of GitHub for four.
func servers() int {
	if os.Getenv("CI") != "" {
		if n, err := strconv.Atoi(os.Getenv("HUNT_SLOTS")); err == nil {
			return n
		}

		return 2
	}

	return 1
}

type production struct {
	name    string
	address string
	client  string
	dump    string
	db      *sql.DB
}

func docker(t *testing.T, arguments ...string) string {
	t.Helper()

	command := exec.CommandContext(t.Context(), "docker", arguments...)

	var problem bytes.Buffer

	command.Stderr = &problem

	out, err := command.Output()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(arguments, " "), err, problem.String())
	}

	return strings.TrimSpace(string(out))
}

// produce starts a server that stands for production.
func produce(t *testing.T, image string, flags ...string) *production {
	t.Helper()

	// Next to the scratch server of the program there is only one more at a time, however many tests wait.
	stage <- struct{}{}

	held := time.Now()
	t.Cleanup(func() { t.Logf("TOOK server %s %.0f s, from %s to %s", image, time.Since(held).Seconds(), held.Format(time.TimeOnly), time.Now().Format(time.TimeOnly)); <-stage })

	processors := "1"
	if os.Getenv("CI") != "" {
		processors = "2"
	}

	arguments := []string{
		"run", "--detach", "--label", "org.umpty.lockcost.test", "--publish", "127.0.0.1::3306", "--cpus", processors, "--memory", "1g", "--pids-limit", "500",
		setting, "MYSQL_ROOT_PASSWORD=lab", setting, "MARIADB_ROOT_PASSWORD=lab", setting, "MYSQL_ROOT_HOST=%",
		"--entrypoint", "sh", image, "-c", `exec timeout 3600 "$(command -v docker-entrypoint.sh || echo /docker-entrypoint.sh)" "$@"`, "sh",
	}
	name := docker(t, slices.Concat(arguments, []string{"--innodb-buffer-pool-size=128M"}, flags)...)

	t.Cleanup(func() {
		remove := exec.CommandContext(context.WithoutCancel(t.Context()), "docker", "rm", "--force", "--volumes", name)
		check(t, remove.Run())
	})

	address, _, _ := strings.Cut(docker(t, "port", name, "3306/tcp"), "\n")

	db, err := sql.Open("mysql", "root:lab@tcp("+address+")/?interpolateParams=true")
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	// A session that comes back from the pool keeps its settings, such as a limit on waiting.
	db.SetMaxIdleConns(0)

	for started := time.Now(); ; time.Sleep(time.Second) {
		err := db.PingContext(t.Context())
		if err == nil {
			break
		}

		running := docker(t, "inspect", "--format", "{{.State.Running}}", name)
		if running != "true" || time.Since(started) > 5*time.Minute {
			logs, _ := exec.CommandContext(t.Context(), "docker", "logs", "--tail", "10", name).CombinedOutput() //nolint:errcheck // the test fails anyway
			t.Fatalf("production does not start (running: %s): %v\n%s", running, err, logs)
		}
	}

	made := &production{name: name, address: address, client: "mysql", dump: "mysqldump", db: db}
	if strings.HasPrefix(image, "mariadb") {
		made.client, made.dump = "mariadb", "mariadb-dump"
	}

	return made
}

func (p *production) do(t *testing.T, statements ...string) {
	t.Helper()

	session, err := p.db.Conn(t.Context())
	check(t, err)

	defer func() { check(t, session.Close()) }()

	for _, statement := range append([]string{"CREATE DATABASE IF NOT EXISTS shop", useShop}, statements...) {
		if _, err := session.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

func check(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}
