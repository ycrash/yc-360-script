//go:build e2e

package application

import (
	"fmt"
	"net"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestModeNothingToCaptureSaysWhatToPass(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: []string{"-s", srv.URL(), "-k", srv.APIKey()}})

	assert.Equal(t, 1, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "No target given, so there is nothing to capture. Pass -p <pid or process token> for on-demand mode, -m3 for M3 mode, or -port <n> for API mode",
		"the console")
	// The startup attendance is sent before the run's targets are checked.
	requireStartupAttendanceFirst(t, srv, false)
	assert.Len(t, srv.Requests(), 1, "requests to the server")
	requireNoCaptureDir(t, dir)
	harness.RequireNoViolations(t, srv)
}

func TestModeOnDemandAndM3AreRefusedTogether(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	writeConfig(t, dir, fmt.Sprintf("version: '1'\noptions:\n  k: %s\n  s: %s\n", srv.APIKey(), srv.URL()))

	// The sidecar page's command.
	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: []string{
		"-m3", "-c", "yc-config.yaml", "-p", strconv.Itoa(app.pid), "-j", javaHome,
	}})

	assert.Equal(t, 1, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "OnDemand and M3 mode can not run together.", "the console")
	// The startup attendance is sent before the run's targets are checked.
	requireStartupAttendanceFirst(t, srv, true)
	assert.Len(t, srv.Requests(), 1, "requests to the server")
	requireNoCaptureDir(t, dir)
	harness.RequireNoViolations(t, srv)
}

func TestModeM3AndAPIRunTogether(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	port := harness.FreePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	// The Fargate page's shape: M3 and the API in one agent.
	agent := harness.Start(t, harness.Command{Bin: yc, Dir: dir, Args: append([]string{
		"-m3", "-m3Frequency", "10s", "-processTokens", app.token + "$" + m3AppName,
		"-port", strconv.Itoa(port), "-address", "127.0.0.1",
		"-j", javaHome, "-jfrCaptureDuration", "10s", "-k", srv.APIKey(), "-s", srv.URL(),
	}, pingThisMachine...)})

	waitForListen(t, addr)
	harness.WaitUntil(t, m3Timeout, "the first cycle's /m3-fin", func() bool {
		return len(harness.RequestsTo(srv, fakeserver.M3Fin)) >= 1
	})

	// In the pause after a cycle.
	time.Sleep(time.Second)

	reply := action(t, "http://"+addr+"/action", map[string]any{
		"key": srv.APIKey(), "actions": []string{fmt.Sprintf("capture %d", app.pid)}, "waitFor": true,
	}, nil)

	fins := len(harness.RequestsTo(srv, fakeserver.M3Fin))
	harness.WaitUntil(t, m3Timeout, "a cycle's /m3-fin after the capture", func() bool {
		return len(harness.RequestsTo(srv, fakeserver.M3Fin)) > fins
	})
	agent.Stop(t, syscall.SIGTERM)

	assert.Equal(t, float64(0), reply.Body["Code"], "the reply's Code, with Msg %q", reply.Body["Msg"])
	assert.Equal(t, []any{srv.URL() + "/report"}, reply.Body["DashboardReportURLs"], "the reply's report URLs")
	requireStartupAttendanceFirst(t, srv, true)

	captured := harness.Uploads(srv, fakeserver.Receiver)
	for _, dt := range []string{"meta", "gc", "td", "jfr", "top", "ps", "vmstat"} {
		assert.Equal(t, 1, captured[dt], "the capture's %s uploads to /ycrash-receiver", dt)
	}

	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")
	assert.GreaterOrEqual(t, uploadsFor(srv, "td", app.pid), 2, "the cycles' thread dumps sent under the pid")

	// Under -m3 an /action capture writes into a directory of its own, removed with -d.
	requireNothingElseIn(t, dir, captureDirName)

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestModeM3AndAPIActionDuringACycle(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	port := harness.FreePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	// The action's JFR recording runs longer than the cycle it starts in.
	agent := harness.Start(t, harness.Command{Bin: yc, Dir: dir, Args: append([]string{
		"-m3", "-m3Frequency", "120s", "-processTokens", app.token + "$" + m3AppName,
		"-port", strconv.Itoa(port), "-address", "127.0.0.1",
		"-j", javaHome, "-jfrCaptureDuration", "60s", "-k", srv.APIKey(), "-s", srv.URL(),
	}, pingThisMachine...)})

	waitForListen(t, addr)
	harness.WaitUntil(t, m3Timeout, "the first cycle's first upload", func() bool {
		return len(harness.RequestsTo(srv, fakeserver.M3Receiver)) >= 1
	})

	reply := action(t, "http://"+addr+"/action", map[string]any{
		"key": srv.APIKey(), "actions": []string{fmt.Sprintf("capture %d", app.pid)}, "waitFor": true,
	}, nil)

	harness.WaitUntil(t, m3Timeout, "the cycle's /m3-fin", func() bool {
		return len(harness.RequestsTo(srv, fakeserver.M3Fin)) >= 1
	})
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Equal(t, float64(0), reply.Body["Code"], "the reply's Code, with Msg %q", reply.Body["Msg"])
	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")

	// The action writes into a directory of its own, which the cycle does not remove,
	// so the recording that finishes after the cycle arrives.
	assert.NotContains(t, res.Console, "failed to create JFR recording", "yc's console")
	assert.Equal(t, 1, harness.Uploads(srv, fakeserver.Receiver)["jfr"], "jfr uploads to /ycrash-receiver")
	requireNothingElseIn(t, dir, captureDirName)

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
