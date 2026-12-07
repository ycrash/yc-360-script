//go:build e2e

package postgres

import (
	"fmt"
	"os"
	"runtime"
	"testing"

	"yc-agent/test/e2e/harness"
)

var (
	// yc is the agent run on this machine, for the tests that reach no database.
	yc string
	// ycLinux is the agent run in a container: the database's, as on its host, or one of
	// its own, as on another machine.
	ycLinux string
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	arch, err := harness.DockerArch()
	if err != nil {
		fmt.Fprintln(os.Stderr, "The PostgreSQL tests need Docker:", err)

		return 1
	}

	dir, err := os.MkdirTemp("", "yc-e2e-build-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}
	defer os.RemoveAll(dir)

	if ycLinux, err = harness.BuildForContainer(dir, arch); err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}

	// On Linux the static build runs here too; a plain go build would need procps'
	// static ncurses on this machine.
	yc = ycLinux
	if runtime.GOOS != "linux" {
		if yc, err = harness.Build(dir); err != nil {
			fmt.Fprintln(os.Stderr, err)

			return 1
		}
	}

	return m.Run()
}
