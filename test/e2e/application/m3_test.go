//go:build e2e

package application

import (
	"fmt"
	"os"
	"path/filepath"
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

// startM3 starts yc monitoring app, found by its token, with a cycle every 10s.
func startM3(t *testing.T, dir string, app javaApp, srv *fakeserver.Server) *harness.Agent {
	t.Helper()

	config := fmt.Sprintf(`version: "1"
options:
  m3Frequency: 10s
  jfrCaptureDuration: 10s
  processTokens:
    - %s
`, app.token)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "m3.yaml"), []byte(config), 0o600))

	return harness.Start(t, harness.Command{Bin: yc, Dir: dir, Args: []string{
		"-c", "m3.yaml", "-m3", "-j", javaHome, "-k", srv.APIKey(), "-s", srv.URL(),
	}})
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
	assert.NotContains(t, res.Console, "No PID includes ProcessTokens", "the console")

	for _, fin := range harness.RequestsTo(srv, fakeserver.M3Fin) {
		assert.Contains(t, strings.Split(fin.Query.Get("pids"), ","), strconv.Itoa(app.pid),
			"the pids of /m3-fin request %d", fin.Seq)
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
	srv := harness.StartServer(t, dir, fakeserver.Options{FinReplies: []fakeserver.FinReply{
		{},
		{Actions: []string{fmt.Sprintf("capture %d", app.pid)}},
		{},
	}})
	agent := startM3(t, dir, app, srv)

	harness.WaitUntil(t, m3Timeout, "the capture /m3-fin asked for to reach /yc-fin", func() bool {
		return len(harness.RequestsTo(srv, fakeserver.Fin)) > 0
	})
	agent.Stop(t, syscall.SIGTERM)

	captured := harness.Uploads(srv, fakeserver.Receiver)
	for _, dt := range []string{"meta", "gc", "td", "jfr", "top", "ps", "vmstat"} {
		assert.Positive(t, captured[dt], "the capture's %s upload to /ycrash-receiver", dt)
	}

	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
