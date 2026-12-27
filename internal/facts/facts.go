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
	// Free is the room in its files that no row takes, and File how large they are. Both are read from the disk,
	// and all other sizes are what the server counted the last time it looked.
	Free int64
	File int64
	// Unknown says that the migration left the table with rows that cannot be counted here.
	Unknown bool
}

const (
	doubtful = 2
	slack    = 8 << 20
)

// Stale says that the statistics of the server do not fit the files of the table, so that its size is not known.
func (t *Table) Stale() bool {
	if t.File == 0 {
		return false
	}

	used := max(0, t.File-t.Free)

	return used > doubtful*t.Bytes()+slack || t.Bytes() > doubtful*t.File+slack || t.Rows == 0 && used > slack
}

// Sized says that the size of the table can be used.
func (t *Table) Sized() bool { return !t.Unknown && !t.Stale() }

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
	Free         whole   `json:"free"`
	Space        string  `json:"space"`
	Size         whole   `json:"size"`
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
		spaces   []*answer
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
		} else if read.Space != "" {
			spaces = append(spaces, &read)
		} else if err := facts.take(&read); err != nil {
			return nil, err
		}
	}

	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("read the facts: %w", err)
	}

	if err := facts.finish(inside, spaces, hasStart, ended); err != nil {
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
	case read.Variable == "tx_isolation":
		f.Settings["transaction_isolation"] = read.Value
	case read.Variable != "":
		f.Settings[read.Variable] = read.Value
	case read.Table != "":
		if read.Type != "VIEW" {
			f.Tables[read.Table] = Table{
				Rows: int64(read.Rows), Data: int64(read.Data), Indexes: int64(read.Indexes), Engine: read.Engine, Hidden: lab.Hidden{RowFormat: read.Format}, Free: int64(read.Free),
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

func (f *Facts) finish(inside, spaces []*answer, hasStart, ended bool) error {
	switch {
	case !hasStart:
		return ErrFormat
	case f.on("innodb_stats_on_metadata"):
		return ErrStats
	case !ended:
		return ErrCut
	}

	files := map[string]int64{}
	for _, found := range spaces {
		files[table(found.Space)] += int64(found.Size)
	}

	plain := map[string][]*answer{}

	for _, found := range inside {
		plain[table(found.Inside)] = append(plain[table(found.Inside)], found)
	}

	for name, known := range f.Tables {
		candidates := plain[f.Schema+"/"+name]
		if len(candidates) == 0 {
			candidates = inside
		}

		pattern := sqltext.Name{Schema: f.Schema, Table: name}.FileName()

		for _, found := range candidates {
			if pattern.MatchString(found.Inside) {
				known.Hidden.Versions = max(known.Hidden.Versions, int(found.Versions))
				known.Hidden.DocumentID = known.Hidden.DocumentID || int(found.Columns) > known.Hidden.Stored+lab.SystemColumns
			}
		}

		if size, direct := files[f.Schema+"/"+name]; direct {
			known.File = size
			f.Tables[name] = known

			continue
		}

		for file, size := range files {
			if pattern.MatchString(file) {
				known.File += size
			}
		}

		f.Tables[name] = known
	}

	return nil
}

// table returns the file name of a table without that of its partition.
func table(file string) string {
	name, _, _ := strings.Cut(strings.Replace(file, "#P#", "#p#", 1), "#p#")

	return name
}

func (f *Facts) on(setting string) bool {
	return strings.EqualFold(f.Settings[setting], "ON") || f.Settings[setting] == "1"
}

// Table returns what is known of a table, with its name in this database.
func (f *Facts) Table(name sqltext.Name) (Table, bool) {
	if f == nil || name.Schema != f.Schema {
		return Table{}, false
	}

	found, known := f.Tables[name.Table]

	return found, known
}

func (f *Facts) set(name sqltext.Name, table Table) {
	if f != nil && name.Schema == f.Schema {
		f.Tables[name.Table] = table
	}
}

// Forget is for a table that is gone.
func (f *Facts) Forget(name sqltext.Name) {
	if f != nil && name.Schema == f.Schema {
		delete(f.Tables, name.Table)
	}
}

// Rename moves what is known of a table to its new name.
func (f *Facts) Rename(from, to sqltext.Name) {
	table, known := f.Table(from)
	f.Forget(from)
	f.Forget(to)

	if known {
		f.set(to, table)
	}
}

// Empty is for a table that was just made, or that lost its rows.
func (f *Facts) Empty(name sqltext.Name) {
	table, _ := f.Table(name)
	f.set(name, Table{Engine: table.Engine, Hidden: table.Hidden})
}

// Bare reports whether the table is only known to be there, without a row.
func (f *Facts) Bare(name sqltext.Name) bool {
	table, known := f.Table(name)

	return known && table.Rows == 0 && !table.Unknown
}

// Blur is for a table that got rows of which nobody knows how many.
func (f *Facts) Blur(name sqltext.Name) {
	table, _ := f.Table(name)
	table.Unknown = true
	f.set(name, table)
}

// Grow is for a table that got the rows of others. It counts all of them, because a condition can let all pass.
func (f *Facts) Grow(name sqltext.Name, from []sqltext.Name) {
	table, known := f.Table(name)
	if !known {
		return
	}

	for _, source := range from {
		given, known := f.Table(source)
		if !known || !given.Sized() {
			f.Blur(name)

			return
		}

		table.Rows, table.Data, table.Indexes = table.Rows+given.Rows, table.Data+given.Data, table.Indexes+given.Indexes
	}

	table.File, table.Free = 0, 0
	f.set(name, table)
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
		"alter_algorithm", "character_set_server", "collation_server", "explicit_defaults_for_timestamp", "foreign_key_checks",
		"innodb_autoinc_lock_mode", "innodb_default_row_format",
		"innodb_file_per_table", "innodb_instant_alter_column_allowed", "innodb_page_size", "innodb_sort_buffer_size", "innodb_strict_mode",
		"lower_case_table_names", "old_alter_table", "old_mode", "sql_mode", "transaction_isolation",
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
