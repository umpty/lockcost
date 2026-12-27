// Package sqltext cuts SQL into statements and reads what a statement changes.
package sqltext

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrOpen says that a quote or comment has no end.
var ErrOpen = errors.New("no end")

// Dialect is what decides how a server reads the same text.
type Dialect struct {
	// Version is the number of the server as in executable comments, 80413 for 8.4.13.
	Version int
	MariaDB bool
}

type kind int

const (
	word kind = iota
	name
	text
	symbol
)

type token struct {
	value string
	kind  kind
	start int
	end   int
	// comment is where the executable comment around the token starts, or -1.
	comment int
}

func (t token) is(words ...string) bool {
	if t.kind != word && t.kind != symbol {
		return false
	}

	for _, candidate := range words {
		if strings.EqualFold(t.value, candidate) {
			return true
		}
	}

	return false
}

// constant reports whether the token is a value and not the name of something.
func (t token) constant() bool {
	return t.kind == text || t.kind == word && t.value[0] >= '0' && t.value[0] <= '9'
}

const (
	shortVersion = 5
	longVersion  = 6
	mysqlOnly    = 50700
	mysqlOnlyEnd = 99999
)

type scanner struct {
	source    string
	delimiter string
	at        int
	dialect   Dialect
	opened    int
	closed    int
}

// next returns the following token. It returns false at the end of the text and at the delimiter.
func (l *scanner) next() (token, bool, error) {
	for l.at < len(l.source) {
		rest := l.source[l.at:]

		if strings.HasPrefix(rest, l.delimiter) {
			return token{}, false, nil
		}

		if skipped, err := l.skip(rest); err != nil {
			return token{}, false, err
		} else if skipped {
			continue
		}

		read, err := l.read(rest)
		read.comment = l.opened

		return read, err == nil, err
	}

	if l.opened >= 0 {
		return token{}, false, fmt.Errorf("%w to a comment", ErrOpen)
	}

	return token{}, false, nil
}

// skip moves over blanks and comments.
func (l *scanner) skip(rest string) (bool, error) {
	switch {
	case blank(rest[0]):
		l.at++
	case rest[0] == '#', strings.HasPrefix(rest, "--") && (len(rest) == len("--") || rest[2] <= ' '):
		end := strings.IndexByte(rest, '\n')
		if end < 0 {
			end = len(rest) - 1
		}

		l.at += end + 1
	case l.opened >= 0 && strings.HasPrefix(rest, "*/"):
		l.opened = -1
		l.at += len("*/")
		l.closed = l.at
	case strings.HasPrefix(rest, "/*"):
		return true, l.comment(rest)
	default:
		return false, nil
	}

	return true, nil
}

// comment steps into an executable comment that the server would run, and over any other.
func (l *scanner) comment(rest string) error {
	mark := len("/*!")
	marked := strings.HasPrefix(rest, "/*!")

	if l.dialect.MariaDB && strings.HasPrefix(rest, "/*M!") {
		mark, marked = len("/*M!"), true
	}

	if marked && l.opened < 0 {
		version, digits := number(rest[mark:])
		if l.runs(version, rest[:mark]) {
			l.opened = l.at
			l.at += mark + digits

			return nil
		}
	}

	end := strings.Index(rest[2:], "*/")
	if end < 0 {
		return fmt.Errorf("%w to a comment", ErrOpen)
	}

	l.at += len("/*") + end + len("*/")

	return nil
}

func (l *scanner) runs(version int, mark string) bool {
	if l.dialect.MariaDB && mark == "/*!" && version >= mysqlOnly && version <= mysqlOnlyEnd {
		return false
	}

	return version <= l.dialect.Version
}

func number(rest string) (value, digits int) {
	for digits < len(rest) && digits < longVersion && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}

	if digits < shortVersion {
		return 0, 0
	}

	value, _ = strconv.Atoi(rest[:digits]) //nolint:errcheck // these are at most six digits

	return value, digits
}

func (l *scanner) read(rest string) (token, error) {
	start := l.at

	switch first := rest[0]; {
	case first == '\'' || first == '"':
		return l.quoted(rest, text)
	case first == '`':
		return l.quoted(rest, name)
	case wordByte(first):
		size := 1
		for size < len(rest) && wordByte(rest[size]) && !strings.HasPrefix(rest[size:], l.delimiter) {
			size++
		}

		l.at += size

		return token{value: rest[:size], kind: word, start: start, end: l.at}, nil
	default:
		l.at++

		return token{value: rest[:1], kind: symbol, start: start, end: l.at}, nil
	}
}

func (l *scanner) quoted(rest string, as kind) (token, error) {
	quote := rest[0]

	var value strings.Builder

	for at := 1; at < len(rest); at++ {
		switch {
		case rest[at] == '\\' && as == text && at+1 < len(rest):
			at++
			value.WriteByte(rest[at])
		case rest[at] == quote && at+1 < len(rest) && rest[at+1] == quote:
			at++
			value.WriteByte(quote)
		case rest[at] == quote:
			start := l.at
			l.at += at + 1

			return token{value: value.String(), kind: as, start: start, end: l.at}, nil
		default:
			value.WriteByte(rest[at])
		}
	}

	return token{}, fmt.Errorf("%w to a quote", ErrOpen)
}

func blank(char byte) bool {
	return char <= ' '
}

func wordByte(char byte) bool {
	return char == '_' || char == '$' || char == '@' || char >= utf8.RuneSelf ||
		char >= '0' && char <= '9' || char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z'
}
