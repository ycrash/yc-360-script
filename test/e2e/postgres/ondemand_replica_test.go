//go:build e2e

package postgres

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

const (
	// replicator is the role the standby streams as.
	replicator         = "yc_replicator"
	replicatorPassword = "yc-e2e-repl-pw"
	// standbyName is the application_name the standby gives its stream, which the
	// primary shows for it.
	standbyName = "yc-standby"
	standbySlot = "yc_standby_slot"
	// standbyOwnSlot is a slot made on the standby itself, for a standby of its own.
	standbyOwnSlot = "yc_standby_own_slot"
)

func TestOnDemandPrimaryAndItsStandbyAreCaptured(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	primary := startDatabase(t, dir, databaseOptions{})
	standby := startStandby(t, dir, primary)

	// The standby's settings hold the replication role's password: it may arrive nowhere.
	opts := serverOptions()
	opts.Secrets = append(opts.Secrets, replicatorPassword)

	t.Run("the primary", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		srv, server := harness.StartServerForContainers(t, dir, opts)
		config := primary.config(t, dir, target{where: fromAnotherMachine})

		res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
			Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
		assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta")), "replication_configured,true\n",
			"pg_metadata.txt as the server received it")

		replication := string(harness.Body(t, srv, fakeserver.Receiver, "pgReplication"))
		assert.True(t, hasLine(replication, ","+replicator+","+standbyName+",", ",streaming,"),
			"pg_replication.txt names the standby's stream:\n%s", replication)
		assert.True(t, hasLine(replication, standbySlot+",,physical,", ",true,"),
			"pg_replication.txt names the standby's slot, active:\n%s", replication)

		harness.RequireFinLast(t, srv)
		harness.RequireEveryRequest(t, srv, 200)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("the standby", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		srv, server := harness.StartServerForContainers(t, dir, opts)
		config := standby.config(t, dir, target{where: fromAnotherMachine})

		// A slot the standby holds WAL for, as for a standby that streams from it.
		standby.exec(t, "SELECT pg_create_physical_replication_slot('"+standbyOwnSlot+"', true)")

		res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
			Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
		requireSummaries(t, res.Console)

		// The slot's row, with where it holds WAL from and how much it holds.
		replication := string(harness.Body(t, srv, fakeserver.Receiver, "pgReplication"))
		assert.Regexp(t, `(?m)^`+standbyOwnSlot+`,,physical,,,false,false,,,,[0-9A-F]+/[0-9A-F]+,\d+,`, replication,
			"pg_replication.txt as the server received it names the standby's own slot")

		// A standby in recovery refuses some reads a primary answers; the capture asks
		// none of them.
		for dt, file := range files {
			assert.NotContains(t, string(harness.Body(t, srv, fakeserver.Receiver, dt)), " error=",
				"%s as the server received it", file)
		}

		assert.True(t, hasLine(string(harness.Body(t, srv, fakeserver.Receiver, "pgSettings")),
			"primary_conninfo,", "user="+replicator+" ", "password=<redacted> "),
			"pg_nondefault_settings.txt lists where the standby streams from, its password replaced")

		harness.RequireFinLast(t, srv)
		harness.RequireEveryRequest(t, srv, 200)
		harness.RequireNoViolations(t, srv)
	})
}

// startStandby starts a streaming standby of primary in a container of its own, from a
// base backup taken under a slot, as its replication role, and waits until the primary
// shows it streaming.
func startStandby(t *testing.T, dir string, primary *database) *database {
	t.Helper()

	primary.exec(t, fmt.Sprintf("CREATE ROLE %s REPLICATION LOGIN PASSWORD '%s'", replicator, replicatorPassword))
	// The image's pg_hba.conf admits every database from anywhere, but not replication.
	primary.container.Exec(t, "sh", "-c",
		`echo "host replication `+replicator+` all scram-sha-256" >> "$PGDATA"/pg_hba.conf`)
	primary.exec(t, "SELECT pg_reload_conf()")

	s := &database{port: harness.FreePort(t)}

	// pg_basebackup -R writes the connection, password included, into the standby's
	// primary_conninfo, as a standby set up from its documentation has it.
	conninfo := fmt.Sprintf("host=host.docker.internal port=%d user=%s password=%s application_name=%s",
		primary.port, replicator, replicatorPassword, standbyName)
	script := `mkdir -p "$PGDATA" && chown postgres "$PGDATA" && chmod 700 "$PGDATA" && ` +
		`gosu postgres pg_basebackup -d "` + conninfo + `" -D "$PGDATA" -R -X stream -C -S ` + standbySlot + ` && ` +
		`exec docker-entrypoint.sh postgres -c shared_preload_libraries=pg_stat_statements -c logging_collector=on`

	s.container = harness.StartContainer(t, dir, postgresImage, []string{
		harness.ContainerHostOption,
		"-p", fmt.Sprintf("%s:%d:5432", harness.HostAddress(t), s.port),
		"-e", "POSTGRES_PASSWORD=" + superPassword,
		"--entrypoint", "bash",
	}, "-c", script)
	s.waitReady(t)

	harness.WaitUntil(t, time.Minute, "the primary to show the standby streaming", func() bool {
		return primary.exec(t, "SELECT count(*) FROM pg_stat_replication WHERE application_name = '"+standbyName+
			"' AND state = 'streaming'") == "1\n"
	})

	return s
}
