package judge

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/umpty/lockcost/internal/facts"
	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	pageBytes = 16 << 10
	// copies is how often a new table is written: to its place, to the doublewrite buffer and to the log.
	copies = 3
)

// sizing says how large the tables are made for a measurement.
const (
	firstNine = 90000
	keyedRows = 100000
	quarter   = 4
)

type sizing struct {
	table sqltext.Name
	real  facts.Table
	known bool
	// stale says that production has statistics that do not fit the file, which has this many bytes.
	stale bool
	file  int64
	// rowBytes is the size of a row without the indexes, or 0.
	rowBytes int64
	// ratio is how many times larger the table is in production than the memory for it.
	ratio float64
	rows  []int64
}

// largest returns the target with the most bytes in production, leaving out what the migration made itself.
func (j *Judge) largest(about *subject) *sizing {
	chosen := &sizing{}

	for _, target := range about.targets {
		if about.before[target] == nil || j.isFresh(target) && len(j.live(about.around)) == 0 {
			continue
		}

		candidate := &sizing{table: target}
		if table, known := j.facts.Table(target); known {
			candidate.known = table.Sized()
			candidate.stale = table.Stale()
			candidate.file = table.File

			if candidate.known {
				candidate.real = table
			}
		}

		if chosen.table.Table == "" || candidate.real.Bytes() > chosen.real.Bytes() {
			chosen = candidate
		}
	}

	return chosen
}

func (j *Judge) size(about *subject) *sizing {
	chosen := j.largest(about)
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

	j.keyed(about, chosen)

	return chosen
}

// keyed gives the scratch server fewer rows for a copy of a table with a key on MySQL 9. That takes memory for every row
// (about 2 KB, measured on 9.7.4 and 26.10.0), and the server has 1 GB. The numbers are carried over to the size of production.
// The two sizes stay a factor of four apart, because only the difference between them shows that a change grows with rows.
func (j *Judge) keyed(about *subject, chosen *sizing) {
	if !about.copied || j.lab.Dialect.MariaDB || j.lab.Dialect.Version < firstNine || len(about.around) == 0 || len(chosen.rows) != 2 {
		return
	}

	large := min(chosen.rows[1], keyedRows)
	chosen.rows = []int64{max(1, min(chosen.rows[0], large/quarter)), large}
}

func (j *Judge) buffer() int64 {
	if j.facts == nil {
		return 0
	}

	return j.facts.Buffer()
}

// decide turns what the server said and what was seen into a verdict. Where the two differ the worse one counts.
func (j *Judge) decide(answer *Answer, about *subject, said *word, seen *sight) {
	last, read := seen.last(), answer.Statement.Read()
	answer.Algorithm, answer.Lock, answer.Why = said.clauses.Algorithm, said.clauses.Lock, said.why
	answer.Rewrites = last.Copied > 0 || last.Rebuilt && said.known
	answer.Guard = said.guard

	if !said.known && last.Copied > 0 {
		answer.Algorithm = byCopy
	}

	for i := range seen.runs {
		answer.Measured = append(answer.Measured, Measurement{Rows: seen.rows[i], Bytes: seen.bytes[i], Took: seen.runs[i].Took})
	}

	if said.known || len(seen.runs) > 0 {
		targets := append(make([]string, 0, len(read.Others)+1), read.Targets[0].Table)
		for _, other := range read.Others {
			targets = append(targets, other.Table)
		}

		j.settled(answer, about, said, seen, targets)

		return
	}

	if quick(read.Kind) {
		answer.Verdict = Moment

		return
	}

	answer.Verdict = Unjudged
	answer.Reason = "the server has no way to ask how it does this, and it was not seen on rows"
}

// settled gives the verdict as those see it who use the tables. A table that nobody else knows yet holds up nobody.
func (j *Judge) settled(answer *Answer, about *subject, said *word, seen *sight, targets []string) {
	verdict, stopped := judged(answer, said, seen, targets)
	used := j.inUse(about, stopped)

	if len(stopped) > 0 && len(used) == 0 {
		verdict = Online

		if j.facts.Bare(j.lab.Full(answer.Statement.Read().Targets[0])) {
			verdict = Moment
		}
	}

	answer.Verdict, answer.Stopped = verdict, used
	if verdict == WritesWait || verdict == AllWait {
		j.rowsHeld(answer, about, seen.last())
		j.together(answer, about)
	}

	if !said.known && seen.last().Took < tellable && verdict == AllWait {
		answer.Notes = append(answer.Notes, Note{
			Code: "unmeasured-reads", Text: "reads may wait too: this server cannot say how it does it, and the run here was too short to see",
		})
	}
}

