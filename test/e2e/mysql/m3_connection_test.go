//go:build e2e

package mysql

import (
	"fmt"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/test/e2e/harness"
)

func TestM3StartsANewRunWhenItsConnectionIsKilled(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, fromAnotherMachine, period, period)

	agent := startAgentOnAnotherMachine(t, dir, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// A DBA kills the connection the agent holds from cycle to cycle: the monitoring
	// user's oldest, since a cycle's health check closes its own once answered.
	var heldID int64
	require.NoError(t, db.root.QueryRowContext(t.Context(), "SELECT MIN(PROCESSLIST_ID) FROM performance_schema.threads "+
		"WHERE PROCESSLIST_USER = '"+monitorUser+"'").Scan(&heldID))
	db.exec(t, fmt.Sprintf("KILL %d", heldID))

	harness.WaitUntil(t, 3*period, "two samples after the connection was killed", func() bool {
		return len(samples(srv)) >= 3
	})
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	first, lost, next := harness.RequestBody(t, sent[0]), harness.RequestBody(t, sent[1]), harness.RequestBody(t, sent[2])

	// The next cycle finds the connection gone and says why; the one after opens another,
	// which starts a new run and sends the statement texts again.
	assert.Equal(t, "connection_lost", harness.SampleStatus(lost),
		"the status of the sample after the connection was killed")
	assert.Contains(t, harness.ClosingLine(lost), `connection_error="invalid connection: unexpected EOF"`,
		"the closing line of the sample after the connection was killed")
	assert.Contains(t, res.Console, "MySQL connection lost: the server closed the connection. The next cycle opens a "+
		"new connection.", "the console")

	firstCaptureID, _ := harness.SampleIDs(first)
	lostCaptureID, lostSampleID := harness.SampleIDs(lost)
	nextCaptureID, nextSampleID := harness.SampleIDs(next)
	assert.Equal(t, firstCaptureID, lostCaptureID, "the capture_id of the sample that found the connection gone")
	assert.Equal(t, "2", lostSampleID, "the sample_id of the sample that found the connection gone")
	assert.Equal(t, "complete", harness.SampleStatus(next), "the status of the sample on a new connection")
	assert.NotEqual(t, firstCaptureID, nextCaptureID, "the capture_id of the sample on a new connection")
	assert.Equal(t, "1", nextSampleID, "the sample_id of the sample on a new connection")
	assert.NotEmpty(t, digestTexts(first), "statement texts in the first sample")
	assert.Subset(t, digestTexts(next), digestTexts(first), "statement texts in the sample on a new connection")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3ContinuesWhenTheServerHasNoFreeConnection(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{ServerOptions: []string{"--max-connections=20"}})
	faults := db.faults(t, dir)
	srv, server := harness.StartServerForContainers(t, dir, withPlantedValues(serverOptions(), faults))
	config := db.config(t, dir, fromAnotherMachine, period, period)

	agent := startAgentOnAnotherMachine(t, dir, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// Another application takes every connection the server has for users like the agent's.
	release, _, err := faults.FillConnections(t.Context())
	require.NoError(t, err)
	t.Cleanup(release)

	firstWhileFull := len(samples(srv))
	harness.WaitUntil(t, 3*period, "two samples while the server has no free connection", func() bool {
		return len(samples(srv)) >= firstWhileFull+2
	})
	release()

	agent.Stop(t, syscall.SIGTERM)

	// The held connection goes on reading; each new connection the health check opens
	// is refused, and the sample records why with the server's message.
	for _, sample := range samples(srv)[firstWhileFull : firstWhileFull+2] {
		body := harness.RequestBody(t, sample)
		check := harness.Block(body, "health_check")
		assert.Equal(t, "complete", harness.SampleStatus(body), "sample %d's status", sample.Seq)
		assert.Regexp(t, `(?m)^1,[^,]*,[^,]*,,too_many_connections,Error 1040 \(08004\): Too many connections,$`, check,
			"sample %d's health check records the refusal", sample.Seq)
		assert.Contains(t, check, " rows=1 ", "sample %d's health check is not retried", sample.Seq)
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
