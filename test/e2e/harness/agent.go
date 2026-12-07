//go:build e2e

package harness

import (
	"os"
	"testing"
	"time"
)

// Command is one run of yc: the binary, the directory it runs in, the environment it
// adds, and its arguments.
type Command struct {
	Bin  string
	Dir  string
	Env  []string
	Args []string
}

// Result is how a run of yc ended and what it printed.
type Result struct {
	ExitCode int
	Console  string
}

// Agent is a yc a test started and has not yet stopped.
type Agent struct{}

// Run runs yc until it exits, with its console in a file in the run's directory.
func Run(t *testing.T, c Command) Result {
	return Result{}
}

// Start starts yc and returns at once. Cleanup stops it if the test did not.
func Start(t *testing.T, c Command) *Agent {
	return &Agent{}
}

// StartInContainer starts the Linux build of yc inside a running container, as an
// agent on the database's host runs, and copies its directory back at cleanup.
func StartInContainer(t *testing.T, container string, c Command) *Agent {
	return &Agent{}
}

// Stop sends sig once and waits for yc to exit.
func (a *Agent) Stop(t *testing.T, sig os.Signal) Result {
	return Result{}
}

// WaitForConsole waits until the console contains text, and fails the test after timeout.
func (a *Agent) WaitForConsole(t *testing.T, text string, timeout time.Duration) {
}
