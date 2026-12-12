//go:build e2e

package mysql

import (
	"fmt"
	"strings"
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

	agent := startAgentElsewhere(t, dir, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// A DBA kills the connection the agent holds from cycle to cycle: the monitoring
	// user's oldest, since a cycle's health check closes its own once answered.
	var held int64
	require.NoError(t, db.root.QueryRowContext(t.Context(), "SELECT MIN(PROCESSLIST_ID) FROM performance_schema.threads "+
		"WHERE PROCESSLIST_USER = '"+monitorUser+"'").Scan(&held))
	db.exec(t, fmt.Sprintf("KILL %d", held))

	harness.WaitUntil(t, 3*period, "two samples after the connection was killed", func() bool {
		return len(samples(srv)) >= 3
	})
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	first, lost, next := harness.BodyOf(t, sent[0]), harness.BodyOf(t, sent[1]), harness.BodyOf(t, sent[2])

	// The next cycle finds the connection gone and says why; the one after opens another,
	// which starts a new run and sends the statement texts again.
	assert.Equal(t, "connection_lost", harness.SampleStatus(lost),
		"the status of the sample after the connection was killed")
	assert.Contains(t, harness.ClosingLine(lost), `connection_error="invalid connection: unexpected EOF"`,
		"the closing line of the sample after the connection was killed")
	assert.Contains(t, res.Console, "MySQL connection lost: invalid connection: unexpected EOF. The next cycle opens a "+
		"new connection.", "the console")

	firstRun, _ := harness.RunOf(first)
	lostRun, lostID := harness.RunOf(lost)
	nextRun, nextID := harness.RunOf(next)
	assert.Equal(t, firstRun, lostRun, "the capture_id of the sample that found the connection gone")
	assert.Equal(t, "2", lostID, "the sample_id of the sample that found the connection gone")
	assert.Equal(t, "complete", harness.SampleStatus(next), "the status of the sample on a new connection")
	assert.NotEqual(t, firstRun, nextRun, "the capture_id of the sample on a new connection")
	assert.Equal(t, "1", nextID, "the sample_id of the sample on a new connection")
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

	agent := startAgentElsewhere(t, dir, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// Another application takes every connection the server has for users like the agent's.
	release, _, err := faults.FillConnections(t.Context())
	require.NoError(t, err)

	full := len(samples(srv))
	harness.WaitUntil(t, 3*period, "two samples while the server has no free connection", func() bool {
		return len(samples(srv)) >= full+2
	})
	release()

	agent.Stop(t, syscall.SIGTERM)

	// The held connection goes on reading; each new connection the health check opens
	// is refused, and the sample records why with the server's message.
	for _, sample := range samples(srv)[full : full+2] {
		body := harness.BodyOf(t, sample)
		check := harness.Block(body, "health_check")
		assert.Equal(t, "complete", harness.SampleStatus(body), "sample %d's status", sample.Seq)
		assert.True(t, hasLine(check, "1,", ",too_many_connections,Error 1040 (08004): Too many connections,"),
			"sample %d's health check records the refusal:\n%s", sample.Seq, check)
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

// hasLine says whether one line of text holds every one of parts.
func hasLine(text string, parts ...string) bool {
	for line := range strings.Lines(text) {
		all := true
		for _, part := range parts {
			all = all && strings.Contains(line, part)
		}

		if all {
			return true
		}
	}

	return false
}
