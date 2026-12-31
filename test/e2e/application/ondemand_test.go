//go:build e2e

package application

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// everyPlatform are the data types a Java capture uploads on every platform the agent
// ships for.
var everyPlatform = []string{"meta", "gc", "td", "jfr", "top", "ps", "vmstat", "ns", "df", "ping"}

// perOS are the data types a Java capture uploads on one OS besides everyPlatform's.
var perOS = map[string][]string{
	"darwin": {"kernel", "hdsub"},
	"linux":  {"dmesg", "hdsub", "kernel"},
}

// javaUploads is what a Java capture sends to /ycrash-receiver on this OS, each once,
// with the agent's own log last.
func javaUploads() map[string]int {
	want := map[string]int{"agentlog": 1}
	for _, dt := range append(append([]string{}, everyPlatform...), perOS[runtime.GOOS]...) {
		want[dt] = 1
	}

	return want
}

// pingThisMachine points ping.out at this machine: it is uploaded only when a reply comes
// back, and a CI runner's pings to the internet get none.
var pingThisMachine = []string{"-pingHost", "127.0.0.1"}

// onDemandArgs captures app once, with its JFR recording cut to 10s.
func onDemandArgs(app javaApp, server, key string) []string {
	return append([]string{
		"-p", strconv.Itoa(app.pid), "-j", javaHome, "-jfrCaptureDuration", "10s",
		"-k", key, "-s", server,
	}, pingThisMachine...)
}

func TestOnDemandJavaCaptureUploadsEveryArtifactThenFin(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	requireStartupAttendanceFirst(t, srv, false)
	assert.Equal(t, javaUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	harness.RequireFinLast(t, srv)
	assert.Contains(t, res.Console, srv.URL()+"/report", "the report URL /yc-fin answered with")
	// The ps output includes the agent's own command line, -k key and all.
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "ps")), srv.APIKey(), "the key in the ps output")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "ping")), "127.0.0.1", "the host -pingHost names")
	// The capture's directory is removed once it is uploaded, -d being on by default, and
	// nothing else is left beside it.
	requireNothingElseIn(t, dir)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestOnDemandHeapDumpStreamsToTheHeapReceiver(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()), "-hd")})

	assert.Equal(t, 0, res.ExitCode, "exit code")

	heap := harness.RequestsTo(srv, fakeserver.HeapReceiver)
	if assert.Len(t, heap, 1, "requests to /yc-receiver-heap") {
		assert.Equal(t, "hd", heap[0].DT, "the heap dump's dt")
		assert.Equal(t, "zst", heap[0].Query.Get("Content-Encoding"), "the heap dump's compression")

		body, err := heap[0].Body()
		require.NoError(t, err)

		dump, err := unzstd(body, 12)
		require.NoError(t, err, "unpacking the heap dump")
		assert.Equal(t, "JAVA PROFILE", string(dump), "the start of the heap dump")
	}

	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestOnlyCaptureSendsNothingAndWritesTheBundle(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	run := filepath.Join(dir, "run")
	require.NoError(t, os.Mkdir(run, 0o700))

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()), "-onlyCapture"),
	})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Empty(t, srv.Requests(), "requests to the server")

	names := harness.BundleFiles(t, harness.OneBundle(t, run))
	for _, want := range bundleHolds {
		assert.Contains(t, names, want, "a file the bundle holds")
	}
}

func TestOnDemandUploadsOverTLSWithTheCACert(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{TLS: true})
	require.True(t, strings.HasPrefix(srv.URL(), "https://"), "the fake serves HTTPS")

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: dir, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()), "-caCertPath", srv.CACertPath()),
	})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Equal(t, javaUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestOnDemandWithARefusedKeyStillExitsZero(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), "someone-else@00000000-0000-0000-0000-000000000000"),
	})

	// The agent exits 0 even when the server refused every request.
	assert.Equal(t, 0, res.ExitCode, "exit code")

	requests := srv.Requests()
	assert.NotEmpty(t, requests, "requests to the server")

	for _, r := range requests {
		assert.Equal(t, http.StatusUnauthorized, r.Status, "request %d %s dt=%q", r.Seq, r.Path, r.DT)
	}

	for _, v := range srv.Violations() {
		assert.Equal(t, fakeserver.RuleAuth, v.Rule, "violation %s", v)
	}
}

func TestOnDemandWhenTheReceiverFailsStillCallsFin(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{
		Replies: map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.Receiver: {{Status: http.StatusInternalServerError}}},
	})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})

	// The agent exits 0 even when every upload failed.
	assert.Equal(t, 0, res.ExitCode, "exit code")

	uploads := harness.RequestsTo(srv, fakeserver.Receiver)
	assert.NotEmpty(t, uploads, "uploads to /ycrash-receiver")

	for _, r := range uploads {
		assert.Equal(t, http.StatusInternalServerError, r.Status, "upload %d dt=%q", r.Seq, r.DT)
	}

	assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")
	harness.RequireNoViolations(t, srv)
}

