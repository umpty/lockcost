package report

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/umpty/lockcost/internal/judge"
	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	label     = 11
	longest   = 110
	oldEnough = 10 * time.Second
	minute    = 60
	patience  = 90
	hours     = 48
	day       = 24
	group     = 3
)

type printer struct {
	out   strings.Builder
	color bool
}

func (p *printer) paint(code, text string) string {
	if !p.color {
		return text
	}

	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (p *printer) row(name, text string) {
	if text != "" {
		fmt.Fprintf(&p.out, "   %-*s%s\n", label, name, Visible(text))
	}
}

// Text writes the report for people.
func (r *Report) Text(out io.Writer, color bool) error {
	printer := &printer{color: color}
	printer.head(r)

	for i := range r.Answers {
		printer.answer(i+1, &r.Answers[i], r.Limit)
	}

	printer.foot(r)

	if _, err := io.WriteString(out, printer.out.String()); err != nil {
		return fmt.Errorf("write the report: %w", err)
	}

	return nil
}

func (p *printer) head(r *Report) {
	name := "MySQL "
	if strings.Contains(r.Version, "MariaDB") {
		name = "MariaDB "
	}

	version, _, _ := strings.Cut(r.Version, "-")
	fmt.Fprintf(&p.out, "%s%s on %s", name, Visible(version), Visible(r.Server))

	if r.Production == "" {
		p.out.WriteString(". Production was not asked: its version, sizes and settings are not known\n")
	} else {
		there, _, _ := strings.Cut(strings.TrimPrefix(r.Production, "5.5.5-"), "-")
		if there == version {
			p.out.WriteString(", the version of production\n")
		} else {
			p.out.WriteString(". Production has " + Visible(there) + "\n")
		}
	}

	if len(r.Different) > 0 {
		fmt.Fprintf(&p.out, "%s %s\n", p.paint("33", "OTHER SETTINGS"), Visible(strings.Join(r.Different, ", ")))
	}
}

func (p *printer) answer(number int, answer *judge.Answer, limit time.Duration) {
	fmt.Fprintf(&p.out, "\n%s  %s  %s\n", p.paint("1", strconv.Itoa(number)), p.paint("1", cut(Visible(answer.Statement.OneLine()))),
		p.paint("2", "line "+strconv.Itoa(answer.Statement.Line)))

	word, code, text := headline(answer, limit)
	fmt.Fprintf(&p.out, "   %s%s\n", p.paint(code, fmt.Sprintf("%-*s", label, word)), Visible(text))

	if answer.Time != nil {
		p.row("time", between(*answer.Time)+size(answer))
	} else if answer.Unmeasured != "" {
		p.row("time", "not known, "+answer.Unmeasured+size(answer))
	}

	if answer.Verdict != judge.Moment || answer.Why == "" {
		p.row("because", answer.Why)
	}

	p.row("waits for", waits(answer))

	if answer.Disk > 0 {
		p.row("needs", judge.Bytes(answer.Disk)+" of free disk until it is done")
	}

	for _, note := range answer.Notes {
		p.row("note", note.Text)
		p.row("", note.SQL)
	}

	p.row("run as", guard(answer))
}

func cut(text string) string {
	letters := []rune(text)
	if len(letters) <= longest {
		return text
	}

	return string(letters[:longest-len("...")]) + "..."
}

func headline(answer *judge.Answer, limit time.Duration) (word, code, text string) {
	const good, bad, unsure = "32", "1;31", "33"

	how, stopped := manner(answer), strings.Join(answer.Stopped, " and ")

	switch answer.Verdict {
	case judge.Free:
		return "ok", good, "locks no table that was there before"
	case judge.Moment:
		return "ok", good, "done in a moment" + how
	case judge.Online:
		return "ok", good, "takes long, and reads and writes go on" + how
	case judge.Fails:
		return "FAILS", bad, answer.Reason
	case judge.Unjudged:
		return "NOT KNOWN", unsure, answer.Reason
	case judge.WritesWait:
		text = "writes to " + stopped + " stand still, reads go on" + how
	case judge.AllWait:
		text = allWait(answer, stopped, how)
	}

	if !answer.Finding(limit) {
		return "ok", good, "short: " + text
	}

	return "LOCKS", bad, text
}

// allWait says that reads stand still, or that they may when the answer says that it did not see it.
func allWait(answer *judge.Answer, stopped, how string) string {
	if slices.ContainsFunc(answer.Notes, func(n judge.Note) bool { return n.Code == "lockup" || n.Code == "unmeasured-reads" }) {
		return "writes to " + stopped + " stand still, reads may too" + how
	}

	return "reads and writes of " + stopped + " stand still" + how
}

// manner tells between brackets how the server does it.
func manner(answer *judge.Answer) string {
	how := answer.Algorithm
	if answer.Rewrites {
		how = strings.TrimPrefix(how+", ", ", ") + "the table is written anew"
	}

	if how == "" {
		return ""
	}

	return " (" + how + ")"
}

func size(answer *judge.Answer) string {
	if len(answer.Measured) == 0 {
		return ""
	}

	last := answer.Measured[len(answer.Measured)-1]

	return fmt.Sprintf(" (here %s for %s rows, %s)", span(last.Took), thousands(last.Rows), judge.Bytes(last.Bytes))
}

func between(took judge.Range) string {
	low, high := span(took.Low), span(took.High)
	if low == high {
		return low
	}

	return low + " to " + high
}

// span writes a time in the unit that people would use for it.
func span(length time.Duration) string {
	seconds := length.Seconds()

	switch {
	case seconds < 1:
		return "less than 1 s"
	case seconds < patience:
		return fmt.Sprintf("%.0f s", seconds)
	case seconds < patience*minute:
		return fmt.Sprintf("%.0f min", seconds/minute)
	case seconds < hours*minute*minute:
		return fmt.Sprintf("%.0f hours", seconds/minute/minute)
	default:
		return fmt.Sprintf("%.0f days", seconds/minute/minute/day)
	}
}

func thousands(number int64) string {
	digits := strconv.FormatInt(number, 10)

	for at := len(digits) - group; at > 0; at -= group {
		digits = digits[:at] + "," + digits[at:]
	}

	return digits
}

func waits(answer *judge.Answer) string {
	var users, writers []string

	for _, wait := range answer.Waits {
		if wait.Writes {
			writers = append(writers, wait.Table.Table)
		} else {
			users = append(users, wait.Table.Table)
		}
	}

	slices.Sort(users)
	slices.Sort(writers)

	var parts []string
	if len(users) > 0 {
		parts = append(parts, "each open transaction that used "+strings.Join(users, " or "))
	}

	if len(writers) > 0 {
		parts = append(parts, "each open transaction that wrote "+strings.Join(writers, " or "))
	}

	return strings.Join(parts, ", and ")
}

// guard returns the statement to run instead, on one line, or the words to add to it.
func guard(answer *judge.Answer) string {
	if answer.Guard == "" || answer.Finding(0) {
		return ""
	}

	guarded, err := sqltext.One(answer.Guard, 1, answer.Statement.Dialect())
	if err != nil {
		return ""
	}

	line, can := guarded.Runnable()
	if !can {
		return ""
	}

	return line
}

func (p *printer) foot(r *Report) {
	p.out.WriteString("\n")

	waiting := slices.ContainsFunc(r.Answers, func(a judge.Answer) bool { return len(a.Waits) > 0 })
	if waiting {
		p.out.WriteString("A statement that waits keeps every later query on those tables waiting too. " +
			"Give up in time: SET SESSION lock_wait_timeout = 5\n")
	}

	if waiting && r.Oldest >= oldEnough {
		fmt.Fprintf(&p.out, "A transaction was open for %s when production was asked\n", span(r.Oldest))
	}

	fmt.Fprintf(&p.out, "%s\n", summary(r))
}

func summary(r *Report) string {
	parts := []string{count(len(r.Answers), "statement")}

	if findings := r.Findings(); findings > 0 {
		parts = append(parts, fmt.Sprintf("%d that %s", findings, plural(findings, "locks for longer than "+r.Limit.String()+" or fails", "lock for longer than "+r.Limit.String()+" or fail")))
	} else {
		parts = append(parts, "none that locks for longer than "+r.Limit.String())
	}

	if open := r.Open(); open > 0 {
		parts = append(parts, strconv.Itoa(open)+" not judged")
	}

	return strings.Join(parts, ", ")
}

func plural(number int, one, more string) string {
	if number == 1 {
		return one
	}

	return more
}

func count(number int, what string) string {
	if number == 1 {
		return "1 " + what
	}

	return strconv.Itoa(number) + " " + what + "s"
}
