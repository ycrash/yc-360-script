//go:build e2e

package application

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"yc-agent/test/e2e/harness"
)

var (
	// yc is the agent under test, built once for every test.
	yc string
	// javaHome is the JDK the tests' Java program runs on, and the agent's -j.
	javaHome string
	// classes holds YcBusy.class.
	classes string
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	javaHome = findJavaHome()
	if javaHome == "" {
		fmt.Fprintln(os.Stderr, "The application tests need a JDK: set JAVA_HOME to one with bin/javac.")

		return 1
	}

	dir, err := os.MkdirTemp("", "yc-e2e-build-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}
	defer os.RemoveAll(dir)

	if yc, err = harness.Build(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}

	classes = filepath.Join(dir, "classes")

	javac := exec.Command(filepath.Join(javaHome, "bin", "javac"), "-d", classes, filepath.Join("testdata", "YcBusy.java"))
	if out, err := javac.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "javac YcBusy.java: %v\n%s", err, out)

		return 1
	}

	return m.Run()
}

// findJavaHome is JAVA_HOME, or on macOS the JDK java_home names, when it has javac.
func findJavaHome() string {
	home := os.Getenv("JAVA_HOME")
	if home == "" && runtime.GOOS == "darwin" {
		if out, err := exec.Command("/usr/libexec/java_home").Output(); err == nil {
			home = strings.TrimSpace(string(out))
		}
	}

	if home == "" {
		return ""
	}

	if _, err := os.Stat(filepath.Join(home, "bin", "javac")); err != nil {
		return ""
	}

	return home
}
