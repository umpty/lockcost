package sqltext

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Clauses are the algorithm and the lock that a statement asks for. Empty means not asked.
type Clauses struct {
	Algorithm string
	Lock      string
}

// String writes the clauses the way ALTER TABLE takes them.
func (c Clauses) String() string {
	return c.join(", ")
}

func (c Clauses) join(between string) string {
	var parts []string
	if c.Algorithm != "" {
		parts = append(parts, "ALGORITHM="+c.Algorithm)
	}

	if c.Lock != "" {
		parts = append(parts, "LOCK="+c.Lock)
	}

	return strings.Join(parts, between)
}

type clause struct {
	name  string
	value string
	from  int
	to    int
}

// Asked returns the clauses that are in the statement already.
func (s Statement) Asked() Clauses {
	var asked Clauses

	for _, found := range s.clauses() {
		if found.name == "ALGORITHM" {
			asked.Algorithm = found.value
		} else {
			asked.Lock = found.value
		}
	}

	return asked
}

// clauses finds ALGORITHM and LOCK outside of brackets, as positions of tokens.
func (s Statement) clauses() []clause {
	var found []clause

	depth := 0

	for i, t := range s.tokens {
		switch {
		case t.is("("):
			depth++
		case t.is(")"):
			depth--
		case depth == 0 && t.is("ALGORITHM", "LOCK"):
			value := i + 1
			if value < len(s.tokens) && s.tokens[value].is("=") {
				value++
			}

			if value < len(s.tokens) && s.tokens[value].is("DEFAULT", "INSTANT", "INPLACE", "NOCOPY", "COPY", "NONE", "SHARED", "EXCLUSIVE") {
				found = append(found, clause{
					name: strings.ToUpper(t.value), value: strings.ToUpper(s.tokens[value].value), from: i, to: value,
				})
			}
		}
	}

	return found
}

// Guard returns the statement with these clauses, so that the server refuses to do it in a worse way.
// It returns false for a statement that cannot carry them.
func (s Statement) Guard(clauses Clauses) (string, bool) {
	bare := s.without()

	switch s.Read().Kind {
	case AlterTable:
		return bare.guardAlter(clauses), true
	case CreateIndex:
		return bare.Text + " " + clauses.join(" "), true
	case DropIndex:
		reader := reader{tokens: bare.tokens}
		reader.takeAll("DROP", "INDEX")
		reader.ifExists()

		index := bare.Text[bare.tokens[2].start:reader.peek(0).end]
		on := reader.after("ON")

		if len(on) == 0 {
			return "", false
		}

		return "ALTER TABLE " + on[0].String() + " DROP INDEX " + index + ", " + clauses.String(), true
	default:
		return "", false
	}
}

func (s Statement) guardAlter(clauses Clauses) string {
	reader := reader{tokens: s.tokens}
	first := reader.first()

	if first >= len(s.tokens) {
		return s.Text + " " + clauses.String()
	}

	reader.at = first
	if reader.peek(1).is("PARTITION") && !reader.peek(0).is("REMOVE") || reader.peek(0).is("PARTITION") && !reader.peek(1).is("BY") {
		at := s.tokens[first].start

		return s.Text[:at] + clauses.String() + ", " + s.Text[at:]
	}

	for ; reader.at < len(s.tokens); reader.at++ {
		options := reader.peek(0).is("PARTITION") && reader.peek(1).is("BY") || reader.peek(0).is("REMOVE") && reader.peek(1).is("PARTITIONING")
		if !options || reader.depth() > 0 {
			continue
		}

		at := s.tokens[reader.at].start
		if reader.at == first {
			return s.Text[:at] + clauses.String() + " " + s.Text[at:]
		}

		behind := s.tokens[reader.at-1].end

		return s.Text[:behind] + ", " + clauses.String() + " " + s.Text[at:]
	}

	return s.Text + ", " + clauses.String()
}

// without returns the statement without its own clauses and without comments behind it.
func (s Statement) without() Statement {
	end := len(s.Text)
	if last := s.tokens[len(s.tokens)-1]; last.comment < 0 {
		end = last.end
	}

	var bare strings.Builder

	at := 0

	for _, own := range s.clauses() {
		from, to := s.tokens[own.from].start, s.tokens[own.to].end

		switch {
		case own.from > 0 && s.tokens[own.from-1].is(",") && s.tokens[own.from-1].start >= at:
			from = s.tokens[own.from-1].start
		case own.to+2 < len(s.tokens) && s.tokens[own.to+1].is(","):
			to = s.tokens[own.to+2].start
		}

		bare.WriteString(s.Text[at:max(at, from)])
		at = to
	}

	bare.WriteString(s.Text[at:max(at, end)])

	again, err := One(bare.String(), s.Line, s.dialect)
	if err != nil || len(again.tokens) == 0 {
		return s
	}

	return again
}

// String writes the name the way SQL takes it.
func (n Name) String() string {
	if n.Schema != "" {
		return Quote(n.Schema) + "." + Quote(n.Table)
	}

	return Quote(n.Table)
}

// Quote writes a name between backticks.
func Quote(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// FileName matches the name that InnoDB gives a table, or one of its partitions.
// Letters outside of ASCII have a code of their own that is not worked out, so any code matches them.
func (n Name) FileName() *regexp.Regexp {
	return regexp.MustCompile("^" + fileName(n.Schema) + "/" + fileName(n.Table) + `(?i:#p#.*)?$`)
}

func fileName(name string) string {
	var pattern strings.Builder

	for _, letter := range name {
		switch {
		case letter >= utf8.RuneSelf:
			pattern.WriteString("(?:@[0-9a-f]{4}|@[0-9][0-9a-zA-Z])")
		case letter == '_' || wordByte(byte(letter)) && letter != '$' && letter != '@':
			pattern.WriteRune(letter)
		default:
			fmt.Fprintf(&pattern, "@%04x", letter)
		}
	}

	return pattern.String()
}
