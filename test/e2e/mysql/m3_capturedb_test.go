//go:build e2e

package mysql

import (
	"fmt"
	"path/filepath"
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

// historyBlockHeader finds the header line of each block of my_log_history.txt, one per
// log file.
var historyBlockHeader = regexp.MustCompile(`(?m)^# engine=mysql source=my_log_history .* log_path=\S+`)

// eventErrorLine is the line the server logs for the injector's event name, its duplicate
// value replaced.
func eventErrorLine(name string) string {
	return "[ERROR] [MY-010045] [Server] Event Scheduler: [root@%][yc_faults." + name + "] Duplicate entry '<redacted>'"
}

// hostUploads is what a full capture on the database's host sends: fullCaptureUploads,
// the host's files and more. MySQL's images have no ps or sysctl to send.
func hostUploads(more ...string) map[string]int {
	want := fullCaptureUploads()
	for _, dt := range append([]string{"top", "vmstat", "ns", "df", "dmesg"}, more...) {
		want[dt] = 1
	}

	return want
}

// psAndSysctlUploads are the data types a full capture on the database's host adds where
// the image has ps and sysctl, as Percona Server's and MariaDB's do.
var psAndSysctlUploads = []string{"ps", "kernel"}

// deadlockTransaction finds each transaction of a deadlock report as the server logs it at
// the default verbosity, its statement with its values replaced.
var deadlockTransaction = regexp.MustCompile(`(?m)^TRANSACTION \d+, ACTIVE .*\n(?:.*\n){3}` +
	regexp.QuoteMeta(`UPDATE yc_faults.items SET note = '<redacted>' WHERE id = <redacted>`) + `$`)

// The rows that say how the agent found that it shares the server's host. The image's
// entrypoint starts mysqld's process before the server, whose start its threads match; a
// server started by mysqld --daemonize starts with its process.
const (
	sameHostByThreadStart  = "agent_on_db_host_by,thread_start_time\n"
	sameHostByProcessStart = "agent_on_db_host_by,process_start_time\n"
)

// dataDirectoryRow finds the data directory's row in a sample's host_volumes block.
var dataDirectoryRow = regexp.MustCompile(`(?m)^datadir,/var/lib/mysql,\d+,\d+,$`)

// logErrorLines returns the log_error_lines blocks of every sample in sent.
func logErrorLines(t *testing.T, sent []fakeserver.Request) string {
	t.Helper()

	var b strings.Builder
	for _, sample := range sent {
		b.WriteString(harness.Block(harness.RequestBody(t, sample), "log_error_lines"))
	}

	return b.String()
}

func TestM3RunsTheFullCaptureTheServerAsksFor(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
	faults := db.faults(t, dir)

	// Before the agent starts, the server logs an error that carries a value, and a
	// deadlock report.
	ctx := t.Context()
	require.NoError(t, faults.EventError(ctx, "before_monitoring"))
	require.NoError(t, faults.Deadlock(ctx))

	opts := withPlantedValues(serverOptions(), faults)
	opts.FinReplies = []fakeserver.FinReply{{}, {Actions: []string{"capture-db " + targetID}}, {}}
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))

	// The samples read the log from where it ended when monitoring started, and follow it
	// across a rotation.
	harness.WaitUntil(t, 2*time.Minute, "the first sample", func() bool { return len(samples(srv)) >= 1 })
	db.rotateLog(t)
	require.NoError(t, faults.EventError(ctx, "after_rotation"))

	agent.WaitForConsole(t, "The server asked for a full capture of the database "+targetID+", for the incident at",
		4*time.Minute)

	// A deadlock after the log history has read the log is the deadlock tail's to copy.
	harness.WaitUntil(t, time.Minute, "the log history's read", func() bool {
		out, err := db.container.TryExec("sh", "-c", "cat "+harness.ContainerRunDir+"/yc-db-*/my_log_history.txt")

		return err == nil && strings.Contains(out, " sample=1 ")
	})
	require.NoError(t, faults.Deadlock(ctx))

	agent.WaitForConsole(t, "The full capture of the database "+targetID+" has ended.", 5*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Contains(t, res.Console, "the samples continue while it runs", "the console")
	assert.Equal(t, hostUploads(), harness.Uploads(srv, fakeserver.Receiver), "the full capture's uploads by dt")
	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")
	meta := string(harness.Body(t, srv, fakeserver.Receiver, "myMeta"))
	assert.Contains(t, meta, "agent_on_db_host,yes\n", "the full capture's my_metadata.txt as the server received it")
	assert.Contains(t, meta, sameHostByThreadStart,
		"the full capture's my_metadata.txt as the server received it")

	// The samples go on beside the full capture, and say it is running. Each measures
	// that it runs on the database's host; each whole one ends with the sizes of the
	// volumes the database writes to.
	during := 0

	for _, sample := range samples(srv) {
		body := harness.RequestBody(t, sample)

		if strings.Contains(body, "deep_capture_running,true") {
			during++
		}

		assert.Contains(t, body, "agent_on_db_host,yes\n", "sample %d", sample.Seq)
		assert.Contains(t, body, sameHostByThreadStart, "sample %d", sample.Seq)

		if harness.SampleStatus(body) == "complete" {
			assert.Regexp(t, dataDirectoryRow, harness.Block(body, "host_volumes"), "sample %d", sample.Seq)
		}
	}

	assert.Positive(t, during, "samples sent while the full capture ran")

	monitoring := harness.Uploads(srv, fakeserver.M3Receiver)
	assert.Positive(t, monitoring["top"], "top sent with the samples")
	assert.Positive(t, monitoring["df"], "df sent with the samples")

	// The samples carry the errors logged while monitoring, their values replaced, and
	// none logged before it started.
	lines := logErrorLines(t, samples(srv))
	assert.Contains(t, lines, eventErrorLine("after_rotation"), "the samples' log_error_lines")
	assert.NotContains(t, lines, "before_monitoring", "the samples' log_error_lines")

	// The full capture's history holds what was logged before the incident, from both
	// files of the rotation, with its values replaced.
	history := string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory"))
	for _, name := range []string{"before_monitoring", "after_rotation"} {
		assert.Contains(t, history, eventErrorLine(name), "my_log_history.txt as the server received it")
	}

	assert.Len(t, historyBlockHeader.FindAllString(history, -1), 2, "log files in my_log_history.txt")
	assert.Len(t, deadlockTransaction.FindAllString(history, -1), 2,
		"the two transactions of the deadlock before the incident in my_log_history.txt")

	// The deadlock while the capture ran is in its deadlock file alone, its values replaced.
	deadlocks := string(harness.Body(t, srv, fakeserver.Receiver, "myDeadlocks"))
	assert.Len(t, deadlockTransaction.FindAllString(deadlocks, -1), 2,
		"the two transactions of the deadlock while the capture ran in my_deadlocks.txt")

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3OnTheDatabaseHostCarriesWhatItKnowsThroughAnOutage(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{
		DockerOptions:               []string{harness.ContainerHostOption},
		KeepRunningAfterServerStops: true,
	})
	faults := db.faults(t, dir)

	// Before the agent starts, the server logs an error that carries a value, and a
	// deadlock report.
	ctx := t.Context()
	require.NoError(t, faults.EventError(ctx, "before_outage"))
	require.NoError(t, faults.Deadlock(ctx))

	opts := withPlantedValues(serverOptions(), faults)
	// The server asks for a full capture in its third reply; the database is down from
	// the first.
	opts.FinReplies = []fakeserver.FinReply{{}, {}, {Actions: []string{"capture-db " + targetID}}, {}}
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))

	// MySQL stops once the first cycle has ended; the agent beside it goes on.
	harness.WaitUntil(t, 2*hostPeriod, "the first cycle's end", func() bool {
		return len(harness.RequestsTo(srv, fakeserver.M3Fin)) >= 1
	})

	stopped := time.Now()
	db.stopServer(t)

	agent.WaitForConsole(t, "The server asked for a full capture of the database "+targetID+", for the incident at",
		4*hostPeriod)
	agent.WaitForConsole(t, "The full capture of the database "+targetID+" has ended.", 5*time.Minute)

	// Once the full capture has ended, MySQL starts again and logs an error that carries
	// a value.
	db.startServer(t)

	started := time.Now()
	require.NoError(t, faults.EventError(ctx, "after_restart"))

	harness.WaitUntil(t, 3*hostPeriod, "a sample with what was logged after the restart", func() bool {
		return strings.Contains(logErrorLines(t, samples(srv)), "after_restart")
	})
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	statuses := make([]string, len(sent))

	for i, sample := range sent {
		statuses[i] = harness.SampleStatus(harness.RequestBody(t, sample))
	}

	outageStart := slices.IndexFunc(statuses, func(status string) bool { return status != "complete" })
	require.Positive(t, outageStart, "complete samples before the outage: %v", statuses)

	outageEnd := outageStart + slices.Index(statuses[outageStart:], "complete")
	require.Greater(t, outageEnd, outageStart+1, "samples sent while the database was down: %v", statuses)

	for _, sample := range sent[:outageStart] {
		assert.Contains(t, harness.RequestBody(t, sample), sameHostByThreadStart,
			"sample %d, before the outage", sample.Seq)
	}

	// The outage's first cycle finds its connection ended by the shutdown, and each one
	// after it is refused.
	assert.Equal(t, "connection_lost", statuses[outageStart], "the status of the outage's first sample")
	assert.Contains(t, harness.ClosingLine(harness.RequestBody(t, sent[outageStart])),
		`connection_error="invalid connection: unexpected EOF"`, "the outage's first sample's closing line")
	assert.Contains(t, res.Console, "MySQL connection lost: invalid connection: unexpected EOF. The next cycle opens a new "+
		"connection.", "the console")

	for i := outageStart + 1; i < outageEnd; i++ {
		assert.Equal(t, "connect_failed", statuses[i], "the status of sample %d, while the database was down", sent[i].Seq)
	}

	failed := "1 failed cycle"
	if n := outageEnd - outageStart - 1; n > 1 {
		failed = fmt.Sprintf("%d failed cycles", n)
	}

	assert.Contains(t, res.Console, "MySQL connection restored after "+failed+" (unreachable since ", "the console")
	assert.NotContains(t, res.Console, "The MySQL error log", "the console: the log is read throughout")

	// Each keeps the last answer the agent measured, ends with the volumes the database
	// writes to, and still reads the log.
	for _, sample := range sent[outageStart:outageEnd] {
		body := harness.RequestBody(t, sample)
		assert.Contains(t, body, "agent_on_db_host,yes\n", "sample %d, while the database was down", sample.Seq)
		assert.Contains(t, body, "agent_on_db_host_by,carried\n", "sample %d, while the database was down", sample.Seq)
		assert.Regexp(t, dataDirectoryRow, harness.Block(body, "host_volumes"), "sample %d", sample.Seq)
		assert.Regexp(t, `(?m)^# sample_id=.* matched=\d+`, harness.Block(body, "log_error_lines"),
			"sample %d's log block, while the database was down", sample.Seq)
	}

	// top and df go on with the samples while the database is down.
	for _, dt := range []string{"top", "df"} {
		n := 0

		for _, r := range harness.RequestsTo(srv, fakeserver.M3Receiver) {
			if r.DT == dt && r.Time.After(stopped) && r.Time.Before(started) {
				n++
			}
		}

		assert.Positive(t, n, "%s sent while the database was down", dt)
	}

	// The full capture, with no server to read, takes the cycles' answer and the error
	// log's settings: it sends the host's files, the log before the incident, and a
	// deadlock tail that read the cycles' log.
	assert.Equal(t, hostUploads(), harness.Uploads(srv, fakeserver.Receiver), "the full capture's uploads by dt")
	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")
	assert.Contains(t, res.Console, "MySQL connection failed: nothing is accepting connections at 127.0.0.1:3306.",
		"the console")

	meta := string(harness.Body(t, srv, fakeserver.Receiver, "myMeta"))
	assert.Contains(t, meta, "source=my_metadata_agent", "the full capture's my_metadata.txt")
	assert.Contains(t, meta, "agent_on_db_host_by,carried\n", "the full capture's my_metadata.txt")
	assert.Contains(t, meta, errorLog, "the full capture's my_metadata.txt")

	deadlocks := string(harness.Body(t, srv, fakeserver.Receiver, "myDeadlocks"))
	assert.Contains(t, deadlocks, "log_path="+errorLog, "the full capture's my_deadlocks.txt")
	assert.Contains(t, deadlocks, "status=connect_failed", "the full capture's my_deadlocks.txt")

	history := string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory"))
	assert.Contains(t, history, eventErrorLine("before_outage"), "my_log_history.txt as the server received it")
	assert.Len(t, deadlockTransaction.FindAllString(history, -1), 2,
		"the two transactions of the deadlock before the incident in my_log_history.txt")

	// After the restart the samples measure again on a new connection, so a new run, and
	// read what was logged since, its values replaced.
	firstCaptureID, _ := harness.SampleIDs(harness.RequestBody(t, sent[0]))
	restartCaptureID, restartSampleID := harness.SampleIDs(harness.RequestBody(t, sent[outageEnd]))
	assert.NotEqual(t, firstCaptureID, restartCaptureID, "the capture_id of the first sample after the restart")
	assert.Equal(t, "1", restartSampleID, "the sample_id of the first sample after the restart")
	assert.Contains(t, harness.RequestBody(t, sent[outageEnd]), sameHostByProcessStart,
		"the first sample after the restart, whose server's process started with it")
	assert.Contains(t, logErrorLines(t, sent[outageEnd:]), eventErrorLine("after_restart"),
		"the log_error_lines of the samples after the restart")

	// Every cycle starts on the period's clock, and none is skipped.
	first := harness.ScheduledStart(t, harness.RequestBody(t, sent[0]))
	for _, sample := range sent {
		body := harness.RequestBody(t, sample)
		assert.Zero(t, harness.ScheduledStart(t, body).Sub(first)%hostPeriod,
			"sample %d's start, on the %s clock", sample.Seq, hostPeriod)
		assert.Regexp(t, harness.NoCyclesSkipped, harness.ClosingLine(body), "sample %d's closing line", sample.Seq)
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3StopEndsAFullCaptureAndActsOnlyOnItsOwnDatabase(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})

	// The second reply asks for everything at once, each action with an incident time; the
	// third asks again while that capture runs.
	opts := serverOptions()
	opts.FinReplies = []fakeserver.FinReply{
		{},
		{
			Actions: []string{"capture 4242", "capture-db other-db", "capture-db " + targetID, "capture-db " + targetID},
			Timestamps: []string{"2026-12-09T01-00-00", "2026-12-09T01-00-01", "2026-12-09T01-00-02",
				"2026-12-09T01-00-03"},
		},
		{Actions: []string{"capture-db " + targetID}},
		{},
	}
	srv, server := harness.StartServerForContainers(t, dir, opts)
	// The full capture runs past the next cycle.
	config := db.config(t, dir, fromAnotherMachine, period, 3*time.Minute)

	agent := startAgentOnAnotherMachine(t, dir, monitorArgs(config, server, srv.APIKey()))
	agent.WaitForConsole(t, "a full capture of this database has been running since", 4*period)

	// A stop ends the capture early, which sends what it has.
	signalled := time.Now()
	res := agent.Stop(t, syscall.SIGTERM)
	took := time.Since(signalled)

	for _, line := range []string{
		`Ignored the server's action "capture 4242": this installation monitors the database ` + targetID +
			", and a process is captured by its application's own installation.",
		`Ignored the server's action "capture-db other-db": it names another database; this installation monitors ` +
			targetID + ".",
		`Ignored the server's action "capture-db ` + targetID + `": the same reply already asked for this capture.`,
		"The server asked for a full capture of the database " + targetID + ", for the incident at 2026-12-09T01-00-02.",
	} {
		assert.Contains(t, res.Console, line, "the console")
	}

	assert.Less(t, took, 12*time.Second, "time from SIGTERM to exit during a full capture")
	assert.Equal(t, fullCaptureUploads(), harness.Uploads(srv, fakeserver.Receiver), "the full capture's uploads by dt")
	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")

	for _, r := range harness.RequestsTo(srv, fakeserver.Receiver) {
		assert.Equal(t, "2026-12-09T01-00-02", r.Query.Get("ts"), "the ts= of the full capture's %s upload", r.DT)
	}

	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "mySessions")), " status=cancelled ",
		"the stopped capture's my_sessions.txt")

	// From another machine the full capture sends no host data, and says why.
	meta := string(harness.Body(t, srv, fakeserver.Receiver, "myMeta"))
	assert.NotContains(t, meta, "agent_on_db_host,yes\n", "the full capture's my_metadata.txt")
	assert.Regexp(t, `(?m)^agent_on_db_host_reason,\w+$`, meta, "the full capture's my_metadata.txt")
	assert.Contains(t, meta, "host_artifacts,skipped\n", "the full capture's my_metadata.txt")

	left, err := filepath.Glob(filepath.Join(dir, "yc-db-*"))
	require.NoError(t, err)
	assert.Empty(t, left, "full capture directories left behind")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
