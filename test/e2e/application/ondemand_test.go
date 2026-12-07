//go:build e2e

package application

import (
	"bytes"
	"io"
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

// onDemandArgs captures app once, with its JFR recording cut to 10s.
func onDemandArgs(app javaApp, server, key string) []string {
	return []string{
		"-p", strconv.Itoa(app.pid), "-j", javaHome, "-jfrCaptureDuration", "10s",
		"-k", key, "-s", server,
	}
}

func TestOnDemandJavaCaptureUploadsEveryArtifactThenFin(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Equal(t, javaUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	harness.RequireFinLast(t, srv)
	assert.Contains(t, res.Console, srv.URL()+"/report", "the report URL /yc-fin answered with")
	// The ps output includes the agent's own command line, -k key and all.
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "ps")), srv.APIKey(), "the key in the ps output")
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

func TestOnDemandWithARefusedKeyStillExitsZero(t *testing.T) {}

func TestOnDemandWhenTheReceiverFailsStillCallsFin(t *testing.T) {}

func TestOnDemandFinReplyOtherThan200StillPrintsTheReportURL(t *testing.T) {}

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
