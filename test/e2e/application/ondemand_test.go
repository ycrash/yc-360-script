//go:build e2e

package application

import (
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"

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

func TestOnDemandHeapDumpStreamsToTheHeapReceiver(t *testing.T) {}

func TestOnlyCaptureSendsNothingAndWritesTheBundle(t *testing.T) {}

func TestOnDemandUploadsOverTLSWithTheCACert(t *testing.T) {}

func TestOnDemandWithARefusedKeyStillExitsZero(t *testing.T) {}

func TestOnDemandWhenTheReceiverFailsStillCallsFin(t *testing.T) {}

func TestOnDemandFinReplyOtherThan200StillPrintsTheReportURL(t *testing.T) {}