// rowsHeld adds the tables in use of which the server said that the statement kept rows locked, such as the parent of a table
// that is copied. Whoever changes those rows waits, and the copy waits for whoever got there first.
func (j *Judge) rowsHeld(answer *Answer, about *subject, last *lab.Run) {
	var parents []string

	for _, other := range about.all() {
		if j.isLive(other) && slices.Contains(last.Held, j.lab.Same(other)) && !slices.Contains(about.targets, other) {
			answer.Stopped, parents = add(answer.Stopped, other.Table), append(parents, other.Table)
		}
	}

	if len(parents) == 0 || !last.LockedUp {
		return
	}

	slices.Sort(parents)

	wait, asked := j.facts.LockWait()
	source := "set there"

	if !asked {
		source = "the default, it was not asked"
	}

	answer.Verdict, answer.Lockup = AllWait, time.Duration(wait)*time.Second
	answer.Notes = append(answer.Notes, Note{
		Code: "lockup",
		Text: "reads may wait too: this change and edits of " + strings.Join(parents, " and ") + " can hold each other up for as long as innodb_lock_wait_timeout, " +
			strconv.Itoa(wait) + " s (" + source + "), and then reads of " + answer.Statement.Read().Targets[0].Table + " stand still as well. " +
			"After that time one of the two fails with error 1205: this change, or the edit. " +
			"Run it when nobody edits " + strings.Join(parents, " and ") + ", or lower innodb_lock_wait_timeout in the sessions that do",
	})
}

// together adds the tables in use that stand still because a change of theirs needs one that does.
func (j *Judge) together(answer *Answer, about *subject) {
	var deletes []string

	// Only what the statement changes is locked. The others wait for that, and nobody waits for them.
	first := slices.DeleteFunc(slices.Concat(about.targets, about.added), func(n sqltext.Name) bool { return !slices.Contains(answer.Stopped, n.Table) })

	for _, name := range first {
		writers, parents := j.graph.held(j.lab.Same(name))

		for _, other := range about.all() {
			same := j.lab.Same(other)
			if !j.isLive(other) || !slices.Contains(writers, same) && !slices.Contains(parents, same) {
				continue
			}

			answer.Stopped = add(answer.Stopped, other.Table)

			if !slices.Contains(writers, same) && !slices.Contains(about.targets, other) {
				deletes = add(deletes, other.Table)
			}
		}
	}

	slices.Sort(deletes)

	if len(deletes) > 0 {
		answer.Notes = append(answer.Notes, Note{
			Code: "parents", Text: "of " + strings.Join(deletes, " and ") + " only deletes and changes of the key stand still, because rows here change with them",
		})
	}
}

// inUse leaves out the tables that nobody else knows yet.
func (j *Judge) inUse(about *subject, tables []string) []string {
	return slices.DeleteFunc(tables, func(table string) bool {
		at := slices.IndexFunc(about.all(), func(n sqltext.Name) bool { return n.Table == table })

		return at >= 0 && j.isFresh(about.all()[at])
	})
}

// judged returns the verdict on what the server explained or what was seen on rows, and the tables that others wait for.
func judged(answer *Answer, said *word, seen *sight, targets []string) (verdict Verdict, stopped []string) {
	last := seen.last()
	unseen := len(seen.runs) == 0 && said.clauses.Algorithm != instant

	if !answer.Rewrites && !seen.grows() && !unseen {
		return Moment, nil
	}

	writes, reads := waiting(said, last, targets[0])

	switch {
	case len(reads) > 0:
		return AllWait, reads
	case len(writes) > 0:
		return WritesWait, writes
	case !said.known && last.Took < tellable:
		return AllWait, targets
	default:
		return Online, nil
	}
}

