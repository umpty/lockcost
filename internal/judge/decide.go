package judge

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/umpty/lockcost/internal/facts"
	"github.com/umpty/lockcost/internal/sqltext"
)

// plan says how large the tables are made for a measurement.
type plan struct {
	table sqltext.Name
	real  facts.Table
	known bool
	// rowBytes is the size of a row without the indexes, or 0.
	rowBytes int64
	// ratio is how many times larger the table is in production than the memory for it.
	ratio float64
	rows  []int64
}

func (j *Judge) plan(about *subject) plan {
	var chosen plan

	for _, target := range about.targets {
		if about.before[target] == nil || slices.Contains(j.fresh, target) {
			continue
		}

		candidate := plan{table: target}
		if j.facts != nil {
			candidate.real, candidate.known = j.facts.Tables[target.Table]
			candidate.known = candidate.known && target.Schema == j.facts.Schema
		}

		if chosen.table.Table == "" || candidate.real.Bytes() > chosen.real.Bytes() {
			chosen = candidate
		}
	}

	if chosen.table.Table == "" {
		return chosen
	}

	row := int64(assumedRow)
	if chosen.known && chosen.real.Rows > 0 {
		row = max(1, chosen.real.Bytes()/chosen.real.Rows)
		chosen.rowBytes = chosen.real.Data / chosen.real.Rows
	}

	if buffer := j.buffer(); buffer > 0 {
		chosen.ratio = float64(chosen.real.Bytes()) / float64(buffer)
	}

	large := int64(largeBytes)
	if chosen.ratio > largeBytes/leastBuffer {
		large = largerBytes
	}

	chosen.rows = []int64{min(mostRows/half, smallBytes/row), min(mostRows, large/row)}
	if chosen.known && chosen.real.Rows < chosen.rows[1] {
		chosen.rows = []int64{max(1, chosen.real.Rows/(largeBytes/smallBytes)), max(1, chosen.real.Rows)}
	}

	return chosen
}

func (j *Judge) buffer() int64 {
	if j.facts == nil {
		return 0
	}

	return j.facts.Buffer()
}

// decide turns what the server said and what was seen into a verdict. Where the two differ the worse one counts.
func decide(answer *Answer, said word, seen sight) {
	last := seen.last()
	answer.Algorithm, answer.Lock, answer.Why = said.clauses.Algorithm, said.clauses.Lock, said.why
	answer.Rewrites = last.Copied > 0 || last.Rebuilt && said.known
	answer.Guard = said.guard

	if !said.known && last.Copied > 0 {
		answer.Algorithm = byCopy
	}

	for i, run := range seen.runs {
		answer.Measured = append(answer.Measured, Measurement{Rows: seen.rows[i], Bytes: seen.bytes[i], Took: run.Took})
	}

	target := answer.Statement.Read().Targets
	heavy := answer.Rewrites || seen.grows() || len(seen.runs) == 0 && said.clauses.Algorithm != instant

	writes, reads := stopped(last, false), stopped(last, true)

	if said.clauses.Lock == shared || said.clauses.Lock == exclusive {
		writes = add(writes, target[0].Table)
	}

	if said.clauses.Lock == exclusive {
		reads = add(reads, target[0].Table)
	}

	switch {
	case !said.known && len(seen.runs) == 0:
		answer.Verdict = Unjudged
		answer.Reason = "the server has no way to ask how it does this, and it was not seen on rows"

		if quick(answer.Statement.Read().Kind) {
			answer.Verdict, answer.Reason = Moment, ""
		}
	case !heavy:
		answer.Verdict = Moment
	case len(reads) > 0:
		answer.Verdict, answer.Stopped = AllWait, reads
	case len(writes) > 0:
		answer.Verdict, answer.Stopped = WritesWait, writes
	case !said.known && last.Took < tellable:
		answer.Verdict, answer.Stopped = AllWait, add(nil, target[0].Table)
	default:
		answer.Verdict = Online
	}
}

