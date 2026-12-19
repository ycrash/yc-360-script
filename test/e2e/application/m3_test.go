//go:build e2e

package application

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

// m3Timeout bounds a wait for M3 cycles: one takes about 40s, three thread dumps 10s
// apart and top, and a full capture about 45s more.
const m3Timeout = 5 * time.Minute

// m3AppName is the application name startM3's token gives its JVM, after the token's $.
const m3AppName = "OrderService"

// startM3 starts yc monitoring app, found by its token, with a pause of 10s after each
// cycle, and args added to its command line.
func startM3(t *testing.T, dir string, app javaApp, srv *fakeserver.Server, args ...string) *harness.Agent {
	t.Helper()

	config := fmt.Sprintf(`version: "1"
options:
  m3Frequency: 10s
  jfrCaptureDuration: 10s
  processTokens:
    - %s$%s
`, app.token, m3AppName)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "m3.yaml"), []byte(config), 0o600))

	return harness.Start(t, harness.Command{Bin: yc, Dir: dir, Args: append(append([]string{
		"-c", "m3.yaml", "-m3", "-j", javaHome, "-k", srv.APIKey(), "-s", srv.URL(),
	}, pingThisMachine...), args...)})
}

// uploadsFor counts the uploads to /m3-receiver with dt that name pid.
func uploadsFor(srv *fakeserver.Server, dt string, pid int) int {
	n := 0

	for _, r := range harness.RequestsTo(srv, fakeserver.M3Receiver) {
		if r.DT == dt && r.Query.Get("pid") == strconv.Itoa(pid) {
			n++
		}
	}

	return n
}

