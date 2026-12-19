//go:build e2e

package application

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"runtime"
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
	requireNothingElseIn(t, dir)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

// startAPI starts yc in API mode on a free loopback port, with JFR cut to 10s and pings
// to this machine, and args added. It returns the agent and its /action URL, once the
// API accepts connections.
func startAPI(t *testing.T, dir string, srv *fakeserver.Server, args ...string) (*harness.Agent, string) {
	t.Helper()

	port := strconv.Itoa(harness.FreePort(t))
	agent := harness.Start(t, harness.Command{Bin: yc, Dir: dir, Args: append(append([]string{
		"-port", port, "-j", javaHome, "-jfrCaptureDuration", "10s", "-k", srv.APIKey(), "-s", srv.URL(),
	}, pingThisMachine...), args...)})

	addr := net.JoinHostPort("127.0.0.1", port)
	waitForListen(t, addr)

	return agent, "http://" + addr + "/action"
}

// nonLoopbackAddress is this machine's first IPv4 address that is not a loopback or
// link-local one, or skips the test if it has none.
func nonLoopbackAddress(t *testing.T) string {
	t.Helper()

	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)

	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}

		if ip := ipNet.IP.To4(); ip != nil && ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast() {
			return ip.String()
		}
	}

	t.Skip("this machine has no IPv4 address other than its loopback")

	return ""
}

func TestAPIListensOnTheAddressItIsGiven(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	ip := nonLoopbackAddress(t)

	// A request with the wrong key is answered without a capture.
	wrongKey := map[string]any{"key": "someone-else", "actions": []string{"capture 1"}, "waitFor": true}

	t.Run("address 0.0.0.0", func(t *testing.T) {
		run := subDir(t, dir, "all")
		port := strconv.Itoa(harness.FreePort(t))
		// The API page's YAML.
		writeConfig(t, run, fmt.Sprintf("version: '1'\noptions:\n  port: %s\n  address: 0.0.0.0\n", port))

		agent := harness.Start(t, harness.Command{Bin: yc, Dir: run, Args: []string{
			"-c", "yc-config.yaml", "-j", javaHome, "-k", srv.APIKey(), "-s", srv.URL(),
		}})
		defer agent.Stop(t, syscall.SIGTERM)

		addr := net.JoinHostPort(ip, port)
		waitForListen(t, addr)

		reply := action(t, "http://"+addr+"/action", wrongKey, nil)
		assert.Equal(t, "invalid key passed", reply.Body["Msg"], "the reply on %s", addr)
	})

	t.Run("no address", func(t *testing.T) {
		run := subDir(t, dir, "default")
		port := strconv.Itoa(harness.FreePort(t))
		writeConfig(t, run, fmt.Sprintf("version: '1'\noptions:\n  port: %s\n", port))

		agent := harness.Start(t, harness.Command{Bin: yc, Dir: run, Args: []string{
			"-c", "yc-config.yaml", "-j", javaHome, "-k", srv.APIKey(), "-s", srv.URL(),
		}})
		defer agent.Stop(t, syscall.SIGTERM)

		// address defaults to localhost, so the API answers on the loopback only.
		waitForListen(t, net.JoinHostPort("127.0.0.1", port))

		for _, host := range []string{ip, "::1"} {
			conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 5*time.Second)
			if err == nil {
				conn.Close()
			}

			assert.Error(t, err, "connecting to the API on %s", host)
		}
	})

	assert.Empty(t, harness.RequestsTo(srv, fakeserver.Receiver), "uploads to /ycrash-receiver")
	harness.RequireNoViolations(t, srv)
}

