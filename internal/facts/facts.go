// Package facts reads what production says about itself in answer to the printed questions.
package facts

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

// Questions is the SQL that people run in production themselves.
//
//go:embed questions.sql
var Questions string

// What can be wrong with a file of facts.
var (
	ErrFormat = errors.New("this is not the answer to the questions of lockcost")
	ErrCut    = errors.New("the facts stop halfway: the questions need the PROCESS privilege and no change that is waiting at that moment, so look at what the client printed")
	ErrSchema = errors.New("the questions were asked without naming a database")
	ErrStats  = errors.New("the facts have no tables, because innodb_stats_on_metadata is on and asking would make the server count again: ask a replica, or turn it off")
	ErrAurora = errors.New("this is Aurora, which changes tables in its own way: use an empty Aurora server of the same version with --server")
)

const longestLine = 1 << 20

// Table is what production says about one table.
type Table struct {
	Rows    int64
	Data    int64
	Indexes int64
	Engine  string
	Hidden  lab.Hidden
}

// Bytes is what the table takes with its indexes.
func (t *Table) Bytes() int64 { return t.Data + t.Indexes }

// Facts are the answers of one server.
type Facts struct {
	Version  string
	Build    string
	Schema   string
	Settings map[string]string
	Tables   map[string]Table
	// Oldest is how long the oldest open transaction was open at that moment.
	Oldest   time.Duration
	Replicas int
}

// whole is a number that MariaDB before 10.11 puts between quotes when it was counted.
type whole int64

func (w *whole) UnmarshalJSON(text []byte) error {
	return json.Unmarshal(bytes.Trim(text, `"`), (*int64)(w)) //nolint:wrapcheck // the caller says which line
}

type answer struct {
	Lockcost     whole   `json:"lockcost"`
	Version      string  `json:"version"`
	Build        string  `json:"build"`
	Schema       *string `json:"schema"`
	Variable     string  `json:"variable"`
	Value        string  `json:"value"`
	Table        string  `json:"table"`
	Type         string  `json:"type"`
	Engine       string  `json:"engine"`
	Format       string  `json:"format"`
	Rows         whole   `json:"rows"`
	Data         whole   `json:"data"`
	Indexes      whole   `json:"indexes"`
	Stored       string  `json:"stored"`
	Columns      whole   `json:"columns"`
	Inside       string  `json:"inside"`
	Versions     whole   `json:"versions"`
	Transactions *whole  `json:"transactions"`
	Oldest       whole   `json:"oldest"`
	Replicas     whole   `json:"replicas"`
	End          whole   `json:"end"`
}

// Read takes the answers, one JSON object on a line.
func Read(source io.Reader) (*Facts, error) {
	facts := &Facts{Settings: map[string]string{}, Tables: map[string]Table{}}

	lines := bufio.NewScanner(source)
	lines.Buffer(nil, longestLine)

	var (
		inside   []*answer
		ended    bool
		hasStart bool
	)

	for number := 1; lines.Scan(); number++ {
		line := bytes.TrimSpace(lines.Bytes())
		if len(line) == 0 {
			continue
		}

		read, err := parse(line)
		if err != nil || !hasStart && read.Lockcost != 1 {
			return nil, fmt.Errorf("line %d: %w", number, ErrFormat)
		}

		hasStart, ended = true, read.End == 1

		if read.Inside != "" {
			inside = append(inside, &read)
		} else if err := facts.take(&read); err != nil {
			return nil, err
		}
	}

	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("read the facts: %w", err)
	}

	if err := facts.finish(inside, hasStart, ended); err != nil {
		return nil, err
	}

	return facts, nil
}

