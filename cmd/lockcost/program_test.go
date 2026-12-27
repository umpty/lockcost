package main_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

// One at a time: every copy of the program writes its coverage to the same directory.
//
//nolint:gochecknoglobals // it guards a directory that all tests share
var turn sync.Mutex

//nolint:gochecknoglobals // building takes long, and every test uses the same program
var build = sync.OnceValues(func() (string, error) {
	directory, err := os.MkdirTemp("", "lockcost-test-")
	if err != nil {
		return "", err //nolint:wrapcheck // the caller stops at any error
	}

	binary := filepath.Join(directory, "lockcost")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}

	arguments := []string{"build", "-o", binary}
	if testing.CoverMode() != "" {
		arguments = append(arguments, "-cover", "-covermode=atomic", "-coverpkg=github.com/umpty/lockcost/...")
	}

	out, err := exec.Command("go", append(arguments, ".")...).CombinedOutput() //nolint:noctx // it is the first thing any test does
	if err != nil {
		return "", errors.New(string(out)) //nolint:err113 // the compiler says it
	}

	return binary, nil
})

func program(t *testing.T, environment []string, arguments ...string) (out, problems string, code int) {
	t.Helper()

	binary, err := build()
	check(t, err)
	turn.Lock()
	defer turn.Unlock()

	command := exec.CommandContext(t.Context(), binary, arguments...)
	command.Env = append(os.Environ(), environment...)

	var stdout, stderr bytes.Buffer

	command.Stdout, command.Stderr = &stdout, &stderr

	err = command.Run()
	if exit := new(exec.ExitError); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}

	return stdout.String(), stderr.String(), command.ProcessState.ExitCode()
}
