package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/umpty/lockcost/internal/facts"
	"github.com/umpty/lockcost/internal/judge"
	"github.com/umpty/lockcost/internal/lab"
	"github.com/umpty/lockcost/internal/report"
	"github.com/umpty/lockcost/internal/sqltext"
)

const (
	passwordVariable = "LOCKCOST_PASSWORD"
	defaultSchema    = "lockcost_scratch"
	largestInput     = 64 << 20
	usualLimit       = time.Second
)

var (
	errNoServer  = errors.New("name the server of production: --server mysql:8.4.13, or --facts with the answers of production")
	errTooLarge  = errors.New("larger than 64 MB: a schema is made without rows, with --no-data")
	errVersions  = errors.New("the versions differ, and with them the answers")
	errSettings  = errors.New("the settings differ, and with them the answers")
	errTwice     = errors.New("only one of the inputs can be -")
	errColor     = errors.New("--color takes auto, always or never")
	errLimit     = errors.New("--limit cannot be negative")
	errNoMigrate = errors.New("there is no statement in it")
	errGalera    = errors.New("production is a Galera cluster, where each change of a table holds up the whole cluster. That is not judged")
)

type settings struct {
	server  string
	schema  string
	facts   string
	color   string
	limit   time.Duration
	json    bool
	quiet   bool
	another bool
}

func checkCommand() *cobra.Command {
	var chosen settings

	command := &cobra.Command{
		Use:   "check [flags] [migration.sql | -]",
		Short: "Runs a migration on a scratch server and tells what it locks",
		Long: `Runs a migration on a scratch server and tells what each statement locks, and for how long.

The scratch server is a container that lockcost starts and removes, or an empty server of yours:
--server mysql://user@host:port with the password in LOCKCOST_PASSWORD. Nothing is sent to production.

--json writes one document:
  lockcost          the version of this format, 1
  server            name and version of the scratch server
  production        version, and oldest_transaction_seconds when it was asked. null without --facts
  findings          how many statements lock for longer than the limit, or fail
  not_judged        how many got no answer
  limit_seconds     the limit
  statements        one for each statement:
    line, sql       where it is, and what it is without the values of rows
    verdict         free, moment, online, writes wait, reads and writes wait, fails or not judged
    finding         whether it counts for exit code 1
    stopped         the tables that others wait for
    algorithm, lock what the server uses, empty when it has no word for it
    rewrites        whether the table is written anew
    why             what the server said about a better way
    waits           the tables whose open transactions it waits for. writes_only: only those that wrote
    seconds         low and high in production, null when not known
    unmeasured      why it is not known
    measured        rows, bytes and seconds of each run on the scratch server
    disk_bytes      free space it needs, 0 when not known
    reason          why it fails or was not judged
    notes           code, text, and sql that finds out more
    guard           the statement in a form that the server refuses when it cannot do it this way`,
		Args: usage(cobra.MaximumNArgs(1)),
		RunE: func(command *cobra.Command, arguments []string) error {
			migration := "-"
			if len(arguments) == 1 {
				migration = arguments[0]
			}

			return check(command.Context(), &chosen, migration)
		},
	}

	flags := command.Flags()
	flags.StringVar(&chosen.server, "server", "", "image or address of the scratch server, such as mysql:8.4.13 or mariadb:11.8.10")
	flags.StringVar(&chosen.schema, "schema", "", "file with the tables before the migration, from mysqldump --no-data --skip-lock-tables")
	flags.StringVar(&chosen.facts, "facts", "", "file with what production answered to lockcost questions")
	flags.DurationVar(&chosen.limit, "limit", usualLimit, "how long a table may be locked before it is a finding")
	flags.BoolVar(&chosen.another, "other-version", false, "go on when the scratch server has another version than production, or other settings")
	flags.BoolVar(&chosen.json, "json", false, "write one JSON document")
	flags.BoolVar(&chosen.quiet, "quiet", false, "write no progress")
	flags.StringVar(&chosen.color, "color", "auto", "auto, always or never")

	return command
}

func questionsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "questions",
		Short: "Prints the SQL that asks production for its version, sizes and settings",
		Long: `Prints the SQL that asks production for its version, its settings, and the size and state of its tables.

You run it yourself. It reads in a read only session, takes no lock on a table and does not wait for one for longer than 2 seconds.
It needs a user with SELECT and PROCESS.`,
		Example: "  lockcost questions | mysql --batch --raw --skip-column-names shop > facts.json",
		Args:    usage(cobra.NoArgs),
		RunE: func(*cobra.Command, []string) error {
			_, err := os.Stdout.WriteString(facts.Questions)

			return err //nolint:wrapcheck // a closed pipe is told apart by the caller
		},
	}
}

func (s *settings) valid(migration string) error {
	inputs := 0

	for _, input := range []string{migration, s.schema, s.facts} {
		if input == "-" {
			inputs++
		}
	}

	switch {
	case inputs > 1:
		return usageError{errTwice}
	case s.color != "auto" && s.color != "always" && s.color != "never":
		return usageError{errColor}
	case s.limit < 0:
		return usageError{errLimit}
	case s.server == "" && s.facts == "":
		return usageError{errNoServer}
	}

	return nil
}

func check(ctx context.Context, chosen *settings, migration string) error {
	err := chosen.valid(migration)
	if err != nil {
		return err
	}

	known, err := chosen.production()
	if err != nil {
		return err
	}

	given, err := chosen.read(migration)
	if err != nil {
		return err
	}

	options, err := chosen.options(known)
	if err != nil {
		return err
	}

	server, err := lab.Open(ctx, &options)
	if errors.Is(err, lab.ErrServer) || errors.Is(err, lab.ErrPassword) {
		return usageError{err}
	}

	if err != nil {
		return err //nolint:wrapcheck // the lab says what it did
	}

	err = chosen.report(ctx, server, known, given)

	// Something that is left on a server has to be known, also when the exit code would only tell about findings.
	if left := server.Close(ctx); left != nil {
		if _, only := errors.AsType[result](err); only {
			err = nil
		}

		err = errors.Join(err, left)
	}

	return err
}

func (s *settings) report(ctx context.Context, server *lab.Server, known *facts.Facts, given input) error {
	found, err := s.judge(ctx, server, known, given)
	if err != nil {
		return err
	}

	return s.write(found)
}

// input is what the files hold.
type input struct {
	migration string
	schema    string
}

func (s *settings) read(migration string) (given input, err error) {
	if given.migration, err = read(migration); err != nil || s.schema == "" {
		return given, err
	}

	given.schema, err = read(s.schema)

	return given, err
}

func (s *settings) production() (*facts.Facts, error) {
	if s.facts == "" {
		return nil, nil //nolint:nilnil // no facts is a case of its own
	}

	text, err := read(s.facts)
	if err != nil {
		return nil, err
	}

	known, err := facts.Read(strings.NewReader(text))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.facts, err)
	}

	if known.Galera() {
		return nil, errGalera
	}

	return known, nil
}

func (s *settings) options(known *facts.Facts) (lab.Options, error) {
	options := lab.Options{Server: s.server, Password: os.Getenv(passwordVariable), Progress: s.progress}

	if known == nil {
		return options, nil
	}

	options.Settings = known.ServerSettings()
	options.Charset, options.Collation = options.Settings["character_set_server"], options.Settings["collation_server"]

	if options.Server == "" {
		image, err := known.Image()
		if err != nil {
			return options, err //nolint:wrapcheck // it says what to do
		}

		options.Server = image
	}

	return options, nil
}

func (s *settings) progress(text string) {
	if !s.quiet {
		fmt.Fprintln(os.Stderr, "lockcost: "+report.Visible(text))
	}
}

