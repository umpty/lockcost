//go:build prove

package main_test

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHunt(t *testing.T) {
	made := produce(t, "mysql:5.7.44")
	made.do(t, "CREATE TABLE control (n INT)", "INSERT INTO control VALUES (0)", "CREATE TABLE digits (d INT)", "INSERT INTO digits VALUES (0),(1),(2),(3),(4),(5),(6),(7),(8),(9)",
		fmt.Sprintf(proofTable, "base"), fmt.Sprintf(`INSERT INTO base SELECT n + 1, 1 + n %% %d, n %% 1000, 1 + n %% 3, LEFT(SHA2(n, 256), 32), LEFT(SHA2(n + 1, 256), 30), '2020-01-01' + INTERVAL n MINUTE
		FROM (SELECT a.d + 10 * b.d + 100 * c.d + 1000 * d.d + 10000 * e.d + 100000 * f.d AS n FROM digits a, digits b, digits c, digits d, digits e, digits f) numbers
		WHERE n < %d ORDER BY n`, proofParent, proofRows))

	cases := proofs()
	at := slices.IndexFunc(cases, func(p proof) bool { return p.statement == "ALTER TABLE k ADD COLUMN extra INT" })
	made.build(t, 0, cases[at], true)
	made.do(t, "SET GLOBAL innodb_print_all_deadlocks = 1")

	for _, query := range []string{"EXPLAIN SELECT * FROM k0 LIMIT 1 FOR UPDATE", "EXPLAIN DELETE FROM t0 WHERE id = 1"} {
		rows, err := made.db.Query(strings.Replace(query, "FROM ", "FROM shop.", 1))
		check(t, err)
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			for i := range values {
				values[i] = new([]byte)
			}
			check(t, rows.Scan(values...))
			line := query + ":"
			for i := range values {
				line += " " + columns[i] + "=" + string(*values[i].(*[]byte))
			}
			t.Log(line)
		}
		rows.Close()
	}

	tables := made.tables(t, 0)
	rounds := 0

	for started := time.Now(); time.Since(started) < 12*time.Minute && !t.Failed(); rounds++ {
		made.watch(t, "ALTER TABLE k0 ADD COLUMN extra INT", tables, nil)

		if !t.Failed() {
			made.do(t, "ALTER TABLE k0 DROP COLUMN extra")
		}
	}

	t.Logf("%d rounds, failed %v, tables %v", rounds, t.Failed(), tables)

	var kind, name, status string
	check(t, made.db.QueryRow("SHOW ENGINE INNODB STATUS").Scan(&kind, &name, &status))
	if _, last, found := strings.Cut(status, "LATEST DETECTED DEADLOCK"); found {
		last, _, _ = strings.Cut(last, "\nTRANSACTIONS\n")
		t.Log("status:" + last)
	} else {
		t.Log("status: InnoDB saw no deadlock")
	}

	logs, _ := exec.Command("docker", "logs", made.name).CombinedOutput()
	lines := strings.Split(string(logs), "\n")
	t.Logf("%d lines of log, %d say deadlock", len(lines), strings.Count(strings.ToLower(string(logs)), "deadlock"))
	if len(lines) > 150 {
		lines = lines[len(lines)-150:]
	}
	t.Log(strings.Join(lines, "\n"))
}
