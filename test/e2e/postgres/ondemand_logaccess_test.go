//go:build e2e

package postgres

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/dbfaults"
	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestOnDemandLogTheAgentCannotReadIsExplained(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: onTheHost})

	// The server's log is its own account's alone, as an installation writes it.
	res := harness.StartInContainer(t, db.container.Name, harness.Command{
		Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
		User: "nobody",
	}).Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "Confirmed this machine runs the database", "the console")
	assert.Contains(t, res.Console, "pg_metadata.txt written (log_access=none, agent_on_db_host=yes)", "the console")
	assert.True(t, hasLine(res.Console, "pg_errors.txt written (",
		"; log file not read (cannot open /var/lib/postgresql/18/docker/log/postgresql-",
		"); empty file, not uploaded"), "the console's line for pg_errors.txt names the file it could not open:\n%s", res.Console)
	assert.True(t, hasLine(res.Console,
		"The PostgreSQL server log was not read: the agent cannot open /var/lib/postgresql/18/docker/log/postgresql-",
		". This capture has none of the log's errors, deadlocks, lock timeouts or checkpoints. "+
			"Run the agent as the postgres OS user, or let its account read the log:"),
		"the console warns that the log was not read, and says how to let the agent read it:\n%s", res.Console)

	// The rest of the capture is sent; pg_errors.txt, empty, is not.
	assert.Equal(t, hostUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta")), "log_access,none\n",
		"pg_metadata.txt as the server received it")

	// A log it could not read is not read as one with nothing in it.
	for _, dt := range logFiles {
		body := string(harness.Body(t, srv, fakeserver.Receiver, dt))
		assert.True(t, hasLine(body,
			"reason=unreadable log_access=none", "log_path=/var/lib/postgresql/18/docker/log/", "log_readable=false"),
			"%s as the server received it says the log could not be read, and where it is", dt)
		assert.NotContains(t, body, "matched=", "%s as the server received it", dt)
	}

	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestOnDemandLogNotWrittenToAFileIsExplained(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{
		DockerOptions: []string{harness.ContainerHostOption},
		ServerOptions: []string{"-c", "logging_collector=off"},
	})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: onTheHost})

	res := harness.StartInContainer(t, db.container.Name, harness.Command{
		Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
	}).Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.True(t, hasLine(res.Console, "pg_errors.txt written (",
		"; log file not read (logging_collector is off); empty file, not uploaded"),
		"the console's line for pg_errors.txt says the server writes no log file:\n%s", res.Console)
	assert.Contains(t, res.Console, "The PostgreSQL server log was not read: logging_collector is off, so PostgreSQL "+
		"writes no log file the agent can find. This capture has none of the log's errors, deadlocks, lock timeouts "+
		"or checkpoints. Set logging_collector = on and restart PostgreSQL.", "the console")
	assert.Equal(t, hostUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

	for _, dt := range logFiles {
		assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, dt)), "reason=collector_off log_access=none",
			"%s as the server received it", dt)
	}

	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestOnDemandDocumentedLogAccessDeploymentsLetTheAgentReadTheLog(t *testing.T) {
	t.Parallel()

	t.Run("the agent run as the postgres account", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})

		// It may read the data directory, so it finds the log in current_logfiles there.
		requireLogRead(t, captureWithDeadlock(t, dir, db, db.faults(t, dir), "postgres"), dataLogDir, "current_logfiles")
	})

	t.Run("the log moved out of the data directory, 0640, the agent's account in the postgres group", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})

		// As a DBA applies it to a running server: the directory, the two settings and a
		// reload, then a new file, since the mode applies only to files created after it.
		const moved = "/var/log/postgresql-yc/"
		db.container.Exec(t, "install", "-d", "-o", "postgres", "-g", "postgres", "-m", "0750", moved)
		db.exec(t, "ALTER SYSTEM SET log_directory = '"+moved+"'")
		db.exec(t, "ALTER SYSTEM SET log_file_mode = '0640'")
		db.exec(t, "SELECT pg_reload_conf()")
		faults := db.faults(t, dir)
		require.NoError(t, faults.RotateLog(t.Context()))
		harness.WaitUntil(t, 30*time.Second, "the server to write its log in "+moved, func() bool {
			return strings.HasPrefix(db.exec(t, "SELECT pg_current_logfile()"), moved)
		})

		// The data directory is still closed to it, so the server names the file.
		requireLogRead(t, captureWithDeadlock(t, dir, db, faults, "nobody:postgres"), moved, "pg_current_logfile")

		// The directory and the mode are one half; the group is the other.
		dir = filepath.Join(dir, "without-the-group")
		require.NoError(t, os.Mkdir(dir, 0o700))
		srv, server := harness.StartServerForContainers(t, dir, serverOptions())
		config := db.config(t, dir, target{where: onTheHost})

		res := harness.StartInContainer(t, db.container.Name, harness.Command{
			Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
			User: "nobody",
		}).Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")

		for _, dt := range logFiles {
			body := string(harness.Body(t, srv, fakeserver.Receiver, dt))
			assert.True(t, hasLine(body, "reason=unreadable log_access=none", "log_path="+moved),
				"%s as the server received it says the log in %s could not be read", dt, moved)
			assert.NotContains(t, body, "matched=", "%s as the server received it", dt)
		}

		harness.RequireNoViolations(t, srv)
	})

	t.Run("a data directory initialised for group access, the agent's account in the postgres group", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		db := startDatabase(t, dir, databaseOptions{
			DockerOptions: []string{harness.ContainerHostOption, "-e", "POSTGRES_INITDB_ARGS=--allow-group-access"},
			ServerOptions: []string{"-c", "log_file_mode=0640"},
		})

		// The image creates the data directory as root, in root's group; initdb run by the
		// postgres account, as an installation runs it, leaves it in postgres's.
		db.container.Exec(t, "sh", "-c", `chgrp postgres "$PGDATA"`)

		requireLogRead(t, captureWithDeadlock(t, dir, db, db.faults(t, dir), "nobody:postgres"), dataLogDir, "current_logfiles")
	})
}