// waiting lists the tables that writers and that readers wait for, by what the server says and by what was seen.
func waiting(said *word, last *lab.Run, target string) (writes, reads []string) {
	writes, reads = stopped(last, lab.Writing, said.least(lab.Writing)), stopped(last, lab.Reading, said.least(lab.Reading))

	if said.clauses.Lock == shared || said.clauses.Lock == exclusive {
		writes = add(writes, target)
	}

	if said.clauses.Lock == exclusive {
		reads = add(reads, target)
	}

	return writes, reads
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
func (j *Judge) estimate(answer *Answer, about *subject, seen *sight) {
	if answer.Verdict == Moment || answer.Verdict == Unjudged || len(seen.runs) == 0 {
		return
	}

	size := j.size(about)
	if size.stale {
		answer.Unmeasured = "because the statistics of production do not fit the file of " + size.table.Table + ", which has " + Bytes(size.file) +
			". Run ANALYZE TABLE there and ask again"

		return
	}

	if !size.known {
		answer.Unmeasured = "because the size of " + size.table.Table + " in production is not known"

		return
	}

	last := len(seen.runs) - 1
	_, large := size.scale(seen.rows[last], seen.bytes[last])

	took, operations, moved := seen.own()
	busy := took.Seconds() * highEnd * large * math.Pow(large, growth(seen))
	disk := max(float64(operations)*large/DiskOperations, float64(moved)*large/DiskBytes)

	if answer.Algorithm == "" && !answer.Rewrites {
		if seen.last().Took < tellable && span(busy+disk) < time.Second {
			answer.Verdict, answer.Stopped = Moment, nil

			return
		}
	} else {
		disk = max(disk, j.whole(answer, &size.real))
	}

	answer.Time = &Range{Low: span(seen.fastest(size) * lowEnd), High: span(busy+disk) + answer.Lockup}
	answer.Disk = size.disk(answer, float64(seen.grown)*large)
}

// disk is the space that a change needs: another copy of the table, or as much as was seen on made-up rows.
func (s *sizing) disk(answer *Answer, grown float64) int64 {
	if answer.Rewrites {
		return s.real.Bytes()
	}

	return int64(max(grown, 0))
}

// whole is how many seconds the disk needs to go through a table, and to write it anew. Without a word of the server
// and without a copy, nothing says that a statement does that.
func (j *Judge) whole(answer *Answer, table *facts.Table) float64 {
	// In production the table may not be in memory. Then it is read page by page.
	read := max(float64(table.Data)/DiskBytes, float64(table.Data)/pageBytes/DiskOperations)

	if answer.Rewrites {
		return read + copies*float64(table.Bytes())/DiskBytes
	}

	// Before it starts the server writes the pages of the table that changed in memory.
	return read + float64(min(table.Bytes(), max(j.buffer(), leastBuffer)))/DiskBytes
}

// own is what the change itself takes at the size of the last run: what that run took and did on the disk, or less where
// the run with nobody next to it shows that the sessions of lockcost held it up.
func (s *sight) own() (took time.Duration, operations, moved int64) {
	took, operations, moved = s.last().Took, s.operations, s.moved
	if s.quiet == nil || s.quiet.rows <= 0 {
		return took, operations, moved
	}

	share := float64(s.rows[len(s.rows)-1]) / float64(s.quiet.rows)

	return min(took, time.Duration(float64(s.quiet.run.Took)*share)), min(operations, int64(float64(s.quiet.run.Operations)*share)),
		min(moved, int64(float64(s.quiet.run.Bytes)*share))
}

// fastest carries the faster run over. Another program on this machine only makes a run slower. A run that waited until the
// server gave up on an edit does not tell how long the change works: the wait it was taken out of ran next to the work.
func (s *sight) fastest(size *sizing) float64 {
	low := math.Inf(1)

	for i := range s.runs {
		if s.runs[i].Lockup == 0 {
			scale, _ := size.scale(s.rows[i], s.bytes[i])
			low = min(low, s.runs[i].Took.Seconds()*scale)
		}
	}

	if s.quiet != nil {
		scale, _ := size.scale(s.quiet.rows, s.quiet.bytes)
		low = min(low, s.quiet.run.Took.Seconds()*scale)
	}

	if math.IsInf(low, 1) {
		scale, _ := size.scale(s.rows[len(s.rows)-1], s.bytes[len(s.bytes)-1])
		low = s.last().Took.Seconds() * scale
	}

	return low
}

// scale is how many times larger the table is in production, by rows or by bytes, the smaller of the two first.
func (s *sizing) scale(rows, bytes int64) (small, large float64) {
	byRows := float64(s.real.Rows) / float64(max(rows, 1))
	bySize := float64(s.real.Bytes()) / float64(max(bytes, 1))

	return max(1, min(byRows, bySize)), max(1, byRows, bySize)
}

func span(seconds float64) time.Duration {
	return time.Duration(min(seconds, math.MaxInt64/float64(time.Second)/half) * float64(time.Second))
}

// note adds what has to be known besides the lock and the time.
func (j *Judge) note(answer *Answer, about *subject) {
	works := slices.Contains([]Verdict{Online, WritesWait, AllWait}, answer.Verdict)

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
		answer.Notes = append(answer.Notes, refusals(about, target)...)
	}
}

func refusals(about *subject, target sqltext.Name) []Note {
	before, after := about.before[target], about.after[target]
	if before == nil || after == nil {
		return nil
	}

	found := before.Refusals(after, target, about.renamed)
	notes := make([]Note, 0, len(found))

	for _, refusal := range found {
		notes = append(notes, Note(refusal))
	}

	return notes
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
