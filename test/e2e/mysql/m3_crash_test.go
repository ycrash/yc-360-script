//go:build e2e

package mysql

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// crashStatement is a statement that runs a minute, over several lines, with planted
// values, as an application's query does.
func crashStatement(prefix, number string) string {
	return fmt.Sprintf("SELECT SLEEP(60),\n  '%[1]s-crash-2' AS a,\n  %[2]s AS card_no,\n  '%[1]s-crash-4' AS c\nFROM DUAL",
		prefix, number)
}

// crashReportMarker is in the first line of a crash report, whatever the server's version.
const crashReportMarker = "mysqld got signal 11"

var (
	// undatedCrashStart finds the first line of a crash report up to MySQL 8.0.30, which
	// carries a time of day and no date.
	undatedCrashStart = regexp.MustCompile(`(?m)^\d{2}:\d{2}:\d{2} UTC - mysqld got signal 11`)
	// queryLine finds a crash report's line that carries the statement.
	queryLine = regexp.MustCompile(`(?m)^Query \(.*$`)
)

// uploadsAfterRestart returns what a full capture of a server restarted while monitored
// sends: the host's files only where the capture's own my_metadata.txt answered yes. The
// process start the agent works out from /proc follows the machine's clock, which can
// move it away from a restarted server's own start while the server runs.
func uploadsAfterRestart(t *testing.T, srv *fakeserver.Server) map[string]int {
	t.Helper()

	if strings.Contains(string(harness.Body(t, srv, fakeserver.Receiver, "myMeta")), "\nagent_on_db_host,yes\n") {
		return hostUploads()
	}

	t.Log("the full capture did not establish that it runs on the database's host; no host files expected")

	return fullCaptureUploads()
}

// statusCounts counts the samples the server received by status.
func statusCounts(t *testing.T, srv *fakeserver.Server) map[string]int {
	t.Helper()

	counts := map[string]int{}
	for _, sample := range samples(srv) {
		counts[harness.SampleStatus(harness.RequestBody(t, sample))]++
	}

	return counts
}

// assertQueryLinePlanted checks that the raw log's Query line holds a planted value, so
// that a test of its redaction can fail.
func assertQueryLinePlanted(t *testing.T, raw, value string) {
	t.Helper()

	assert.True(t, slices.ContainsFunc(queryLine.FindAllString(raw, -1), func(line string) bool {
		return strings.Contains(line, value)
	}), "the raw error log's Query line holds the planted value")
}

func TestM3SendsACrashReportWithoutTheStatementsValues(t *testing.T) {
	t.Parallel()

	for _, image := range []string{"mysql:8.0", "mysql:8.4", "mysql:9.7"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()

			dir := harness.TestDir(t)
			db := startDatabase(t, dir, databaseOptions{
				Image:                       image,
				DockerOptions:               []string{harness.ContainerHostOption},
				KeepRunningAfterServerStops: true,
			})
			faults := db.faults(t, dir)
			number := plantedNumber()

			opts := withPlantedValues(serverOptions(), faults, number)
			opts.FinReplies = fullCaptureInReply(5)
			srv, server := harness.StartServerForContainers(t, dir, opts)
			config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

			agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
			harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })

			// The server crashes while it runs a statement, starts again, and logs an error
			// that carries a value.
			db.crashWhileRunning(t, crashStatement(faults.Prefix(), number))
			require.NoError(t, faults.EventError(t.Context(), "after_crash"))

			agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
			res := agent.Stop(t, syscall.SIGTERM)

			assert.Zero(t, res.ExitCode, "yc's exit code")
			assertQueryLinePlanted(t, db.errorLogText(t), number)

			// The cycle after the crash finds its connection gone; the samples carry the
			// crash report, its statement's values replaced.
			counts := statusCounts(t, srv)
			assert.Positive(t, counts["connection_lost"], "samples that found the connection gone: %v", counts)
			assert.GreaterOrEqual(t, counts["complete"], 3, "complete samples: %v", counts)

			lines := logErrorLines(t, samples(srv))
			assert.Contains(t, lines, crashReportMarker, "the samples' log_error_lines")
			assert.Regexp(t, queryLine, lines, "the samples' log_error_lines")

			assertFullCapture(t, srv, res.Console, uploadsAfterRestart(t, srv))

			history := string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory"))
			assert.Contains(t, history, crashReportMarker, "my_log_history.txt as the server received it")
			assert.Regexp(t, queryLine, history, "my_log_history.txt as the server received it")
			assert.Contains(t, history, eventErrorLine("after_crash"), "my_log_history.txt as the server received it")
			assertConsoleClean(t, res.Console)
			harness.RequireEveryRequest(t, srv, 200)
			harness.RequireNoViolations(t, srv)
		})
	}
}