func TestAPICaptureActionForms(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)

	t.Run("an agent started with -a and -tags", func(t *testing.T) {
		t.Parallel()

		run := subDir(t, dir, "named")
		app := startJava(t, run)
		srv := harness.StartServer(t, run, fakeserver.Options{})
		agent, url := startAPI(t, run, srv, "-a", "FromFlag", "-tags", "x")

		capture := func(actions []string, fields map[string]any) actionReply {
			body := map[string]any{"key": srv.APIKey(), "actions": actions, "waitFor": true}
			for k, v := range fields {
				body[k] = v
			}

			return action(t, url, body, nil)
		}
		pid := strconv.Itoa(app.pid)
		reportURLs := []any{srv.URL() + "/report"}

		// One capture per request, in turn; each reply names the capture's report.
		replies := []actionReply{
			capture([]string{"capture " + app.token}, nil),
			capture([]string{"capture " + pid + "$OrderService"}, nil),
			capture([]string{"capture " + pid}, map[string]any{"hd": true}),
			capture([]string{"capture " + pid}, map[string]any{"tags": "a,b"}),
		}
		for i, reply := range replies {
			assert.Equal(t, float64(0), reply.Body["Code"], "reply %d's Code, with Msg %q", i+1, reply.Body["Msg"])
			assert.Equal(t, reportURLs, reply.Body["DashboardReportURLs"], "reply %d's report URLs", i+1)
		}

		// Two actions in one request: two captures, one reply.
		two := capture([]string{"capture " + pid, "capture " + pid}, nil)
		assert.Equal(t, float64(0), two.Body["Code"], "the two actions' Code, with Msg %q", two.Body["Msg"])

		// Without waitFor the reply comes at once, and the capture follows; the next
		// request waits for it, since captures run one at a time.
		start := time.Now()
		quick := action(t, url, map[string]any{"key": srv.APIKey(), "actions": []string{"capture " + pid}}, nil)
		assert.Less(t, time.Since(start), 5*time.Second, "how long the reply without waitFor took")
		assert.Equal(t, map[string]any{"Code": float64(0), "Msg": ""}, quick.Body, "the reply without waitFor")

		last := capture([]string{"capture " + pid}, nil)
		assert.Equal(t, reportURLs, last.Body["DashboardReportURLs"], "the last reply's report URLs")

		agent.Stop(t, syscall.SIGTERM)

		got := captures(srv)
		require.Len(t, got, 8, "captures, by ts")

		metas := make([]map[string]string, len(got))
		for i, c := range got {
			metas[i] = meta(c.body(t, "meta"))
			assert.Equal(t, pid, metas[i]["processId"], "capture %d's processId", i+1)
		}

		// A token with no $name names its capture with nothing, over -a: the token's
		// match carries an empty name, which ProcessPids prefers.
		assert.Empty(t, metas[0]["appName"], "the token capture's appName")
		assert.Equal(t, "x", metas[0]["tags"], "the token capture's tags")
		// $name names the capture over -a.
		assert.Equal(t, "OrderService", metas[1]["appName"], "the $name capture's appName")
		assert.Equal(t, "FromFlag", metas[2]["appName"], "a pid capture's appName")
		assert.Equal(t, "hd", got[2].find(t, fakeserver.HeapReceiver, "hd").DT, "the hd capture's heap dump")
		assert.Equal(t, "x,a,b", metas[3]["tags"], "the tags capture's tags")

		// The capture after the one without waitFor began once that one had ended.
		assert.Less(t, got[6].find(t, fakeserver.Fin, "").Seq, got[7].find(t, fakeserver.Receiver, "meta").Seq,
			"the capture without waitFor's /yc-fin before the next capture's meta")

		heaps := harness.RequestsTo(srv, fakeserver.HeapReceiver)
		assert.Len(t, heaps, 1, "requests to /yc-receiver-heap")
		harness.RequireEveryRequest(t, srv, 200)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("an agent started with -hd", func(t *testing.T) {
		t.Parallel()

		run := subDir(t, dir, "hd")
		app := startJava(t, run)
		srv := harness.StartServer(t, run, fakeserver.Options{})
		agent, url := startAPI(t, run, srv, "-hd")

		reply := action(t, url, map[string]any{
			"key": srv.APIKey(), "actions": []string{fmt.Sprintf("capture %d", app.pid)}, "waitFor": true, "hd": false,
		}, nil)
		agent.Stop(t, syscall.SIGTERM)

		// The request's hd: false wins over the agent's -hd.
		assert.Equal(t, float64(0), reply.Body["Code"], "the reply's Code, with Msg %q", reply.Body["Msg"])
		assert.Empty(t, harness.RequestsTo(srv, fakeserver.HeapReceiver), "requests to /yc-receiver-heap")
		assert.Equal(t, javaUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
		harness.RequireNoViolations(t, srv)
	})
}

func TestAPIRefusesWhatItCannotDo(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	gone := startJava(t, dir)
	gone.stop()

	srv := harness.StartServer(t, dir, fakeserver.Options{})
	run := subDir(t, dir, "agent")
	agent, url := startAPI(t, run, srv)

	request := func(actions ...string) []byte {
		body, err := json.Marshal(map[string]any{"key": srv.APIKey(), "actions": actions, "waitFor": true})
		require.NoError(t, err)

		return body
	}
	wrongKey, err := json.Marshal(map[string]any{"key": "someone-else", "actions": []string{"capture 1"}, "waitFor": true})
	require.NoError(t, err)

	noActions, err := json.Marshal(map[string]any{"key": srv.APIKey(), "waitFor": true})
	require.NoError(t, err)

	pid := strconv.Itoa(gone.pid)

	cases := []struct {
		name   string
		method string
		body   []byte
		want   map[string]any
	}{
		{"a wrong key", http.MethodPost, wrongKey, map[string]any{"Code": float64(-1), "Msg": "invalid key passed"}},
		{"a pid that is not running", http.MethodPost, request("capture " + pid),
			map[string]any{"Code": float64(-1), "Msg": "You have entered non-existent process ids."}},
		{"an action it does not know", http.MethodPost, request("restart everything"),
			map[string]any{"Code": float64(-1), "Msg": "", "Output": []any{[]any{"Unsupported Operation"}}}},
		{"a body that is not JSON", http.MethodPost, []byte("not json"),
			map[string]any{"Code": float64(-1), "Msg": "invalid character 'o' in literal null (expecting 'u')"}},
		// The docs say Msg gives the reason; for these four it is empty.
		{"no actions", http.MethodPost, noActions, map[string]any{"Code": float64(-1), "Msg": ""}},
		{"two spaces after capture", http.MethodPost, request("capture  " + pid), map[string]any{"Code": float64(-1), "Msg": ""}},
		{"the attendance action", http.MethodPost, request("attendance"), map[string]any{"Code": float64(-1), "Msg": ""}},
		{"a token that matches nothing", http.MethodPost, request("capture yc-e2e-matches-no-process"),
			map[string]any{"Code": float64(-1), "Msg": ""}},
		{"a GET with no body", http.MethodGet, nil, map[string]any{"Code": float64(-1), "Msg": "EOF"}},
	}

	for _, tc := range cases {
		reply := rawAction(t, tc.method, url, tc.body, nil)
		assert.Equal(t, http.StatusOK, reply.Status, "%s: the HTTP status", tc.name)
		assert.Equal(t, tc.want, reply.Body, "%s: the reply", tc.name)
	}

	agent.Stop(t, syscall.SIGTERM)

	// Nothing is captured; the attendance action still reports in.
	var attendances []string
	for _, r := range srv.Requests() {
		assert.Equal(t, string(fakeserver.Attendance), r.Path, "request %d's path", r.Seq)
		attendances = append(attendances, r.Query.Get("type"))
	}

	assert.Equal(t, []string{"startup", "api"}, attendances, "the attendances' types")
	harness.RequireNoViolations(t, srv)
}

func TestAPIForwardsWithTheYcrashForwardHeader(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	runB := subDir(t, dir, "b")
	srvB := harness.StartServer(t, runB, fakeserver.Options{})
	agentB, urlB := startAPI(t, runB, srvB)

	runA := subDir(t, dir, "a")
	srvA := harness.StartServer(t, runA, fakeserver.Options{})
	agentA, urlA := startAPI(t, runA, srvA)

	captureBody := map[string]any{"key": srvB.APIKey(), "actions": []string{fmt.Sprintf("capture %d", app.pid)}, "waitFor": true}
	forwardTo := func(target string) map[string]string { return map[string]string{"ycrash-forward": target} }

	// A relays the request to B and B's reply back: B captures, A does not.
	reply := action(t, urlA, captureBody, forwardTo(urlB))
	assert.Equal(t, map[string]any{"Code": float64(0), "Msg": "", "DashboardReportURLs": []any{srvB.URL() + "/report"}},
		reply.Body, "the relayed reply")
	assert.Equal(t, javaUploads(), harness.Uploads(srvB, fakeserver.Receiver), "B's uploads by dt")

	// A checks no key: B refuses a wrong one.
	refused := action(t, urlA, map[string]any{"key": "someone-else", "actions": []string{"capture 1"}}, forwardTo(urlB))
	assert.Equal(t, map[string]any{"Code": float64(-1), "Msg": "invalid key passed"}, refused.Body, "the relayed refusal")

	closed := "http://127.0.0.1:" + strconv.Itoa(harness.FreePort(t)) + "/action"
	unreachable := action(t, urlA, captureBody, forwardTo(closed))
	assert.Equal(t, float64(-2), unreachable.Body["Code"], "the reply when B cannot be reached")
	assert.Contains(t, unreachable.Body["Msg"], "connection refused", "the reply when B cannot be reached")

	consoleA := agentA.Stop(t, syscall.SIGTERM).Console
	assert.Empty(t, harness.RequestsTo(srvA, fakeserver.Receiver), "A's uploads")
	assert.NotContains(t, consoleA, "THREAD DUMP DATA", "a capture on A's console")
	// A writes its own reply after relaying B's, beyond the length B's reply declared.
	assert.Contains(t, consoleA, "http: wrote more than the declared Content-Length", "A's console")

	// A's -httpClientTimeout bounds the relayed capture, which goes on at B.
	runSlow := subDir(t, dir, "a-timeout")
	srvSlow := harness.StartServer(t, runSlow, fakeserver.Options{})
	agentSlow, urlSlow := startAPI(t, runSlow, srvSlow, "-httpClientTimeout", "5s")

	fins := len(harness.RequestsTo(srvB, fakeserver.Fin))
	timedOut := action(t, urlSlow, captureBody, forwardTo(urlB))
	assert.Equal(t, float64(-2), timedOut.Body["Code"], "the reply when B takes longer than A's timeout")
	harness.WaitUntil(t, 2*time.Minute, "B's /yc-fin for the capture A gave up on", func() bool {
		return len(harness.RequestsTo(srvB, fakeserver.Fin)) > fins
	})

	agentSlow.Stop(t, syscall.SIGTERM)
	agentB.Stop(t, syscall.SIGTERM)
	harness.RequireNoViolations(t, srvA)
	harness.RequireNoViolations(t, srvB)
}

func TestAPIThatCannotListenKeepsRunning(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer busy.Close()

	_, busyPort, _ := net.SplitHostPort(busy.Addr().String())

	// The system's own words for EADDRNOTAVAIL.
	notOnThisMachine := "bind: cannot assign requested address"
	if runtime.GOOS == "darwin" {
		notOnThisMachine = "bind: can't assign requested address"
	}

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"a port in use", []string{"-port", busyPort}, "bind: address already in use"},
		// 192.0.2.1 is reserved for documentation, so it is on no machine.
		{"an address not on this machine", []string{"-port", strconv.Itoa(harness.FreePort(t)), "-address", "192.0.2.1"},
			notOnThisMachine},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := subDir(t, dir, strings.ReplaceAll(tc.name, " ", "-"))
			agent := harness.Start(t, harness.Command{Bin: yc, Dir: run, Args: append([]string{
				"-j", javaHome, "-k", srv.APIKey(), "-s", srv.URL(),
			}, tc.args...)})

			// The agent warns once and runs on, answering nothing.
			agent.WaitForConsole(t, tc.want, 30*time.Second)
			time.Sleep(5 * time.Second)
			res := agent.Stop(t, syscall.SIGTERM)

			assert.Equal(t, 1, strings.Count(res.Console, tc.want), "warnings that the API cannot listen")
			assert.Contains(t, res.Console, "Received OS signal: terminated", "the agent still running at the stop")
		})
	}

	harness.RequireNoViolations(t, srv)
}
