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
	Routine       Kind = "routine"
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
	// Renames holds the new names, in the order in which the server gives them.
	Renames []Rename
	// Others are further tables that the change takes rows from or exchanges them with.
	Others []Name
	// Partition is what is exchanged with the first of the others.
	Partition string
	// Copies says that a new table is filled from others.
	Copies bool
}

// Read tells what the statement changes.
func (s Statement) Read() Change {
	reader := cursor{tokens: s.tokens}
	change := reader.change()

	if change.Kind != Unknown && change.needsTarget() && len(change.Targets) == 0 {
		return Change{Kind: Unknown}
	}

	return change
}

func (c *Change) needsTarget() bool {
	return !slices.Contains([]Kind{Session, Transaction, Read, Write}, c.Kind)
}

type cursor struct {
	tokens []token
	at     int
}

// Finds returns the columns that a write compares with one value each, when it finds its rows by all of them at once.
func (s Statement) Finds() []string {
	where := slices.IndexFunc(s.tokens, func(t token) bool { return t.is("WHERE") })
	if where < 0 {
		return nil
	}

	var columns []string

	for reader := (cursor{tokens: s.tokens, at: where + 1}); reader.at < len(s.tokens); reader.at++ {
		if reader.peek(0).is("OR", "XOR", "|", "NOT", "!", "SELECT", "CASE", "IF") {
			return nil
		}

		if reader.depth() == 0 && s.tokens[reader.at-1].is("WHERE", "AND", ".") && reader.compares() {
			columns = append(columns, reader.peek(0).value)
		}
	}

	return columns
}

// compares reports whether a column has to be equal to one value here.
func (r *cursor) compares() bool {
	const value, behind = 2, 3

	if column := r.peek(0); column.kind != word && column.kind != name {
		return false
	}

	if !r.peek(1).is("=") || !r.peek(value).constant() {
		return false
	}

	return r.at+behind >= len(r.tokens) || r.peek(behind).is("AND", "LIMIT", "ORDER")
}

// Mentions reports whether a name occurs in the statement.
func (s Statement) Mentions(table string) bool {
	return slices.ContainsFunc(s.tokens, func(t token) bool {
		return (t.kind == word || t.kind == name) && strings.EqualFold(t.value, table)
	})
}

func (r *cursor) peek(ahead int) token {
	if r.at+ahead < len(r.tokens) {
		return r.tokens[r.at+ahead]
	}

	return token{kind: text}
}

func (r *cursor) take(words ...string) bool {
	if r.peek(0).is(words...) {
		r.at++

		return true
	}

	return false
}

// takeAll moves over every one of the words, in any order.
func (r *cursor) takeAll(words ...string) {
	for r.take(words...) {
	}
}