// parse also takes a line in which the client doubled the backslashes.
func parse(line []byte) (answer, error) {
	var read answer

	err := json.Unmarshal(line, &read)
	if err != nil {
		err = json.Unmarshal(bytes.ReplaceAll(line, []byte(`\\`), []byte(`\`)), &read)
	}

	return read, err //nolint:wrapcheck // the caller says which line
}

func (f *Facts) take(read *answer) error {
	switch {
	case read.Lockcost == 1:
		if read.Schema == nil {
			return ErrSchema
		}

		f.Version, f.Build, f.Schema = read.Version, read.Build, *read.Schema
	case read.Variable != "":
		f.Settings[read.Variable] = read.Value
	case read.Table != "":
		if read.Type != "VIEW" {
			f.Tables[read.Table] = Table{
				Rows: int64(read.Rows), Data: int64(read.Data), Indexes: int64(read.Indexes), Engine: read.Engine, Hidden: lab.Hidden{RowFormat: read.Format},
			}
		}
	case read.Stored != "":
		if table, known := f.Tables[read.Stored]; known {
			table.Hidden.Stored = int(read.Columns)
			f.Tables[read.Stored] = table
		}
	case read.Transactions != nil:
		f.Oldest = time.Duration(read.Oldest) * time.Second
	case read.Replicas > 0:
		f.Replicas = int(read.Replicas)
	}

	return nil
}

func (f *Facts) finish(inside []*answer, hasStart, ended bool) error {
	switch {
	case !hasStart:
		return ErrFormat
	case f.on("innodb_stats_on_metadata"):
		return ErrStats
	case !ended:
		return ErrCut
	}

	plain := map[string][]*answer{}

	for _, found := range inside {
		name, _, _ := strings.Cut(strings.Replace(found.Inside, "#P#", "#p#", 1), "#p#")
		plain[name] = append(plain[name], found)
	}

	for name, table := range f.Tables {
		candidates := plain[f.Schema+"/"+name]
		if len(candidates) == 0 {
			candidates = inside
		}

		pattern := sqltext.Name{Schema: f.Schema, Table: name}.FileName()

		for _, found := range candidates {
			if pattern.MatchString(found.Inside) {
				table.Hidden.Versions = max(table.Hidden.Versions, int(found.Versions))
				table.Hidden.DocumentID = table.Hidden.DocumentID || int(found.Columns) > table.Hidden.Stored+lab.SystemColumns
			}
		}

		f.Tables[name] = table
	}

	return nil
}

func (f *Facts) on(setting string) bool {
	return strings.EqualFold(f.Settings[setting], "ON") || f.Settings[setting] == "1"
}

// Rename lets a table be found under the name that the migration gives it.
func (f *Facts) Rename(from, to sqltext.Name) {
	if f == nil || from.Schema != f.Schema {
		return
	}

	if table, known := f.Tables[from.Table]; known {
		delete(f.Tables, from.Table)

		if to.Schema == f.Schema {
			f.Tables[to.Table] = table
		}
	}
}

// Logged says that the server writes what replicas follow.
func (f *Facts) Logged() bool { return f.on("log_bin") }

// Galera says that the server is a node of a cluster that applies a change on all nodes at once.
func (f *Facts) Galera() bool { return f.on("wsrep_on") }

// Buffer is the memory that production keeps tables in.
func (f *Facts) Buffer() int64 { return f.size("innodb_buffer_pool_size") }

// LogSize is how many bytes of changes an online change can keep up with.
func (f *Facts) LogSize() int64 { return f.size("innodb_online_alter_log_max_size") }

func (f *Facts) size(setting string) int64 {
	size, err := strconv.ParseInt(f.Settings[setting], 10, 64)
	if err != nil {
		return 0
	}

	return size
}

// ServerSettings are the settings that change an answer, for a scratch server that is started for it.
func (f *Facts) ServerSettings() map[string]string {
	settings := map[string]string{}

	for _, name := range []string{
		"alter_algorithm", "character_set_server", "collation_server", "explicit_defaults_for_timestamp", "innodb_default_row_format",
		"innodb_file_per_table", "innodb_instant_alter_column_allowed", "innodb_page_size", "innodb_sort_buffer_size", "innodb_strict_mode",
		"lower_case_table_names", "old_alter_table", "old_mode", "sql_mode",
	} {
		if value, known := f.Settings[name]; known {
			settings[name] = value
		}
	}

	return settings
}

// Image names the container image with the version of production.
func (f *Facts) Image() (string, error) {
	if f.Settings["aurora_version"] != "" || strings.Contains(strings.ToLower(f.Version), "aurora") {
		return "", ErrAurora
	}

	version, _, _ := strings.Cut(strings.TrimPrefix(f.Version, "5.5.5-"), "-")

	switch {
	case strings.Contains(strings.ToLower(f.Version), "mariadb"):
		return "mariadb:" + version, nil
	case strings.Contains(strings.ToLower(f.Build), "percona"):
		full, _, _ := strings.Cut(f.Version, "-log")

		return "percona/percona-server:" + full, nil
	default:
		return "mysql:" + version, nil
	}
}

// Hidden is the state of every table, by its full name.
func (f *Facts) Hidden() map[sqltext.Name]lab.Hidden {
	hidden := map[sqltext.Name]lab.Hidden{}
	for name, table := range f.Tables {
		hidden[sqltext.Name{Schema: f.Schema, Table: name}] = table.Hidden
	}

	return hidden
}
