package sqltext

import (
	"slices"
	"strings"
	"unicode"
)

// OneLine writes the statement on one line, without comments. Values in it are left out, unless
// the statement is about the definition of a table.
func (s Statement) OneLine() string {
	var masked []kind
	if slices.Contains([]Kind{Write, Insert, Unknown, Session}, s.Read().Kind) {
		masked = append(masked, text)
	}

	line, _ := s.line(masked...)

	return line
}

// Hide leaves the values that OneLine leaves out of a message about the statement. A server cuts long ones off.
func (s Statement) Hide(message string) string {
	const cut = 16

	if s.Read().Kind != Write {
		return message
	}

	for _, t := range s.tokens {
		if t.kind != text || t.value == "" {
			continue
		}

		message = strings.ReplaceAll(message, t.value, "...")

		if len(t.value) <= cut {
			continue
		}

		if at := strings.Index(message, t.value[:cut]); at >= 0 {
			message = message[:at] + "..."
		}
	}

	return message
}

// Runnable writes the statement on one line that does the same. It returns false when that cannot be done.
func (s Statement) Runnable() (string, bool) {
	return s.line()
}

func (s Statement) line(masked ...kind) (string, bool) {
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

		if slices.Contains(masked, t.kind) {
			written = "'...'"
		}

		line.WriteString(written)
	}

	return line.String(), same
}

// Dialect returns how the statement was read.
func (s Statement) Dialect() Dialect { return s.dialect }
