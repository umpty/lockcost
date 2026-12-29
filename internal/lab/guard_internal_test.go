package lab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	scratch = "lockcost_scratch"
	one     = "SELECT 1"
)

// Only one of these servers runs at a time, however many tests wait for it.
//
//nolint:gochecknoglobals // all tests share the machine
var stage = make(chan struct{}, 1)

// contain runs a command of docker, and fails the test when it fails.
func contain(t *testing.T, arguments ...string) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "docker", arguments...).Output()
	if err != nil {
		t.Fatalf("docker %s: %v", strings.Join(arguments, " "), err)
	}

	return strings.TrimSpace(string(out))
}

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

func serve(t *testing.T, flags ...string) (db *sql.DB, address string) {
	t.Helper()
	needsDocker(t)

	stage <- struct{}{}

	t.Cleanup(func() { <-stage })

	arguments := append([]string{
		"run", "--detach", "--label", "org.umpty.lockcost.test", "--publish", "127.0.0.1::3306", "--cpus", "1", "--memory", "1g", "--pids-limit", "500",
		"--env", "MYSQL_ROOT_PASSWORD=lab", "--env", "MYSQL_ROOT_HOST=%", "mysql:8.4.13", "--innodb-buffer-pool-size=128M",
	}, flags...)
	name := contain(t, arguments...)

	t.Cleanup(func() {
		if err := exec.CommandContext(context.WithoutCancel(t.Context()), "docker", "rm", "--force", "--volumes", name).Run(); err != nil {
			t.Error(err)
		}
	})

	address, _, _ = strings.Cut(contain(t, "port", name, "3306/tcp"), "\n")

	db, err := sql.Open("mysql", "root:lab@tcp("+address+")/?interpolateParams=true")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() }) //nolint:errcheck // nothing more to do

	for began := time.Now(); db.PingContext(t.Context()) != nil; time.Sleep(time.Second) {
		if time.Since(began) > 3*time.Minute {
			t.Fatal("the server does not start")
		}
	}

	return db, address
}

func begin(t *testing.T, address string) (*Lab, *Server) {
	t.Helper()

	server, err := Open(t.Context(), &Options{Server: "mysql://root@" + address, Password: "lab", Progress: func(string) {}})
	if err != nil {
		t.Fatal(err)
	}

	laboratory, err := Prepare(t.Context(), server, scratch, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = server.Close(context.WithoutCancel(t.Context())) }) //nolint:errcheck // what is left is the test of others

	return laboratory, server
}

func exists(t *testing.T, db *sql.DB, query string) bool {
	t.Helper()

	var found int
	if err := db.QueryRowContext(t.Context(), query).Scan(&found); err != nil {
		t.Fatal(err)
	}

	return found > 0
}

// Each check has its own test, which comes after the one that looks at everything first, so that it is the check itself
// that is seen at work. Somebody else makes the thing at the moment between the look and the drop.
func TestEveryDropChecksWhoseItIs(t *testing.T) {
	t.Parallel()

	db, address := serve(t)
	laboratory, _ := begin(t, address)

	if err := laboratory.Load(t.Context(), "CREATE TABLE arch (id INT PRIMARY KEY);\nCREATE VIEW cheap AS SELECT 1 AS id;\n"); err != nil {
		t.Fatal(err)
	}

	for _, statement := range []string{"CREATE TABLE lockcost_scratch.intruder (id INT)", "CREATE VIEW lockcost_scratch.rival AS SELECT 2 AS id"} {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}

	if err := laboratory.clear(t.Context(), nil); !errors.Is(err, ErrForeign) {
		t.Errorf("clear: %v", err)
	}

	if !exists(t, db, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'lockcost_scratch' AND table_name = 'intruder'") {
		t.Error("clear dropped the table of somebody else")
	}

	if err := laboratory.show(t.Context(), nil); !errors.Is(err, ErrForeign) {
		t.Errorf("show: %v", err)
	}

	if !exists(t, db, "SELECT COUNT(*) FROM information_schema.views WHERE table_schema = 'lockcost_scratch' AND table_name = 'rival'") {
		t.Error("show dropped the view of somebody else")
	}
}

