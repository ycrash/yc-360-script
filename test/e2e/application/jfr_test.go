//go:build e2e

package application

import (
	"bytes"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// requireJFR is the body of srv's one jfr upload. Without one it fails the test with the
// console's JFR lines, which say why the recording was discarded.
func requireJFR(t *testing.T, srv *fakeserver.Server, console string) []byte {
	t.Helper()

	for _, r := range harness.RequestsTo(srv, fakeserver.Receiver) {
		if r.DT == "jfr" {
			body, err := r.Body()
			require.NoError(t, err)

			return body
		}
	}

	var lines []string

	for _, line := range strings.Split(console, "\n") {
		if strings.Contains(line, "JFR") {
			lines = append(lines, line)
		}
	}

	t.Fatalf("no jfr upload; the console's JFR lines:\n%s", strings.Join(lines, "\n"))

	return nil
}

// uploadsHolding are the dt of srv's uploads, to either receiver, whose bodies hold value.
func uploadsHolding(t *testing.T, srv *fakeserver.Server, value string) []string {
	t.Helper()

	var found []string

	for _, endpoint := range []fakeserver.Endpoint{fakeserver.Receiver, fakeserver.HeapReceiver} {
		for _, r := range harness.RequestsTo(srv, endpoint) {
			body, err := r.Body()
			require.NoError(t, err)

			if bytes.Contains(body, []byte(value)) {
				found = append(found, r.DT)
			}
		}
	}

	return found
}

func TestJFRExcludeSensitiveDataCoversOnlyTheEnvironment(t *testing.T) {
	// Not parallel, so it runs before the parallel tests: under load a JVM has discarded a
	// recording.
	dir := harness.TestDir(t)
	inEnv := "yc-e2e-planted-env-" + filepath.Base(dir)
	inProperty := "yc-e2e-planted-property-" + filepath.Base(dir)

	// The environment value is on no command line.
	app := startJavaWith(t, dir, javaOptions{env: []string{"YC_E2E_PLANTED=" + inEnv}, flags: []string{"-Dyc.e2e.planted=" + inProperty}})

	// One run at a time against the one JVM.
	t.Run("by default", func(t *testing.T) {
		run := subDir(t, dir, "default")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		jfr := requireJFR(t, srv, res.Console)
		assert.Contains(t, string(jfr), inEnv, "the jfr upload")
		assert.Contains(t, string(jfr), inProperty, "the jfr upload")
		// jdk.SystemProcess records every process on the machine: on Linux by its command
		// line, the agent's own key included, and on macOS by its program's path alone.
		if runtime.GOOS == "darwin" {
			assert.NotContains(t, string(jfr), srv.APIKey(), "the jfr upload")
		} else {
			assert.Contains(t, string(jfr), srv.APIKey(), "the jfr upload")
		}
		harness.RequireNoViolations(t, srv)
	})

	t.Run("-excludeSensitiveData", func(t *testing.T) {
		run := subDir(t, dir, "excluded")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-excludeSensitiveData")})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		jfr := requireJFR(t, srv, res.Console)
		assert.Empty(t, uploadsHolding(t, srv, inEnv), "uploads holding the environment's value")
		// A system property is not left out: the JVM's arguments in the recording hold it,
		// as do its command lines on Linux, the system properties and ps.
		assert.Contains(t, string(jfr), inProperty, "the jfr upload")
		assert.ElementsMatch(t, []string{"jfr", "hdsub", "ps"}, uploadsHolding(t, srv, inProperty), "uploads holding the property's value")
		harness.RequireNoViolations(t, srv)
	})
}

func TestJFRSettingsProfileAndAnUnusableFile(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	// One run at a time against the one JVM.
	t.Run("profile", func(t *testing.T) {
		run := subDir(t, dir, "profile")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-jfrSettings", "profile")})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		assert.Regexp(t, regexp.MustCompile(`(?m)JFR\.start .*settings=profile`), res.Console, "yc's console")
		requireJFR(t, srv, res.Console)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("a file that does not exist", func(t *testing.T) {
		run := subDir(t, dir, "missing")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-jfrSettings", "/nonexistent/x.jfc")})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		assert.Contains(t, res.Console, "ERR jfrSettings: cannot use the JFR settings file /nonexistent/x.jfc: the file does not exist. "+
			"Using the JDK's default JFR settings instead.", "yc's console")
		requireJFR(t, srv, res.Console)
		harness.RequireNoViolations(t, srv)
	})
}
