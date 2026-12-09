//go:build e2e

package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/dbfaults"
	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// explainWarning is what the agent says at startup under explain: all.
const explainWarning = "postgres.explain=all - captured query text, with the parameter values the server logged, " +
	"will be submitted back to the database as EXPLAIN statements"

func TestOnDemandPlansAUserAsksForArriveWithTheirValuesReplaced(t *testing.T) {
	t.Parallel()

	t.Run("explain: all", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		// A log in the stderr format carries a statement's query identifier only through %Q.
		db := startDatabase(t, dir, databaseOptions{
			DockerOptions: []string{harness.ContainerHostOption},
			ServerOptions: []string{"-c", "log_line_prefix=%m [%p] %q%u@%d %Q "},
		})
		// The grant the docs give for plans, and a finite cap on the parameters the
		// server logs, which the agent's own session must see.
		db.exec(t, "GRANT pg_read_all_data TO "+monitorUser)
		db.exec(t, "ALTER ROLE "+monitorUser+" SET log_parameter_max_length = 1024")
		faults := db.faults(t, dir)

		srv, agent := startExplainCapture(t, dir, db, faults, "all")
		// The application runs a statement with a value it binds; the server logs each
		// execution with the value.
		require.NoError(t, faults.BoundStatements(t.Context(), 40))
		res := agent.Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Contains(t, res.Console, explainWarning, "the console")

		plans := string(harness.Body(t, srv, fakeserver.Receiver, "pgExplain"))
		assert.True(t, hasLine(plans, "mode=ESTIMATED_LITERAL", "queryid_match=true"),
			"pg_explain.txt holds a plan for the statement with the value that ran:\n%s", plans)

		// What ran on the database, from its own statistics.
		assert.NotEqual(t, "0\n", db.exec(t, agentStatements+"'EXPLAIN')"), "the agent's EXPLAIN statements the server recorded")
		assert.Equal(t, "0\n", db.exec(t, agentStatements+`'EXPLAIN \([^)]*ANALYZE')`),
			"the agent's EXPLAIN ANALYZE statements the server recorded")

		harness.RequireFinLast(t, srv)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("explain: all, with no grant beyond pg_monitor", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
		faults := db.faults(t, dir)

		srv, agent := startExplainCapture(t, dir, db, faults, "all")
		require.NoError(t, faults.BoundStatements(t.Context(), 40))
		res := agent.Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Contains(t, res.Console, explainWarning, "the console")

		// The server checks the role may read what the statement reads, here the
		// application's schema; the block says it may not.
		plans := string(harness.Body(t, srv, fakeserver.Receiver, "pgExplain"))
		assert.True(t, hasLine(plans, "status=ERROR", "mode=none", `error="ERROR: permission denied for schema yc_faults`),
			"pg_explain.txt says the statement could not be planned, and why:\n%s", plans)
		assert.Equal(t, "0\n", db.exec(t, agentStatements+`'EXPLAIN \([^)]*ANALYZE')`),
			"the agent's EXPLAIN ANALYZE statements the server recorded")

		harness.RequireFinLast(t, srv)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("explain: logged", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
		faults := db.faults(t, dir)

		srv, agent := startExplainCapture(t, dir, db, faults, "logged")
		// The application's session logs the plan of each statement it runs.
		require.NoError(t, faults.LoggedPlans(t.Context(), 40))
		res := agent.Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.NotContains(t, res.Console, explainWarning, "the console")

		plans := string(harness.Body(t, srv, fakeserver.Receiver, "pgExplain"))
		assert.Contains(t, plans, "mode=LOGGED", "pg_explain.txt holds the plan the server logged")
		assert.NotContains(t, plans, "mode=ESTIMATED", "pg_explain.txt holds no plan the agent asked for")
		assert.Equal(t, "0\n", db.exec(t, agentStatements+"'EXPLAIN')"), "the agent's EXPLAIN statements the server recorded")

		harness.RequireFinLast(t, srv)
		harness.RequireNoViolations(t, srv)
	})
}

// agentStatements counts the statements in pg_stat_statements that the agent sent, each
// opening with its comment, and then the pattern the query ends with.
const agentStatements = `SELECT count(*) FROM pg_stat_statements WHERE query ~ ('^(/\* yCrash-DB-Agent \*/ )?' || `

// startExplainCapture starts a one-shot capture under explain: mode on the database's
// host, its fake refusing every value faults plants, and returns once the capture reads
// the log, with only what runs from then on new to it.
func startExplainCapture(t *testing.T, dir string, db *database, faults *dbfaults.Injector, mode string) (*fakeserver.Server, *harness.Agent) {
	t.Helper()

	db.exec(t, "SELECT pg_stat_statements_reset()")

	opts := serverOptions()
	opts.Secrets = append(opts.Secrets, faults.Prefix())
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, target{where: onTheHost, configFile: configFile{explain: mode}})

	agent := harness.StartInContainer(t, db.container.Name, harness.Command{
		Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
	})
	agent.WaitForConsole(t, "Confirmed this machine runs the database", time.Minute)
	time.Sleep(logStartMargin)

	return srv, agent
}
