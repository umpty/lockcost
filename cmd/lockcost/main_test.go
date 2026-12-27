package main_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestAnswersArguments(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	migration := save(t, directory, "migration.sql", "ALTER TABLE t ADD x INT;\n")
	aurora := save(t, directory, "aurora.json", `{"lockcost": 1, "version": "8.0.mysql_aurora.3.11.0", "schema": "shop"}`+"\n"+`{"end": 1}`+"\n")
	galera := save(t, directory, "galera.json", `{"lockcost": 1, "version": "11.8.10-MariaDB", "schema": "shop"}`+"\n"+
		`{"variable": "wsrep_on", "value": "ON"}`+"\n"+`{"end": 1}`+"\n")

	for name, test := range map[string]struct {
		arguments []string
		code      int
		stdout    string
		stderr    string
	}{
		"no arguments":        {stdout: "Exit codes: 0"},
		"help":                {arguments: []string{"check", "--help"}, stdout: "--facts"},
		"version":             {arguments: []string{"--version"}, stdout: "lockcost "},
		"questions":           {arguments: []string{"questions"}, stdout: "SELECT JSON_OBJECT('end', 1);"},
		"unknown command":     {arguments: []string{"chekc"}, code: 2, stderr: "did you mean check"},
		"no such command":     {arguments: []string{"zzzzzz"}, code: 2, stderr: `unknown command "zzzzzz"`},
		"unknown option":      {arguments: []string{"check", "--what"}, code: 2, stderr: "usage: lockcost check"},
		"two migrations":      {arguments: []string{"check", "a", "b"}, code: 2, stderr: "usage: lockcost check"},
		"no server":           {arguments: []string{"check", migration}, code: 2, stderr: "name the server of production"},
		"input twice":         {arguments: []string{"check", "--server", "mysql:8.4.13", "--schema", "-", "-"}, code: 2, stderr: "only one of the inputs"},
		"color":               {arguments: []string{"check", "--server", "mysql:8.4.13", "--color", "blue", migration}, code: 2, stderr: "--color takes"},
		"limit":               {arguments: []string{"check", "--server", "mysql:8.4.13", "--limit", "-1s", migration}, code: 2, stderr: "--limit cannot"},
		"no such migration":   {arguments: []string{"check", "--server", "mysql:8.4.13", migration + "x"}, code: 3, stderr: "migration.sqlx"},
		"no such schema":      {arguments: []string{"check", "--server", "mysql:8.4.13", "--schema", migration + "x", migration}, code: 3, stderr: "migration.sqlx"},
		"no such facts":       {arguments: []string{"check", "--facts", migration + "x", migration}, code: 3, stderr: "migration.sqlx"},
		"facts are something": {arguments: []string{"check", "--facts", migration, migration}, code: 3, stderr: "this is not the answer to the questions"},
		"aurora":              {arguments: []string{"check", "--facts", aurora, migration}, code: 3, stderr: "this is Aurora"},
		"galera":              {arguments: []string{"check", "--facts", galera, migration}, code: 3, stderr: "Galera"},
		"no address":          {arguments: []string{"check", "--server", "production", migration}, code: 2, stderr: "mysql://user@host:port"},
		"password":            {arguments: []string{"check", "--server", "mysql://root:secret@127.0.0.1:1", migration}, code: 2, stderr: "LOCKCOST_PASSWORD"},
		"nobody answers":      {arguments: []string{"check", "--server", "mysql://root@127.0.0.1:1", migration}, code: 3, stderr: "connect to 127.0.0.1:1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out, problems, code := program(t, nil, test.arguments...)
			if code != test.code || !strings.Contains(out, test.stdout) || !strings.Contains(problems, test.stderr) {
				t.Errorf("exit %d, want %d\n%s\n%s", code, test.code, out, problems)
			}

			if test.stderr == "" && problems != "" || strings.Contains(problems, "secret") {
				t.Errorf("stderr = %q", problems)
			}
		})
	}
}

func TestNeedsDockerForAnImage(t *testing.T) {
	t.Parallel()

	migration := save(t, t.TempDir(), "migration.sql", "ALTER TABLE t ADD x INT;\n")

	_, problems, code := program(t, []string{"PATH=" + t.TempDir()}, "check", "--server", "mysql:8.4.13", migration)
	if code != 3 || !strings.Contains(problems, "docker is needed") {
		t.Errorf("exit %d: %s", code, problems)
	}
}

func TestRefusesInputThatIsTooLarge(t *testing.T) {
	t.Parallel()

	name := filepath.Join(t.TempDir(), "large.sql")
	check(t, os.WriteFile(name, nil, 0o600))
	check(t, os.Truncate(name, 64<<20+1))

	_, problems, code := program(t, nil, "check", "--server", "mysql:8.4.13", name)
	if code != 3 || !strings.Contains(problems, "larger than 64 MB") {
		t.Errorf("exit %d: %s", code, problems)
	}
}

func TestFailsWhenOutputCannotBeWritten(t *testing.T) {
	t.Parallel()

	readOnly, err := os.Open(os.DevNull)
	check(t, err)

	defer readOnly.Close()

	code, problems := into(t, readOnly)
	if code != 3 || !strings.HasPrefix(problems, "lockcost: ") {
		t.Errorf("exit %d: %q", code, problems)
	}
}

func TestStopsQuietlyWhenNobodyReads(t *testing.T) {
	t.Parallel()

	reader, writer, err := os.Pipe()
	check(t, err)
	check(t, reader.Close())

	defer writer.Close()

	code, problems := into(t, writer)
	if runtime.GOOS == "windows" && code != 0 || runtime.GOOS != "windows" && code != -int(syscall.SIGPIPE) || problems != "" {
		t.Errorf("exit %d: %q", code, problems)
	}
}

// into runs the questions with this output, and returns the number of a signal as a negative code.
func into(t *testing.T, output *os.File) (code int, problems string) {
	t.Helper()

	binary, err := build()
	check(t, err)
	turn.Lock()
	defer turn.Unlock()

	var stderr strings.Builder

	command := exec.CommandContext(t.Context(), binary, "questions")
	command.Stdout, command.Stderr = output, &stderr

	exit := new(exec.ExitError)
	if err := command.Run(); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}

	if status, ok := command.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return -int(status.Signal()), stderr.String()
	}

	return command.ProcessState.ExitCode(), stderr.String()
}

func save(t *testing.T, directory, name, content string) string {
	t.Helper()

	path := filepath.Join(directory, name)
	check(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}
