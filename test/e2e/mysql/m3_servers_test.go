//go:build e2e

package mysql

import (
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/dbfaults"
	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestM3MonitorsEachServerOnItsHost(t *testing.T) {
	t.Parallel()

	// MySQL 8.4, which the other tests run, is left out.
	for _, tc := range []struct {
		image       string
		hostUploads map[string]int
	}{
		{"mysql:8.0", hostUploads()},
		{"mysql:9.7", hostUploads()},
		{"mysql:26", hostUploads()},
		{"percona/percona-server:8.0", hostUploads(psAndSysctlUploads...)},
		{"percona/percona-server:8.4", hostUploads(psAndSysctlUploads...)},
		{"percona/percona-server:9.7", hostUploads(psAndSysctlUploads...)},
	} {
		t.Run(tc.image, func(t *testing.T) {
			t.Parallel()

			dir := harness.TestDir(t)
			db := startDatabase(t, dir, databaseOptions{Image: tc.image, DockerOptions: []string{harness.ContainerHostOption}})
			faults := db.faults(t, dir)

			opts := withPlantedValues(serverOptions(), faults)
			opts.FinReplies = fullCaptureInReply(4)
			srv, server := harness.StartServerForContainers(t, dir, opts)
			config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

			agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
			harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })

			// While monitored, the server logs an error that carries a value and a deadlock
			// report, and a session waits for a row past the next cycle's start.
			ctx := t.Context()
			require.NoError(t, faults.EventError(ctx, "while_monitored"))
			require.NoError(t, faults.Deadlock(ctx))

			wait, err := faults.LockWait(ctx, 70*time.Second)
			require.NoError(t, err)

			agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
			res := agent.Stop(t, syscall.SIGTERM)
			require.NoError(t, wait(), "the waiting session's end")

			assert.Zero(t, res.ExitCode, "yc's exit code")
			assertSamplesComplete(t, srv, 3)
			assertOnTheHost(t, srv)
			assertAgentInstrumented(t, srv, "NO")
			assertTextsSentOnce(t, srv)
			assertBlockedCounted(t, srv)
			assert.Contains(t, logErrorLines(t, samples(srv)), eventErrorLine("while_monitored"),
				"the samples' log_error_lines")

			assertFullCapture(t, srv, res.Console, tc.hostUploads)

			history := string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory"))
			assert.Contains(t, history, eventErrorLine("while_monitored"), "my_log_history.txt as the server received it")
			assert.Contains(t, history, deadlockStatement, "my_log_history.txt as the server received it")
			assertConsoleClean(t, res.Console)
			harness.RequireEveryRequest(t, srv, 200)
			harness.RequireNoViolations(t, srv)
		})
	}
}

func TestM3MonitorsMariaDBThoughItIsNotSupported(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{
		Image:                     "mariadb:11.4",
		DockerOptions:             []string{harness.ContainerHostOption},
		WithoutDocumentedSettings: true,
		WithoutSetupActorsRow:     true,
	})
	faults := db.faults(t, dir)

	opts := withPlantedValues(serverOptions(), faults)
	opts.FinReplies = fullCaptureInReply(3)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	db.eventErrorInLog(t, faults, "on_mariadb")
	require.NoError(t, faults.Deadlock(t.Context()))

	agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")
	assert.Contains(t, db.errorLogText(t), faults.Prefix()+"-event-on_mariadb",
		"the raw error log holds the event's planted value")

	// The samples still come, each saying what it could not read, and name the server.
	sent := samples(srv)
	require.NotEmpty(t, sent, "samples")

	for _, sample := range sent[:len(sent)-1] {
		assert.Equal(t, "complete", harness.SampleStatus(harness.RequestBody(t, sample)), "sample %d's status", sample.Seq)
	}

	first := harness.RequestBody(t, sent[0])
	assert.Regexp(t, `(?m)^# capture_id=\S+ target_id=`+targetID+` engine=mysql engine_version=\S*MariaDB`, first,
		"the first sample's capture lines")
	assert.Regexp(t, sameHostMeasured, harness.Block(first, "agent"), "the first sample's agent block")
	assert.Contains(t, res.Console, "which the MySQL capture does not support", "the console")

	// The server block's read fails in every cycle, so no read names the directories.
	assert.Contains(t, harness.Block(first, "host_volumes"), " reason=settings_unread ", "the first sample's host_volumes")

	// MariaDB writes its entries in a shape of its own, which the history replaces whole.
	assertFullCapture(t, srv, res.Console, hostUploads(psAndSysctlUploads...))

	history := string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory"))
	assert.NotContains(t, history, "["+dbfaults.Schema+".on_mariadb] Duplicate", "my_log_history.txt")
	assert.Regexp(t, `untimed_lines_replaced=[1-9]`, history, "my_log_history.txt")
	assertConsoleClean(t, res.Console)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
