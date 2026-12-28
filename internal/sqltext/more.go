package sqltext

import (
	"slices"
	"strings"
)

// Rename gives a table another name.
type Rename struct {
	From Name
	To   Name
}

// Query returns the query that fills a new table, or false when there is none that can be told apart.
func (s Statement) Query() (string, bool) {
	reader := cursor{tokens: s.tokens}
	if s.Read().Kind != CreateTable {
		return "", false
	}

	reader.at = reader.query()
	if reader.at >= len(s.tokens) {
		return "", false
	}

	return s.Text[s.tokens[reader.at].start:s.tokens[len(s.tokens)-1].end], true
}

// query returns where the query of CREATE TABLE starts, or the number of tokens.
func (r *cursor) query() int {
	reader := cursor{tokens: r.tokens}
	for reader.at = r.at; reader.at < len(r.tokens); reader.at++ {
		here, next := reader.peek(0), reader.peek(1)
		if here.is("WITH") && next.is("SYSTEM") {
			continue
		}

		if !here.is("SELECT", "WITH") && (!here.is("TABLE") || reader.at < len("ab") || !reader.behindDefinition()) {
			continue
		}

		start := reader.at
		for start > 0 && r.tokens[start-1].is("(") {
			start--
		}

		return start
	}

	return len(r.tokens)
}

// behindDefinition tells the TABLE of a query from the one of CREATE TABLE.
func (r *cursor) behindDefinition() bool {
	return !r.tokens[r.at-1].is("CREATE", "REPLACE", "TEMPORARY")
}

// Patient returns the statement without its own limit on waiting. On the scratch server only lockcost holds the tables.
func (s Statement) Patient() string {
	var text strings.Builder

	at := 0

	for _, wait := range s.waits() {
		text.WriteString(strings.TrimRight(s.Text[at:s.tokens[wait[0]].start], " "))
		at = s.tokens[wait[1]].end
	}

	text.WriteString(s.Text[at:])

	return text.String()
}

// waits finds WAIT n and NOWAIT of MariaDB, as the first and the last token.
func (s Statement) waits() [][2]int {
	kind := s.Read().Kind
	if !s.dialect.MariaDB || !slices.Contains([]Kind{AlterTable, CreateIndex, DropIndex, DropTable, RenameTable, Truncate, Optimize}, kind) {
		return nil
	}

	var found [][2]int

	reader := cursor{tokens: s.tokens}
	for ; reader.at < len(s.tokens); reader.at++ {
		// Between the clauses of ALTER TABLE it can only be the name of a column.
		if kind == AlterTable && reader.at >= reader.first() || reader.depth() > 0 || reader.at == 0 {
			continue
		}

		if length := reader.limit(); length > 0 {
			found = append(found, [2]int{reader.at, reader.at + length - 1})
		}
	}

	return found
}

// limit returns how many tokens a limit on waiting has here, or 0.
func (r *cursor) limit() int {
	const alone, counted = 1, 2

	if r.peek(0).is("NOWAIT") {
		return alone
	}

	if r.peek(0).is("WAIT") && r.peek(1).constant() {
		return counted
	}

	return 0
}

// RenamedColumns returns the old name of each column that an ALTER TABLE renames, by its new name in small letters.
func (s Statement) RenamedColumns() map[string]string {
	renamed := map[string]string{}
	if s.Read().Kind != AlterTable {
		return renamed
	}

	reader := cursor{tokens: s.tokens}
	for reader.at = reader.first(); reader.at < len(s.tokens); reader.at++ {
		if reader.depth() > 0 || !reader.starts() {
			continue
		}

		if from, to := reader.renamed(); !strings.EqualFold(from, to) {
			renamed[strings.ToLower(to)] = from
		}
	}

	return renamed
}

// renamed reads the two names of a column that gets another one here, or nothing.
func (r *cursor) renamed() (from, to string) {
	if !r.peek(0).is("CHANGE") && (!r.peek(0).is("RENAME") || !r.peek(1).is("COLUMN")) {
		return "", ""
	}

	r.at++
	r.take("COLUMN")
	r.ifExists()

	from = r.peek(0).value
	r.at++
	r.take("TO")

	return from, r.peek(0).value
}

// Writes tells what a statement does to rows. It says rather too much than too little.
func (s Statement) Writes() (inserts, updates, deletes bool) {
	for i, t := range s.tokens {
		called := i+1 < len(s.tokens) && s.tokens[i+1].is("(")

		inserts = inserts || t.is("INSERT", "REPLACE") && !called
		updates = updates || t.is("UPDATE")
		deletes = deletes || t.is("DELETE") || t.is("REPLACE") && !called
	}

	return inserts, updates, deletes
}

