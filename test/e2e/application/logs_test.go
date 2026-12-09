//go:build e2e

package application

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// numberedLines are the lines "line <from>" to "line <to>", each ending in a newline.
func numberedLines(from, to int) string {
	var b strings.Builder

	for n := from; n <= to; n++ {
		fmt.Fprintf(&b, "line %d\n", n)
	}

	return b.String()
}

// writeAppLogs writes a.log, 10,000 numbered lines, and b.log into dir, and returns the
// -appLogs arguments naming a.log for OrderService and b.log for Other, by their paths
// as written: from prefix.
func writeAppLogs(t *testing.T, dir, prefix string) []string {
	t.Helper()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.log"), []byte(numberedLines(1, 10000)), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.log"), []byte("the other app's log\n"), 0o600))

	return []string{
		"-appLogs", filepath.Join(prefix, "a.log") + "$OrderService",
		"-appLogs", filepath.Join(prefix, "b.log") + "$Other",
		"-appLogLineCount", "5000",
	}
}

func TestLogsAppLogsForTheNamedApp(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	// One run at a time against the one JVM.
	t.Run("absolute paths", func(t *testing.T) {
		run := subDir(t, dir, "absolute")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		args := append(onDemandArgs(app, srv.URL(), srv.APIKey()), writeAppLogs(t, run, run)...)
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(args, "-a", "OrderService")})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// Only the named app's log, and only its last appLogLineCount lines.
		logs := appLogs(t, srv)
		assert.ElementsMatch(t, []string{"a.log"}, keys(logs), "applog uploads by logName")
		assert.Equal(t, numberedLines(5001, 10000), string(logs["a.log"]), "the a.log upload")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("relative paths", func(t *testing.T) {
		run := subDir(t, dir, "relative")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		args := append(onDemandArgs(app, srv.URL(), srv.APIKey()), writeAppLogs(t, run, "")...)
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(args, "-a", "OrderService")})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// The paths are read from the capture's directory, where the files are not; since
		// an entry matched the app, the JVM's open logs are not looked for either.
		assert.Contains(t, res.Console, "Application log a.log doesn't exist, so it isn't captured", "yc's console")
		assert.Empty(t, appLogs(t, srv), "applog uploads by logName")
		harness.RequireNoViolations(t, srv)
	})
}

func TestLogsAppLogsWithoutAnAppName(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	args := append(onDemandArgs(app, srv.URL(), srv.APIKey()), writeAppLogs(t, dir, dir)...)
	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: args})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	assert.Contains(t, res.Console, "appLogs contain '$<appName>' pattern but appName is not configured", "yc's console")

	logs := appLogs(t, srv)
	assert.Contains(t, logs, "a.log", "applog uploads by logName")
	assert.Contains(t, logs, "b.log", "applog uploads by logName")
	harness.RequireNoViolations(t, srv)
}

func TestLogsDiscoversTheLogsTheJVMHasOpen(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJavaWith(t, dir, javaOptions{args: []string{"log=" + filepath.Join(dir, "app.log")}})
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	// The GC log, which the JVM also has open, is left out. macOS finds open files with
	// lsof, which may name more.
	assert.Regexp(t, `App logs Auto discovery: Ignored \S*/gc\.log because it is detected as a GC log`, res.Console, "yc's console")

	logs := appLogs(t, srv)
	assert.Contains(t, string(logs["app.log"]), "YcBusy log line 1\n", "the app.log upload")

	for name, body := range logs {
		assert.NotContains(t, string(body), "[gc", "the %s upload", name)
	}

	harness.RequireNoViolations(t, srv)
}

func TestLogsAppNameMatchingNoEntrySendsNoListedLog(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJavaWith(t, dir, javaOptions{args: []string{"log=" + filepath.Join(dir, "app.log")}})
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	args := append(onDemandArgs(app, srv.URL(), srv.APIKey()), writeAppLogs(t, dir, dir)...)
	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: append(args, "-a", "NoSuchApp")})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	// No entry names the app, so none is sent, and the JVM's open logs are looked for.
	logs := appLogs(t, srv)
	assert.Contains(t, logs, "app.log", "applog uploads by logName")
	assert.NotContains(t, logs, "a.log", "applog uploads by logName")
	assert.NotContains(t, logs, "b.log", "applog uploads by logName")
	harness.RequireNoViolations(t, srv)
}
