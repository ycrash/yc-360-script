//go:build e2e

package application

import (
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestOnlyCaptureFromTheDocsCommandNeedsNoServer(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	run := subDir(t, dir, "run")

	// The only-capture page's command as written: no server, and JFR at its default 60s.
	res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: []string{
		"-onlyCapture", "-p", strconv.Itoa(app.pid), "-j", javaHome, "-a", "DocsApp",
	}})

	assert.Equal(t, 0, res.ExitCode, "exit code")

	bundle := harness.OneBundle(t, run)
	names := harness.BundleFiles(t, bundle)

	// ping.out depends on google.com answering, so it is left out.
	for _, want := range bundleHolds {
		if want != "ping.out" {
			assert.Contains(t, names, want, "a file the bundle holds")
		}
	}

	assert.Equal(t, "DocsApp", meta(harness.BundleFile(t, bundle, "meta-info.txt"))["appName"], "meta's appName in the bundle")
	requireNothingElseIn(t, run, regexp.MustCompile(`^`+regexp.QuoteMeta(filepath.Base(bundle))+`$`))
}

func TestOnlyCaptureWritesTheBundleUnderStoragePath(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	run := subDir(t, dir, "run")
	store := subDir(t, run, "store")

	res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(
		onDemandArgs(app, srv.URL(), srv.APIKey()), "-onlyCapture", "-storagePath", "store")})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Empty(t, srv.Requests(), "requests to the server")

	// The bundle is yc-<ts>.zst under storagePath, where the docs say yc-<ts>.zip in the
	// directory the command ran in.
	bundle := harness.OneBundle(t, store)
	assert.Regexp(t, regexp.MustCompile(`^yc-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}\.zst$`), filepath.Base(bundle), "the bundle's name")
	assert.Contains(t, res.Console, "All dumps can be found in "+filepath.Join("store", filepath.Base(bundle)), "the console")

	bundles, err := filepath.Glob(filepath.Join(run, "yc-*"))
	require.NoError(t, err)
	assert.Empty(t, bundles, "bundles or capture directories in the run's directory")
}

func TestOnlyCaptureWithAHeapDump(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	run := subDir(t, dir, "run")

	// The how-to-capture-heapdump FAQ's command.
	res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(
		onDemandArgs(app, srv.URL(), srv.APIKey()), "-onlyCapture", "-hd")})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Empty(t, srv.Requests(), "requests to the server")

	names := harness.BundleFiles(t, harness.OneBundle(t, run))
	for _, want := range bundleHolds {
		assert.Contains(t, names, want, "a file the bundle holds")
	}

	assert.Contains(t, names, "heap_dump.out", "the heap dump in the bundle")
}
