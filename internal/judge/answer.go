// Package judge decides what a statement costs the sessions that use its tables.
package judge

import (
	"time"

	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

// Verdict is the short answer about one statement.
type Verdict string

// The answers that a statement can get.
const (
	// Free locks no table that was there before.
	Free Verdict = "free"
	// Moment needs its tables for itself for an instant that does not grow with them.
	Moment Verdict = "moment"
	// Online works for long while others go on reading and writing.
	Online Verdict = "online"
	// WritesWait keeps others from writing for as long as it works.
	WritesWait Verdict = "writes wait"
	// AllWait keeps others from reading and writing for as long as it works.
	AllWait Verdict = "reads and writes wait"
	// Fails is refused by the server.
	Fails Verdict = "fails"
	// Unjudged says that no answer was found.
	Unjudged Verdict = "not judged"
)

// Range is a time in production. The low end is the speed of the scratch server,
// the high end that of a disk with DiskOperations a second and DiskBytes a second.
type Range struct {
	Low  time.Duration
	High time.Duration
}

// The disk that the high end of a range is meant for: a common cloud volume without extras.
const (
	DiskOperations = 3000
	DiskBytes      = 125 << 20
)

// Measurement is one run on made-up rows.
type Measurement struct {
	Rows  int64
	Bytes int64
	Took  time.Duration
}

// Note is something to know about a statement, with SQL that finds out more where there is any.
type Note struct {
	Code string
	Text string
	SQL  string
}

// Answer is all that was found out about one statement.
type Answer struct {
	// Lockup is how long the change and edits of a parent can hold each other up, at most.
	Lockup    time.Duration
	Statement sqltext.Statement
	Verdict   Verdict
	// Stopped are the tables that others cannot use while the statement works.
	Stopped []string
	// Algorithm and Lock are what the server uses, empty when it has no word for it.
	Algorithm string
	Lock      string
	// Why holds what the server said when it was asked for something better.
	Why string
	// Rewrites says that the table is written anew.
	Rewrites bool
	// Waits are the tables whose open transactions the statement has to wait for.
	Waits []lab.Wait
	// Time is how long it takes in production, nil when that is not known.
	Time     *Range
	Measured []Measurement
	// Unmeasured says why there is no time.
	Unmeasured string
	// Disk is the space it needs until it is done, 0 when it is not known.
	Disk int64
	// Reason says why it fails or was not judged.
	Reason string
	Notes  []Note
	// Guard is the statement in a form that the server refuses when it cannot do it this way.
	Guard string
}

// Finding reports whether the statement stops others for longer than the limit, or fails.
func (a *Answer) Finding(limit time.Duration) bool {
	switch a.Verdict {
	case Fails:
		return true
	case WritesWait, AllWait:
		return a.Time == nil || a.Time.High > limit
	case Free, Moment, Online, Unjudged:
	}

	return false
}
