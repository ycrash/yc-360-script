//go:build e2e

// Package deployment runs yc where users deploy it: inside the JVM's container, as
// another user, beside a JRE, on other JDKs, on the host of a containerised JVM, and as a
// sidecar. It needs Docker.
package deployment

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"yc-agent/test/e2e/harness"
)

var (
	// yc is the Linux build of the agent, run in containers and, on Linux, on this machine.
	yc string
	// classes holds YcBusy compiled for Java 8, so that every image's JVM runs it.
	classes string
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	arch, err := harness.DockerArch()
	if err != nil {
		fmt.Fprintln(os.Stderr, "The deployment tests need Docker:", err)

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

	if classes, err = compileYcBusy(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}

	return m.Run()
}

// compileYcBusy compiles the application tests' YcBusy in the JDK 8 image, as this
// machine's user, into a directory every container can read.
func compileYcBusy(dir string) (string, error) {
	root, err := harness.ModuleRoot()
	if err != nil {
		return "", err
	}

	out := filepath.Join(dir, "classes")
	if err := os.Mkdir(out, 0o755); err != nil {
		return "", err
	}

	// MkdirTemp's 0700 would keep a container's other users out.
	if err := os.Chmod(dir, 0o755); err != nil {
		return "", err
	}

	cmd := exec.Command("docker", "run", "--rm",
		"--user", strconv.Itoa(os.Getuid())+":"+strconv.Itoa(os.Getgid()),
		"-v", filepath.Join(root, "test", "e2e", "application", "testdata")+":/src:ro",
		"-v", out+":/out",
		jdk8, "javac", "-d", "/out", "/src/YcBusy.java")

	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("compiling YcBusy: %w\n%s", err, output)
	}

	return out, nil
}
