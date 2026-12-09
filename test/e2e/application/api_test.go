//go:build e2e

package application

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestAPICaptureActionRunsAFullCaptureAndReturnsTheReportURL(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(harness.FreePort(t)))
	_, port, _ := net.SplitHostPort(addr)

	agent := harness.Start(t, harness.Command{Bin: yc, Dir: dir, Args: append([]string{
		"-port", port, "-j", javaHome, "-jfrCaptureDuration", "10s", "-k", srv.APIKey(), "-s", srv.URL(),
	}, pingThisMachine...)})

	waitForListen(t, addr)

	// The keys as the API page writes them; the agent matches them in any case.
	reply := action(t, "http://"+addr+"/action", map[string]any{
		"key": srv.APIKey(), "actions": []string{fmt.Sprintf("capture %d", app.pid)}, "waitFor": true,
	}, nil)

	harness.WaitUntil(t, 30*time.Second, "the agent's log to arrive after /yc-fin", func() bool {
		return harness.Uploads(srv, fakeserver.Receiver)["agentlog"] > 0
	})
	agent.Stop(t, syscall.SIGTERM)

	assert.Equal(t, http.StatusOK, reply.Status, "the /action reply's status")
	// Scripts reading the reply with jq or Python match its keys by case.
	assert.ElementsMatch(t, []string{"Code", "Msg", "DashboardReportURLs"}, keys(reply.Body), "the reply's keys")
	assert.Equal(t, float64(0), reply.Body["Code"], "the reply's Code, with Msg %q", reply.Body["Msg"])
	assert.Equal(t, []any{srv.URL() + "/report"}, reply.Body["DashboardReportURLs"], "the reply's report URLs")
	requireStartupAttendanceFirst(t, srv, false)
	assert.Equal(t, javaUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
