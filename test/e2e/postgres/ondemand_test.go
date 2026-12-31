//go:build e2e

package postgres

import (
	"os"
	"path/filepath"
	"regexp"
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

func TestOnDemandFromAnotherMachineUploadsEveryFile(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine})

	res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
		Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, `Capturing the PostgreSQL database "`+targetID+`" (host.docker.internal:`, "the console")
	assert.Contains(t, res.Console, ") for 30s.", "the console")
	assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	requireSummaries(t, res.Console)
	// In a container of its own the agent cannot see the database's processes, and says it cannot tell.
	assert.Contains(t, res.Console, "pg_metadata.txt written (log_access=none, agent_on_db_host=unknown)", "the console")
	assert.True(t, hasLine(res.Console, "The PostgreSQL server log was not read: /var/lib/postgresql/18/docker/log/postgresql-",
		" does not exist on this machine. This capture has none of the log's errors, deadlocks, lock timeouts or "+
			"checkpoints. Run the agent on the database's machine to read the log."),
		"the console says the log is on the database's machine:\n%s", res.Console)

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

func TestOnDemandOnTheDatabaseHostAddsTheLogAndHostFiles(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: onTheHost})

	res := harness.StartInContainer(t, db.container.Name, harness.Command{
		Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
	}).Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "This machine runs the database (", "the console")
	requireSummaries(t, res.Console)
	assert.Contains(t, res.Console, "pg_metadata.txt written (log_access=direct, agent_on_db_host=yes)", "the console")

	assert.Equal(t, hostUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

	// Measured: the agent found the process serving its own connection.
	meta := string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta"))
	for _, row := range []string{"agent_on_db_host,yes\n", "agent_on_db_host_by,backend_pid\n", "host_artifacts,captured\n"} {
		assert.Contains(t, meta, row, "pg_metadata.txt as the server received it")
	}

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

func TestOnDemandOnlyCaptureKeepsTheCaptureInABundleAndSendsNothing(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	run := filepath.Join(dir, "run")
	require.NoError(t, os.Mkdir(run, 0o700))
	config := db.config(t, run, target{where: fromAnotherMachine})

	res := startAgentOnAnotherMachine(t, run, passwordEnv,
		append(captureArgs(config, server, srv.APIKey()), "-onlyCapture")).Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Empty(t, srv.Requests(), "requests to the server")

	// Each file is written and kept, not sent.
	for _, file := range files {
		assert.Regexp(t, regexp.QuoteMeta(file)+` written \([^)]*\)(; [^\n]*)?; in only capture mode`, res.Console,
			"the console's line for %s", file)
	}

	names := harness.BundleFiles(t, harness.OneBundle(t, run))
	for _, file := range files {
		assert.Contains(t, names, file, "a file the bundle holds")
	}

	assert.Contains(t, names, "pg_errors.txt", "a file the bundle holds")

	// There is no application, so none of an application's files.
	for _, file := range []string{"gc.log", "threaddump.out"} {
		assert.NotContains(t, names, file, "a file the bundle holds")
	}
}

func TestOnDemandStoppedEarlySendsWhatItHas(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine, configFile: configFile{captureDuration: "5m"}})

	agent := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey()))
	agent.WaitForConsole(t, "Could not tell whether this machine runs the database", time.Minute)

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

	assert.Contains(t, res.Console, "stopped early: the agent was stopped before the capture window ended", "the console")
	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}
