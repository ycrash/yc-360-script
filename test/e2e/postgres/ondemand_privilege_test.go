//go:build e2e

package postgres

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestOnDemandLoginOnlyRoleCapturesWhatItMaySee(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{ServerOptions: []string{"-c", "log_line_prefix=%m [%p] %a "}})
	db.exec(t, fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", restrictedUser, restrictedPassword))
	faults := db.faults(t, dir)

	opts := serverOptions()
	opts.Secrets = append(opts.Secrets, faults.Prefix())
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, target{where: fromAnotherMachine, configFile: configFile{user: restrictedUser}})

	// Another role's statement runs through the whole capture.
	sessionEnded, err := faults.HoldSession(t.Context(), 40*time.Second)
	require.NoError(t, err)

	res := startAgentOnAnotherMachine(t, dir, "YC_PG_PASSWORD="+restrictedPassword,
		captureArgs(config, server, srv.APIKey())).Wait(t, harness.RunTimeout)
	sessionEnded()

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	requireSummaries(t, res.Console)

	body := func(dt string) string { return string(harness.Body(t, srv, fakeserver.Receiver, dt)) }

	for _, setting := range []string{"has_pg_monitor_role,false\n", "has_pg_read_all_stats,false\n", "log_access_reason,unresolved\n"} {
		assert.Contains(t, body("pgMeta"), setting, "pg_metadata.txt as the server received it")
	}

	assert.True(t, hasLine(body("pgMemory"), "source=pg_shmem_allocations", "reason=permission_denied"),
		"pg_memory.txt says the role may not read the server's memory")
	assert.True(t, hasLine(body("pgCapacity"), "source=pg_ls_waldir", "reason=permission_denied"),
		"pg_capacity.txt says the role may not list the WAL directory")
	assert.True(t, hasLine(body("pgSessions"), ",postgres,yc-db-faults,", ",<insufficient privilege>"),
		"pg_sessions.txt hides another role's statement")
	assert.Contains(t, body("pgTablespaces"), "sizes_unread=1", "pg_tablespaces.txt as the server received it")

	for _, dt := range logFiles {
		assert.Contains(t, body(dt), "reason=unresolved log_access=none", "%s as the server received it", dt)
	}

	assert.True(t, hasLine(res.Console, "pg_errors.txt written (", "; log file not read (this role cannot see where the log is)"),
		"the console's line for pg_errors.txt:\n%s", res.Console)
	assert.Contains(t, res.Console, "The PostgreSQL server log was not read: this role cannot see where the server log "+
		"is. This capture has none of the log's errors, deadlocks, lock timeouts or checkpoints. Grant the role "+
		"pg_monitor, or pg_read_all_settings, so that it may read data_directory and log_directory.", "the console")

	// The agent asks before a read the role would be refused, so it logs no error.
	var logged []string
	for line := range strings.Lines(db.container.Exec(t, "sh", "-c", `cat "$PGDATA"/log/*.log`)) {
		if strings.Contains(line, "ERROR:") || strings.Contains(line, "FATAL:") {
			logged = append(logged, line)
		}
	}
	assert.Empty(t, logged, "errors in the server's log")

	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