func TestM3UploadsEachCyclesArtifactsUnderThePid(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	agent := startM3(t, dir, app, srv)

	harness.WaitUntil(t, m3Timeout, "two cycles to reach /m3-fin", func() bool {
		return len(harness.RequestsTo(srv, fakeserver.M3Fin)) >= 2
	})
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Contains(t, res.Console, "Running M3 mode", "the console")
	assert.NotContains(t, res.Console, "No running process matches processTokens", "the console")
	requireStartupAttendanceFirst(t, srv, true)

	// pids= and m3apptoken= are lists in the same order, their items separated by ($).
	for _, fin := range harness.RequestsTo(srv, fakeserver.M3Fin) {
		pids := strings.Split(fin.Query.Get("pids"), "($)")
		names := strings.Split(fin.Query.Get("m3apptoken"), "($)")

		i := slices.Index(pids, strconv.Itoa(app.pid))
		if assert.GreaterOrEqual(t, i, 0, "the pid in /m3-fin request %d's pids %q", fin.Seq, pids) &&
			assert.Len(t, names, len(pids), "/m3-fin request %d's m3apptoken %q", fin.Seq, names) {
			assert.Equal(t, m3AppName, names[i], "the pid's name in /m3-fin request %d", fin.Seq)
		}
	}

	assert.GreaterOrEqual(t, uploadsFor(srv, "gc", app.pid), 2, "GC logs sent under the pid")
	assert.GreaterOrEqual(t, uploadsFor(srv, "td", app.pid), 2, "thread dumps sent under the pid")
	assert.Empty(t, harness.RequestsTo(srv, fakeserver.Receiver), "uploads to /ycrash-receiver")
	// A cycle's files stay in its directory, which the stop can leave behind.
	requireNothingElseIn(t, dir, captureDirName)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3RunsTheCaptureM3FinAsksFor(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	// The incident's time in the agent's own ts= form, and tags, which FinReply has no
	// field for; a literal body also keeps the JSON as the server writes it.
	const incident = "2026-01-02T03-04-05"
	finReply := fmt.Sprintf(`{"actions":["capture %d"],"tags":["fromServer1","fromServer2"],"timestamps":["%s"]}`,
		app.pid, incident)
	srv := harness.StartServer(t, dir, fakeserver.Options{Replies: map[fakeserver.Endpoint][]fakeserver.Reply{
		fakeserver.M3Fin: {{}, {Body: &finReply}, {}},
	}})
	agent := startM3(t, dir, app, srv, "-tags", "fromConfig")

	harness.WaitUntil(t, m3Timeout, "the capture /m3-fin asked for to reach /yc-fin", func() bool {
		return len(harness.RequestsTo(srv, fakeserver.Fin)) > 0
	})
	agent.Stop(t, syscall.SIGTERM)

	captured := harness.Uploads(srv, fakeserver.Receiver)
	for _, dt := range []string{"meta", "gc", "td", "jfr", "top", "ps", "vmstat"} {
		assert.Positive(t, captured[dt], "the capture's %s upload to /ycrash-receiver", dt)
	}

	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")

	// The capture carries the pid's name from its token, the configured tags followed by
	// the reply's, and the reply's time as its ts=.
	m := meta(harness.Body(t, srv, fakeserver.Receiver, "meta"))
	assert.Equal(t, m3AppName, m["appName"], "meta's appName")
	assert.Equal(t, "fromConfig,fromServer1,fromServer2", m["tags"], "meta's tags")

	for _, r := range srv.Requests() {
		switch fakeserver.Endpoint(r.Path) {
		case fakeserver.Receiver, fakeserver.Fin:
			assert.Equal(t, incident, r.Query.Get("ts"), "the ts of request %d %s dt=%q", r.Seq, r.Path, r.DT)
		}
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

// finCount is the number of requests to /m3-fin, answered or not.
func finCount(srv *fakeserver.Server) int {
	return len(harness.RequestsTo(srv, fakeserver.M3Fin))
}

// waitForFins waits until srv has received n requests to /m3-fin.
func waitForFins(t *testing.T, srv *fakeserver.Server, n int) {
	t.Helper()

	harness.WaitUntil(t, m3Timeout, fmt.Sprintf("%d requests to /m3-fin", n), func() bool {
		return finCount(srv) >= n
	})
}

// finPids reads an /m3-fin request's pids= and m3apptoken= as pid to name.
func finPids(fin fakeserver.Request) map[string]string {
	pairs := map[string]string{}
	if fin.Query.Get("pids") == "" {
		return pairs
	}

	pids := strings.Split(fin.Query.Get("pids"), "($)")
	names := strings.Split(fin.Query.Get("m3apptoken"), "($)")

	for i, pid := range pids {
		if i < len(names) {
			pairs[pid] = names[i]
		} else {
			pairs[pid] = ""
		}
	}

	return pairs
}

// m3Uploads are the uploads to /m3-receiver with dt that arrived after the request
// numbered after, in order.
func m3Uploads(srv *fakeserver.Server, dt string, after int) []fakeserver.Request {
	var out []fakeserver.Request

	for _, r := range harness.RequestsTo(srv, fakeserver.M3Receiver) {
		if r.DT == dt && r.Seq > after {
			out = append(out, r)
		}
	}

	return out
}

// appendLines appends lines to the file at path, creating it.
func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)

	_, err = f.WriteString(strings.Join(lines, "\n") + "\n")
	require.NoError(t, f.Close())
	require.NoError(t, err)
}

func TestM3FromTheDocsSampleYAML(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	accessLog := filepath.Join(dir, "access.log")
	appendLines(t, accessLog, `127.0.0.1 - - [09/Dec/2026:10:00:00 +0000] "GET /before HTTP/1.1" 200 12 3`)

	// The M3 page's sample with its TAB replaced by spaces and its values by this test's;
	// s keeps the sample's trailing slash.
	writeConfig(t, dir, fmt.Sprintf(`version: '1'
options:
  k: %s
  s: "%s/"
  j: "%s"
  processTokens:
    - %s$myApp1
  accessLogs:
    - %s$myApp1
  accessLogFormats:
    - "%%h %%l %%u %%t %%r %%s %%b %%D$myApp1"
  accessLogSources:
    - Apache$myApp1
  m3Frequency: 10s
  pingHost: 127.0.0.1
`, srv.APIKey(), srv.URL(), javaHome, app.token, accessLog))

	// The M3 page's command.
	agent := harness.Start(t, harness.Command{Bin: yc, Dir: dir, Args: []string{"-c", "yc-config.yaml", "-m3"}})

	first := []string{
		`127.0.0.1 - - [09/Dec/2026:10:01:00 +0000] "GET /one HTTP/1.1" 200 12 3`,
		`127.0.0.1 - - [09/Dec/2026:10:01:01 +0000] "POST /two HTTP/1.1" 201 0 7`,
	}
	second := []string{`127.0.0.1 - - [09/Dec/2026:10:02:00 +0000] "GET /three HTTP/1.1" 404 0 1`}

	waitForFins(t, srv, 1)
	appendLines(t, accessLog, first...)
	waitForFins(t, srv, 2)
	appendLines(t, accessLog, second...)
	waitForFins(t, srv, 3)
	agent.Stop(t, syscall.SIGTERM)

	fins := harness.RequestsTo(srv, fakeserver.M3Fin)
	for _, fin := range fins {
		assert.Equal(t, map[string]string{strconv.Itoa(app.pid): "myApp1"}, finPids(fin), "/m3-fin request %d's pids", fin.Seq)
	}

	// A file is not sent in the cycle that first finds it, so the line written before
	// then never arrives. After that, each cycle sends the lines added since the last.
	assert.Empty(t, uploadsBefore(srv, "accessLog", fins[0].Seq), "accessLog uploads in the first cycle")

	header := "%h %l %u %t %r %s %b %D\naccessLogSource: Apache\n"
	for i, want := range [][]string{first, second} {
		got := m3Uploads(srv, "accessLog", fins[i].Seq)
		if !assert.NotEmpty(t, got, "accessLog uploads after /m3-fin %d", i+1) {
			continue
		}

		assert.Equal(t, "access.log", got[0].Query.Get("logName"), "the access log's logName")
		assert.Equal(t, strconv.Itoa(app.pid), got[0].Query.Get("pid"), "the access log's pid")
		assert.Less(t, got[0].Seq, fins[i+1].Seq, "the access log sent in the cycle after /m3-fin %d", i+1)

		body, err := got[0].Body()
		require.NoError(t, err)
		assert.Equal(t, header+strings.Join(want, "\n")+"\n", string(body), "the access log's body after /m3-fin %d", i+1)
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

// uploadsBefore are the uploads to /m3-receiver with dt that arrived before the request
// numbered before.
func uploadsBefore(srv *fakeserver.Server, dt string, before int) []fakeserver.Request {
	var out []fakeserver.Request

	for _, r := range harness.RequestsTo(srv, fakeserver.M3Receiver) {
		if r.DT == dt && r.Seq < before {
			out = append(out, r)
		}
	}

	return out
}

func TestM3TwoAppsEachWithItsLogsAndAnExcludedProcess(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	base := "yc.e2e.id=" + filepath.Base(dir)
	appA := startJavaWith(t, dir, javaOptions{token: base + "-appA"})
	appB := startJavaWith(t, dir, javaOptions{token: base + "-appB"})
	// Its token holds appA's, so only the exclude token keeps it out.
	excluded := startJavaWith(t, dir, javaOptions{token: base + "-appA-excluded"})
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	logA, logB, logRel := filepath.Join(dir, "a.log"), filepath.Join(dir, "b.log"), filepath.Join(dir, "rel.log")
	appendLines(t, logA, "a: before the first cycle")
	appendLines(t, logB, "b: before the first cycle")
	appendLines(t, logRel, "rel: before the first cycle")

	// App2 has no access log, and rel.log is relative, so looked up in the agent's
	// directory.
	writeConfig(t, dir, fmt.Sprintf(`version: '1'
options:
  m3Frequency: 10s
  pingHost: 127.0.0.1
  appLogs:
    - %s$App1
    - %s$App2
    - rel.log$App1
  accessLogs:
    - %s$App1
  accessLogFormats:
    - "%%h %%l %%u %%t %%r %%s %%b %%D$App1"
`, logA, logB, filepath.Join(dir, "access.log")))
	appendLines(t, filepath.Join(dir, "access.log"))

	// The docs' command-line form: one -processTokens per token.
	agent := harness.Start(t, harness.Command{Bin: yc, Dir: dir, Args: []string{
		"-c", "yc-config.yaml", "-m3", "-j", javaHome, "-k", srv.APIKey(), "-s", srv.URL(),
		"-processTokens", appA.token + "$App1", "-processTokens", appB.token + "$App2",
		"-excludeTokens", "appA-excluded",
	}})

	waitForFins(t, srv, 1)
	appendLines(t, logA, "a: after the first cycle")
	appendLines(t, logB, "b: after the first cycle")
	appendLines(t, logRel, "rel: after the first cycle")
	waitForFins(t, srv, 2)
	res := agent.Stop(t, syscall.SIGTERM)

	pidA, pidB, pidExcluded := strconv.Itoa(appA.pid), strconv.Itoa(appB.pid), strconv.Itoa(excluded.pid)

	fins := harness.RequestsTo(srv, fakeserver.M3Fin)
	for _, fin := range fins {
		assert.Equal(t, map[string]string{pidA: "App1", pidB: "App2"}, finPids(fin), "/m3-fin request %d's pids", fin.Seq)
	}

	// Each log goes only with the pid of the app its $name names.
	for _, tc := range []struct{ log, pid, line string }{
		{"a.log", pidA, "a: after the first cycle\n"},
		{"b.log", pidB, "b: after the first cycle\n"},
		{"rel.log", pidA, "rel: after the first cycle\n"},
	} {
		var sent []fakeserver.Request

		for _, r := range m3Uploads(srv, "applog", 0) {
			if r.Query.Get("logName") == tc.log {
				sent = append(sent, r)
			}
		}

		if assert.Len(t, sent, 1, "applog uploads of %s", tc.log) {
			assert.Equal(t, tc.pid, sent[0].Query.Get("pid"), "the pid %s is sent under", tc.log)
			assert.Greater(t, sent[0].Seq, fins[0].Seq, "%s sent after the first cycle", tc.log)

			body, err := sent[0].Body()
			require.NoError(t, err)
			assert.Equal(t, tc.line, string(body), "the body of %s", tc.log)
		}
	}

	// The excluded JVM is in no request and not in the process list, only in top's
	// listing of every process.
	for _, r := range srv.Requests() {
		assert.NotEqual(t, pidExcluded, r.Query.Get("pid"), "request %d %s dt=%q's pid", r.Seq, r.Path, r.DT)
	}

	for _, r := range m3Uploads(srv, "lp", 0) {
		body, err := r.Body()
		require.NoError(t, err)

		var listed []struct{ ProcessId int }
		require.NoError(t, json.Unmarshal(body, &listed), "lp upload %d", r.Seq)

		var pids []string
		for _, p := range listed {
			pids = append(pids, strconv.Itoa(p.ProcessId))
		}

		assert.ElementsMatch(t, []string{pidA, pidB}, pids, "the pids lp upload %d lists", r.Seq)
	}

	tops := m3Uploads(srv, "top", 0)
	if assert.NotEmpty(t, tops, "top uploads") {
		body, err := tops[0].Body()
		require.NoError(t, err)
		assert.Regexp(t, `(?m)^\s*`+pidExcluded+`\s`, string(body), "the excluded JVM in top")
	}

	// Each cycle says why App2's access log is not sent.
	assert.NotContains(t, res.Console, "rel.log doesn't exist", "yc's console")
	assert.GreaterOrEqual(t, strings.Count(res.Console, "Unable to find the access logs at the specified location"), 2,
		"cycles that say App2 has no access log")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3FollowsProcessesThatStartAndStop(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	token := "yc.e2e.id=" + filepath.Base(dir) + "-later"
	run := subDir(t, dir, "agent")

	writeConfig(t, run, fmt.Sprintf(`version: '1'
options:
  m3Frequency: 10s
  pingHost: 127.0.0.1
  processTokens:
    - %s$Later
`, token))

	agent := harness.Start(t, harness.Command{Bin: yc, Dir: run, Args: []string{
		"-c", "yc-config.yaml", "-m3", "-j", javaHome, "-k", srv.APIKey(), "-s", srv.URL(),
	}})

	// The JVM starts after the first cycle, and stops in the pause after one that saw it.
	waitForFins(t, srv, 1)
	app := startJavaWith(t, dir, javaOptions{token: token})
	pid := strconv.Itoa(app.pid)

	harness.WaitUntil(t, m3Timeout, "an /m3-fin with the JVM's pid", func() bool {
		fins := harness.RequestsTo(srv, fakeserver.M3Fin)
		_, ok := finPids(fins[len(fins)-1])[pid]

		return ok
	})
	app.stop()

	seen := finCount(srv)
	waitForFins(t, srv, seen+1)

	// A stop while a cycle runs: wait for the cycle's first upload.
	fins := harness.RequestsTo(srv, fakeserver.M3Fin)
	last := fins[len(fins)-1]
	harness.WaitUntil(t, m3Timeout, "the next cycle's first upload", func() bool {
		for _, r := range harness.RequestsTo(srv, fakeserver.M3Receiver) {
			if r.Seq > last.Seq {
				return true
			}
		}

		return false
	})

	stopped := time.Now()
	res := agent.Stop(t, syscall.SIGTERM)
	took := time.Since(stopped)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Less(t, took, 10*time.Second, "how long the agent took to stop")

	assert.Empty(t, finPids(fins[0]), "the first cycle's pids")
	assert.Contains(t, finPids(fins[seen-1]), pid, "the pids of the cycle that saw the JVM")
	assert.Empty(t, finPids(last), "the pids of the first cycle after the JVM stopped")
	assert.GreaterOrEqual(t, strings.Count(res.Console,
		fmt.Sprintf("No running process matches processTokens [%q]. Checking again in 10s.", token+"$Later")), 2,
		"cycles that found no process")

	// m3Frequency is a pause after each cycle: the next cycle starts that long after
	// the last one's /m3-fin.
	for _, fin := range fins {
		for _, r := range harness.RequestsTo(srv, fakeserver.M3Receiver) {
			if r.Seq > fin.Seq {
				assert.GreaterOrEqual(t, r.Time.Sub(fin.Time), 9*time.Second,
					"from /m3-fin request %d to the next cycle's first upload", fin.Seq)

				break
			}
		}
	}

	// A stop leaves the cycle in flight's directory in place, although -d is on.
	assert.Len(t, captureDirs(t, run), 1, "capture directories left in the agent's directory")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3KeepsRunningWhileTheServerIsDown(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	// The first two of each: /m3-fin's, and each dt's at /m3-receiver, which are
	// counted apart.
	down := []fakeserver.Reply{{Drop: true}, {Drop: true}, {}}
	srv := harness.StartServer(t, dir, fakeserver.Options{Replies: map[fakeserver.Endpoint][]fakeserver.Reply{
		fakeserver.M3Fin: down, fakeserver.M3Receiver: down,
	}})
	agent := startM3(t, dir, app, srv)

	waitForFins(t, srv, 3)
	res := agent.Stop(t, syscall.SIGTERM)

	fins := harness.RequestsTo(srv, fakeserver.M3Fin)
	for i, fin := range fins[:3] {
		want := 200
		if i < 2 {
			want = 0
		}

		assert.Equal(t, want, fin.Status, "the reply to /m3-fin %d", i+1)
	}

	// Each failed /m3-fin is given up with a warning and not tried again.
	assert.Equal(t, 2, strings.Count(res.Console, "WARNING: Request M3 Fin failed"), "failed /m3-fin warnings")
	assert.Contains(t, res.Console, "EOF", "why /m3-fin failed")

	// The first cycle after the outage is sent whole.
	for _, dt := range []string{"gc", "td", "top"} {
		got := m3Uploads(srv, dt, fins[1].Seq)
		if assert.NotEmpty(t, got, "%s uploads after the outage", dt) {
			assert.Equal(t, 200, got[0].Status, "the reply to the %s upload after the outage", dt)
			assert.Less(t, got[0].Seq, fins[2].Seq, "the %s upload in the cycle after the outage", dt)

			if dt != "top" {
				assert.Equal(t, strconv.Itoa(app.pid), got[0].Query.Get("pid"), "the pid of the %s upload", dt)
			}
		}
	}

	assert.Empty(t, harness.RequestsTo(srv, fakeserver.Receiver), "uploads to /ycrash-receiver")
	harness.RequireNoViolations(t, srv)
}
