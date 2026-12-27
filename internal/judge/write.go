package judge

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	sampleRows = 2000
	smallTable = 10000
)

// write answers for a change of rows, which keeps each row that it read locked until it commits.
func (j *Judge) write(ctx context.Context, answer *Answer, change sqltext.Change) error {
	about := &subject{
		change: change, text: answer.Statement.Text,
		before: map[sqltext.Name]*lab.Shape{}, after: map[sqltext.Name]*lab.Shape{},
	}

	all, err := j.lab.Tables(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	for _, name := range all {
		if answer.Statement.Mentions(name.Table) {
			about.targets = append(about.targets, name)
		}
	}

	if err := j.shapes(ctx, about.targets, about.before); err != nil {
		return err
	}

	if about.kept, err = j.lab.Snapshot(ctx, about.targets); err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	sample := func(ctx context.Context) error {
		for _, name := range about.targets {
			if _, err := j.lab.Fill(ctx, lab.Filling{Table: name, Rows: sampleRows, Shape: about.before[name]}); err != nil {
				return err //nolint:wrapcheck // the lab says what it did
			}
		}

		return nil
	}

	if err := j.lab.Restore(ctx, about.kept, sample); err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	reach, err := j.lab.Reach(ctx, about.text, about.targets)
	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	if err := j.lab.Restore(ctx, about.kept, nil); err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	j.spread(answer, about, reach)

	return nil
}

// spread tells which tables a write goes through as a whole.
func (j *Judge) spread(answer *Answer, about *subject, reach lab.Reach) {
	if reach.Refused != nil {
		answer.Verdict, answer.Reason = Fails, reach.Refused.Error()

		return
	}

	if !j.used(about.targets) {
		return
	}

	for name, share := range reach.Shares {
		if share*half >= 1 && !slices.Contains(j.fresh, name) {
			answer.Stopped = append(answer.Stopped, name.Table)
		}
	}

	slices.Sort(answer.Stopped)

	small, largest := j.small(about.targets)

	switch {
	case small && !reach.Triggers:
		answer.Verdict = Moment
		answer.Notes = append(answer.Notes, Note{Code: "small", Text: fmt.Sprintf("at most about %d rows, which stay locked until it commits", largest)})
	case len(answer.Stopped) > 0:
		answer.Verdict = WritesWait
		answer.Unmeasured = "because it is not known how many rows it changes in production"
		answer.Notes = append(answer.Notes, Note{
			Code: "rows",
			Text: "reads every row of " + strings.Join(answer.Stopped, " and ") + " and keeps each one locked until it commits. Do it in parts, by primary key",
		})
	case len(about.targets) == 1 && about.before[about.targets[0]].Single(answer.Statement.Finds()):
		answer.Verdict = Moment
		answer.Notes = append(answer.Notes, Note{Code: "one", Text: "finds one row by a unique key"})
	default:
		answer.Verdict = Unjudged
		answer.Reason = "it finds its rows through an index, and how many there are in production is not known"
		answer.Notes = append(answer.Notes, Note{
			Code: "explain", Text: "put EXPLAIN in front of it and run that in production: it tells how many, and changes nothing",
		})
	}
}

// small reports whether all of the tables are known to have few rows, and the most that one can have.
func (j *Judge) small(tables []sqltext.Name) (bool, int64) {
	if j.facts == nil {
		return false, 0
	}

	var most int64

	for _, name := range tables {
		if slices.Contains(j.fresh, name) {
			continue
		}

		table, known := j.facts.Tables[name.Table]
		if !known || name.Schema != j.facts.Schema || table.Rows*half > smallTable {
			return false, 0
		}

		most = max(most, table.Rows*half)
	}

	return true, most
}
