//go:build e2e

package postgres

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// captureArgs runs a one-shot capture of the database db.yaml names.
func captureArgs(config, server, key string) []string {
	return []string{"-c", config, "-k", key, "-s", server}
}

func TestCaptureFromAnotherMachineUploadsEveryFile(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv := harness.StartServer(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromThisMachine})

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, srv.URL(), srv.APIKey()),
	})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	requireSummaries(t, res.Console)

	// The log is on the database's machine: each log file says it could not be read.
	for _, dt := range logFiles {
		body := string(harness.Body(t, srv, fakeserver.Receiver, dt))
		assert.Contains(t, body, "log_access=none", "%s as the server received it", dt)
		assert.Contains(t, body, "reason=unreadable", "%s as the server received it", dt)
	}

	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestCaptureOnTheDatabaseHostAddsTheLogAndHostFiles(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: onTheHost})

	res := harness.StartInContainer(t, db.container.Name, harness.Command{
		Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
	}).Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "Confirmed this machine runs the database", "the console")
	requireSummaries(t, res.Console)

	// The database's image has no ping, so its capture sends none.
	want := databaseUploads()
	delete(want, "ping")
	for _, dt := range []string{"top", "ps", "vmstat", "ns", "df", "dmesg", "kernel"} {
		want[dt] = 1
	}
	assert.Equal(t, want, harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta")), "agent_on_db_host,yes",
		"pg_metadata.txt as the server received it")

	for _, dt := range logFiles {
		body := string(harness.Body(t, srv, fakeserver.Receiver, dt))
		assert.Contains(t, body, "log_access=direct", "%s as the server received it", dt)
		assert.Contains(t, body, "matched=", "%s as the server received it", dt)
		assert.NotContains(t, body, "reason=", "%s as the server received it", dt)
	}

	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestOnlyCaptureKeepsTheCaptureInABundleAndSendsNothing(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv := harness.StartServer(t, dir, serverOptions())
	run := filepath.Join(dir, "run")
	require.NoError(t, os.Mkdir(run, 0o700))
	config := db.config(t, run, target{where: fromThisMachine})

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: run, Env: []string{passwordEnv}, Args: append(captureArgs(config, srv.URL(), srv.APIKey()), "-onlyCapture"),
	})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Empty(t, srv.Requests(), "requests to the server")

	names := harness.BundleFiles(t, harness.OneBundle(t, run))
	for _, file := range files {
		assert.Contains(t, names, file, "a file the bundle holds")
	}

	assert.Contains(t, names, "pg_errors.txt", "a file the bundle holds")
}

func TestStoppingACaptureEarlySendsWhatItHas(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv := harness.StartServer(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromThisMachine, captureDuration: "5m"})

	agent := harness.Start(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, srv.URL(), srv.APIKey()),
	})
	agent.WaitForConsole(t, "Host capture skipped", time.Minute)

	res := agent.Stop(t, syscall.SIGINT)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

	// The two files read once, at the start, were whole before the stop.
	for dt, file := range files {
		if dt == "pgMeta" || dt == "pgCatalogMap" {
			continue
		}

		assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, dt)), "status=cancelled",
			"%s as the server received it", file)
	}

	assert.Contains(t, res.Console, "window cancelled", "the console")
	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}
