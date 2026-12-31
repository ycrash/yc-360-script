//go:build e2e

package postgres

import (
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// period is the m3Frequency the monitoring tests run at from another machine: the
// shortest a database allows.
const period = 40 * time.Second

// monitorArgs monitors the database db.yaml names.
func monitorArgs(config, server, key string) []string {
	return append(captureArgs(config, server, key), "-m3")
}

// samples are the M3 samples the server has received, oldest first.
func samples(srv *fakeserver.Server) []fakeserver.Request {
	return harness.Samples(srv, "pgM3")
}

// statementTexts are the queryids of an M3 sample's statement texts.
func statementTexts(sample string) []string {
	var ids []string

	for line := range strings.Lines(harness.Block(sample, "pg_stat_statements_text")) {
		if id, _, ok := strings.Cut(line, ","); ok && !strings.HasPrefix(line, "#") && id != "queryid" {
			ids = append(ids, id)
		}
	}

	return ids
}

func TestM3FrequencyBelow40sIsRefused(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, serverOptions())
	config := writeConfig(t, dir, configFile{host: "127.0.0.1", port: harness.FreePort(t)}, "m3Frequency: 20s")

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: monitorArgs(config, srv.URL(), srv.APIKey()),
	})

	assert.NotEqual(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "20s is too short an m3Frequency for database monitoring", "the console")
	assert.Contains(t, res.Console, "set m3Frequency: 1m", "the console")
	assert.Empty(t, srv.Requests(), "requests to the server")
}

func TestM3SendsASampleEachPeriodAndStopsPromptly(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentOnAnotherMachine(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))

	// A cycle ends with its /m3-fin, after its sample.
	harness.WaitUntil(t, 3*period, "two cycles", func() bool {
		return len(harness.RequestsTo(srv, fakeserver.M3Fin)) >= 2
	})

	signalled := time.Now()
	res := agent.Stop(t, syscall.SIGTERM)
	took := time.Since(signalled)

	// A stop waits for a cycle in flight at most the margin before its deadline: 10s at 40s.
	assert.Less(t, took, 10*time.Second, "time from SIGTERM to exit")

	sent := samples(srv)
	if assert.GreaterOrEqual(t, len(sent), 2, "samples") {
		gap := sent[1].Time.Sub(sent[0].Time)
		assert.InDelta(t, period.Seconds(), gap.Seconds(), 5, "seconds between the first two samples")
	}

	for _, sample := range sent {
		assert.Equal(t, "complete", harness.SampleStatus(harness.RequestBody(t, sample)), "sample %d's status", sample.Seq)
		assert.Equal(t, targetID, sample.Query.Get("target_id"), "sample %d's target_id", sample.Seq)
	}

	// The samples of one connection are one run, numbered from 1, the statement texts in
	// its first sample alone; each cycle starts on the period's clock, at a whole second.
	first := harness.RequestBody(t, sent[0])
	run, _ := harness.SampleIDs(first)
	assert.NotEmpty(t, run, "the first sample's capture_id")
	assert.NotEmpty(t, statementTexts(first), "statement texts in the first sample")

	for i, sample := range sent {
		body := harness.RequestBody(t, sample)
		captureID, sampleID := harness.SampleIDs(body)
		assert.Equal(t, run, captureID, "sample %d's capture_id", sample.Seq)
		assert.Equal(t, strconv.Itoa(i+1), sampleID, "sample %d's sample_id", sample.Seq)
		assert.Equal(t, harness.ScheduledStart(t, body).Truncate(time.Second), harness.ScheduledStart(t, body),
			"sample %d's start", sample.Seq)
		assert.Regexp(t, harness.NoCyclesSkipped, harness.ClosingLine(body), "sample %d's closing line", sample.Seq)

		if i > 0 {
			assert.Equal(t, period, harness.ScheduledStart(t, body).Sub(harness.ScheduledStart(t, harness.RequestBody(t, sent[i-1]))),
				"time between the starts of samples %d and %d", sent[i-1].Seq, sample.Seq)
			assert.Empty(t, statementTexts(body), "statement texts in sample %d", sample.Seq)
		}
	}

	assert.Contains(t, res.Console, `Monitoring the PostgreSQL database "`+targetID+`" (host.docker.internal:`, "the console")
	assert.Contains(t, res.Console, ") every 40s.", "the console")
	assert.Contains(t, res.Console, targetID+": sample sent; PostgreSQL was read. (status=complete sent=true", "the console")
	assert.GreaterOrEqual(t, len(harness.RequestsTo(srv, fakeserver.M3Fin)), 2, "requests to /m3-fin")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

// sentKey is the sent= key of a console line about a sample, "sent=true" or "sent=false".
func sentKey(line string) string {
	for field := range strings.FieldsSeq(line) {
		if strings.HasPrefix(field, "sent=") {
			return field
		}
	}

	return ""
}
