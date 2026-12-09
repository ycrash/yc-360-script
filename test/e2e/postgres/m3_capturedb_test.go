//go:build e2e

package postgres

import (
	"path/filepath"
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

// logPaths finds the log_path= of each block of pg_log_history.txt, one per log file.
var logPaths = regexp.MustCompile(`(?m)^# engine=postgres source=pg_log_history .* log_path=\S+`)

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
