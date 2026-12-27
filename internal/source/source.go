// Package source finds the SQL in what a migration tool prints.
package source

import (
	"fmt"
	"io"

	"github.com/umpty/lockcost/internal/sqltext"
)

// Line is a line that could not be read as SQL.
type Line struct {
	Line int
	Text string
}

// Read returns the statements of a migration.
func Read(text string, dialect sqltext.Dialect) ([]sqltext.Statement, []Line, error) {
	statements, err := sqltext.Split(text, dialect)
	if err != nil {
		return nil, nil, fmt.Errorf("read the migration: %w", err)
	}

	return statements, nil, nil
}

var _ io.Reader
