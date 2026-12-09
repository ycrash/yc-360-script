//go:build e2e

package application

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// givenGCLog is a GC log line no JVM wrote, so a test can tell a given file from the
// JVM's own log.
const givenGCLog = "[0.001s][info][gc] Using the log a test gave the agent\n"

func TestGCLogFallsBackToJstatWhenTheLogIsNotFound(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	// A valid JDK form without file=, which the agent does not read as a GC log path.
	app := startJavaWith(t, dir, javaOptions{gcFlags: []string{"-Xlog:gc*:gcstar.log"}})
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	lines := strings.Split(strings.TrimSpace(string(harness.Body(t, srv, fakeserver.Receiver, "gc"))), "\n")
	assert.Equal(t, []string{"Timestamp", "S0C"}, strings.Fields(lines[0])[:2], "the gc upload's header")
	assert.Len(t, lines[1:], 30, "jstat samples in the gc upload")

	// The real log is sent as an application log, since only a GC log path the agent
	// found is left out of discovery.
	assert.Contains(t, appLogs(t, srv), "gcstar.log", "applog uploads by logName")
	harness.RequireNoViolations(t, srv)
}

// uptime matches the uptime a JVM's unified logging puts first on each line.
var uptime = regexp.MustCompile(`(?m)^\[(\d+\.\d+)s\]`)

func TestGCLogSendsTheCurrentFileOfARotatingLog(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	jvmDir := filepath.Join(dir, "jvm")
	app := startJavaWith(t, dir, javaOptions{dir: jvmDir, gcFlags: []string{
		"-Xlog:gc*:file=" + filepath.Join(jvmDir, "gc-%p-%t.log") + "::filecount=5,filesize=64k",
	}})
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	archives := func() []string {
		found, _ := filepath.Glob(filepath.Join(jvmDir, "gc-*.log.[0-9]"))
		return found
	}
	harness.WaitUntil(t, 2*time.Minute, "the JVM's first GC log archive", func() bool { return len(archives()) > 0 })

	// The uploaded file starts after the last line of the newest archive.
	var newest string

	var newestTime time.Time

	for _, a := range archives() {
		info, err := os.Stat(a)
		require.NoError(t, err)

		if info.ModTime().After(newestTime) {
			newest, newestTime = a, info.ModTime()
		}
	}

	archived, err := os.ReadFile(newest)
	require.NoError(t, err)

	stamps := uptime.FindAllSubmatch(archived, -1)
	require.NotEmpty(t, stamps, "uptimes in %s", newest)
	archivedUntil, err := strconv.ParseFloat(string(stamps[len(stamps)-1][1]), 64)
	require.NoError(t, err)

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	// Read the logs before the JVM rotates the uploaded one again.
	files, err := filepath.Glob(filepath.Join(jvmDir, "gc-*.log*"))
	require.NoError(t, err)

	gc := harness.Body(t, srv, fakeserver.Receiver, "gc")
	require.NotEmpty(t, gc, "the gc upload")
	// The JVM rotates a file once a write takes it past 64 KB.
	assert.Less(t, len(gc), 68*1024, "the gc upload's size")
	assert.NotContains(t, string(gc), "gc,init", "the gc upload, which the first file alone holds")

	first := uptime.FindSubmatch(gc)
	require.NotNil(t, first, "an uptime in the gc upload")
	sentFrom, err := strconv.ParseFloat(string(first[1]), 64)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, sentFrom, archivedUntil, "the gc upload's first uptime against %s's last", newest)

	prefixOf := ""

	for _, f := range files {
		content, err := os.ReadFile(f)
		require.NoError(t, err)

		if bytes.HasPrefix(content, gc) {
			prefixOf = f
		}
	}

	assert.NotEmpty(t, prefixOf, "a GC log file the gc upload is the start of, among %v", files)
	harness.RequireNoViolations(t, srv)
}

