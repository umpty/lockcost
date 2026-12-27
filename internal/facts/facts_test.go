package facts_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/umpty/lockcost/internal/facts"
	"github.com/umpty/lockcost/internal/sqltext"
)

const start = `{"lockcost": 1, "version": "8.4.13", "build": "MySQL Community Server - GPL", "schema": "shop"}` + "\n"

const end = `{"end": 1}` + "\n"

func read(t *testing.T, text string) *facts.Facts {
	t.Helper()

	known, err := facts.Read(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}

	return known
}

func TestReadsWhatProductionAnswered(t *testing.T) {
	t.Parallel()

	known := read(t, start+`{"variable": "log_bin", "value": "ON"}
{"variable": "innodb_buffer_pool_size", "value": "134217728"}
{"variable": "innodb_online_alter_log_max_size", "value": "1048576"}
{"variable": "sql_mode", "value": "STRICT_TRANS_TABLES"}

{"table": "orders", "type": "BASE TABLE", "engine": "InnoDB", "format": "Dynamic", "rows": 1000, "data": 4096, "indexes": 1024}
{"table": "totals", "type": "VIEW", "engine": null, "format": null, "rows": null, "data": null, "indexes": null}
{"stored": "orders", "columns": 3}
{"stored": "totals", "columns": 2}
{"inside": "shop/orders", "columns": 7, "versions": 4}
{"inside": "shop/orders_old", "columns": 90, "versions": 60}
{"transactions": 2, "oldest": 75}
{"replicas": 2}
`+end)

	table := known.Tables["orders"]
	if table.Rows != 1000 || table.Bytes() != 5120 || !table.Hidden.DocumentID || table.Hidden.Versions != 4 || table.Hidden.Stored != 3 {
		t.Errorf("orders = %+v", table)
	}

	if _, view := known.Tables["totals"]; view {
		t.Error("a view counts as a table")
	}

	if known.Oldest != 75*time.Second || known.Replicas != 2 || !known.Logged() || known.Galera() {
		t.Errorf("facts = %+v", known)
	}

	if known.Buffer() != 128<<20 || known.LogSize() != 1<<20 {
		t.Errorf("buffer %d, log %d", known.Buffer(), known.LogSize())
	}

	if settings := known.ServerSettings(); len(settings) != 1 || settings["sql_mode"] != "STRICT_TRANS_TABLES" {
		t.Errorf("settings = %v", settings)
	}

	if hidden := known.Hidden()[sqltext.Name{Schema: "shop", Table: "orders"}]; hidden != table.Hidden {
		t.Errorf("hidden = %+v", hidden)
	}
}

func TestFindsATableByTheNameOfItsFile(t *testing.T) {
	t.Parallel()

	known := read(t, start+`{"table": "big-table", "type": "BASE TABLE", "engine": "InnoDB"}
{"table": "parts", "type": "BASE TABLE", "engine": "InnoDB"}
{"inside": "shop/big@002dtable", "columns": 4, "versions": 2}
{"inside": "shop/parts#p#p0", "columns": 4, "versions": 1}
{"inside": "shop/parts#P#p1", "columns": 4, "versions": 3}
`+end)

	if got := known.Tables["big-table"].Hidden.Versions; got != 2 {
		t.Errorf("versions of big-table = %d, want 2", got)
	}

	if got := known.Tables["parts"].Hidden.Versions; got != 3 {
		t.Errorf("versions of parts = %d, want 3", got)
	}
}

func TestTakesDoubledBackslashes(t *testing.T) {
	t.Parallel()

	known := read(t, start+`{"variable": "datadir", "value": "C:\\\\data \\"x\\""}`+"\n"+end)
	if got := known.Settings["datadir"]; got != `C:\data "x"` {
		t.Errorf("datadir = %q", got)
	}
}

func TestRefusesWhatIsNotAnAnswer(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		text string
		want error
	}{
		"empty":            {"", facts.ErrFormat},
		"something else":   {"id\tname\n", facts.ErrFormat},
		"other JSON":       {`{"end": 1}`, facts.ErrFormat},
		"cut off":          {start + `{"variable": "log_bin", "value": "ON"}`, facts.ErrCut},
		"no database":      {`{"lockcost": 1, "version": "8.4.13", "schema": null}` + "\n" + end, facts.ErrSchema},
		"counts each time": {start + `{"variable": "innodb_stats_on_metadata", "value": "1"}` + "\n" + end, facts.ErrStats},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if _, err := facts.Read(strings.NewReader(test.text)); !errors.Is(err, test.want) {
				t.Errorf("error = %v, want %v", err, test.want)
			}
		})
	}

	if _, err := facts.Read(strings.NewReader(start + strings.Repeat("x", 2<<20))); err == nil {
		t.Error("a line without an end is read")
	}
}

func TestNamesTheImageOfProduction(t *testing.T) {
	t.Parallel()

	for version, test := range map[string]struct{ build, want string }{
		"8.4.13":                          {"MySQL Community Server - GPL", "mysql:8.4.13"},
		"8.0.46-0ubuntu0.24.04.1":         {"(Ubuntu)", "mysql:8.0.46"},
		"8.0.45-36":                       {"Percona Server (GPL), Release 36", "percona/percona-server:8.0.45-36"},
		"5.5.5-10.11.15-MariaDB-log":      {"MariaDB Server", "mariadb:10.11.15"},
		"11.8.10-MariaDB-ubu2404":         {"mariadb.org binary distribution", "mariadb:11.8.10"},
		"8.0.mysql_aurora.3.11.0-MariaDB": {"", ""},
	} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			known := &facts.Facts{Version: version, Build: test.build}

			got, err := known.Image()
			if got != test.want || (err != nil) != (test.want == "") {
				t.Errorf("image = %q, %v, want %q", got, err, test.want)
			}
		})
	}
}
