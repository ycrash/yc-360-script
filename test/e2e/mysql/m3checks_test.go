//go:build e2e

package mysql

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// The console's lines for a full capture the server asked for.
const (
	fullCaptureAsked = "The server asked for a full capture of the database " + targetID + ", for the incident at"
	fullCaptureEnded = "The full capture of the database " + targetID + " has ended."
)

// fullCaptureInReply returns /m3-fin replies whose n-th asks for a full capture of the
// database, and every other for nothing.
func fullCaptureInReply(n int) []fakeserver.FinReply {
	replies := make([]fakeserver.FinReply, n+1)
	replies[n-1].Actions = []string{"capture-db " + targetID}

	return replies
}

// onHostBlocks are the blocks every sample read on the database's host holds. The
// statement texts' block is only in a cycle with a text not yet sent.
var onHostBlocks = []string{
	"my_metadata_target", "agent", "my_metadata_server", "log_error_lines", "global_status",
	"events_statements_summary_global_by_event_name", "innodb_metrics", "wait_instruments", "threads_counts",
	"health_check", "threads_by_application", "events_statements_summary_by_digest_overflow",
	"events_statements_summary_by_digest", "replica_status", "host_volumes",
}

// deadlockStatement is a deadlock report's statement, as the injector's Deadlock runs it,
// with its values replaced.
const deadlockStatement = "UPDATE yc_faults.items SET note = '<redacted>' WHERE id = <redacted>"

// sameHostMeasured finds the agent block's answer that the agent runs on the database's
// host, as measured.
var sameHostMeasured = regexp.MustCompile(`(?m)^agent_on_db_host,yes\nagent_on_db_host_by,(process_start_time|thread_start_time)$`)

// completeSamples returns the samples the server received whose cycle read everything,
// oldest first: a stop can end the last one before its reads.
func completeSamples(t *testing.T, srv *fakeserver.Server) []string {
	t.Helper()

	var complete []string

	for _, sample := range samples(srv) {
		if body := harness.RequestBody(t, sample); harness.SampleStatus(body) == "complete" {
			complete = append(complete, body)
		}
	}

	return complete
}

// assertSamplesComplete checks that at least n samples arrived, each complete but a last
// one a stop ended, and each complete one with every block read on the database's host.
func assertSamplesComplete(t *testing.T, srv *fakeserver.Server, n int) {
	t.Helper()

	sent := samples(srv)

	for i, sample := range sent {
		if status := harness.SampleStatus(harness.RequestBody(t, sample)); status != "complete" &&
			(status != "cancelled" || i != len(sent)-1) {
			t.Errorf("sample %d's status is %s", sample.Seq, status)
		}
	}

	complete := completeSamples(t, srv)
	for i, body := range complete {
		for _, source := range onHostBlocks {
			assert.NotEmpty(t, harness.Block(body, source), "complete sample %d's %s block", i+1, source)
		}
	}

	assert.GreaterOrEqual(t, len(complete), n, "complete samples")
}

// assertEverySampleOnTheHost checks that every complete sample says the agent runs on the
// database's host, after a restart of the server too: measured, or carried where a check
// ran out of time.
func assertEverySampleOnTheHost(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	for i, body := range completeSamples(t, srv) {
		assert.Contains(t, harness.Block(body, "agent"), "\nagent_on_db_host,yes\n", "complete sample %d's agent block", i+1)
	}
}

// assertOnTheHost checks that the samples measured that the agent runs on the database's
// host, and that the host's data went with them.
func assertOnTheHost(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	complete := completeSamples(t, srv)
	if len(complete) == 0 {
		t.Error("no complete sample arrived")

		return
	}

	first, last := complete[0], complete[len(complete)-1]
	assert.Regexp(t, sameHostMeasured, harness.Block(first, "agent"), "the first complete sample's agent block")
	assert.Regexp(t, sameHostMeasured, harness.Block(last, "agent"), "the last complete sample's agent block")
	assert.Regexp(t, dataDirectoryRow, harness.Block(first, "host_volumes"), "the first complete sample's host_volumes")

	monitoring := harness.Uploads(srv, fakeserver.M3Receiver)
	assert.Positive(t, monitoring["top"], "top sent with the samples")
	assert.Positive(t, monitoring["df"], "df sent with the samples")
}

// assertAgentInstrumented checks the agent_instrumented row of every complete sample's
// server block, which says whether the server instruments the agent's own sessions.
func assertAgentInstrumented(t *testing.T, srv *fakeserver.Server, value string) {
	t.Helper()

	for _, sample := range samples(srv) {
		body := harness.RequestBody(t, sample)
		if harness.SampleStatus(body) == "complete" {
			assert.Contains(t, harness.Block(body, "my_metadata_server"), "\nagent_instrumented,"+value+"\n",
				"sample %d's server block", sample.Seq)
		}
	}
}

// assertTextsSentOnce checks that the first sample sends statement texts, and that no
// text goes in two samples of the run.
func assertTextsSentOnce(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	sent := samples(srv)
	if len(sent) == 0 {
		t.Error("no sample arrived")

		return
	}

	assert.NotEmpty(t, digestTexts(harness.RequestBody(t, sent[0])), "statement texts in the first sample")

	textsSent := map[string]int{}

	for _, sample := range sent {
		for _, digest := range digestTexts(harness.RequestBody(t, sample)) {
			textsSent[digest]++
		}
	}

	for digest, n := range textsSent {
		assert.Equal(t, 1, n, "samples that sent the text of %s", digest)
	}
}

// assertBlockedCounted checks that a sample counted a session waiting for a lock as
// blocked.
func assertBlockedCounted(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	assert.True(t, slices.ContainsFunc(samples(srv), func(sample fakeserver.Request) bool {
		blocked := columnValues(harness.Block(harness.RequestBody(t, sample), "threads_counts"), "blocked")
		if len(blocked) != 1 {
			return false
		}

		n, err := strconv.Atoi(blocked[0])

		return err == nil && n > 0
	}), "a sample counts the waiting session as blocked")
}

// assertFullCapture checks that the console says the full capture started and ended, and
// that it sent want to /ycrash-receiver and one /yc-fin.
func assertFullCapture(t *testing.T, srv *fakeserver.Server, console string, want map[string]int) {
	t.Helper()

	assert.Contains(t, console, fullCaptureAsked, "the console")
	assert.Contains(t, console, fullCaptureEnded, "the console")
	assert.Equal(t, want, harness.Uploads(srv, fakeserver.Receiver), "the full capture's uploads by dt")
	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")
}

// assertConsoleClean checks that the console has no error but those holding one of
// allowed, and no warning about listing processes.
func assertConsoleClean(t *testing.T, console string, allowed ...string) {
	t.Helper()

	for _, line := range consoleLines(console, " ERR ") {
		if !slices.ContainsFunc(allowed, func(text string) bool { return strings.Contains(line, text) }) {
			t.Errorf("an error on the console: %s", line)
		}
	}

	assert.NotContains(t, console, "Couldn't list the running processes", "the console")
}

// refusedWhileRestarting is the console's error for a cycle that found the server down
// while it started again.
const refusedWhileRestarting = "MySQL connection failed"

// consoleLines returns the console's lines that hold text.
func consoleLines(console, text string) []string {
	var lines []string

	for line := range strings.Lines(console) {
		if strings.Contains(line, text) {
			lines = append(lines, line)
		}
	}

	return lines
}
