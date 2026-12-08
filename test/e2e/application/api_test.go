//go:build e2e

package application

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

	harness.WaitUntil(t, 30*time.Second, "the agent's API to listen on "+addr, func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			conn.Close()
		}

		return err == nil
	})

	request, err := json.Marshal(map[string]any{
		"Key": srv.APIKey(), "Actions": []string{fmt.Sprintf("capture %d", app.pid)}, "WaitFor": true,
	})
	require.NoError(t, err)

	client := &http.Client{Timeout: harness.RunTimeout}
	resp, err := client.Post("http://"+addr+"/action", "application/json", bytes.NewReader(request))
	require.NoError(t, err)

	var reply struct {
		Code                int
		Msg                 string
		DashboardReportURLs []string
	}

	err = json.NewDecoder(resp.Body).Decode(&reply)
	resp.Body.Close()
	require.NoError(t, err, "decoding the /action reply")

	harness.WaitUntil(t, 30*time.Second, "the agent's log to arrive after /yc-fin", func() bool {
		return harness.Uploads(srv, fakeserver.Receiver)["agentlog"] > 0
	})
	agent.Stop(t, syscall.SIGTERM)

	assert.Equal(t, 0, reply.Code, "the reply's Code, with Msg %q", reply.Msg)
	assert.Equal(t, []string{srv.URL() + "/report"}, reply.DashboardReportURLs, "the reply's report URLs")
	assert.Equal(t, javaUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
