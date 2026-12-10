//go:build e2e

package postgres

import (
	"regexp"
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

// period is the m3Frequency the monitoring tests run at from another machine: the
// shortest a database allows.
const period = 40 * time.Second

// monitorArgs monitors the database db.yaml names.
func monitorArgs(config, server, key string) []string {
	return append(captureArgs(config, server, key), "-m3")
}

// samples are the M3 samples the server has received, oldest first.
func samples(srv *fakeserver.Server) []fakeserver.Request {
	var out []fakeserver.Request

	for _, r := range harness.RequestsTo(srv, fakeserver.M3Receiver) {
		if r.DT == "pgM3" {
			out = append(out, r)
		}
	}

	return out
}

// statusOf is the status the cycle that sent sample closed it with.
func statusOf(t *testing.T, sample fakeserver.Request) string {
	t.Helper()

	body, err := sample.Body()
	require.NoError(t, err)

	return sampleStatus(body)
}

// sampleStatus is the status=, on an M3 sample's closing line, of the cycle that sent it.
func sampleStatus(sample []byte) string {
	var status string

	for _, line := range strings.Split(string(sample), "\n") {
		if strings.HasPrefix(line, "# engine=postgres source=pg_m3 ") && !strings.Contains(line, "status=started") {
			if m := statusValue.FindStringSubmatch(line); m != nil {
				status = m[1]
			}
		}
	}

	return status
}

var statusValue = regexp.MustCompile(`\bstatus=(\S+)`)

// closingLine is an M3 sample's closing line, which says how its cycle ended.
func closingLine(sample string) string {
	var closing string

	for line := range strings.Lines(sample) {
		if strings.HasPrefix(line, "# engine=postgres source=pg_m3 ") && !strings.Contains(line, "status=started") {
			closing = line
		}
	}

	return closing
}

// openedAt is when the cycle that sent an M3 sample was scheduled to start: the ts= of
// the sample's opening line.
func openedAt(t *testing.T, sample string) time.Time {
	t.Helper()

	for line := range strings.Lines(sample) {
		if strings.HasPrefix(line, "# engine=postgres source=pg_m3 ") && strings.Contains(line, "status=started") {
			at, err := time.Parse(time.RFC3339Nano, headerValue(line, "ts"))
			require.NoError(t, err, "the opening line's ts: %s", line)

			return at
		}
	}

	t.Fatalf("no opening line in the sample:\n%s", sample)

	return time.Time{}
}

// runOf is the capture_id and sample_id an M3 sample's blocks carry: the run, one per
// connection, and the sample's place in it.
func runOf(sample string) (captureID, sampleID string) {
	for line := range strings.Lines(sample) {
		if captureID == "" && strings.HasPrefix(line, "# capture_id=") {
			captureID = headerValue(line, "capture_id")
		}

		if sampleID == "" && strings.HasPrefix(line, "# sample_id=") {
			sampleID = headerValue(line, "sample_id")
		}
	}

	return captureID, sampleID
}

// headerValue is the unquoted value of key on a header line.
func headerValue(line, key string) string {
	for field := range strings.FieldsSeq(line) {
		if value, ok := strings.CutPrefix(field, key+"="); ok {
			return value
		}
	}

	return ""
}

// noneSkipped finds cycles_skipped=0 on a closing line.
var noneSkipped = regexp.MustCompile(`\bcycles_skipped=0\b`)

// bodyOf is what the server received in a request.
func bodyOf(t *testing.T, r fakeserver.Request) string {
	t.Helper()

	body, err := r.Body()
	require.NoError(t, err)

	return string(body)
}

// block is an M3 sample's block read from source: its header line and its rows.
func block(sample, source string) string {
	var b strings.Builder

	in := false

	for line := range strings.Lines(sample) {
		if strings.HasPrefix(line, "# ") {
			in = strings.HasPrefix(line, "# sample_id=") && strings.Contains(line, " source="+source+" ")
		}

		if in {
			b.WriteString(line)
		}
	}

	return b.String()
}

// statementTexts are the queryids of an M3 sample's statement texts.
func statementTexts(sample string) []string {
	var ids []string

	for line := range strings.Lines(block(sample, "pg_stat_statements_text")) {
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

	agent := startAgentElsewhere(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))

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
		assert.Equal(t, "complete", statusOf(t, sample), "sample %d's status", sample.Seq)
		assert.Equal(t, targetID, sample.Query.Get("target_id"), "sample %d's target_id", sample.Seq)
	}

	// The samples of one connection are one run, numbered from 1, the statement texts in
	// its first sample alone; each cycle starts on the period's clock, at a whole second.
	first := bodyOf(t, sent[0])
	run, _ := runOf(first)
	assert.NotEmpty(t, run, "the first sample's capture_id")
	assert.NotEmpty(t, statementTexts(first), "statement texts in the first sample")

	for i, sample := range sent {
		body := bodyOf(t, sample)
		captureID, sampleID := runOf(body)
		assert.Equal(t, run, captureID, "sample %d's capture_id", sample.Seq)
		assert.Equal(t, strconv.Itoa(i+1), sampleID, "sample %d's sample_id", sample.Seq)
		assert.Equal(t, openedAt(t, body).Truncate(time.Second), openedAt(t, body), "sample %d's start", sample.Seq)
		assert.Regexp(t, noneSkipped, closingLine(body), "sample %d's closing line", sample.Seq)

		if i > 0 {
			assert.Equal(t, period, openedAt(t, body).Sub(openedAt(t, bodyOf(t, sent[i-1]))),
				"time between the starts of samples %d and %d", sent[i-1].Seq, sample.Seq)
			assert.Empty(t, statementTexts(body), "statement texts in sample %d", sample.Seq)
		}
	}

	assert.Contains(t, res.Console, "Running M3 mode: database monitoring (db: engine postgres, no application target)",
		"the console")
	assert.Contains(t, res.Console, "pg_m3.txt: target_id="+targetID+" status=complete", "the console")
	assert.GreaterOrEqual(t, len(harness.RequestsTo(srv, fakeserver.M3Fin)), 2, "requests to /m3-fin")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
