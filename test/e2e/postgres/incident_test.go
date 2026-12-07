//go:build e2e

package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestAnIncidentOnTheDatabaseHostReachesTheServerRedacted(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
	faults := db.faults(t, dir)

	// Every value the incident carries starts with the injector's prefix: none may arrive.
	opts := serverOptions()
	opts.Secrets = append(opts.Secrets, faults.Prefix())
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, target{where: onTheHost, configFile: configFile{captureDuration: "45s"}})

	agent := harness.StartInContainer(t, db.container.Name, harness.Command{
		Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
	})

	// The line comes once the connections are open; the log is read from where it ends
	// when the window's first samples run, just after.
	agent.WaitForConsole(t, "Confirmed this machine runs the database", time.Minute)
	time.Sleep(logStartMargin)

	ctx := t.Context()
	sessionEnded, err := faults.HoldSession(ctx, 25*time.Second)
	require.NoError(t, err)
	require.NoError(t, faults.Deadlock(ctx))
	require.NoError(t, faults.StatementTimeout(ctx))
	require.NoError(t, faults.LockTimeout(ctx))
	require.NoError(t, faults.IdleInTransactionTimeout(ctx))
	require.NoError(t, faults.Errors(ctx))
	require.NoError(t, faults.Statements(ctx))
	sessionEnded()

	res := agent.Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	requireSummaries(t, res.Console)

	want := hostUploads()
	want["pgErrors"] = 1
	assert.Equal(t, want, harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

	// Each file keeps the entries and the statements, with every value replaced.
	for dt, entries := range map[string][]string{
		"pgDeadlocks": {
			"ERROR:  deadlock detected",
			": UPDATE yc_faults.items SET note = '<redacted>' WHERE id = <redacted>\n",
		},
		"pgTimeouts": {
			"ERROR:  canceling statement due to statement timeout",
			"STATEMENT:  SELECT pg_sleep(<redacted>), '<redacted>'\n",
			"ERROR:  canceling statement due to lock timeout",
			"STATEMENT:  UPDATE yc_faults.items SET note = '<redacted>' WHERE id = <redacted>\n",
			"FATAL:  terminating connection due to idle-in-transaction timeout",
		},
		"pgErrors": {
			`ERROR:  duplicate key value violates unique constraint "items_code_key"`,
			"DETAIL:  Key (code)=(<redacted>) already exists.",
			"ERROR:  division by zero",
			"STATEMENT:  SELECT '<redacted>' AS note, <redacted> / <redacted>\n",
			`ERROR:  invalid input syntax for type integer: "<redacted>"`,
			`FATAL:  database "yc_faults_missing" does not exist`,
		},
		"pgSessions":    {"SELECT pg_sleep(<redacted>), '<redacted>'"},
		"pgSlowQueries": {"COMMENT ON TABLE yc_faults.items IS '<redacted>'", "ALTER ROLE yc_faults_role PASSWORD '<redacted>'"},
	} {
		body := string(harness.Body(t, srv, fakeserver.Receiver, dt))
		for _, entry := range entries {
			assert.Contains(t, body, entry, "%s as the server received it", dt)
		}
	}

	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
