//go:build e2e

package postgres

import (
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestM3ContinuesWhileTheServerIsDown(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	opts := serverOptions()
	opts.Replies = map[fakeserver.Endpoint][]fakeserver.Reply{
		fakeserver.M3Receiver: {{Status: 503}, {Status: 503}, {Status: 200}},
	}
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentOnAnotherMachine(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 5*period, "four samples", func() bool { return len(samples(srv)) >= 4 })
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	assert.Equal(t, []int{503, 503, 200, 200}, []int{sent[0].Status, sent[1].Status, sent[2].Status, sent[3].Status},
		"the server's answers to the first four samples")

	// The console says which samples did not reach the server.
	var lines []string
	for line := range strings.Lines(res.Console) {
		if strings.Contains(line, "pg_m3.txt: target_id="+targetID+" status=complete") {
			lines = append(lines, line[strings.LastIndex(line, " ")+1:])
		}
	}
	assert.Equal(t, []string{"sent=false\n", "sent=false\n", "sent=true\n", "sent=true\n"}, lines[:min(4, len(lines))],
		"the end of the console's line for each of the first four samples")

	for i := 1; i < 4; i++ {
		assert.InDelta(t, period.Seconds(), sent[i].Time.Sub(sent[i-1].Time).Seconds(), 5,
			"seconds between samples %d and %d", i, i+1)
	}

	// Statement texts go with each sample until the server has one; none is lost.
	first := statementTexts(harness.RequestBody(t, sent[0]))
	assert.NotEmpty(t, first, "statement texts in the first sample")
	assert.Equal(t, first, statementTexts(harness.RequestBody(t, sent[1])),
		"statement texts in the second sample, also refused")
	assert.Subset(t, statementTexts(harness.RequestBody(t, sent[2])), first,
		"statement texts in the first sample the server took")
	assert.Empty(t, harness.Block(harness.RequestBody(t, sent[3]), "pg_stat_statements_text"),
		"statement texts after the server took them")
	harness.RequireNoViolations(t, srv)
}
