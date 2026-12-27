package sqltext

import (
	"slices"
	"strings"
	"unicode"
)

// OneLine writes the statement on one line, without comments. Values in it are left out, unless
// the statement is about the definition of a table.
func (s Statement) OneLine() string {
	line, _ := s.line(slices.Contains([]Kind{Write, Insert, Unknown, Session}, s.Read().Kind))

	return line
}

// Runnable writes the statement on one line that does the same. It returns false when that cannot be done.
func (s Statement) Runnable() (string, bool) {
	return s.line(false)
}

func (s Statement) line(masked bool) (string, bool) {
	var line strings.Builder

	same := true

	for i, t := range s.tokens {
		if i > 0 && t.start > s.tokens[i-1].end {
			line.WriteByte(' ')
		}

		same = same && t.comment < 0

		written := s.Text[t.start:t.end]
		if strings.ContainsFunc(written, func(letter rune) bool { return !unicode.IsPrint(letter) }) {
			same = false
		}

		if masked && t.kind == text {
			written = "'...'"
		}

		line.WriteString(written)
	}

	return line.String(), same
}

// Dialect returns how the statement was read.
func (s Statement) Dialect() Dialect { return s.dialect }
