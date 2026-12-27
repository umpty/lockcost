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
	setup     string
	statement string
	// also are tables besides t that the statement could touch.
	also []string
}

// The tables of a case are t, p (a parent) and k (a child), with the number of the case behind it.
func proofs() []proof {
	const child = "ALTER TABLE t ADD CONSTRAINT ft FOREIGN KEY (user_id) REFERENCES p (id)"

	return []proof{
		{"", "ALTER TABLE t ADD COLUMN extra INT", nil},
		{"", "ALTER TABLE t ADD COLUMN extra INT NOT NULL DEFAULT 7 AFTER id", nil},
		{"", "ALTER TABLE t DROP COLUMN note", nil},
		{"", "ALTER TABLE t RENAME COLUMN note TO remark", nil},
		{"", "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL", nil},
		{"", "ALTER TABLE t MODIFY note VARCHAR(63)", nil},
		{"", "ALTER TABLE t MODIFY note VARCHAR(64)", nil},
		{"", "ALTER TABLE t MODIFY note VARCHAR(50) NOT NULL", nil},
		{"", "ALTER TABLE t MODIFY note VARCHAR(40)", nil},
		{"", "ALTER TABLE t MODIFY user_id BIGINT NOT NULL", nil},
		{"", "ALTER TABLE t MODIFY state ENUM('new','paid','sent','lost')", nil},
		{"", "ALTER TABLE t ALTER COLUMN state SET DEFAULT 'paid'", nil},
		{"", "ALTER TABLE t ADD INDEX by_time (created_at)", nil},
		{"", "CREATE INDEX by_state ON t (state, created_at)", nil},
		{"", "ALTER TABLE t ADD UNIQUE (id, code)", nil},
		{"", "DROP INDEX by_user ON t", nil},
		{"", "ALTER TABLE t ADD FULLTEXT INDEX words (note)", nil},
		{"ALTER TABLE t ADD FULLTEXT INDEX words (note)", "ALTER TABLE t ADD COLUMN extra INT", nil},
		{"ALTER TABLE t ADD FULLTEXT INDEX words (note); ALTER TABLE t DROP INDEX words", "ALTER TABLE t ADD COLUMN extra INT", nil},
		{"", "ALTER TABLE t ADD COLUMN double_total DECIMAL(12,2) AS (total * 2) VIRTUAL", nil},
		{"", "ALTER TABLE t ADD COLUMN double_total DECIMAL(12,2) AS (total * 2) STORED", nil},
		{"ALTER TABLE t ADD COLUMN double_total DECIMAL(12,2) AS (total * 2) STORED", "ALTER TABLE t DROP COLUMN double_total", nil},
		{"", "ALTER TABLE t CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_bin", nil},
		{"", "ALTER TABLE t ENGINE=InnoDB", nil},
		{"", "ALTER TABLE t ROW_FORMAT=COMPRESSED", nil},
		{"", "ALTER TABLE t DROP PRIMARY KEY, ADD PRIMARY KEY (id, user_id)", nil},
		{"", "ALTER TABLE t PARTITION BY HASH (id) PARTITIONS 4", nil},
		{"ALTER TABLE t DROP INDEX by_code; ALTER TABLE t PARTITION BY HASH (id) PARTITIONS 2", "ALTER TABLE t ADD PARTITION PARTITIONS 2", nil},
		{"ALTER TABLE t DROP INDEX by_code; ALTER TABLE t PARTITION BY RANGE (id) (PARTITION a VALUES LESS THAN (100000), PARTITION b VALUES LESS THAN MAXVALUE)", "ALTER TABLE t DROP PARTITION a", nil},
		{"ALTER TABLE t DROP INDEX by_code; ALTER TABLE t PARTITION BY HASH (id) PARTITIONS 2", "ALTER TABLE t ADD COLUMN extra INT", nil},
		{"", child, []string{"p"}},
		{child, "ALTER TABLE t ADD COLUMN extra INT", []string{"p"}},
		{child, "ALTER TABLE t DROP FOREIGN KEY ft", []string{"p"}},
		{child, "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL", []string{"p"}},
		{"CREATE TABLE k (id INT PRIMARY KEY, t_id INT NOT NULL, FOREIGN KEY (t_id) REFERENCES t (id))", "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL", []string{"k"}},
		{"CREATE TABLE k (id INT PRIMARY KEY, t_id INT NOT NULL, FOREIGN KEY (t_id) REFERENCES t (id))", "ALTER TABLE t ADD COLUMN extra INT", []string{"k"}},
		{"", "CREATE TABLE k (id INT PRIMARY KEY, t_id INT NOT NULL, FOREIGN KEY (t_id) REFERENCES t (id))", nil},
		{"", "CREATE TRIGGER g BEFORE INSERT ON t FOR EACH ROW SET NEW.note = 'x'", nil},
		{"CREATE TRIGGER g BEFORE UPDATE ON t FOR EACH ROW SET NEW.note = 'x'", "ALTER TABLE t MODIFY total DECIMAL(12,3) NOT NULL", nil},
		{"", "OPTIMIZE TABLE t", nil},
		{"", "RENAME TABLE t TO n", nil},
		{"", "TRUNCATE TABLE t", nil},
		{"", "DROP TABLE t", nil},
		{"", "UPDATE t SET total = total + 1", nil},
		{"", "DELETE FROM t WHERE note = 'nothing'", nil},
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
	names := regexp.MustCompile(`\b(TABLE|ON|REFERENCES|TO|TRIGGER|UPDATE|FROM|CONSTRAINT|FOREIGN KEY) (t|p|k|n|g|ft)\b`)

	return names.ReplaceAllString(statement, "${1} ${2}"+strconv.Itoa(number))
}

func TestProveAnswers(t *testing.T) {
	image := os.Getenv("LOCKCOST_PROVE")
	if image == "" {
		t.Skip("LOCKCOST_PROVE names no image")
	}

	made := produce(t, image)
	made.do(t, "CREATE TABLE digits (d INT)", "INSERT INTO digits VALUES (0),(1),(2),(3),(4),(5),(6),(7),(8),(9)",
		fmt.Sprintf(proofTable, "base"), fmt.Sprintf(`INSERT INTO base SELECT n + 1, 1 + n %% %d, n %% 1000, 1 + n %% 3, LEFT(SHA2(n, 256), 32), LEFT(SHA2(n + 1, 256), 30), '2020-01-01' + INTERVAL n MINUTE
		FROM (SELECT a.d + 10 * b.d + 100 * c.d + 1000 * d.d + 10000 * e.d + 100000 * f.d AS n FROM digits a, digits b, digits c, digits d, digits e, digits f) numbers
		WHERE n < %d ORDER BY n`, proofParent, proofRows))

	cases := proofs()
	if only := os.Getenv("LOCKCOST_CASE"); only != "" {
		cases = slices.DeleteFunc(cases, func(p proof) bool { return !strings.Contains(p.statement, only) })
	}

	var migration strings.Builder

	for i, one := range cases {
		steps := []string{fmt.Sprintf(proofTable, "t"+strconv.Itoa(i)), "INSERT INTO t" + strconv.Itoa(i) + " SELECT * FROM base"}
		if slices.Contains(one.also, "p") {
			steps = append(steps, fmt.Sprintf(proofTable, "p"+strconv.Itoa(i)), fmt.Sprintf("INSERT INTO p%d SELECT * FROM base WHERE id <= %d", i, proofParent))
		}

		for _, step := range strings.Split(rename(one.setup, i), "; ") {
			if step != "" {
				steps = append(steps, step)
			}
		}

		if slices.Contains(one.also, "k") {
			steps = append(steps, fmt.Sprintf("INSERT INTO k%d SELECT id, id FROM base WHERE id <= %d", i, proofParent))
		}

		made.do(t, append(steps, "ANALYZE TABLE t"+strconv.Itoa(i))...)
		migration.WriteString(rename(one.statement, i) + ";\n")
	}

	answers := made.ask(t, migration.String())
	if len(answers) != len(cases) {
		t.Fatalf("%d answers for %d statements", len(answers), len(cases))
	}

	for i, one := range cases {
		made.compare(t, i, rename(one.statement, i), one, answers[i])
	}
}

// ask follows the README: the questions, the dump and the check.
func (p *production) ask(t *testing.T, migration string) []answered {
	t.Helper()

	directory := t.TempDir()
	questions, _, _ := program(t, nil, "questions")
	facts := p.answer(t, questions)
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

	return document.Statements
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
}

// compare runs the statement in production while others use the tables, and holds the answer against it.
func (p *production) compare(t *testing.T, number int, statement string, one proof, answer answered) {
	t.Helper()

	tables := []string{"t" + strconv.Itoa(number)}
	for _, also := range one.also {
		tables = append(tables, also+strconv.Itoa(number))
	}

	if answer.Verdict == "fails" {
		if err := p.attempt(t, statement); err == nil {
			t.Errorf("%s: said to fail (%s), and it did not", statement, answer.Reason)
		} else {
			t.Logf("%-14s %s: %v", "fails", statement, err)
		}

		return
	}

	write := strings.HasPrefix(statement, "UPDATE") || strings.HasPrefix(statement, "DELETE")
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

	// The README says to run it as printed, and the server refuses that when it cannot keep the promise.
	if answer.Guard != "" {
		statement = strings.TrimSuffix(answer.Guard, ";")
	}

	p.rest(t)

	truth := p.watch(t, statement, tables, free)
	// Where nothing should stand still, a slow disk can stretch the moment at the end. A copy of this table takes longer.
	least := 500 * time.Millisecond
	if len(answer.Stopped) > 0 {
		least = 20 * time.Millisecond
	}

	stood := func(waits map[string]time.Duration) []string {
		var stopped []string

		for table, waited := range waits {
			if truth.took > least && waited*2 > truth.took {
				stopped = append(stopped, table)
			}
		}

		slices.Sort(stopped)

		return stopped
	}

	reads, writes := stood(truth.reads), stood(truth.writes)
	stopped := append([]string{}, answer.Stopped...)
	slices.Sort(stopped)

	report := fmt.Sprintf("%-22s %s: %v (%s %s), took %v, reads stood on %v, writes on %v, longest write %v", answer.Verdict, statement, answer.Stopped,
		answer.Algo, answer.Lock, truth.took.Round(time.Millisecond), reads, writes, truth.writes[tables[0]].Round(time.Millisecond))
	if answer.Seconds != nil {
		report += fmt.Sprintf(", said %.2f to %.2f s", answer.Seconds.Low, answer.Seconds.High)
	}

	t.Log(report)

	switch answer.Verdict {
	case "moment", "free", "online":
		if len(writes) > 0 || len(reads) > 0 {
			t.Errorf("WRONG, it locks: %s", report)
		}

		if answer.Verdict != "online" && truth.took > time.Second {
			t.Errorf("WRONG, no moment: %s", report)
		}
	case "writes wait":
		if !slices.Equal(stopped, writes) || len(reads) > 0 {
			t.Errorf("DIFFERS: %s", report)
		}
	case "reads and writes wait":
		if len(reads) == 0 {
			t.Errorf("DIFFERS: %s", report)
		}
	default:
		t.Errorf("NO ANSWER: %s: %s", report, answer.Reason)
	}

	if answer.Seconds != nil && (truth.took.Seconds() < answer.Seconds.Low || truth.took.Seconds() > answer.Seconds.High+slack) {
		t.Errorf("TIME: %s", report)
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
		_, err := session.ExecContext(t.Context(), "DELETE FROM "+table+" WHERE 1 = 0")
		check(t, err)
	}

	return func() {
		_, err := session.ExecContext(context.Background(), "ROLLBACK")
		check(t, errors.Join(err, session.Close()))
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

			if writes {
				query, into = "SELECT * FROM "+table+" LIMIT 1 FOR UPDATE", truth.writes
			}

			ready.Add(1)
			group.Go(func() {
				defer session.Close()

				first := true

				for {
					from := time.Now()
					err := drain(context.Background(), session, query)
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

					// A table that is dropped or renamed is gone for the witness too.
					if err != nil {
						if !strings.Contains(err.Error(), "1146") {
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

	ready.Wait()
	lock.Lock()
	starts = time.Now()
	lock.Unlock()

	err := p.attempt(t, statement)

	lock.Lock()
	truth.took = time.Since(starts)
	lock.Unlock()
	close(done)
	group.Wait()

	if err != nil {
		t.Errorf("%s: %v", statement, err)
	}

	return truth
}