func TestRefusesWhatNamesAnotherDatabase(t *testing.T) {
	t.Parallel()

	db, address := serve(t)
	_, server := begin(t, address)

	if _, err := db.ExecContext(t.Context(), "CREATE DATABASE colleague"); err != nil {
		t.Fatal(err)
	}

	for text, want := range map[string]error{
		"DROP TABLE colleague.work":                   ErrTaken,
		"UPDATE lockcost_scratch.a JOIN colleague.b":  ErrTaken,
		"DROP TABLE mysql.user":                       ErrSystem,
		"DROP TABLE lockcost_scratch.arch":            nil,
		"DROP TABLE nowhere.arch":                     nil,
		one:                                           nil,
		"ALTER TABLE `colleague`.`work` ADD x INT":    ErrTaken,
		"CREATE TABLE lockcost.copy LIKE colleague.w": ErrTaken,
	} {
		statement, err := sqltext.One(text, 1, server.Dialect)
		if err != nil {
			t.Fatalf("%s: %v", text, err)
		}

		if got := server.allowed(t.Context(), statement); !errors.Is(got, want) || want == nil && got != nil {
			t.Errorf("%s: %v, want %v", text, got, want)
		}
	}
}

func TestSaysWhoGivesNumbersOneAtATime(t *testing.T) {
	t.Parallel()

	for flags, want := range map[string]bool{"--innodb-autoinc-lock-mode=2": false, "--innodb-autoinc-lock-mode=1": true, "--innodb-autoinc-lock-mode=0": true} {
		t.Run(flags, func(t *testing.T) {
			t.Parallel()

			_, address := serve(t, flags)

			laboratory, _ := begin(t, address)
			if err := laboratory.Load(t.Context(), "CREATE TABLE counted (id INT AUTO_INCREMENT PRIMARY KEY);\nCREATE TABLE plain (id INT PRIMARY KEY);\n"); err != nil {
				t.Fatal(err)
			}

			for table, expected := range map[string]bool{"counted": want, "plain": false} {
				got, err := laboratory.GivesNumbersAlone(t.Context(), sqltext.Name{Schema: scratch, Table: table})
				if err != nil || got != expected {
					t.Errorf("%s: %t, %v, want %t", table, got, err, expected)
				}
			}
		})
	}
}

// Somebody else wants to drop a table that a transaction of this run holds on purpose. Every later look at the tables queues
// behind that, and the transaction ends only when the run does. So a look has to give up.
func TestDoesNotHangBehindAChangeOfSomebodyElse(t *testing.T) {
	t.Parallel()

	db, address := serve(t)
	laboratory, server := begin(t, address)

	if err := laboratory.Load(t.Context(), "CREATE TABLE settings (id INT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}

	holder := hold(t, db)

	dropped := make(chan error, 1)

	go func() {
		_, err := db.ExecContext(context.WithoutCancel(t.Context()), "DROP TABLE lockcost_scratch.settings")
		dropped <- err
	}()

	for began := time.Now(); !exists(t, db, "SELECT COUNT(*) FROM information_schema.processlist WHERE info LIKE 'DROP TABLE lockcost_scratch.settings'"); time.Sleep(100 * time.Millisecond) {
		if time.Since(began) > time.Minute {
			t.Fatal("the change of somebody else does not wait")
		}
	}

	ctx, stop := context.WithTimeout(t.Context(), 4*time.Minute)
	defer stop()

	if _, err := server.objects(ctx); err == nil || ctx.Err() != nil {
		t.Errorf("a look behind the change of somebody else: %v, %v", err, ctx.Err())
	}

	if _, err := holder.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}

	if err := <-dropped; err != nil {
		t.Errorf("the change of somebody else: %v", err)
	}
}

// hold opens a transaction that has read the table of settings, as a witness of this run does.
func hold(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()

	holder, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = holder.Close() }) //nolint:errcheck // nothing more to do

	for _, statement := range []string{"START TRANSACTION", "SELECT * FROM lockcost_scratch.settings LIMIT 1"} {
		if _, err := holder.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}

	return holder
}

// The server tells which tables a statement holds rows of while it runs, and a table that it only reads is not among them.
func TestSeesWhichRowsAStatementHolds(t *testing.T) {
	t.Parallel()

	_, address := serve(t)
	laboratory, _ := begin(t, address)

	if err := laboratory.Load(t.Context(), "CREATE TABLE held (id INT PRIMARY KEY, n INT);\nCREATE TABLE other (id INT PRIMARY KEY);\nINSERT INTO held VALUES (1, 0), (2, 0);\n"); err != nil {
		t.Fatal(err)
	}

	watched := []sqltext.Name{{Schema: scratch, Table: "held"}, {Schema: scratch, Table: "other"}}

	if _, err := laboratory.Run(t.Context(), "INSERT INTO held VALUES (1, 0), (2, 0)", nil); err != nil {
		t.Fatal(err)
	}

	run, err := laboratory.Run(t.Context(), "UPDATE held SET n = SLEEP(0.4)", watched)
	if err != nil || run.Refused != nil {
		t.Fatalf("%v, %v", err, run.Refused)
	}

	if len(run.Held) != 1 || run.Held[0].Table != "held" {
		t.Errorf("held %v", run.Held)
	}
}