// Away reports whether a table would live on another server, which a scratch server must never reach.
func (s Statement) Away() bool {
	for i, t := range s.tokens {
		if !t.is("ENGINE") || i+1 >= len(s.tokens) {
			continue
		}

		value := s.tokens[i+1]
		if value.is("=") && i+2 < len(s.tokens) {
			value = s.tokens[i+2]
		}

		if slices.ContainsFunc([]string{"FEDERATED", "FEDERATEDX", "CONNECT", "SPIDER", "S3", "MROONGA"}, func(engine string) bool {
			return strings.EqualFold(engine, value.value)
		}) {
			return true
		}
	}

	return false
}

// Alters reports whether a statement that was not understood can leave other tables behind than there were.
func (s Statement) Alters() bool {
	return s.tokens[0].is("CREATE", "ALTER", "DROP", "LOAD", "RENAME", "TRUNCATE") && !slices.ContainsFunc(s.tokens[:min(len(s.tokens), definer)],
		func(t token) bool { return t.is("USER", "ROLE", "SERVER", "PREPARE") })
}

// Blinds reports whether a statement that was not understood can change anything, so that nothing behind it can be judged.
func (s Statement) Blinds() bool {
	if s.Read().Kind != Unknown || s.tokens[0].is("CREATE", "ALTER", "DROP", "RENAME", "TRUNCATE") {
		return false
	}

	reader := cursor{tokens: s.tokens}

	switch {
	case reader.take("FLUSH"):
		return reader.has("LOCK", "EXPORT")
	case reader.take("ANALYZE"):
		return !reader.peek(0).is("TABLE", "TABLES", "LOCAL", "NO_WRITE_TO_BINLOG")
	default:
		return !reader.take("GRANT", "REVOKE", "CHECK", "CHECKSUM", "DEALLOCATE", "KILL", "HELP", "UNLOCK", "SELECT", "SHOW", "DESCRIBE", "DESC", "EXPLAIN")
	}
}

// Locks and Unlocks report whether a statement keeps whole tables from others until it is told to stop.
func (s Statement) Locks() bool {
	return s.tokens[0].is("LOCK") || s.tokens[0].is("FLUSH") && slices.ContainsFunc(s.tokens, func(t token) bool { return t.is("LOCK", "EXPORT") })
}

// Unlocks is the end of what Locks reports.
func (s Statement) Unlocks() bool { return s.tokens[0].is("UNLOCK") }

// Schedules reports whether a statement makes the server do something by itself later.
func (s Statement) Schedules() bool {
	return s.tokens[0].is("CREATE", "ALTER") && slices.ContainsFunc(s.tokens[:min(len(s.tokens), definer)], func(t token) bool { return t.is("EVENT") })
}

// Queries reports whether a statement is a query, which can call a function that does more than read.
func (s Statement) Queries() bool { return s.tokens[0].is("SELECT", "WITH", "DO") }

// Calls returns the procedures that a statement or the body of a trigger calls.
func (s Statement) Calls() []string {
	var names []string

	for i, t := range s.tokens {
		if t.is("CALL") {
			reader := cursor{tokens: s.tokens, at: i + 1}
			for _, called := range reader.names(1) {
				names = append(names, called.Table)
			}
		}
	}

	return names
}

// Composes reports whether a body runs statements that it puts together itself, so that nobody can tell what they reach.
func (s Statement) Composes() bool {
	return slices.ContainsFunc(s.tokens, func(t token) bool { return t.is("PREPARE", "EXECUTE") })
}

// Dropped returns what a statement removes when it removes a procedure or a function, with the word for it.
func (s Statement) Dropped() (word string, routine Name, drops bool) {
	if change := s.Read(); change.Kind == Routine && s.tokens[0].is("DROP") {
		return strings.ToUpper(s.tokens[1].value), change.Targets[0], true
	}

	return "", Name{}, false
}

// Creates returns the names that a statement that was not understood gives to what it makes.
func (s Statement) Creates() []string {
	var names []string

	for i, t := range s.tokens {
		if t.is("TABLE", "VIEW") {
			reader := cursor{tokens: s.tokens, at: i + 1}
			reader.ifExists()

			for _, made := range reader.names(1) {
				names = append(names, made.Table)
			}
		}
	}

	return names
}

// Rereads reports whether a statement names a table more than once, such as an INSERT that copies a table into itself.
func (s Statement) Rereads(table string) bool {
	times := 0

	for i, t := range s.tokens {
		if (t.kind == word || t.kind == name) && strings.EqualFold(t.value, table) && (i+1 >= len(s.tokens) || !s.tokens[i+1].is(".")) {
			times++
		}
	}

	return times > 1
}

// Prefix returns the part of an INSERT before its values, which decides whether the server takes it.
func (s Statement) Prefix() string {
	at := slices.IndexFunc(s.tokens, func(t token) bool { return t.is("VALUES", "VALUE", "SET") })
	if at < 0 {
		return s.Text
	}

	return s.Text[:s.tokens[at].start]
}
