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

// logPaths finds the log_path= of each block of pg_log_history.txt, one per log file.
var logPaths = regexp.MustCompile(`(?m)^# engine=postgres source=pg_log_history .* log_path=\S+`)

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

func TestMonitoringSendsASampleEachPeriodAndStopsPromptly(t *testing.T) {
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

	assert.Contains(t, res.Console, "Running M3 mode: database monitoring (postgres: block, no application target)",
		"the console")
	assert.Contains(t, res.Console, "pg_m3.txt: target_id="+targetID+" status=complete", "the console")
	assert.GreaterOrEqual(t, len(harness.RequestsTo(srv, fakeserver.M3Fin)), 2, "requests to /m3-fin")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestMonitoringContinuesThroughADatabaseRestart(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentElsewhere(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))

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
	assert.Equal(t, "complete", statusOf(t, sent[0]), "the first sample's status")

	for _, sample := range sent[before:down] {
		assert.Contains(t, []string{"connection_lost", "connect_failed"}, statusOf(t, sample),
			"the status of sample %d, sent while the database was down", sample.Seq)
	}

	assert.Equal(t, "complete", statusOf(t, sent[down]), "the status of the first sample after the restart")
	assert.Contains(t, res.Console,
		fmt.Sprintf("PostgreSQL connection failed: nothing is accepting connections at host.docker.internal:%d.", db.port),
		"the console")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestMonitoringRunsTheFullCaptureTheServerAsksFor(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
	faults := db.faults(t, dir)

	// Before the agent starts, the server logs errors that carry values, and a marker on
	// each side of a log rotation.
	ctx := t.Context()
	require.NoError(t, faults.Errors(ctx))
	require.NoError(t, faults.LogMarker(ctx, "before_rotation"))
	require.NoError(t, faults.RotateLog(ctx))
	require.NoError(t, faults.LogMarker(ctx, "after_rotation"))

	opts := serverOptions()
	opts.Secrets = append(opts.Secrets, faults.Prefix())
	opts.FinReplies = []fakeserver.FinReply{{}, {Actions: []string{"capture-db " + targetID}}, {}}
	srv, server := harness.StartServerForContainers(t, dir, opts)
	// On the database's host top runs beside the reads and alone takes 40s, so a
	// cycle there needs a longer period.
	config := db.config(t, dir, target{where: onTheHost}, "m3Frequency: 1m")

	agent := harness.StartInContainer(t, db.container.Name, harness.Command{
		Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: monitorArgs(config, server, srv.APIKey()),
	})

	// The samples read the log from where it ended when monitoring started.
	harness.WaitUntil(t, 2*time.Minute, "the first sample", func() bool { return len(samples(srv)) >= 1 })
	require.NoError(t, faults.LogMarker(ctx, "while_monitoring"))
	require.NoError(t, faults.Errors(ctx))

	agent.WaitForConsole(t, "The server asked for a full capture of the database "+targetID+", for the incident at",
		4*time.Minute)
	agent.WaitForConsole(t, "The full capture of the database "+targetID+" has ended.", 5*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Contains(t, res.Console, "the samples continue while it runs", "the console")

	// The full capture sends the log before the incident and, on the database's host,
	// the host files; the database's image has no ping, and under -m3 the agent's own
	// log is not sent.
	want := map[string]int{"meta": 1, "pgLogHistory": 1}
	for dt := range files {
		want[dt] = 1
	}

	for _, dt := range []string{"top", "ps", "vmstat", "ns", "df", "dmesg", "kernel"} {
		want[dt] = 1
	}

	assert.Equal(t, want, harness.Uploads(srv, fakeserver.Receiver), "the full capture's uploads by dt")
	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta")), "agent_on_db_host_by,backend_pid\n",
		"the full capture's pg_metadata.txt as the server received it")

	// The samples go on beside the full capture, and say it is running. Each measures
	// that it runs on the database's host; each whole one ends with the sizes of the
	// volumes the database writes to.
	during := 0

	for _, sample := range samples(srv) {
		body, err := sample.Body()
		require.NoError(t, err)

		if strings.Contains(string(body), "deep_capture_running,true") {
			during++
		}

		assert.Contains(t, string(body), "agent_on_db_host,yes\n", "sample %d", sample.Seq)
		assert.Contains(t, string(body), "agent_on_db_host_by,backend_pid\n", "sample %d", sample.Seq)

		if sampleStatus(body) == "complete" {
			volumes := block(string(body), "host_volumes")
			assert.Regexp(t, `(?m)^data_directory,/var/lib/postgresql/18/docker,\d+,\d+,$`, volumes, "sample %d", sample.Seq)
			assert.Regexp(t, `(?m)^wal,/var/lib/postgresql/18/docker/pg_wal,\d+,\d+,$`, volumes, "sample %d", sample.Seq)
		}
	}

	assert.Positive(t, during, "samples sent while the full capture ran")

	monitoring := harness.Uploads(srv, fakeserver.M3Receiver)
	assert.Positive(t, monitoring["top"], "top sent with the samples")
	assert.Positive(t, monitoring["df"], "df sent with the samples")

	// The samples carry the errors logged while monitoring, each entry's first line with
	// its values replaced, and none logged before it started.
	var logged strings.Builder
	for _, sample := range samples(srv) {
		logged.WriteString(block(bodyOf(t, sample), "log_error_lines"))
	}

	for _, entry := range []string{
		`ERROR:  relation "yc_marker_while_monitoring" does not exist`,
		`ERROR:  invalid input syntax for type integer: "<redacted>"`,
		`FATAL:  database "yc_faults_missing" does not exist`,
	} {
		assert.Contains(t, logged.String(), entry, "the samples' log_error_lines")
	}

	assert.NotContains(t, logged.String(), "yc_marker_before_rotation", "the samples' log_error_lines")

	// The full capture's history holds what was logged before the incident, from both
	// sides of the rotation, with its values replaced.
	history := string(harness.Body(t, srv, fakeserver.Receiver, "pgLogHistory"))
	for _, entry := range []string{
		`ERROR:  relation "yc_marker_before_rotation" does not exist`,
		`ERROR:  relation "yc_marker_after_rotation" does not exist`,
		`ERROR:  relation "yc_marker_while_monitoring" does not exist`,
		"DETAIL:  Key (code)=(<redacted>) already exists.",
	} {
		assert.Contains(t, history, entry, "pg_log_history.txt as the server received it")
	}

	assert.GreaterOrEqual(t, len(logPaths.FindAllString(history, -1)), 2, "log files in pg_log_history.txt")

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestMonitoringContinuesWhenTheServerHasNoFreeConnection(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{ServerOptions: []string{"-c", "max_connections=20"}})
	faults := db.faults(t, dir)
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentElsewhere(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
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
		body := bodyOf(t, sample)
		assert.Equal(t, "complete", sampleStatus([]byte(body)), "sample %d's status", sample.Seq)
		assert.True(t, hasLine(block(body, "health_check"), "1,", ",too_many_connections,",
			"FATAL: remaining connection slots are reserved for roles with the SUPERUSER attribute (SQLSTATE 53300)"),
			"sample %d's health check records the refusal:\n%s", sample.Seq, block(body, "health_check"))
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestMonitoringContinuesWhileTheServerIsDown(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	opts := serverOptions()
	opts.Replies = map[fakeserver.Endpoint][]fakeserver.Reply{
		fakeserver.M3Receiver: {{Status: 503}, {Status: 503}, {Status: 200}},
	}
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentElsewhere(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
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
	first := statementTexts(bodyOf(t, sent[0]))
	assert.NotEmpty(t, first, "statement texts in the first sample")
	assert.Equal(t, first, statementTexts(bodyOf(t, sent[1])), "statement texts in the second sample, also refused")
	assert.Subset(t, statementTexts(bodyOf(t, sent[2])), first, "statement texts in the first sample the server took")
	assert.Empty(t, block(bodyOf(t, sent[3]), "pg_stat_statements_text"), "statement texts after the server took them")
	harness.RequireNoViolations(t, srv)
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