var errGone = errors.New("invalid connection")

func TestSaysWhenTheScratchServerRanOutOfMemory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for docker is a shell script")
	}

	directory := t.TempDir()
	script := "#!/bin/sh\necho \"$LOCKCOST_KILLED\"\n"

	if err := os.WriteFile(directory+"/docker", []byte(script), 0o700); err != nil { //nolint:gosec // it has to run
		t.Fatal(err)
	}

	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))

	broken := fmt.Errorf("read what the disk did: %w", errGone)
	server := &Server{Own: true, container: "x"}

	t.Setenv("LOCKCOST_KILLED", "true")

	if err := server.Memory(t.Context(), broken); !errors.Is(err, ErrMemory) {
		t.Errorf("killed by the kernel: %v", err)
	}

	t.Setenv("LOCKCOST_KILLED", "false")

	if err := server.Memory(t.Context(), broken); !errors.Is(err, broken) {
		t.Errorf("not killed: %v", err)
	}

	if err := (&Server{Own: false}).Memory(t.Context(), broken); !errors.Is(err, broken) {
		t.Errorf("a server of somebody: %v", err)
	}
}

// A change that does not depend on rows must not wait for the witness that deletes a parent with a great many rows below it.
func TestDropsAChildWithoutWaitingForTheDeleteOfItsParent(t *testing.T) {
	t.Parallel()

	_, address := serve(t)
	laboratory, _ := begin(t, address)

	schema := "CREATE TABLE p (id INT PRIMARY KEY);\nCREATE TABLE t (id INT AUTO_INCREMENT PRIMARY KEY, p_id INT NOT NULL, KEY (p_id), FOREIGN KEY (p_id) REFERENCES p (id) ON DELETE CASCADE);\n" +
		"CREATE TABLE k (id INT AUTO_INCREMENT PRIMARY KEY, t_id INT NOT NULL, KEY (t_id), FOREIGN KEY (t_id) REFERENCES t (id) ON DELETE CASCADE);\n"
	if err := laboratory.Load(t.Context(), schema); err != nil {
		t.Fatal(err)
	}

	if err := laboratory.Session(t.Context(), "SET SESSION cte_max_recursion_depth = 1000000"); err != nil {
		t.Fatal(err)
	}

	for _, statement := range []string{
		"INSERT INTO p VALUES (1)", "INSERT INTO t (p_id) WITH RECURSIVE s (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM s WHERE n < 150000) SELECT 1 FROM s",
		"INSERT INTO k (t_id) SELECT id FROM t",
	} {
		if run, err := laboratory.Run(t.Context(), statement, nil); err != nil || run.Refused != nil {
			t.Fatalf("%s: %v, %v", statement, err, run.Refused)
		}
	}

	watched := []sqltext.Name{{Schema: scratch, Table: "p"}, {Schema: scratch, Table: "t"}, {Schema: scratch, Table: "k"}}

	run, err := laboratory.Run(t.Context(), "DROP TABLE k", watched)
	if err != nil || run.Refused != nil {
		t.Fatalf("%v, %v", err, run.Refused)
	}

	if run.Took > time.Second {
		t.Errorf("a drop took %v", run.Took)
	}
}

// A table that others refer to gets a session that changes a row of it and leaves the key alone, next to the one that deletes.
func TestEditsARowThatOthersReferTo(t *testing.T) {
	t.Parallel()

	_, address := serve(t)
	laboratory, _ := begin(t, address)

	if err := laboratory.Load(t.Context(), "CREATE TABLE p (id INT PRIMARY KEY, name INT);\nCREATE TABLE t (id INT PRIMARY KEY, FOREIGN KEY (id) REFERENCES p (id));\n"); err != nil {
		t.Fatal(err)
	}

	parent, child := sqltext.Name{Schema: scratch, Table: "p"}, sqltext.Name{Schema: scratch, Table: "t"}

	for _, statement := range []string{"INSERT INTO p VALUES (1, 1)", "INSERT INTO t VALUES (1)"} {
		if run, err := laboratory.Run(t.Context(), statement, nil); err != nil || run.Refused != nil {
			t.Fatalf("%s: %v, %v", statement, err, run.Refused)
		}
	}

	session, err := laboratory.session(t.Context(), scratch)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = session.Close() }) //nolint:errcheck // nothing more to do

	act, err := laboratory.writer(t.Context(), session, parent, []sqltext.Name{parent, child})
	if err != nil {
		t.Fatal(err)
	}

	want := "UPDATE `lockcost_scratch`.`p` SET `id` = `id`, `name` = `name` WHERE `id` = ?"
	if len(act.edits) != 1 || act.edits[0].query != want {
		t.Errorf("edits %+v", act.edits)
	}
}
