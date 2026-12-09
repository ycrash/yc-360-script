//go:build e2e

package postgres

import (
	"fmt"
	"path/filepath"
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

	assert.Contains(t, res.Console, "Running M3 mode: database monitoring (postgres: block, no application target)",
		"the console")
	assert.Contains(t, res.Console, "pg_m3.txt: target_id="+targetID+" status=complete", "the console")
	assert.GreaterOrEqual(t, len(harness.RequestsTo(srv, fakeserver.M3Fin)), 2, "requests to /m3-fin")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3ContinuesThroughADatabaseRestart(t *testing.T) {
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

func TestM3RunsTheFullCaptureTheServerAsksFor(t *testing.T) {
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

func TestM3ContinuesWhenTheServerHasNoFreeConnection(t *testing.T) {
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

func TestM3StartsANewRunWhenItsConnectionIsEnded(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine}, "m3Frequency: 40s")

	agent := startAgentElsewhere(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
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
	first, lost, next := bodyOf(t, sent[0]), bodyOf(t, sent[1]), bodyOf(t, sent[2])

	// The next cycle finds the connection gone and says why; the one after opens another,
	// which starts a new run and sends the statement texts again.
	assert.Equal(t, "connection_lost", sampleStatus([]byte(lost)), "the status of the sample after the connection was ended")
	assert.Contains(t, closingLine(lost), "terminating connection due to administrator command (SQLSTATE 57P01)",
		"the closing line of the sample after the connection was ended")
	assert.Contains(t, res.Console, "PostgreSQL connection lost: FATAL: terminating connection due to administrator "+
		"command (SQLSTATE 57P01). The next cycle opens a new connection.", "the console")

	firstRun, _ := runOf(first)
	lostRun, lostID := runOf(lost)
	nextRun, nextID := runOf(next)
	assert.Equal(t, firstRun, lostRun, "the capture_id of the sample that found the connection gone")
	assert.Equal(t, "2", lostID, "the sample_id of the sample that found the connection gone")
	assert.Equal(t, "complete", sampleStatus([]byte(next)), "the status of the sample on a new connection")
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

	agent := startAgentElsewhere(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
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
		body := bodyOf(t, sample)
		assert.Contains(t, []string{"connection_lost", "connect_failed"}, sampleStatus([]byte(body)),
			"the status of sample %d, sent while the database was frozen", sample.Seq)
		assert.Less(t, sample.Time.Sub(openedAt(t, body)), 31*time.Second,
			"time from sample %d's start to its arrival", sample.Seq)
	}

	assert.Equal(t, "complete", statusOf(t, sent[thawed]), "the status of the first sample after the database answers")

	for i := 1; i < len(sent); i++ {
		body := bodyOf(t, sent[i])
		assert.Equal(t, period, openedAt(t, body).Sub(openedAt(t, bodyOf(t, sent[i-1]))),
			"time between the starts of samples %d and %d", sent[i-1].Seq, sent[i].Seq)
		assert.Regexp(t, noneSkipped, closingLine(body), "sample %d's closing line", sent[i].Seq)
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

	agent := startAgentElsewhere(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// The database freezes before the next cycle, which is stopped 3s after it starts,
	// its first read waiting on a database that never answers.
	db.container.Pause(t)
	time.Sleep(time.Until(openedAt(t, bodyOf(t, samples(srv)[0])).Add(period + 3*time.Second)))

	signalled := time.Now()
	agent.Stop(t, syscall.SIGTERM)
	took := time.Since(signalled)

	// A stop starts no further read and waits for the cycle at most the margin before its
	// deadline, 10s at 40s; the read running ends at its own 10s limit, so the sample is
	// sent within it.
	assert.Less(t, took, 12*time.Second, "time from SIGTERM to exit")

	sent := samples(srv)
	if assert.Len(t, sent, 2, "samples") {
		assert.Equal(t, "connection_lost", statusOf(t, sent[1]), "the status of the cycle stopped while the database was frozen")
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3ActsOnlyOnACaptureOfItsOwnDatabase(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})

	// The second reply asks for everything at once, each action with an incident time; the
	// third asks again while that capture runs; the fourth asks once it has ended.
	opts := serverOptions()
	opts.FinReplies = []fakeserver.FinReply{
		{},
		{
			Actions: []string{"capture 4242", "capture-db other-db", "capture-db " + targetID, "capture-db " + targetID},
			Timestamps: []string{"2026-12-09T01-00-00", "2026-12-09T01-00-01", "2026-12-09T01-00-02",
				"2026-12-09T01-00-03"},
		},
		{Actions: []string{"capture-db " + targetID}},
		{Actions: []string{"capture-db " + targetID}},
		{},
	}
	srv, server := harness.StartServerForContainers(t, dir, opts)
	// The full capture runs past the next cycle.
	config := writeConfig(t, dir, configFile{host: "host.docker.internal", port: db.port, captureDuration: "60s"},
		"m3Frequency: 40s")

	agent := startAgentElsewhere(t, dir, passwordEnv, monitorArgs(config, server, srv.APIKey()))
	agent.WaitForConsole(t, "The full capture of the database "+targetID+" has ended.", 4*period)
	harness.WaitUntil(t, 2*period, "the second full capture", func() bool {
		return strings.Count(agent.Console(), "The server asked for a full capture of the database "+targetID) >= 2
	})

	// A stop ends the second capture early, which sends what it has.
	time.Sleep(5 * time.Second)

	signalled := time.Now()
	res := agent.Stop(t, syscall.SIGTERM)
	took := time.Since(signalled)

	for _, line := range []string{
		`Ignored the server's action "capture 4242": this installation monitors the database ` + targetID +
			", and a process is captured by its application's own installation.",
		`Ignored the server's action "capture-db other-db": it names another database; this installation monitors ` +
			targetID + ".",
		`Ignored the server's action "capture-db ` + targetID + `": the same reply already asked for this capture.`,
		`Ignored the server's action "capture-db ` + targetID + `": a full capture of this database has been running since `,
		"The server asked for a full capture of the database " + targetID + ", for the incident at 2026-12-09T01-00-02.",
	} {
		assert.Contains(t, res.Console, line, "the console")
	}

	assert.Equal(t, 2, strings.Count(res.Console, "The server asked for a full capture of the database "+targetID),
		"full captures started")
	assert.Less(t, took, 10*time.Second, "time from SIGTERM to exit during a full capture")

	// The first capture is dated by the incident time at its action's position; the
	// second, asked for with none, by when its reply came.
	dates := map[string]int{}
	for _, r := range harness.RequestsTo(srv, fakeserver.Receiver) {
		dates[r.Query.Get("ts")]++
	}

	assert.Len(t, dates, 2, "the dates of the full captures' uploads: %v", dates)
	assert.Positive(t, dates["2026-12-09T01-00-02"], "uploads dated by the incident time: %v", dates)
	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 2, "requests to /yc-fin")

	var cancelled bool

	for _, r := range harness.RequestsTo(srv, fakeserver.Receiver) {
		if r.DT == "pgSessions" && r.Query.Get("ts") != "2026-12-09T01-00-02" {
			cancelled = strings.Contains(bodyOf(t, r), " status=cancelled ")
		}
	}

	assert.True(t, cancelled, "the stopped capture's pg_sessions.txt closes cancelled")

	// The samples go on beside both captures, every 40s, and say when one runs.
	sent := samples(srv)
	during := 0

	for i, sample := range sent {
		body := bodyOf(t, sample)
		assert.Equal(t, "complete", sampleStatus([]byte(body)), "sample %d's status", sample.Seq)

		if i > 0 {
			assert.Equal(t, period, openedAt(t, body).Sub(openedAt(t, bodyOf(t, sent[i-1]))),
				"time between the starts of samples %d and %d", sent[i-1].Seq, sample.Seq)
		}

		if strings.Contains(body, "deep_capture_running,true\n") {
			during++
		}
	}

	assert.Positive(t, during, "samples sent while a full capture ran")

	left, err := filepath.Glob(filepath.Join(dir, "yc-db-*"))
	require.NoError(t, err)
	assert.Empty(t, left, "full capture directories left behind")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