func (r *cursor) change() Change {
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

func (r *cursor) other() Change {
	switch {
	case r.take("INSERT", "REPLACE"):
		return r.insert()
	case r.take("UPDATE", "DELETE"):
		return Change{Kind: Write}
	case r.take("WITH"):
		return r.with()
	case r.take("USE"):
		return Change{Kind: Use, Targets: r.names(1)}
	case r.take("SET"):
		return r.set()
	case r.transaction():
		return Change{Kind: Transaction}
	case r.lockCall():
		return Change{Kind: Read}
	case r.take("SELECT", "SHOW", "DESCRIBE", "DESC", "EXPLAIN"):
		return r.reads()
	default:
		return Change{Kind: Unknown}
	}
}

// with is a query that names its parts first, or a change of rows that does.
func (r *cursor) with() Change {
	if r.has("UPDATE", "DELETE") {
		return Change{Kind: Write}
	}

	return Change{Kind: Read}
}

// lockCall is the call of a lock of the session, which waits for no table.
func (r *cursor) lockCall() bool {
	return r.peek(0).is("DO") && r.peek(1).is("GET_LOCK", "RELEASE_LOCK", "RELEASE_ALL_LOCKS")
}

// transaction recognizes the statements that begin or end one. MariaDB has BEGIN NOT ATOMIC for a block of statements, and
// START also starts a replica.
func (r *cursor) transaction() bool {
	return r.peek(0).is("BEGIN") && !r.peek(1).is("NOT") || r.peek(0).is("START") && r.peek(1).is("TRANSACTION") ||
		r.peek(0).is("COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE")
}

// reads refuses a query that locks rows or writes a file.
func (r *cursor) reads() Change {
	if r.has("INTO", "FOR", "LOCK", "ANALYZE", "SLEEP") {
		return Change{Kind: Unknown}
	}

	return Change{Kind: Read}
}

// set takes settings of the session only.
func (r *cursor) set() Change {
	outside := r.has("GLOBAL", "PERSIST", "PERSIST_ONLY", "PASSWORD", "ROLE", "RESOURCE", "SELECT", "STATEMENT",
		"@@GLOBAL", "@@PERSIST", "@@PERSIST_ONLY", "SQL_LOG_BIN", "OLD_ALTER_TABLE", "ALTER_ALGORITHM")
	if outside {
		return Change{Kind: Unknown}
	}

	return Change{Kind: Session}
}

func (r *cursor) insert() Change {
	r.takeAll("LOW_PRIORITY", "DELAYED", "HIGH_PRIORITY", "IGNORE", "INTO")

	targets := r.names(1)
	if r.has("SELECT", "TABLE", "WITH", "DUPLICATE") || r.tokens[0].is("REPLACE") {
		return Change{Kind: Write, Targets: targets}
	}

	return Change{Kind: Insert, Targets: targets}
}

func (r *cursor) alter() Change {
	r.takeAll("ONLINE", "OFFLINE", "IGNORE")

	if !r.take("TABLE") {
		return Change{Kind: Unknown}
	}

	r.ifExists()

	change := Change{Kind: AlterTable, Targets: r.names(1)}
	if len(change.Targets) == 0 {
		return change
	}

	for ; r.at < len(r.tokens); r.at++ {
		if r.depth() == 0 && r.starts() {
			r.clause(&change)
		}
	}

	return change
}

// clause reads what a clause of ALTER TABLE does with the names of tables.
func (r *cursor) clause(change *Change) {
	switch {
	case r.peek(0).is("RENAME") && !r.peek(1).is("COLUMN", "INDEX", "KEY"):
		r.at++
		r.take("TO", "AS", "=")

		if to := r.names(1); len(to) > 0 {
			change.Renames = append(change.Renames, Rename{From: change.Targets[0], To: to[0]})
		}
	case r.peek(0).is("EXCHANGE", "CONVERT") && r.peek(1).is("PARTITION", "TABLE"):
		r.at++

		if r.take("PARTITION") {
			change.Partition = r.peek(0).value
			r.at++
		}

		r.takeAll("WITH", "TO", "TABLE")
		change.Others = append(change.Others, r.names(1)...)
	}
}

func (r *cursor) create() Change {
	replaced := r.take("OR") && r.take("REPLACE")
	r.takeAll("ONLINE", "OFFLINE", "UNIQUE", "FULLTEXT", "SPATIAL")

	switch {
	case r.take("INDEX"):
		r.ifExists()

		return Change{Kind: CreateIndex, Targets: r.on()}
	case r.take("TABLE"):
		r.ifExists()

		change := Change{Kind: CreateTable, Targets: r.names(1), Copies: r.query() < len(r.tokens)}
		if replaced {
			return Change{Kind: Unknown}
		}

		return change
	default:
		return r.createOther()
	}
}

func (r *cursor) createOther() Change {
	for ; r.at < len(r.tokens); r.at++ {
		switch {
		case r.take("TRIGGER"):
			return Change{Kind: CreateTrigger, Targets: r.on()}
		case r.take("VIEW"):
			r.ifExists()

			return Change{Kind: CreateView, Targets: r.names(1)}
		case r.peek(0).is("PROCEDURE", "FUNCTION") && !r.has("SONAME"):
			r.at++
			r.ifExists()

			return Change{Kind: Routine, Targets: r.names(1)}
		case r.peek(0).is("PROCEDURE", "FUNCTION", "EVENT", "TEMPORARY", "DATABASE", "SCHEMA", "USER", "ROLE", "SEQUENCE", "SERVER"):
			return Change{Kind: Unknown}
		}
	}

	return Change{Kind: Unknown}
}

func (r *cursor) drop() Change {
	switch {
	case r.take("INDEX"):
		return Change{Kind: DropIndex, Targets: r.on()}
	case r.take("TABLE", "TABLES"):
		r.ifExists()

		return Change{Kind: DropTable, Targets: r.names(len(r.tokens))}
	case r.take("VIEW"):
		r.ifExists()

		return Change{Kind: DropView, Targets: r.names(len(r.tokens))}
	case r.take("TRIGGER"):
		r.ifExists()

		return Change{Kind: DropTrigger, Targets: r.names(1)}
	case r.take("PROCEDURE", "FUNCTION"):
		r.ifExists()

		return Change{Kind: Routine, Targets: r.names(1)}
	default:
		return Change{Kind: Unknown}
	}
}

func (r *cursor) rename() Change {
	if !r.take("TABLE", "TABLES") {
		return Change{Kind: Unknown}
	}

	r.ifExists()

	change := Change{Kind: RenameTable}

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
		change.Renames = append(change.Renames, Rename{From: from[0], To: to[0]})

		if !r.take(",") {
			return change
		}
	}
}