func TestM3SendsTheUndatedCrashReportsOfMySQL8027(t *testing.T) {
	t.Parallel()

	// The image exists for amd64 only. The agent runs on another machine that mounts the
	// server's log directory at the same path, so that it runs on this machine's
	// architecture and still reads the log.
	dir := harness.TestDir(t)
	logs := harness.CreateVolume(t)
	db := startDatabase(t, dir, databaseOptions{
		Image:                       "mysql:8.0.27",
		DockerOptions:               []string{"--platform", "linux/amd64"},
		LogVolume:                   logs,
		KeepRunningAfterServerStops: true,
	})
	faults := db.faults(t, dir)
	number := plantedNumber()

	opts := withPlantedValues(serverOptions(), faults, number)
	opts.FinReplies = fullCaptureInReply(7)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, fromAnotherMachine, period, time.Minute)

	machine := anotherMachine(t, dir, "-v", logs+":"+path.Dir(errorLog))
	agent := startAgentIn(t, machine, dir, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// The server crashes twice: once alone, and once directly after a deadlock report.
	db.crashWhileRunning(t, crashStatement(faults.Prefix(), number))

	afterFirst := len(samples(srv))
	harness.WaitUntil(t, 3*period, "a sample after the first crash", func() bool { return len(samples(srv)) > afterFirst })
	require.NoError(t, faults.Deadlock(t.Context()))
	db.crashWhileRunning(t, crashStatement(faults.Prefix(), number))

	agent.WaitForConsole(t, fullCaptureEnded, 10*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")

	raw := db.errorLogText(t)
	assert.Len(t, undatedCrashStart.FindAllString(raw, -1), 2, "undated crash reports in the raw error log")
	assertQueryLinePlanted(t, raw, number)

	lines := logErrorLines(t, samples(srv))
	assert.Regexp(t, undatedCrashStart, lines, "the samples' log_error_lines")
	assert.Regexp(t, queryLine, lines, "the samples' log_error_lines")

	assertFullCapture(t, srv, res.Console, fullCaptureUploads())

	history := string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory"))
	assert.Len(t, undatedCrashStart.FindAllString(history, -1), 2, "crash reports in my_log_history.txt")
	assert.Len(t, queryLine.FindAllString(history, -1), 2, "Query lines in my_log_history.txt")
	assert.Contains(t, history, deadlockStatement, "my_log_history.txt as the server received it")
	assertConsoleClean(t, res.Console)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3CutsTheCrashReportOfAStatementOfSeveralMegabytes(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{
		DockerOptions:               []string{harness.ContainerHostOption},
		KeepRunningAfterServerStops: true,
	})
	faults := db.faults(t, dir)
	number := plantedNumber()

	opts := withPlantedValues(serverOptions(), faults, number)
	opts.FinReplies = fullCaptureInReply(5)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// A statement of about 3 MB on one line, 70,000 rows each with a planted value, which
	// the crash report's Query line holds whole.
	rows := make([]string, 70000)
	for i := range rows {
		rows[i] = fmt.Sprintf("%d,'%s-bulk-%06d',%s", i, faults.Prefix(), i, number)
	}

	db.crashWhileRunning(t, "SELECT SLEEP(60) /* long statement */, COUNT(*) FROM (VALUES ROW("+
		strings.Join(rows, "),ROW(")+")) AS v(a,b,c)")

	agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")

	raw := db.errorLogText(t)
	assertQueryLinePlanted(t, raw, number)
	assert.Greater(t, len(queryLine.FindString(raw)), 1<<21, "the raw error log's Query line's length")

	// No line the agent sends is longer than 256 KiB; the Query line, cut, says so.
	const longest = 256<<10 + 16

	lines := logErrorLines(t, samples(srv))
	assert.Regexp(t, `(?m)^Query \(.*\.\.\.$`, lines, "the samples' log_error_lines")
	assert.LessOrEqual(t, longestLine(lines), longest, "the longest line of the samples' log_error_lines")

	assertFullCapture(t, srv, res.Console, uploadsAfterRestart(t, srv))

	history := string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory"))
	assert.Regexp(t, `events_truncated=[1-9]`, history, "my_log_history.txt as the server received it")
	assert.LessOrEqual(t, longestLine(history), longest, "the longest line of my_log_history.txt")
	assertConsoleClean(t, res.Console)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

// longestLine returns the length of text's longest line.
func longestLine(text string) int {
	longest := 0
	for line := range strings.Lines(text) {
		longest = max(longest, len(strings.TrimSuffix(line, "\n")))
	}

	return longest
}
