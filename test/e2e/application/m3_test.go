//go:build e2e

package application

import (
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