// ifExists moves over IF EXISTS and IF NOT EXISTS.
func (r *cursor) ifExists() {
	if r.peek(0).is("IF") && r.peek(1).is("EXISTS", "NOT") {
		r.takeAll("IF", "NOT", "EXISTS")
	}
}

// wait moves over WAIT n and NOWAIT of MariaDB.
func (r *cursor) wait() {
	if r.take("WAIT") {
		r.at++
	} else {
		r.take("NOWAIT")
	}
}

// names reads up to limit names with commas between them.
func (r *cursor) names(limit int) []Name {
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

func (r *cursor) name() (Name, bool) {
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

// on returns the table that an index is on.
func (r *cursor) on() []Name {
	for ; r.at < len(r.tokens); r.at++ {
		if r.depth() == 0 && r.take("ON") {
			return r.names(1)
		}
	}

	return nil
}

func (r *cursor) has(words ...string) bool {
	return slices.ContainsFunc(r.tokens[r.at:], func(t token) bool { return t.is(words...) })
}

// depth is the number of brackets that are open at the current token.
func (r *cursor) depth() int {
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
func (r *cursor) starts() bool {
	return r.at > 0 && (r.tokens[r.at-1].is(",") || r.at == r.first())
}

// first is where the clauses of ALTER TABLE begin.
func (r *cursor) first() int {
	behind := cursor{tokens: r.tokens}
	behind.takeAll("ALTER", "ONLINE", "OFFLINE", "IGNORE", "TABLE")
	behind.ifExists()
	behind.name()
	behind.wait()

	return behind.at
}

// CreatesDatabase returns the name when the statement creates a database.
func (s Statement) CreatesDatabase() (string, bool) {
	reader := cursor{tokens: s.tokens}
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

// Builds reports whether a statement that changes no table still belongs to a schema. Accounts and what is of the
// server as a whole do not.
func (s Statement) Builds() bool {
	if s.tokens[0].is("SET") {
		return !slices.ContainsFunc(s.tokens, func(t token) bool {
			return t.is("GLOBAL", "@@GLOBAL", "PERSIST", "@@PERSIST", "PERSIST_ONLY", "@@PERSIST_ONLY", "SQL_LOG_BIN", "PASSWORD", "ROLE", "RESOURCE")
		})
	}

	if !s.tokens[0].is("CREATE", "ALTER", "DROP") {
		return false
	}

	object := slices.IndexFunc(s.tokens, func(t token) bool {
		return t.is("DATABASE", "SCHEMA", "TABLE", "INDEX", "VIEW", "TRIGGER", "PROCEDURE", "FUNCTION", "EVENT", "SEQUENCE", "PACKAGE", "TYPE",
			"USER", "ROLE", "SERVER", "TABLESPACE", "LOGFILE", "RESOURCE", "INSTANCE", "SONAME")
	})

	return object > 0 && s.tokens[object].is("DATABASE", "SCHEMA", "TABLE", "INDEX", "VIEW", "TRIGGER", "PROCEDURE", "FUNCTION",
		"SEQUENCE", "PACKAGE", "TYPE") && !slices.ContainsFunc(s.tokens, func(t token) bool { return t.is("SONAME") })
}

// Qualifies reports whether the statement can mean something in this database.
func (s Statement) Qualifies(schema string) bool {
	for i, t := range s.tokens {
		if t.kind != word && t.kind != name || !strings.EqualFold(t.value, schema) {
			continue
		}

		if i+1 < len(s.tokens) && s.tokens[i+1].is(".") || i > 0 && s.tokens[i-1].is("USE", "DATABASE", "SCHEMA", "EXISTS") {
			return true
		}
	}

	return false
}

// definer is how many tokens CREATE DEFINER = a @ b PROCEDURE has at most.
const definer = 8

// System reports whether the statement could change a database that belongs to the server itself, such as that of the
// accounts. A view on one only reads it, and nobody can change information_schema.
func (s Statement) System() bool {
	if change := s.Read(); change.Kind == CreateView {
		return slices.ContainsFunc(change.Targets, func(n Name) bool { return System(n.Schema) })
	}

	for i, t := range s.tokens {
		if t.kind != word && t.kind != name || !System(t.value) {
			continue
		}

		if i+1 < len(s.tokens) && s.tokens[i+1].is(".") || i > 0 && s.tokens[i-1].is("USE", "DATABASE", "SCHEMA", "EXISTS") {
			return true
		}
	}

	return false
}

// System reports whether a database belongs to the server itself and can be changed.
func System(schema string) bool {
	return slices.ContainsFunc([]string{"mysql", "sys", "performance_schema"}, func(own string) bool {
		return strings.EqualFold(own, schema)
	})
}