func TestGCLogWithARelativePathFromAnotherDirectory(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	jvmDir := filepath.Join(dir, "a")
	app := startJavaWith(t, dir, javaOptions{dir: jvmDir, gcFlags: []string{"-Xlog:gc*:file=gc.log"}})
	gcLog := filepath.Join(jvmDir, "gc.log")
	harness.WaitUntil(t, 30*time.Second, "the JVM's GC log", func() bool {
		info, err := os.Stat(gcLog)
		return err == nil && info.Size() > 0
	})

	srv := harness.StartServer(t, dir, fakeserver.Options{})
	res := harness.Run(t, harness.Command{Bin: yc, Dir: subDir(t, dir, "b"), Args: onDemandArgs(app, srv.URL(), srv.APIKey())})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	// The path is joined to the JVM's working directory, not the agent's.
	realJVMDir, err := filepath.EvalSymlinks(jvmDir)
	require.NoError(t, err)
	assert.Contains(t, res.Console, "GC Path: "+filepath.Join(realJVMDir, "gc.log"), "yc's console")

	logged, err := os.ReadFile(gcLog)
	require.NoError(t, err)

	gc := harness.Body(t, srv, fakeserver.Receiver, "gc")
	require.NotEmpty(t, gc, "the gc upload")
	assert.True(t, bytes.HasPrefix(logged, gc), "the gc upload is the start of %s", gcLog)
	harness.RequireNoViolations(t, srv)
}

