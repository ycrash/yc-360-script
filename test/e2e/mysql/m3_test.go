//go:build e2e

package mysql

import (
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestM3SendsASampleEachMinuteForTenMinutes(t *testing.T) {
	t.Parallel()

	const minutes = 10

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	faults := db.faults(t, dir)
	srv, server := harness.StartServerForContainers(t, dir, withPlantedValues(serverOptions(), faults))
	config := db.config(t, dir, fromAnotherMachine, time.Minute, period)

	agent := startAgentOnAnotherMachine(t, dir, monitorArgs(config, server, srv.APIKey()))

	// From the third cycle on, an application's session waits for a row another holds, until
	// past the next cycle's start.
	harness.WaitUntil(t, 4*time.Minute, "the third sample", func() bool { return len(samples(srv)) >= 3 })

	wait, err := faults.LockWait(t.Context(), 70*time.Second)
	require.NoError(t, err)
	require.NoError(t, wait(), "the waiting session's end")

	harness.WaitUntil(t, (minutes+1)*time.Minute, "ten samples", func() bool { return len(samples(srv)) >= minutes })
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	first := harness.RequestBody(t, sent[0])
	firstCaptureID, _ := harness.SampleIDs(first)
	blocked := 0
	textsSent := map[string]int{}

	// The samples of one connection are one run, numbered from 1, one for each minute,
	// each started on the minute's clock; a statement's text goes in the first sample
	// that has it, and in no later one.
	for i, sample := range sent {
		body := harness.RequestBody(t, sample)
		captureID, sampleID := harness.SampleIDs(body)
		assert.Equal(t, "complete", harness.SampleStatus(body), "sample %d's status", sample.Seq)
		assert.Equal(t, targetID, sample.Query.Get("target_id"), "sample %d's target_id", sample.Seq)
		assert.Equal(t, firstCaptureID, captureID, "sample %d's capture_id", sample.Seq)
		assert.Equal(t, strconv.Itoa(i+1), sampleID, "sample %d's sample_id", sample.Seq)
		assert.Equal(t, harness.ScheduledStart(t, body).Truncate(time.Second), harness.ScheduledStart(t, body),
			"sample %d's start", sample.Seq)
		assert.Regexp(t, harness.NoCyclesSkipped, harness.ClosingLine(body), "sample %d's closing line", sample.Seq)

		if i > 0 {
			previous := harness.ScheduledStart(t, harness.RequestBody(t, sent[i-1]))
			assert.Equal(t, time.Minute, harness.ScheduledStart(t, body).Sub(previous),
				"time between the starts of samples %d and %d", sent[i-1].Seq, sample.Seq)
		}

		for _, digest := range digestTexts(body) {
			textsSent[digest]++
		}

		// The setup_actors row keeps the agent's own statements out of the statement tables.
		serverBlock := harness.Block(body, "my_metadata_server")
		assert.Contains(t, serverBlock, "\nagent_instrumented,NO\n", "sample %d's server block", sample.Seq)
		assert.Contains(t, serverBlock, "\nevents_waits_current_consumer,yes\n", "sample %d's server block", sample.Seq)
		assert.Empty(t, harness.Block(body, "agent_statement_digests"), "sample %d's own digests", sample.Seq)

		// From another machine the agent sends no host data, and the sample says why.
		agentBlock := harness.Block(body, "agent")
		assert.NotContains(t, agentBlock, "agent_on_db_host,yes\n", "sample %d's agent block", sample.Seq)
		assert.Regexp(t, `(?m)^agent_on_db_host_reason,\w+$`, agentBlock, "sample %d's agent block", sample.Seq)
		assert.Contains(t, harness.Block(body, "log_error_lines"), " log_access=none ", "sample %d's log block", sample.Seq)

		counts := harness.Block(body, "threads_counts")
		if slices.Equal(columnValues(counts, "blocked"), []string{"1"}) {
			blocked++

			assert.Equal(t, []string{"1"}, columnValues(counts, "w_lock"), "sample %d's threads waiting for a lock", sample.Seq)
		}
	}

	assert.GreaterOrEqual(t, len(sent), minutes, "samples")
	assert.NotEmpty(t, digestTexts(first), "statement texts in the first sample")

	for digest, n := range textsSent {
		assert.Equal(t, 1, n, "samples that sent the text of %s", digest)
	}

	// The wait began just after a cycle's start and ended before the next but one's.
	assert.Equal(t, 1, blocked, "samples that counted the waiting session as blocked")
	assert.Equal(t, map[string]int{"myM3": len(sent)}, harness.Uploads(srv, fakeserver.M3Receiver),
		"uploads to the M3 receiver by dt")
	assert.Contains(t, res.Console, `Monitoring the MySQL database "`+targetID+`" (host.docker.internal:`, "the console")
	assert.Contains(t, res.Console, ") every 40s.", "the console")
	assert.Contains(t, res.Console, targetID+": sample sent; MySQL was read. (status=complete sent=true", "the console")
	assert.NotContains(t, res.Console, "Couldn't list the running processes", "the console")
	assert.Equal(t, 1, strings.Count(res.Console, "The MySQL error log is not read"),
		"lines that say the error log is not read, in ten cycles")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3ContinuesWhileTheServerIsDown(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	opts := serverOptions()
	opts.Replies = map[fakeserver.Endpoint][]fakeserver.Reply{
		fakeserver.M3Receiver: {{Status: 503}, {Status: 503}, {Status: 200}},
	}
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, fromAnotherMachine, period, period)

	agent := startAgentOnAnotherMachine(t, dir, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 5*period, "four samples", func() bool { return len(samples(srv)) >= 4 })
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	assert.Equal(t, []int{503, 503, 200, 200}, []int{sent[0].Status, sent[1].Status, sent[2].Status, sent[3].Status},
		"the server's answers to the first four samples")

	// The console says which samples did not reach the server.
	var lines []string
	for line := range strings.Lines(res.Console) {
		if strings.Contains(line, targetID+": ") && strings.Contains(line, "(status=complete ") {
			lines = append(lines, sentKey(line))
		}
	}
	assert.Equal(t, []string{"sent=false", "sent=false", "sent=true", "sent=true"}, lines[:min(4, len(lines))],
		"whether the console's line for each of the first four samples says it was sent")

	// Statement texts go with each sample until the server has one; none is lost.
	first := digestTexts(harness.RequestBody(t, sent[0]))
	assert.NotEmpty(t, first, "statement texts in the first sample")
	assert.Equal(t, first, digestTexts(harness.RequestBody(t, sent[1])), "statement texts in the second sample, also refused")
	assert.Subset(t, digestTexts(harness.RequestBody(t, sent[2])), first, "statement texts in the first sample the server took")
	assert.Empty(t, digestTexts(harness.RequestBody(t, sent[3])), "statement texts after the server took them")
	harness.RequireNoViolations(t, srv)
}
