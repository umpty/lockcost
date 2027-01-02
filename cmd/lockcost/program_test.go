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
	"time"
)

// As many copies of the program run at once as there is room for databases. On Windows only one does: each copy renames
// a file of the coverage into place, which fails there when another does the same.
//
//nolint:gochecknoglobals // all tests share the machine
var turn = &turns{slots: make(chan struct{}, copies())}

func copies() int {
	if runtime.GOOS == windows {
		return 1
	}

	return servers()
}

type turns struct {
	// gate keeps two who want all places from each taking a part of them.
	gate  sync.Mutex
	slots chan struct{}
}

func (s *turns) Lock() {
	s.gate.Lock()
	defer s.gate.Unlock()

	s.slots <- struct{}{}
}

func (s *turns) Unlock() { <-s.slots }

// alone waits until no copy of the program runs and keeps it so, for a look at what is left on the machine. What it
// returns ends that.
func (s *turns) alone() func() {
	s.gate.Lock()

	for range cap(s.slots) {
		s.slots <- struct{}{}
	}

	return func() {
		for range cap(s.slots) {
			<-s.slots
		}

		s.gate.Unlock()
	}
}

//nolint:gochecknoglobals // building takes long, and every test uses the same program
var build = sync.OnceValues(func() (string, error) {
	directory, err := os.MkdirTemp("", "lockcost-test-")
	if err != nil {
		return "", err //nolint:wrapcheck // the caller stops at any error
	}

	binary := filepath.Join(directory, "lockcost")
	if runtime.GOOS == windows {
		binary += ".exe"
	}

	arguments := []string{"build", "-o", binary}
	if testing.CoverMode() != "" {
		arguments = append(arguments, "-cover", "-covermode=atomic", "-coverpkg=github.com/umpty/lockcost/...")
	}

	out, err := exec.Command("go", append(arguments, ".")...).CombinedOutput()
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

	ran := time.Now()
	err = command.Run()
	t.Logf("TOOK program %.0f s %v", time.Since(ran).Seconds(), arguments)
	if exit := new(exec.ExitError); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}

	return stdout.String(), stderr.String(), command.ProcessState.ExitCode()
}