func TestOnDemandFinReplyOtherThan200StillPrintsTheReportURL(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{
		Replies: map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.Fin: {{Status: http.StatusInternalServerError}}},
	})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})

	// The agent exits 0 even when the server refused its closing call.
	assert.Equal(t, 0, res.ExitCode, "exit code")
	// A yc-fin reply other than 200 still counts as success: its report URL is printed.
	assert.Contains(t, res.Console, srv.URL()+"/report", "the report URL in the refused /yc-fin reply")

	fins := harness.RequestsTo(srv, fakeserver.Fin)
	if assert.Len(t, fins, 1, "requests to /yc-fin") {
		assert.Equal(t, http.StatusInternalServerError, fins[0].Status, "the /yc-fin reply")
	}

	harness.RequireNoViolations(t, srv)
}

func TestOnDemandSendsAppNameAndTags(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	// The tags page's form, a space after the comma.
	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: append(
		onDemandArgs(app, srv.URL(), srv.APIKey()), "-a", "OrderService", "-tags", "prod, checkout")})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	requireJavaCapture(t, srv)

	m := meta(harness.Body(t, srv, fakeserver.Receiver, "meta"))
	assert.Equal(t, "OrderService", m["appName"], "meta's appName")
	assert.Equal(t, "prod, checkout", m["tags"], "meta's tags")
}

func TestOnDemandPrintsTheServerReply(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	t.Run("the docs' reply", func(t *testing.T) {
		run := subDir(t, dir, "docs")

		// The script-response page's example, written as the server writes it, & unescaped.
		urls := map[string]string{
			"dashboardReportURL": "http://192.168.1.70:8080/tier1app/yc-report.jsp?ou=buggycompany&de=192.168.1.70&app=yc&ts=2020-06-11T11-43-26",
			"gcMetricsURL":       "http://192.168.1.70:8080/tier1app/yc-reader?ou=buggycompany&de=192.168.1.70&app=yc&ts=2020-06-11T11-43-26&dt=gc&apiKey=XXXXXXXX",
			"threadMetricsURL":   "http://192.168.1.70:8080/tier1app/yc-reader?ou=buggycompany&de=192.168.1.70&app=yc&ts=2020-06-11T11-43-26&dt=td&apiKey=XXXXXXXX",
			"heapMetricsURL":     "http://192.168.1.70:8080/tier1app/yc-reader?ou=buggycompany&de=192.168.1.70&app=yc&ts=2020-06-11T11-43-26&dt=hd&apiKey=XXXXXXXX",
		}
		body := `{"dashboardReportURL":"` + urls["dashboardReportURL"] + `","gcMetricsURL":"` + urls["gcMetricsURL"] +
			`","threadMetricsURL":"` + urls["threadMetricsURL"] + `","heapMetricsURL":"` + urls["heapMetricsURL"] + `"}`
		srv := harness.StartServer(t, run, fakeserver.Options{
			Replies: map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.Fin: {{Body: &body}}},
		})

		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})

		assert.Equal(t, 0, res.ExitCode, "exit code")
		requireJavaCapture(t, srv)
		// Users' scripts read the reply from stdout as the server sent it.
		assert.Contains(t, res.Console, "\n"+body+"\n", "the reply on the console")

		table := resultTable(res.Console)
		for key, url := range urls {
			assert.Equal(t, url, table[key], "the table's %s row", key)
		}

		assert.Equal(t, "success", table["Status"], "the table's Status row")
	})

	t.Run("a value that is not a string", func(t *testing.T) {
		run := subDir(t, dir, "number")
		body := `{"dashboardReportURL":"http://127.0.0.1/report","count":3}`
		srv := harness.StartServer(t, run, fakeserver.Options{
			Replies: map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.Fin: {{Body: &body}}},
		})

		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Contains(t, res.Console, "\n"+body+"\n", "the reply on the console")
		// The reply is read as strings only, so one number leaves the table out altogether.
		assert.Empty(t, resultTable(res.Console), "the result table")
	})
}

// resultTable reads the boxed table the agent prints after /yc-fin: one key and value
// per row, a value too long for 80 columns continued on rows with no key.
func resultTable(console string) map[string]string {
	table := map[string]string{}

	start := strings.LastIndex(console, "╭")
	if start < 0 {
		return table
	}

	var key string

	for line := range strings.SplitSeq(console[start:], "\n") {
		if strings.HasPrefix(line, "╰") {
			break
		}

		row, ok := strings.CutPrefix(line, "│ ")
		if !ok {
			continue
		}

		k, v, ok := strings.Cut(strings.TrimSuffix(strings.TrimRight(row, " "), "│"), "│")
		if !ok {
			continue
		}

		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k != "" {
			key = k
			table[key] = v
		} else if key != "" {
			table[key] += v
		}
	}

	return table
}

// bundleHolds are the files of everyPlatform's data types, and the agent's own log, that
// an -onlyCapture bundle holds.
var bundleHolds = []string{
	"meta-info.txt", "gc.log", "threaddump.out", "my.jfr", "top.out", "ps.out", "vmstat.out",
	"netstat.out", "disk.out", "ping.out", "yc360Logs.out",
}

// unzstd unpacks the first n bytes of zstd data.
func unzstd(data []byte, n int) ([]byte, error) {
	r, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer r.Close()

	head := make([]byte, n)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, err
	}

	return head, nil
}
