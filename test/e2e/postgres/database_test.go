//go:build e2e

package postgres

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

const (
	// postgresImage is the one PostgreSQL every test runs; the capture packages' matrix
	// covers the other versions.
	postgresImage = "postgres:18"
	// targetID names the database in every config, and so in every request about it.
	targetID        = "e2e-db"
	monitorUser     = "yc_monitor"
	monitorPassword = "yc-e2e-monitor-pw"
	superPassword   = "yc-e2e-superuser-pw"
)

// passwordEnv gives the config's ${YC_PG_PASSWORD} the monitoring role's password, so
// that it is on no command line.
const passwordEnv = "YC_PG_PASSWORD=" + monitorPassword

// serverOptions are what every test's fake checks: the database's id on its requests,
// and no password anywhere in what arrives.
func serverOptions() fakeserver.Options {
	return fakeserver.Options{TargetID: targetID, Secrets: []string{monitorPassword, superPassword}}
}

// database is a PostgreSQL container started for one test, with a monitoring role in
// pg_monitor.
type database struct {
	container *harness.Container
	// port is where the database listens on this machine's loopback. It is fixed, so it
	// stays the same when the container is stopped and started again.
	port int
}

// databaseOptions says how a test's PostgreSQL is started.
type databaseOptions struct {
	// DockerOptions are added to docker run, such as harness.ContainerHostOption.
	DockerOptions []string
	// ServerOptions are added to the server's command line.
	ServerOptions []string
}

// startDatabase starts PostgreSQL in a container, with pg_stat_statements loaded and its
// log written by the logging collector, waits until it accepts connections, and creates
// the monitoring role.
func startDatabase(t *testing.T, dir string, opts databaseOptions) *database {
	t.Helper()

	d := &database{port: harness.FreePort(t)}

	dockerOptions := append([]string{
		"-p", fmt.Sprintf("127.0.0.1:%d:5432", d.port),
		"-e", "POSTGRES_PASSWORD=" + superPassword,
	}, opts.DockerOptions...)
	command := append([]string{
		"-c", "shared_preload_libraries=pg_stat_statements",
		"-c", "logging_collector=on",
	}, opts.ServerOptions...)

	d.container = harness.StartContainer(t, dir, postgresImage, dockerOptions, command...)
	d.waitReady(t)
	d.exec(t, "CREATE EXTENSION IF NOT EXISTS pg_stat_statements")
	d.exec(t, fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s' IN ROLE pg_monitor", monitorUser, monitorPassword))

	return d
}

// waitReady waits until the server accepts connections over TCP, which the image's own
// setup server, on its socket alone, never does.
func (d *database) waitReady(t *testing.T) {
	t.Helper()

	harness.WaitUntil(t, 2*time.Minute, "PostgreSQL to accept connections", func() bool {
		_, err := d.container.TryExec("pg_isready", "-q", "-h", "127.0.0.1", "-U", "postgres")

		return err == nil
	})
}

// exec runs a statement as the superuser and returns its output.
func (d *database) exec(t *testing.T, statement string) string {
	t.Helper()

	return d.container.Exec(t, "psql", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "postgres",
		"-Atq", "-c", statement)
}

// place is where the agent runs: where the config's host and port must lead.
type place int

const (
	// fromThisMachine is another machine than the database's: the published port.
	fromThisMachine place = iota
	// onTheHost is inside the database's container.
	onTheHost
)

// target is what a config says about the database besides its fixed settings.
type target struct {
	where place
	// captureDuration is a full capture's window; 30s when empty.
	captureDuration string
}

// config writes db.yaml into dir, readable by its owner alone, naming d as seen from
// tg.where, with options added under options:, and returns its name.
func (d *database) config(t *testing.T, dir string, tg target, options ...string) string {
	t.Helper()

	return writeConfig(t, dir, d.port, tg, options...)
}

// writeConfig writes db.yaml for a database at port on this machine's loopback.
func writeConfig(t *testing.T, dir string, port int, tg target, options ...string) string {
	t.Helper()

	if tg.where == onTheHost {
		port = 5432
	}

	if tg.captureDuration == "" {
		tg.captureDuration = "30s"
	}

	var b strings.Builder

	b.WriteString("version: \"1\"\noptions:\n")

	for _, option := range options {
		b.WriteString("  " + option + "\n")
	}

	fmt.Fprintf(&b, `  postgres:
    - id: %s
      host: 127.0.0.1
      port: %d
      database: postgres
      username: %s
      password: ${YC_PG_PASSWORD}
      tls:
        enabled: false
      captureDuration: %s
      frequency: 10s
`, targetID, port, monitorUser, tg.captureDuration)

	if err := os.WriteFile(filepath.Join(dir, "db.yaml"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	return "db.yaml"
}

// files maps the data type of each file a one-shot capture sends to the file's name;
// pg_errors.txt, empty when nothing was logged, is not sent.
var files = map[string]string{
	"pgMeta":          "pg_metadata.txt",
	"pgCatalogMap":    "pg_catalog_map.txt",
	"pgSessions":      "pg_sessions.txt",
	"pgHealth":        "pg_health.txt",
	"pgXidAge":        "pg_xid_age.txt",
	"pgReplication":   "pg_replication.txt",
	"pgSettings":      "pg_nondefault_settings.txt",
	"pgMemory":        "pg_memory.txt",
	"pgCapacity":      "pg_capacity.txt",
	"pgBloat":         "pg_bloat.txt",
	"pgIndexUsage":    "pg_index_usage.txt",
	"pgTablespaces":   "pg_tablespaces.txt",
	"pgSlowQueries":   "pg_slow_queries.txt",
	"pgExplain":       "pg_explain.txt",
	"pgDeadlocks":     "pg_deadlocks.txt",
	"pgTimeouts":      "pg_timeouts.txt",
	"pgCheckpointLog": "pg_checkpoint_log.txt",
}

// logFiles are the files read from the server's log that say whether it could be read.
var logFiles = []string{"pgDeadlocks", "pgTimeouts", "pgCheckpointLog"}

// databaseUploads is what a one-shot capture from another machine sends to
// /ycrash-receiver, each once: the database's files, the run's metadata and ping,
// and the agent's own log.
func databaseUploads() map[string]int {
	want := map[string]int{"meta": 1, "ping": 1, "agentlog": 1}
	for dt := range files {
		want[dt] = 1
	}

	return want
}

// requireSummaries fails the test unless the console says every file was sent, with a
// summary line for each file but the metadata, whose line is a reading of its own.
func requireSummaries(t *testing.T, console string) {
	t.Helper()

	if !strings.Contains(console, "POSTGRES CAPTURE\nIs transmission completed: true") {
		t.Errorf("the console does not say the capture was sent")
	}

	for dt, file := range files {
		if dt != "pgMeta" && !strings.Contains(console, file+" written (") {
			t.Errorf("the console has no summary line for %s", file)
		}
	}
}