func TestGCLogGivenByPathOrCommand(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	given := filepath.Join(dir, "given-gc.log")
	require.NoError(t, os.WriteFile(given, []byte(givenGCLog), 0o600))

	// One run at a time against the one JVM.
	t.Run("an absolute -gcPath", func(t *testing.T) {
		run := subDir(t, dir, "path")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-gcPath", given)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		assert.Equal(t, givenGCLog, string(harness.Body(t, srv, fakeserver.Receiver, "gc")), "the gc upload")
		// The JVM's own GC log is still discovered, and sent as an application log.
		assert.Contains(t, appLogs(t, srv), "gc.log", "applog uploads by logName")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("-gcCaptureCmd", func(t *testing.T) {
		run := subDir(t, dir, "command")
		marker := filepath.Join(run, "script-ran")
		script := writeScript(t, run, "find-gc.sh", fmt.Sprintf("echo \"$pid $(pwd)\" > %s\necho %s\n", marker, given))

		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-gcCaptureCmd", script)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		ran, err := os.ReadFile(marker)
		require.NoError(t, err, "the script's marker")

		fields := strings.Fields(string(ran))
		require.Len(t, fields, 2, "the script's pid and working directory, %q", ran)
		assert.Equal(t, strconv.Itoa(app.pid), fields[0], "the pid the script was given")

		// The script runs in the capture's directory.
		realRun, err := filepath.EvalSymlinks(run)
		require.NoError(t, err)
		assert.Equal(t, realRun, filepath.Dir(fields[1]), "the script's working directory's parent")
		assert.Regexp(t, `^yc-\d{4}-`, filepath.Base(fields[1]), "the script's working directory")

		assert.Equal(t, givenGCLog, string(harness.Body(t, srv, fakeserver.Receiver, "gc")), "the gc upload")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("a relative -gcPath", func(t *testing.T) {
		run := subDir(t, dir, "relative")
		require.NoError(t, os.WriteFile(filepath.Join(run, "given-gc.log"), []byte(givenGCLog), 0o600))

		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-gcPath", "given-gc.log")})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// The path is read from the capture's directory, where the file is not, and the
		// empty file that leaves stops the jstat fallback.
		assert.Regexp(t, `process log file failed given-gc\.log, err: .*does not exist`, res.Console, "yc's console")
		assert.NotContains(t, res.Console, "Trying to capture gc log using jstat", "yc's console")
		assert.NotContains(t, harness.Uploads(srv, fakeserver.Receiver), "gc", "uploads to /ycrash-receiver by dt")
		harness.RequireNoViolations(t, srv)
	})
}

func TestGCLogCaptureModeAsTheDocsShowIt(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	pid := strconv.Itoa(app.pid)

	// The docs' command, writing into this test's directory.
	out := filepath.Join(dir, "gc_$pid.log")
	command := "jcmd $pid GC.class_histogram > " + out + " && echo " + out
	key := []string{"-k", srv.APIKey(), "-s", srv.URL()}

	t.Run("before -k and -s", func(t *testing.T) {
		res := harness.Run(t, harness.Command{Bin: yc, Dir: subDir(t, dir, "middle"),
			Args: append([]string{"-p", pid, "-gcCaptureMode", command}, key...)})

		// The mode is a switch, so the command ends the arguments, and the refusal
		// prints the key that follows it.
		assert.Equal(t, 1, res.ExitCode, "yc's exit code")
		assert.Contains(t, res.Console, fmt.Sprintf(
			"%q is not an argument or the value of one, so the yc-360 script stopped reading arguments there and would ignore: -k %s -s %s.",
			command, srv.APIKey(), srv.URL()), "yc's console")
	})

	t.Run("the docs' line", func(t *testing.T) {
		res := harness.Run(t, harness.Command{Bin: yc, Dir: subDir(t, dir, "docs"), Args: []string{"-gcCaptureMode", command}})

		assert.Equal(t, 1, res.ExitCode, "yc's exit code")
		assert.Contains(t, res.Console, "invalid -p ", "yc's console")
	})

	t.Run("last, without pid in the environment", func(t *testing.T) {
		res := harness.Run(t, harness.Command{Bin: yc, Dir: subDir(t, dir, "last"),
			Args: append(append([]string{"-p", pid}, key...), "-gcCaptureMode", command)})

		assert.Equal(t, 1, res.ExitCode, "yc's exit code")
		assert.Contains(t, res.Console, "Could not start attach mechanism", "yc's console")
	})

	t.Run("last, with pid in the environment", func(t *testing.T) {
		res := harness.Run(t, harness.Command{Bin: yc, Dir: subDir(t, dir, "last-pid"), Env: []string{"pid=" + pid},
			Args: append(append([]string{"-p", pid}, key...), "-gcCaptureMode", command)})

		// The mode runs GC.class_stats whatever the command: JDK 11 to 14 print its table,
		// and later JDKs refuse it.
		if strings.Contains(res.Console, "Unknown diagnostic command") {
			assert.Equal(t, 255, res.ExitCode, "yc's exit code")
		} else {
			assert.Equal(t, 0, res.ExitCode, "yc's exit code")
			assert.Contains(t, res.Console, "InstBytes KlassBytes", "GC.class_stats' header on yc's console")
		}

		assert.NotContains(t, res.Console, "#instances", "GC.class_histogram's header on yc's console")
	})

	t.Run("in a -c file", func(t *testing.T) {
		run := subDir(t, dir, "file")
		writeConfig(t, run, fmt.Sprintf("version: '1'\noptions:\n  gcCaptureMode: %q\n", command))
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append([]string{"-c", "yc-config.yaml", "-p", pid}, key...)})

		assert.Equal(t, 1, res.ExitCode, "yc's exit code")
		assert.Regexp(t, "cannot unmarshal !!str `jcmd \\$p\\.\\.\\.` into bool", res.Console, "yc's console")
	})

	written, err := filepath.Glob(filepath.Join(dir, "gc_*.log"))
	require.NoError(t, err)
	assert.Empty(t, written, "files the docs' command writes")
	assert.Empty(t, srv.Requests(), "requests to the fake server")
}

func TestGCLogPathTheAgentCannotUseSkipsJstat(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJavaWith(t, dir, javaOptions{gcFlags: []string{"-Xlog:gc:stdout"}})
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	// stdout is read as a file in the JVM's directory: the empty file that leaves is
	// dropped, and stops the jstat fallback.
	assert.Contains(t, res.Console, "skipped empty file gc.log", "yc's console")
	assert.NotContains(t, res.Console, "Trying to capture gc log using jstat", "yc's console")
	assert.NotContains(t, harness.Uploads(srv, fakeserver.Receiver), "gc", "uploads to /ycrash-receiver by dt")
	harness.RequireNoViolations(t, srv)
}