func (s *settings) judge(ctx context.Context, server *lab.Server, known *facts.Facts, given input) (*report.Report, error) {
	found := &report.Report{Server: server.Name, Version: server.Version, Limit: s.limit}
	name := defaultSchema

	var hidden map[sqltext.Name]lab.Hidden

	if known != nil {
		if !same(known.Version, server.Version) && !s.another {
			return nil, fmt.Errorf("%w: production has %s, the scratch server %s. Leave --server out, or add --other-version",
				errVersions, known.Version, server.Version)
		}

		found.Production, found.Oldest = known.Version, known.Oldest
		name, hidden = known.Schema, known.Hidden()
	}

	statements, err := given.statements(server.Dialect)
	if err != nil {
		return nil, err
	}

	laboratory, err := lab.Prepare(ctx, server, name, hidden)
	if err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	err = laboratory.Load(ctx, given.schema)
	if err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	if known != nil {
		found.Different, err = s.adopt(ctx, laboratory, known)
		if err != nil {
			return nil, err
		}
	}

	found.Answers, err = s.answers(ctx, judge.New(laboratory, known), statements)

	return found, err
}

func (i *input) statements(dialect sqltext.Dialect) ([]sqltext.Statement, error) {
	statements, err := sqltext.Split(i.migration, dialect)
	if err != nil {
		return nil, fmt.Errorf("read the migration: %w", err)
	}

	if len(statements) == 0 {
		return nil, errNoMigrate
	}

	return statements, nil
}

// adopt gives the scratch server the settings of production, and refuses it when it cannot have those that decide.
func (s *settings) adopt(ctx context.Context, laboratory *lab.Lab, known *facts.Facts) ([]string, error) {
	different, err := laboratory.Adopt(ctx, known.ServerSettings())
	if err != nil {
		return nil, err //nolint:wrapcheck // the lab says what it did
	}

	if len(different) > 0 && !s.another {
		return nil, fmt.Errorf("%w: %s. Leave --server out, change it, or add --other-version", errSettings, strings.Join(different, ", "))
	}

	return different, nil
}

func (s *settings) answers(ctx context.Context, by *judge.Judge, statements []sqltext.Statement) ([]judge.Answer, error) {
	answers := make([]judge.Answer, 0, len(statements))

	for i, statement := range statements {
		s.progress(fmt.Sprintf("%d of %d  %s", i+1, len(statements), lab.Short(statement.OneLine())))

		answer, err := by.Statement(ctx, statement)
		if err != nil {
			return nil, err //nolint:wrapcheck // it says which line
		}

		answers = append(answers, answer)
	}

	return answers, nil
}

// same compares the numbers of two versions and who made them.
func same(production, scratch string) bool {
	return lab.DialectOf(production) == lab.DialectOf(scratch)
}

func (s *settings) write(found *report.Report) error {
	var err error
	if s.json {
		err = found.JSON(os.Stdout)
	} else {
		err = found.Text(os.Stdout, s.colored())
	}

	if err != nil {
		return err //nolint:wrapcheck // a closed pipe is told apart by the caller
	}

	switch {
	case found.Findings() > 0:
		return result(exitFindings)
	case found.Open() > 0:
		return result(exitUnfinished)
	default:
		return nil
	}
}

func (s *settings) colored() bool {
	if s.color != "auto" {
		return s.color == "always"
	}

	about, err := os.Stdout.Stat()

	return err == nil && about.Mode()&os.ModeCharDevice != 0 && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

func read(name string) (string, error) {
	file := os.Stdin

	if name != "-" {
		opened, err := os.Open(name) //nolint:gosec // the user names the file
		if err != nil {
			return "", err //nolint:wrapcheck // it names the file
		}

		defer opened.Close() //nolint:errcheck // it was only read

		file = opened
	}

	content, err := io.ReadAll(io.LimitReader(file, largestInput+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", name, err)
	}

	if len(content) > largestInput {
		return "", fmt.Errorf("%s: %w", name, errTooLarge)
	}

	return string(content), nil
}
