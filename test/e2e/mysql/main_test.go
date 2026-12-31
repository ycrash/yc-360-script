//go:build e2e

package mysql

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"

	"yc-agent/test/e2e/harness"
)

// yc is the agent's Linux build, run in a container: the database's, as on its host, or
// one of its own, as on another machine.
var yc string

// tgkill is the Linux build of testdata/tgkill for each architecture a database's
// container may run on: MySQL 8.0.27's image exists for amd64 only.
var tgkill = map[string]string{}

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

	for _, machine := range []string{"amd64", "arm64"} {
		if tgkill[machine], err = buildTgkill(dir, machine); err != nil {
			fmt.Fprintln(os.Stderr, err)

			return 1
		}
	}

	return m.Run()
}

// buildTgkill builds testdata/tgkill for Linux on arch into dir, and returns its path.
func buildTgkill(dir, arch string) (string, error) {
	root, err := harness.ModuleRoot()
	if err != nil {
		return "", err
	}

	bin := filepath.Join(dir, "tgkill-"+arch)
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "./test/e2e/mysql/testdata/tgkill")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)

	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building tgkill for linux/%s: %w\n%s", arch, err, out)
	}

	return bin, nil
}
