package sqltext

import (
	"slices"
	"strings"
)

// Kind is what a statement does.
type Kind string

// The kinds of statements that are told apart.
const (
	AlterTable    Kind = "alter table"
	CreateIndex   Kind = "create index"
	DropIndex     Kind = "drop index"
	CreateTable   Kind = "create table"
	DropTable     Kind = "drop table"
	RenameTable   Kind = "rename table"
	Truncate      Kind = "truncate"
	Optimize      Kind = "optimize"
	CreateTrigger Kind = "create trigger"
	DropTrigger   Kind = "drop trigger"
	CreateView    Kind = "create view"
	DropView      Kind = "drop view"
	Write         Kind = "write"
	Insert        Kind = "insert"
	Session       Kind = "session"
	Use           Kind = "use"
	Transaction   Kind = "transaction"
	Read          Kind = "read"
	Unknown       Kind = "unknown"
)

// Name is the name of a table, with its database when it was written.
type Name struct {
	Schema string
	Table  string
}

// Change is what could be read from a statement without asking a server.
type Change struct {
	Kind Kind
	// Targets are the tables, views or triggers that the statement names first.
	Targets []Name
	// Renames holds the new name of each target that gets one.
	Renames map[Name]Name
	// Copies says that a new table is filled from others.
	Copies bool
	// Filtered says that a write has a condition or a limit.
	Filtered bool
}

// Read tells what the statement changes.
func (s Statement) Read() Change {
	reader := reader{tokens: s.tokens}
	change := reader.change()

	if change.Kind != Unknown && change.needsTarget() && len(change.Targets) == 0 {
		return Change{Kind: Unknown}
	}

	return change
}

func (c Change) needsTarget() bool {
	return !slices.Contains([]Kind{Session, Transaction, Read, Write}, c.Kind)
}

// Finds returns the columns that a write compares with one value each, when it finds its rows by all of them at once.
func (s Statement) Finds() []string {
	reader := reader{tokens: s.tokens}
	for ; reader.at < len(s.tokens) && !reader.take("WHERE"); reader.at++ {
	}

	var columns []string

	for ; reader.at < len(s.tokens); reader.at++ {
		switch {
		case reader.peek(0).is("OR", "XOR", "|", "NOT", "!", "SELECT", "CASE", "IF"):
			return nil
		case reader.depth() > 0 || !s.tokens[reader.at-1].is("WHERE", "AND", "."):
			continue
		}

		column, value, behind := reader.peek(0), reader.peek(2), reader.peek(3)
		single := value.kind == text || value.kind == word && value.value[0] >= '0' && value.value[0] <= '9'
		ends := reader.at+3 >= len(s.tokens) || behind.is("AND", "LIMIT", "ORDER")

		if (column.kind == word || column.kind == name) && reader.peek(1).is("=") && single && ends {
			columns = append(columns, column.value)
		}
	}

	return columns
}

// Mentions reports whether a name occurs in the statement.
func (s Statement) Mentions(table string) bool {
	return slices.ContainsFunc(s.tokens, func(t token) bool {
		return (t.kind == word || t.kind == name) && strings.EqualFold(t.value, table)
	})
}

type reader struct {
	tokens []token
	at     int
}

func (r *reader) peek(ahead int) token {
	if r.at+ahead < len(r.tokens) {
		return r.tokens[r.at+ahead]
	}

	return token{kind: text}
}

func (r *reader) take(words ...string) bool {
	if r.peek(0).is(words...) {
		r.at++

		return true
	}

	return false
}

// takeAll moves over every one of the words, in any order.
func (r *reader) takeAll(words ...string) {
	for r.take(words...) {
	}
}

func (r *reader) change() Change {
	switch {
	case r.take("ALTER"):
		return r.alter()
	case r.take("CREATE"):
		return r.create()
	case r.take("DROP"):
		return r.drop()
	case r.take("RENAME"):
		return r.rename()
	case r.take("TRUNCATE"):
		r.take("TABLE")

		return Change{Kind: Truncate, Targets: r.names(1)}
	case r.take("OPTIMIZE"):
		r.takeAll("NO_WRITE_TO_BINLOG", "LOCAL")
		r.take("TABLE", "TABLES")

		return Change{Kind: Optimize, Targets: r.names(len(r.tokens))}
	default:
		return r.other()
	}
}

