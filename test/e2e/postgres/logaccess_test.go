//go:build e2e

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestALogTheAgentCannotReadIsExplained(t *testing.T) {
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
	assert.True(t, hasLine(res.Console, "pg_errors.txt written (",
		"; log file not read (cannot open /var/lib/postgresql/18/docker/log/postgresql-",
		"); empty file, not uploaded"), "the console's line for pg_errors.txt names the file it could not open:\n%s", res.Console)

	// The rest of the capture is sent; pg_errors.txt, empty, is not.
	assert.Equal(t, hostUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta")), "log_access,none\n",
		"pg_metadata.txt as the server received it")

	for _, dt := range logFiles {
		assert.True(t, hasLine(string(harness.Body(t, srv, fakeserver.Receiver, dt)),
			"reason=unreadable log_access=none", "log_path=/var/lib/postgresql/18/docker/log/", "log_readable=false"),
			"%s as the server received it says the log could not be read, and where it is", dt)
	}

	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestALogNotWrittenToAFileIsExplained(t *testing.T) {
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
	assert.Equal(t, hostUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

	for _, dt := range logFiles {
		assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, dt)), "reason=collector_off log_access=none",
			"%s as the server received it", dt)
	}

	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
