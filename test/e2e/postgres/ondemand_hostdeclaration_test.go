//go:build e2e

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// declarationWarning starts the warning the agent prints whenever agentOnDbHost is set.
const declarationWarning = "db.agentOnDbHost=true - this machine's process list, connection table, " +
	"kernel messages and kernel settings will be captured and filed under the database"

func TestOnDemandDeclaredDatabaseHostCountsOnlyWhenTheDatabaseCannotAnswer(t *testing.T) {
	t.Parallel()

	t.Run("on another machine, the database answering", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		db := startDatabase(t, dir, databaseOptions{})
		srv, server := harness.StartServerForContainers(t, dir, serverOptions())
		config := db.config(t, dir, target{where: fromAnotherMachine, configFile: configFile{agentOnDbHost: true}})

		// Without /.dockerenv the agent's container reads as a machine of its own, where
		// the agent can tell the database's processes are not there.
		client := anotherMachine(t, dir)
		client.Exec(t, "rm", "-f", "/.dockerenv")

		res := harness.StartInContainer(t, client.Name, harness.Command{
			Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
		}).Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Contains(t, res.Console, declarationWarning, "the console")
		assert.Contains(t, res.Console, "this run measured that the database is on another machine (pid_absent); "+
			"host capture stays off - the measurement wins.", "the console")
		assert.NotContains(t, res.Console, "Confirmed this machine runs the database", "the console")
		assert.Contains(t, res.Console, "Host capture skipped: this run could not establish that this machine runs the "+
			"database (agent_on_db_host=no, reason=pid_absent).", "the console")
		assert.Contains(t, res.Console, "the database runs on another machine", "the console")

		assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

		meta := string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta"))
		for _, row := range []string{
			"agent_on_db_host,no\n", "agent_on_db_host_reason,pid_absent\n", "host_artifacts,skipped\n", "host_metrics_available,false\n",
		} {
			assert.Contains(t, meta, row, "pg_metadata.txt as the server received it")
		}

		harness.RequireFinLast(t, srv)
		harness.RequireEveryRequest(t, srv, 200)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("on the database's machine, the database down", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		srv, server := harness.StartServerForContainers(t, dir, serverOptions())
		config := writeConfig(t, dir, configFile{host: "127.0.0.1", port: 5432, agentOnDbHost: true})

		// The database's machine, with its server not running.
		res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
			Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Contains(t, res.Console, declarationWarning, "the console")
		assert.Contains(t, res.Console, "PostgreSQL connection failed: nothing is accepting connections at 127.0.0.1:5432.",
			"the console")
		assert.Contains(t, res.Console, "Confirmed this machine runs the database (configured)", "the console")

		assert.Equal(t, hostUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

		meta := string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta"))
		for _, row := range []string{"agent_on_db_host,yes\n", "agent_on_db_host_by,configured\n"} {
			assert.Contains(t, meta, row, "pg_metadata.txt as the server received it")
		}

		assert.Contains(t, meta, "connect_error=", "pg_metadata.txt says why the database did not answer")

		harness.RequireFinLast(t, srv)
		harness.RequireEveryRequest(t, srv, 200)
		harness.RequireNoViolations(t, srv)
	})
}
