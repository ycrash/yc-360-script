//go:build e2e

package application

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestServerSlowerThanHTTPClientTimeout(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{
		Replies: map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.Receiver: {{Delay: 30 * time.Second}}},
	})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: append(
		onDemandArgs(app, srv.URL(), srv.APIKey()), "-httpClientTimeout", "3s")})

	// The agent exits 0 even when every upload timed out.
	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "Client.Timeout exceeded while awaiting headers", "the console")

	uploads := harness.RequestsTo(srv, fakeserver.Receiver)
	assert.NotEmpty(t, uploads, "uploads to /ycrash-receiver")

	// Each upload is given up after -httpClientTimeout, long before the reply would come.
	for _, r := range uploads {
		assert.Zero(t, r.Status, "the reply to upload %d dt=%q", r.Seq, r.DT)
		assert.NotEmpty(t, r.Err, "why upload %d dt=%q did not complete", r.Seq, r.DT)
		assert.Less(t, r.Duration, 20*time.Second, "how long upload %d dt=%q lasted", r.Seq, r.DT)
	}

	fins := harness.RequestsTo(srv, fakeserver.Fin)
	if assert.Len(t, fins, 1, "requests to /yc-fin") {
		assert.Equal(t, 200, fins[0].Status, "the /yc-fin reply")
	}

	harness.RequireNoViolations(t, srv)
}

func TestServerUnreachableLosesTheCapture(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	server := "http://127.0.0.1:" + strconv.Itoa(harness.FreePort(t))

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, server, fakeserver.DefaultAPIKey)})

	// The agent exits 0 even when it reached no server.
	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "Is transmission completed: false", "the console")
	assert.Contains(t, res.Console, "connection refused", "the console")
	assert.Regexp(t, `post yc-fin err .*connection refused`, res.Console, "the console")
	// The GC log was captured; only its upload failed, which the warning does not say.
	assert.Contains(t, res.Console, "WARNING: no -gcPath is passed and failed to capture gc log", "the console")
	// With -d on, as by default, the capture's directory is removed although nothing
	// was sent, so the capture is lost.
	requireNoCaptureDir(t, dir)
}

func TestServerKeepsTheCaptureWithDFalse(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	t.Run("in the run's directory", func(t *testing.T) {
		run := subDir(t, dir, "run")
		srv := harness.StartServer(t, run, fakeserver.Options{})

		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(
			onDemandArgs(app, srv.URL(), srv.APIKey()), "-d=false")})

		assert.Equal(t, 0, res.ExitCode, "exit code")
		requireJavaCapture(t, srv)
		requireKeptCapture(t, run, srv)
		requireNothingElseIn(t, run, captureDirName)
	})

	t.Run("under storagePath", func(t *testing.T) {
		run := subDir(t, dir, "stored")
		store := subDir(t, dir, "store")
		srv := harness.StartServer(t, run, fakeserver.Options{})

		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(
			onDemandArgs(app, srv.URL(), srv.APIKey()), "-d=false", "-storagePath", store)})

		assert.Equal(t, 0, res.ExitCode, "exit code")
		requireJavaCapture(t, srv)
		requireKeptCapture(t, store, srv)
		requireNoCaptureDir(t, run)
	})
}

// requireKeptCapture fails the test unless dir holds the one capture directory, whose
// meta-info.txt is what srv received and which holds a file for each artifact sent.
// It holds more besides, such as each thread dump and top -H on its own.
func requireKeptCapture(t *testing.T, dir string, srv *fakeserver.Server) {
	t.Helper()

	kept := captureDirs(t, dir)
	require.Len(t, kept, 1, "capture directories kept in %s", dir)

	data, err := os.ReadFile(filepath.Join(kept[0], "meta-info.txt"))
	require.NoError(t, err)
	assert.Equal(t, string(harness.Body(t, srv, fakeserver.Receiver, "meta")), string(data), "the kept meta-info.txt")

	entries, err := os.ReadDir(kept[0])
	require.NoError(t, err)

	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	t.Logf("the kept capture holds: %s", strings.Join(names, " "))

	for _, want := range bundleHolds {
		assert.Contains(t, names, want, "a file the kept capture holds")
	}
}

func TestServerStoragePathThatDoesNotExistCapturesNothing(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	missing := filepath.Join(dir, "nosuchdir")

	for _, onlyCapture := range []bool{false, true} {
		name := "uploading"
		if onlyCapture {
			name = "only capturing"
		}

		t.Run(name, func(t *testing.T) {
			run := subDir(t, dir, strings.ReplaceAll(name, " ", "-"))
			srv := harness.StartServer(t, run, fakeserver.Options{})

			args := append(onDemandArgs(app, srv.URL(), srv.APIKey()), "-storagePath", missing)
			if onlyCapture {
				args = append(args, "-onlyCapture")
			}

			start := time.Now()
			res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: args})
			took := time.Since(start)

			// The capture's directory cannot be created, so nothing is captured, and the
			// agent still exits 0.
			assert.Equal(t, 0, res.ExitCode, "exit code")
			assert.Less(t, took, 10*time.Second, "the run's time")
			assert.Contains(t, res.Console, "unexpected error", "the console")
			assert.Regexp(t, `mkdir \S*nosuchdir/yc-\S+: no such file or directory`, res.Console, "the console")
			assert.NoDirExists(t, missing, "-storagePath")

			bundles, err := filepath.Glob(filepath.Join(run, "yc-*.zst"))
			require.NoError(t, err)
			assert.Empty(t, bundles, "bundles in the run's directory")

			if onlyCapture {
				assert.Empty(t, srv.Requests(), "requests to the server")
			} else {
				requireStartupAttendanceFirst(t, srv, false)
				assert.Len(t, srv.Requests(), 1, "requests to the server")
			}

			harness.RequireNoViolations(t, srv)
		})
	}
}

func TestServerSelfSignedWithVerifySSLOff(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{TLS: true})
	require.True(t, strings.HasPrefix(srv.URL(), "https://"), "the fake serves HTTPS")

	// No -caCertPath: the fake's certificate is signed by a CA no trust store holds.
	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: append(
		onDemandArgs(app, srv.URL(), srv.APIKey()), "-verifySSL", "false")})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	requireJavaCapture(t, srv)
}
