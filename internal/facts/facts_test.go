package facts_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/umpty/lockcost/internal/facts"
	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

const start = `{"lockcost": 1, "version": "8.4.13", "build": "MySQL Community Server - GPL", "schema": "shop"}` + "\n"

const (
	mode = "sql_mode"
	shop = "shop"
)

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
{"stored": "orders", "columns": "3"}
{"stored": "totals", "columns": 2}
{"inside": "shop/orders", "columns": 7, "versions": 4}
{"inside": "shop/orders_old", "columns": 90, "versions": 60}
{"transactions": 2, "oldest": 75}
{"replicas": 2}
`+end)

	hidden := lab.Hidden{RowFormat: "Dynamic", DocumentID: true, Versions: 4, Stored: 3}
	want := &facts.Facts{
		Version: "8.4.13", Build: "MySQL Community Server - GPL", Schema: shop, Oldest: 75 * time.Second, Replicas: 2,
		Settings: map[string]string{
			"log_bin": "ON", "innodb_buffer_pool_size": "134217728", "innodb_online_alter_log_max_size": "1048576", mode: "STRICT_TRANS_TABLES",
		},
		Tables: map[string]facts.Table{"orders": {Rows: 1000, Data: 4096, Indexes: 1024, Engine: "InnoDB", Hidden: hidden}},
	}

	if !reflect.DeepEqual(known, want) {
		t.Errorf("got  %+v\nwant %+v", known, want)
	}

	if got := known.Hidden()[sqltext.Name{Schema: shop, Table: "orders"}]; got != hidden {
		t.Errorf("hidden = %+v", got)
	}
}

func TestKnowsTheSettingsThatMatter(t *testing.T) {
	t.Parallel()

	known := &facts.Facts{Settings: map[string]string{
		"log_bin": "1", "wsrep_on": "OFF", "innodb_buffer_pool_size": "134217728", "innodb_online_alter_log_max_size": "many", mode: "ANSI",
	}}

	if !known.Logged() || known.Galera() {
		t.Errorf("logged %t, Galera %t", known.Logged(), known.Galera())
	}

	if known.Buffer() != 128<<20 || known.LogSize() != 0 {
		t.Errorf("buffer %d, log %d", known.Buffer(), known.LogSize())
	}

	if got := known.ServerSettings(); !reflect.DeepEqual(got, map[string]string{mode: "ANSI"}) {
		t.Errorf("settings = %v", got)
	}
}

func TestFollowsATableToItsNewName(t *testing.T) {
	t.Parallel()

	name := func(schema, table string) sqltext.Name { return sqltext.Name{Schema: schema, Table: table} }
	known := &facts.Facts{Schema: shop, Tables: map[string]facts.Table{"a": {Rows: 1}, "b": {Rows: 2}}}

	known.Rename(name(shop, "a"), name(shop, "c"))
	known.Rename(name(shop, "b"), name("other", "b"))
	known.Rename(name("other", "c"), name(shop, "d"))
	known.Rename(name(shop, "gone"), name(shop, "e"))

	if want := map[string]facts.Table{"c": {Rows: 1}}; !reflect.DeepEqual(known.Tables, want) {
		t.Errorf("tables = %+v, want %+v", known.Tables, want)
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
		"no number":        {start + `{"stored": "a", "columns": "x"}` + "\n" + end, facts.ErrFormat},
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
