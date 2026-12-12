//go:build e2e

package mysql

import (
	"fmt"
	"io"
	"log"
	"os"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"

	"yc-agent/test/e2e/harness"
)

// yc is the agent's Linux build, run in a container: the database's, as on its host, or
// one of its own, as on another machine.
var yc string

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	// The driver logs each refused connection while a test waits for its server to start.
	_ = gomysql.SetLogger(log.New(io.Discard, "", 0))

	arch, err := harness.DockerArch()
	if err != nil {
		fmt.Fprintln(os.Stderr, "The MySQL tests need Docker:", err)

		return 1
	}

	dir, err := os.MkdirTemp("", "yc-e2e-build-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}
	defer os.RemoveAll(dir)

	if yc, err = harness.BuildForContainer(dir, arch); err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}

	return m.Run()
}
