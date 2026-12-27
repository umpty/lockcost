package sqltext

import (
	"fmt"
	"strings"
)

// Statement is one statement of a migration as it was written.
type Statement struct {
	Text    string
	Line    int
	tokens  []token
	dialect Dialect
}

// Split cuts a script into statements the way the client of the server does, DELIMITER included.
func Split(script string, dialect Dialect) ([]Statement, error) {
	lexer := scanner{source: script, delimiter: ";", dialect: dialect, opened: -1}

	var statements []Statement

	for lexer.at < len(script) {
		tokens, err := lexer.statement()
		if err != nil {
			return statements, fmt.Errorf("line %d: %w", line(script, lexer.at), err)
		}

		if len(tokens) > 0 {
			start, end := tokens[0].start, tokens[len(tokens)-1].end
			if tokens[0].comment >= 0 {
				start = tokens[0].comment
			}

			if tokens[len(tokens)-1].comment >= 0 && lexer.opened < 0 {
				end = lexer.closed
			}

			statements = append(statements, whole(script[start:end], line(script, start), shift(tokens, start), dialect))
		}

		lexer.at += len(lexer.delimiter)
	}

	return statements, nil
}

// One reads text that is a single statement, whatever delimiters are inside.
func One(source string, at int, dialect Dialect) (Statement, error) {
	source = strings.TrimSpace(source)
	source = strings.TrimSpace(strings.TrimSuffix(source, ";"))
	lexer := scanner{source: source, delimiter: "\x00", dialect: dialect, opened: -1}

	tokens, err := lexer.statement()
	if err != nil {
		return Statement{Text: source, Line: at}, fmt.Errorf("line %d: %w", at, err)
	}

	return whole(source, at, tokens, dialect), nil
}

func whole(source string, at int, tokens []token, dialect Dialect) Statement {
	return Statement{Text: source, Line: at, tokens: tokens, dialect: dialect}
}

func (l *scanner) statement() ([]token, error) {
	var tokens []token

	for {
		read, found, err := l.next()
		if err != nil {
			return nil, err
		}

		if !found {
			return tokens, nil
		}

		if len(tokens) == 0 && read.is("DELIMITER") {
			l.delimit()

			return nil, nil
		}

		tokens = append(tokens, read)
	}
}

// delimit takes the rest of the line as the new delimiter.
func (l *scanner) delimit() {
	rest, _, _ := strings.Cut(l.source[l.at:], "\n")
	l.at += len(rest)

	if fields := strings.Fields(rest); len(fields) > 0 {
		l.delimiter = fields[0]
	}

	l.at -= len(l.delimiter)
}

func shift(tokens []token, by int) []token {
	for i := range tokens {
		tokens[i].start -= by
		tokens[i].end -= by
		tokens[i].comment = max(tokens[i].comment-by, -1)
	}

	return tokens
}

func line(script string, at int) int {
	return strings.Count(script[:min(at, len(script))], "\n") + 1
}