// dataLogDir is where the server writes its log by default: log/ in the data directory.
const dataLogDir = "/var/lib/postgresql/18/docker/log/"

// captureWithDeadlock runs a one-shot capture on the database's host as account, with a
// deadlock from faults in its window, and returns the fake it was sent to.
func captureWithDeadlock(t *testing.T, dir string, db *database, faults *dbfaults.Injector, account string) *fakeserver.Server {
	t.Helper()

	opts := serverOptions()
	opts.Secrets = append(opts.Secrets, faults.Prefix())
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, target{where: onTheHost})

	agent := harness.StartInContainer(t, db.container.Name, harness.Command{
		Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
		User: account,
	})
	agent.WaitForConsole(t, "Confirmed this machine runs the database", time.Minute)
	time.Sleep(logStartMargin)
	require.NoError(t, faults.Deadlock(t.Context()))

	res := agent.Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Equal(t, hostUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)

	return srv
}

// requireLogRead fails the test unless the capture read the server's log in logDir, found
// through route, the deadlock with it.
func requireLogRead(t *testing.T, srv *fakeserver.Server, logDir, route string) {
	t.Helper()

	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta")), "log_access,direct\n",
		"pg_metadata.txt as the server received it")

	for _, dt := range logFiles {
		body := string(harness.Body(t, srv, fakeserver.Receiver, dt))
		assert.True(t, hasLine(body, "log_access=direct", "log_path="+logDir, "log_resolved_by="+route),
			"%s as the server received it says it read the log in %s, found through %s", dt, logDir, route)
		assert.NotContains(t, body, "reason=", "%s as the server received it", dt)
	}

	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgDeadlocks")), "ERROR:  deadlock detected",
		"pg_deadlocks.txt as the server received it")
}
