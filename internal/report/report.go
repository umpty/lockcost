// Package report writes the answers for people and for programs.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/umpty/lockcost/internal/judge"
	"github.com/umpty/lockcost/internal/source"
)

// Report is everything that one check found out.
type Report struct {
	// Server and Version are what the statements ran on.
	Server  string
	Version string
	// Production is the version of production, empty when it was not asked.
	Production string
	// Oldest is how long a transaction was open in production when it was asked.
	Oldest  time.Duration
	Limit   time.Duration
	Answers []judge.Answer
	// Unread are the lines of the migration that are no SQL and not known otherwise.
	Unread []source.Line
}

// Findings counts the statements that lock for longer than the limit or fail.
func (r *Report) Findings() int {
	count := 0

	for i := range r.Answers {
		if r.Answers[i].Finding(r.Limit) {
			count++
		}
	}

	return count
}

// Open counts what was not judged.
func (r *Report) Open() int {
	count := len(r.Unread)

	for i := range r.Answers {
		if r.Answers[i].Verdict == judge.Unjudged {
			count++
		}
	}

	return count
}

type document struct {
	Lockcost   int             `json:"lockcost"`
	Server     server          `json:"server"`
	Production *production     `json:"production"`
	Statements []statement     `json:"statements"`
	Unread     []unread        `json:"unread"`
	Findings   int             `json:"findings"`
	NotJudged  int             `json:"not_judged"`
	Limit      json.RawMessage `json:"limit_seconds"`
}

type server struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type production struct {
	Version string  `json:"version"`
	Oldest  float64 `json:"oldest_transaction_seconds"`
}

type unread struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

type statement struct {
	Line       int           `json:"line"`
	SQL        string        `json:"sql"`
	Verdict    judge.Verdict `json:"verdict"`
	Finding    bool          `json:"finding"`
	Stopped    []string      `json:"stopped"`
	Algorithm  string        `json:"algorithm"`
	Lock       string        `json:"lock"`
	Rewrites   bool          `json:"rewrites"`
	Why        string        `json:"why"`
	Waits      []wait        `json:"waits"`
	Seconds    *seconds      `json:"seconds"`
	Measured   []measured    `json:"measured"`
	Unmeasured string        `json:"unmeasured"`
	Disk       int64         `json:"disk_bytes"`
	Reason     string        `json:"reason"`
	Notes      []note        `json:"notes"`
	Guard      string        `json:"guard"`
}

type wait struct {
	Table      string `json:"table"`
	WritesOnly bool   `json:"writes_only"`
}

type seconds struct {
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

type measured struct {
	Rows    int64   `json:"rows"`
	Bytes   int64   `json:"bytes"`
	Seconds float64 `json:"seconds"`
}

type note struct {
	Code string `json:"code"`
	Text string `json:"text"`
	SQL  string `json:"sql"`
}

// JSON writes one document.
func (r *Report) JSON(out io.Writer) error {
	limit, err := json.Marshal(r.Limit.Seconds())
	if err != nil {
		return fmt.Errorf("write the report: %w", err)
	}

	written := document{
		Lockcost: 1, Server: server{Name: r.Server, Version: r.Version}, Statements: []statement{}, Unread: []unread{},
		Findings: r.Findings(), NotJudged: r.Open(), Limit: limit,
	}

	if r.Production != "" {
		written.Production = &production{Version: r.Production, Oldest: r.Oldest.Seconds()}
	}

	for _, line := range r.Unread {
		written.Unread = append(written.Unread, unread(line))
	}

	for i := range r.Answers {
		written.Statements = append(written.Statements, r.statement(&r.Answers[i]))
	}

	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")

	if err := encoder.Encode(written); err != nil {
		return fmt.Errorf("write the report: %w", err)
	}

	return nil
}

func (r *Report) statement(answer *judge.Answer) statement {
	written := statement{
		Line: answer.Statement.Line, SQL: answer.Statement.OneLine(), Verdict: answer.Verdict, Finding: answer.Finding(r.Limit),
		Stopped: append([]string{}, answer.Stopped...), Algorithm: answer.Algorithm, Lock: answer.Lock, Rewrites: answer.Rewrites, Why: answer.Why,
		Waits: []wait{}, Measured: []measured{}, Unmeasured: answer.Unmeasured, Disk: answer.Disk, Reason: answer.Reason, Notes: []note{},
		Guard: guard(answer),
	}

	for _, one := range answer.Waits {
		written.Waits = append(written.Waits, wait{Table: one.Table.Table, WritesOnly: one.Writes})
	}

	if answer.Time != nil {
		written.Seconds = &seconds{Low: answer.Time.Low.Seconds(), High: answer.Time.High.Seconds()}
	}

	for _, one := range answer.Measured {
		written.Measured = append(written.Measured, measured{Rows: one.Rows, Bytes: one.Bytes, Seconds: one.Took.Seconds()})
	}

	for _, one := range answer.Notes {
		written.Notes = append(written.Notes, note(one))
	}

	return written
}

// Visible writes characters that a terminal does not show, or obeys, as their number.
func Visible(text string) string {
	var visible strings.Builder

	for _, letter := range text {
		if unicode.IsPrint(letter) {
			visible.WriteRune(letter)
		} else {
			fmt.Fprintf(&visible, "\\u{%x}", letter)
		}
	}

	return visible.String()
}
