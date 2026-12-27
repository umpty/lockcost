// Command lockcost tells whether a migration locks a MySQL or MariaDB table, and for how long.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/umpty/lockcost/internal/report"
)

const (
	exitFindings   = 1
	exitUsage      = 2
	exitUnfinished = 3
	exitSignal     = 128
)

const exitCodes = `Exit codes: 0 nothing locks for longer than the limit, 1 a statement does or fails, 2 wrong usage,
3 something was not judged or the check could not finish, 128 plus the number of a signal.`

var errCommand = errors.New("unknown command")

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	// A terminal that closes ends the run too, unless it was started to outlive it.
	if !signal.Ignored(syscall.SIGHUP) {
		signal.Notify(signals, syscall.SIGHUP)
	}

	go func() {
		stop(signalError{<-signals})
	}()

	found, err := root().ExecuteContextC(ctx)

	if caught, ok := errors.AsType[signalError](context.Cause(ctx)); ok {
		complain(caught)

		return caught.code()
	}

	if err == nil || closedPipe(err) {
		return 0
	}

	if code, ok := errors.AsType[result](err); ok {
		return int(code)
	}

	complain(err)

	if _, usage := errors.AsType[usageError](err); usage {
		fmt.Fprintln(os.Stderr, "usage: "+found.UseLine())

		return exitUsage
	}

	return exitUnfinished
}

func complain(err error) {
	fmt.Fprintln(os.Stderr, "lockcost: "+strings.ReplaceAll(report.Visible(err.Error()), `\u{a}`, "\n  "))
}

// result is an exit code that needs no message.
type result int

func (r result) Error() string { return fmt.Sprintf("exit code %d", int(r)) }

type signalError struct{ os.Signal }

func (s signalError) Error() string { return "stopped: " + s.String() }

func (s signalError) code() int {
	if number, ok := s.Signal.(syscall.Signal); ok {
		return exitSignal + int(number)
	}

	return exitUnfinished
}

type usageError struct{ error }

func (u usageError) Unwrap() error { return u.error }

func root() *cobra.Command {
	command := &cobra.Command{
		Use:   "lockcost",
		Short: "Tells whether a migration locks a MySQL or MariaDB table, and for how long",
		Example: `  lockcost check --server mysql:8.4 --schema schema.sql migration.sql
  lockcost questions | mysql --batch --raw --skip-column-names shop > facts.json
  lockcost check --facts facts.json --schema schema.sql migration.sql`,
		Version:       version(),
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          known,
		RunE:          func(command *cobra.Command, _ []string) error { return command.Help() },
	}
	command.SuggestionsMinimumDistance = 2
	command.SetVersionTemplate("lockcost {{.Version}}\n")
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	command.SetOut(os.Stdout)
	command.SetErr(os.Stderr)
	command.SetUsageTemplate(command.UsageTemplate() + "\n" + exitCodes + "\n")
	command.AddCommand(checkCommand(), questionsCommand())

	return command
}

// known refuses an unknown command and names the ones that look like it.
func known(command *cobra.Command, arguments []string) error {
	if len(arguments) == 0 {
		return nil
	}

	if near := command.SuggestionsFor(arguments[0]); len(near) > 0 {
		return usageError{fmt.Errorf("%w %q, did you mean %s", errCommand, arguments[0], strings.Join(near, " or "))}
	}

	return usageError{fmt.Errorf("%w %q", errCommand, arguments[0])}
}

// usage marks a wrong number of arguments as wrong usage.
func usage(check cobra.PositionalArgs) cobra.PositionalArgs {
	return func(command *cobra.Command, arguments []string) error {
		if err := check(command, arguments); err != nil {
			return usageError{err}
		}

		return nil
	}
}

// version returns the tag the program was built from.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}

	return info.Main.Version
}

// closedPipe reports whether err says that the reader of the output is gone.
// On Unix the runtime ends the program with SIGPIPE before a write returns.
func closedPipe(err error) bool {
	const brokenPipe, noData = syscall.Errno(109), syscall.Errno(232)

	return runtime.GOOS == "windows" && (errors.Is(err, brokenPipe) || errors.Is(err, noData))
}