func add(tables []string, table string) []string {
	if slices.Contains(tables, table) {
		return tables
	}

	return append(tables, table)
}

// quick tells which kinds only change names or definitions, and are done when they have their lock.
func quick(kind sqltext.Kind) bool {
	return slices.Contains([]sqltext.Kind{
		sqltext.RenameTable, sqltext.CreateTrigger, sqltext.DropTrigger, sqltext.CreateView, sqltext.DropView, sqltext.CreateTable,
	}, kind)
}

// estimate carries the measurement over to the size of the table in production.
func (j *Judge) estimate(answer *Answer, about *subject, seen sight) {
	if answer.Verdict == Moment || answer.Verdict == Unjudged || len(seen.runs) == 0 {
		return
	}

	plan := j.plan(about)
	if !plan.known {
		answer.Unmeasured = "because the size of " + plan.table.Table + " in production is not known without --facts"

		return
	}

	made, bytes := seen.rows[len(seen.rows)-1], seen.bytes[len(seen.bytes)-1]
	byRows := float64(plan.real.Rows) / float64(max(made, 1))
	bySize := float64(plan.real.Bytes()) / float64(max(bytes, 1))

	small, large := max(1, min(byRows, bySize)), max(1, byRows, bySize)
	took := seen.last().Took.Seconds()

	busy := took * highEnd * large * math.Pow(large, growth(seen))
	disk := max(float64(seen.operations)*large/DiskOperations, float64(seen.moved)*large/DiskBytes)

	if answer.Rewrites {
		// The old table is read, the new one is written to its place, to the doublewrite buffer and to the log.
		const written = 3

		disk = max(disk, float64(plan.real.Data+written*plan.real.Bytes())/DiskBytes)
		answer.Disk = plan.real.Bytes()
	} else {
		disk = max(disk, float64(plan.real.Data)/DiskBytes)
		answer.Disk = int64(float64(max(seen.grown, 0)) * large)
	}

	answer.Time = &Range{Low: span(took * lowEnd * small), High: span(busy + disk)}
}

func span(seconds float64) time.Duration {
	return time.Duration(min(seconds, math.MaxInt64/float64(time.Second)/half) * float64(time.Second))
}

// note adds what has to be known besides the lock and the time.
func (j *Judge) note(answer *Answer, about *subject, seen sight) {
	works := answer.Verdict == Online || answer.Verdict == WritesWait || answer.Verdict == AllWait

	if works && answer.Lock == none && (answer.Algorithm == inplace || answer.Algorithm == nocopy) {
		answer.Notes = append(answer.Notes, Note{
			Code: "log",
			Text: "fails with error 1799 when others change more than " + j.logSize() + " in the meantime (innodb_online_alter_log_max_size)",
		})
	}

	if works && (j.facts == nil || j.facts.Logged() || j.facts.Replicas > 0) {
		answer.Notes = append(answer.Notes, Note{
			Code: "replicas", Text: "replicas start it when it is done here, and fall behind by as long as it takes",
		})
	}

	for _, target := range about.targets {
		if before, after := about.before[target], about.after[target]; before != nil && after != nil {
			for _, refusal := range before.Refusals(after, target) {
				answer.Notes = append(answer.Notes, Note(refusal))
			}
		}
	}
}

func (j *Judge) logSize() string {
	if j.facts == nil || j.facts.Settings["innodb_online_alter_log_max_size"] == "" {
		return "128 MB, or what the server is set to,"
	}

	return Bytes(j.facts.LogSize())
}

// Bytes writes a size for people.
func Bytes(size int64) string {
	const step = 1024

	value := float64(size)

	for _, unit := range []string{"bytes", "KB", "MB", "GB"} {
		if value < step {
			return strings.TrimSuffix(fmt.Sprintf("%.1f", value), ".0") + " " + unit
		}

		value /= step
	}

	return strings.TrimSuffix(fmt.Sprintf("%.1f", value), ".0") + " TB"
}
