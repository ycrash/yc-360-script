//go:build e2e

package postgres

import (
	"fmt"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/test/e2e/harness"
)

func TestM3ContinuesThroughADatabaseRestart(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentOnAnotherMachine(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))

	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })
	db.container.Stop(t)

	before := len(samples(srv))
	harness.WaitUntil(t, 3*period, "two samples while the database is down", func() bool {
		return len(samples(srv)) >= before+2
	})
	db.container.Start(t)
	db.waitReady(t)

	down := len(samples(srv))
	harness.WaitUntil(t, 3*period, "a sample after the database is back", func() bool {
		return len(samples(srv)) > down
	})
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	assert.Equal(t, "complete", harness.SampleStatus(harness.RequestBody(t, sent[0])), "the first sample's status")

	for _, sample := range sent[before:down] {
		assert.Contains(t, []string{"connection_lost", "connect_failed"}, harness.SampleStatus(harness.RequestBody(t, sample)),
			"the status of sample %d, sent while the database was down", sample.Seq)
	}

	assert.Equal(t, "complete", harness.SampleStatus(harness.RequestBody(t, sent[down])),
		"the status of the first sample after the restart")
	assert.Contains(t, res.Console,
		fmt.Sprintf("PostgreSQL connection failed: nothing is accepting connections at host.docker.internal:%d.", db.port),
		"the console")
	assert.Contains(t, res.Console, "PostgreSQL connection restored after ", "the console")
	assert.Equal(t, 1, strings.Count(res.Console, "The PostgreSQL server log is not read"),
		"lines that say the log is not read, across the restart and its new log file")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3ContinuesWhenTheServerHasNoFreeConnection(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{ServerOptions: []string{"-c", "max_connections=20"}})
	faults := db.faults(t, dir)
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentOnAnotherMachine(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// Another application takes every connection the server has for roles like the agent's.
	release, _, err := faults.FillConnections(t.Context())
	require.NoError(t, err)

	full := len(samples(srv))
	harness.WaitUntil(t, 3*period, "two samples while the server has no free connection", func() bool {
		return len(samples(srv)) >= full+2
	})
	release()

	agent.Stop(t, syscall.SIGTERM)

	// The held connection goes on reading; each new connection the health check opens
	// is refused, and the sample records why.
	for _, sample := range samples(srv)[full : full+2] {
		body := harness.RequestBody(t, sample)
		check := harness.Block(body, "health_check")
		assert.Equal(t, "complete", harness.SampleStatus(body), "sample %d's status", sample.Seq)
		assert.Regexp(t, `(?m)^1,.*,too_many_connections,`+regexp.QuoteMeta("FATAL: remaining connection slots are "+
			"reserved for roles with the SUPERUSER attribute (SQLSTATE 53300)"), check,
			"sample %d's health check records the refusal", sample.Seq)
		assert.Contains(t, check, " rows=1 ", "sample %d's health check is not retried", sample.Seq)
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3StartsANewRunWhenItsConnectionIsEnded(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentOnAnotherMachine(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// A DBA ends the connection the agent holds from cycle to cycle: its oldest session,
	// since a cycle's health check closes its own once answered.
	ended := db.exec(t, "SELECT count(pg_terminate_backend(pid)) FROM (SELECT pid FROM pg_stat_activity "+
		"WHERE usename = '"+monitorUser+"' AND application_name = 'yCrash-DB-Agent' ORDER BY backend_start LIMIT 1) s")
	require.Equal(t, "1", strings.TrimSpace(ended), "connections ended")

	harness.WaitUntil(t, 3*period, "two samples after the connection was ended", func() bool {
		return len(samples(srv)) >= 3
	})
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	first, lost, next := harness.RequestBody(t, sent[0]), harness.RequestBody(t, sent[1]), harness.RequestBody(t, sent[2])

	// The next cycle finds the connection gone and says why; the one after opens another,
	// which starts a new run and sends the statement texts again.
	assert.Equal(t, "connection_lost", harness.SampleStatus(lost), "the status of the sample after the connection was ended")
	assert.Contains(t, harness.ClosingLine(lost), "terminating connection due to administrator command (SQLSTATE 57P01)",
		"the closing line of the sample after the connection was ended")
	assert.Contains(t, res.Console, "PostgreSQL connection lost: FATAL: terminating connection due to administrator "+
		"command (SQLSTATE 57P01). The next cycle opens a new connection.", "the console")

	firstRun, _ := harness.SampleIDs(first)
	lostRun, lostID := harness.SampleIDs(lost)
	nextRun, nextID := harness.SampleIDs(next)
	assert.Equal(t, firstRun, lostRun, "the capture_id of the sample that found the connection gone")
	assert.Equal(t, "2", lostID, "the sample_id of the sample that found the connection gone")
	assert.Equal(t, "complete", harness.SampleStatus(next), "the status of the sample on a new connection")
	assert.NotEqual(t, firstRun, nextRun, "the capture_id of the sample on a new connection")
	assert.Equal(t, "1", nextID, "the sample_id of the sample on a new connection")
	assert.Subset(t, statementTexts(next), statementTexts(first), "statement texts in the sample on a new connection")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3ContinuesThroughAFrozenDatabase(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentOnAnotherMachine(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// The database stops answering without closing anything.
	db.container.Pause(t)

	frozen := len(samples(srv))
	harness.WaitUntil(t, 3*period, "two samples while the database is frozen", func() bool {
		return len(samples(srv)) >= frozen+2
	})
	db.container.Unpause(t)

	thawed := len(samples(srv))
	harness.WaitUntil(t, 3*period, "a sample after the database answers again", func() bool {
		return len(samples(srv)) > thawed
	})
	agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)

	// Each cycle that starts while the database is frozen ends by its deadline, 30s after
	// its start at 40s, and says why it is incomplete; none runs into the next.
	for _, sample := range sent[frozen:thawed] {
		body := harness.RequestBody(t, sample)
		assert.Contains(t, []string{"connection_lost", "connect_failed"}, harness.SampleStatus(body),
			"the status of sample %d, sent while the database was frozen", sample.Seq)
		assert.Less(t, sample.Time.Sub(harness.ScheduledStart(t, body)), 31*time.Second,
			"time from sample %d's start to its arrival", sample.Seq)
	}

	assert.Equal(t, "complete", harness.SampleStatus(harness.RequestBody(t, sent[thawed])),
		"the status of the first sample after the database answers")

	for i := 1; i < len(sent); i++ {
		body := harness.RequestBody(t, sent[i])
		assert.Equal(t, period, harness.ScheduledStart(t, body).Sub(harness.ScheduledStart(t, harness.RequestBody(t, sent[i-1]))),
			"time between the starts of samples %d and %d", sent[i-1].Seq, sent[i].Seq)
		assert.Regexp(t, harness.NoCyclesSkipped, harness.ClosingLine(body), "sample %d's closing line", sent[i].Seq)
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3StopsWithinTheMarginWhileTheDatabaseIsFrozen(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentOnAnotherMachine(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// The database freezes before the next cycle, which is stopped 3s after it starts,
	// its first read waiting on a database that never answers.
	db.container.Pause(t)
	time.Sleep(time.Until(harness.ScheduledStart(t, harness.RequestBody(t, samples(srv)[0])).Add(period + 3*time.Second)))

	signalled := time.Now()
	agent.Stop(t, syscall.SIGTERM)
	took := time.Since(signalled)

	// A stop starts no further read and waits for the cycle at most the margin before its
	// deadline, 10s at 40s; the read running ends at its own 10s limit, so the sample is
	// sent within it.
	assert.Less(t, took, 12*time.Second, "time from SIGTERM to exit")

	sent := samples(srv)
	if assert.Len(t, sent, 2, "samples") {
		assert.Equal(t, "connection_lost", harness.SampleStatus(harness.RequestBody(t, sent[1])),
			"the status of the cycle stopped while the database was frozen")
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