func (r *reader) other() Change {
	switch {
	case r.take("INSERT", "REPLACE"):
		return r.insert()
	case r.take("UPDATE", "DELETE"):
		return Change{Kind: Write, Filtered: r.has("WHERE", "LIMIT", "JOIN", "USING")}
	case r.take("WITH"):
		if r.has("UPDATE", "DELETE") {
			return Change{Kind: Write, Filtered: true}
		}

		return Change{Kind: Read}
	case r.take("USE"):
		return Change{Kind: Use, Targets: r.names(1)}
	case r.take("SET"):
		return r.set()
	case r.take("START", "BEGIN", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE"):
		return Change{Kind: Transaction}
	case r.take("SELECT", "SHOW", "DESCRIBE", "DESC", "EXPLAIN"):
		return r.reads()
	default:
		return Change{Kind: Unknown}
	}
}

// reads refuses a query that locks rows or writes a file.
func (r *reader) reads() Change {
	if r.has("INTO", "FOR", "LOCK", "ANALYZE", "SLEEP", "GET_LOCK") {
		return Change{Kind: Unknown}
	}

	return Change{Kind: Read}
}

// set takes settings of the session only.
func (r *reader) set() Change {
	outside := r.has("GLOBAL", "PERSIST", "PERSIST_ONLY", "PASSWORD", "ROLE", "RESOURCE", "SELECT", "STATEMENT",
		"@@GLOBAL", "@@PERSIST", "@@PERSIST_ONLY", "SQL_LOG_BIN", "OLD_ALTER_TABLE", "ALTER_ALGORITHM")
	if outside {
		return Change{Kind: Unknown}
	}

	return Change{Kind: Session}
}

func (r *reader) insert() Change {
	r.takeAll("LOW_PRIORITY", "DELAYED", "HIGH_PRIORITY", "IGNORE", "INTO")

	targets := r.names(1)
	if r.has("SELECT", "TABLE", "WITH", "DUPLICATE") || r.tokens[0].is("REPLACE") {
		return Change{Kind: Write, Filtered: true}
	}

	return Change{Kind: Insert, Targets: targets}
}

func (r *reader) alter() Change {
	r.takeAll("ONLINE", "OFFLINE", "IGNORE")

	if !r.take("TABLE") {
		return Change{Kind: Unknown}
	}

	r.ifExists()

	change := Change{Kind: AlterTable, Targets: r.names(1), Renames: map[Name]Name{}}
	if len(change.Targets) == 0 {
		return change
	}

	for ; r.at < len(r.tokens); r.at++ {
		if r.depth() == 0 && r.starts() && r.take("RENAME") && !r.peek(0).is("COLUMN", "INDEX", "KEY") {
			r.take("TO", "AS", "=")

			if to := r.names(1); len(to) > 0 {
				change.Renames[change.Targets[0]] = to[0]
			}
		}
	}

	return change
}

func (r *reader) create() Change {
	replaced := r.take("OR") && r.take("REPLACE")
	r.takeAll("ONLINE", "OFFLINE", "UNIQUE", "FULLTEXT", "SPATIAL")

	switch {
	case r.take("INDEX"):
		r.ifExists()

		return Change{Kind: CreateIndex, Targets: r.after("ON")}
	case r.take("TABLE"):
		r.ifExists()

		change := Change{Kind: CreateTable, Targets: r.names(1), Copies: r.selects()}
		if replaced {
			return Change{Kind: Unknown}
		}

		return change
	default:
		return r.createOther()
	}
}

func (r *reader) createOther() Change {
	for ; r.at < len(r.tokens); r.at++ {
		switch {
		case r.take("TRIGGER"):
			return Change{Kind: CreateTrigger, Targets: r.after("ON")}
		case r.take("VIEW"):
			r.ifExists()

			return Change{Kind: CreateView, Targets: r.names(1)}
		case r.peek(0).is("PROCEDURE", "FUNCTION", "EVENT", "TEMPORARY", "DATABASE", "SCHEMA", "USER", "ROLE", "SEQUENCE", "SERVER"):
			return Change{Kind: Unknown}
		}
	}

	return Change{Kind: Unknown}
}

func (r *reader) drop() Change {
	switch {
	case r.take("INDEX"):
		return Change{Kind: DropIndex, Targets: r.after("ON")}
	case r.take("TABLE", "TABLES"):
		r.ifExists()

		return Change{Kind: DropTable, Targets: r.names(len(r.tokens))}
	case r.take("VIEW"):
		r.ifExists()

		return Change{Kind: DropView, Targets: r.names(len(r.tokens))}
	case r.take("TRIGGER"):
		r.ifExists()

		return Change{Kind: DropTrigger, Targets: r.names(1)}
	default:
		return Change{Kind: Unknown}
	}
}

func (r *reader) rename() Change {
	if !r.take("TABLE", "TABLES") {
		return Change{Kind: Unknown}
	}

	r.ifExists()

	change := Change{Kind: RenameTable, Renames: map[Name]Name{}}

	for {
		from := r.names(1)
		if len(from) == 0 {
			return Change{Kind: Unknown}
		}

		r.wait()

		if !r.take("TO") {
			return Change{Kind: Unknown}
		}

		to := r.names(1)
		if len(to) == 0 {
			return Change{Kind: Unknown}
		}

		change.Targets = append(change.Targets, from[0])
		change.Renames[from[0]] = to[0]

		if !r.take(",") {
			return change
		}
	}
}

// ifExists moves over IF EXISTS and IF NOT EXISTS.
func (r *reader) ifExists() {
	if r.peek(0).is("IF") && r.peek(1).is("EXISTS", "NOT") {
		r.takeAll("IF", "NOT", "EXISTS")
	}
}

// wait moves over WAIT n and NOWAIT of MariaDB.
func (r *reader) wait() {
	if r.take("WAIT") {
		r.at++
	} else {
		r.take("NOWAIT")
	}
}

// names reads up to limit names with commas between them.
func (r *reader) names(limit int) []Name {
	var names []Name

	for len(names) < limit {
		read, found := r.name()
		if !found {
			return names
		}

		names = append(names, read)

		if len(names) == limit || !r.take(",") {
			return names
		}
	}

	return names
}

func (r *reader) name() (Name, bool) {
	first := r.peek(0)
	if first.kind != word && first.kind != name {
		return Name{}, false
	}

	r.at++

	if second := r.peek(1); r.peek(0).is(".") && (second.kind == word || second.kind == name) {
		r.at += 2

		return Name{Schema: first.value, Table: second.value}, true
	}

	return Name{Table: first.value}, true
}

// after returns the first name behind the keyword.
func (r *reader) after(keyword string) []Name {
	for ; r.at < len(r.tokens); r.at++ {
		if r.depth() == 0 && r.take(keyword) {
			return r.names(1)
		}
	}

	return nil
}

// selects reports whether the rows of a new table come from a query.
func (r *reader) selects() bool {
	return slices.ContainsFunc(r.tokens[r.at:], func(t token) bool { return t.is("SELECT") })
}

func (r *reader) has(words ...string) bool {
	return slices.ContainsFunc(r.tokens[r.at:], func(t token) bool { return t.is(words...) })
}

// depth is the number of brackets that are open at the current token.
func (r *reader) depth() int {
	depth := 0

	for _, t := range r.tokens[:r.at] {
		switch {
		case t.is("("):
			depth++
		case t.is(")"):
			depth--
		}
	}

	return depth
}

// starts reports whether the current token is the first of a clause of ALTER TABLE.
func (r *reader) starts() bool {
	return r.at > 0 && (r.tokens[r.at-1].is(",") || r.at == r.first())
}

// first is where the clauses of ALTER TABLE begin.
func (r *reader) first() int {
	behind := reader{tokens: r.tokens}
	behind.takeAll("ALTER", "ONLINE", "OFFLINE", "IGNORE", "TABLE")
	behind.ifExists()
	behind.name()
	behind.wait()

	return behind.at
}

// CreatesDatabase returns the name when the statement creates a database.
func (s Statement) CreatesDatabase() (string, bool) {
	reader := reader{tokens: s.tokens}
	if !reader.take("CREATE") || !reader.take("DATABASE", "SCHEMA") {
		return "", false
	}

	reader.ifExists()

	created := reader.names(1)
	if len(created) == 0 {
		return "", false
	}

	return created[0].Table, true
}

// Builds reports whether a statement that changes no table still belongs to a schema.
func (s Statement) Builds() bool {
	return s.tokens[0].is("CREATE", "ALTER", "DROP") || s.tokens[0].is("SET") &&
		!slices.ContainsFunc(s.tokens, func(t token) bool { return t.is("GLOBAL", "@@GLOBAL", "SQL_LOG_BIN", "PASSWORD") })
}
