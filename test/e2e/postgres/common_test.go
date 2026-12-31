//go:build e2e

package postgres

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"yc-agent/internal/dbfaults"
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
	// restrictedUser holds LOGIN and nothing else.
	restrictedUser     = "yc_restricted"
	restrictedPassword = "yc-e2e-restricted-pw"
)

// passwordEnv gives the config's ${YC_PG_PASSWORD} the monitoring role's password, so
// that it is on no command line.
const passwordEnv = "YC_PG_PASSWORD=" + monitorPassword

// serverOptions are what every test's fake checks: the database's id on its requests,
// and no password anywhere in what arrives.
func serverOptions() fakeserver.Options {
	return fakeserver.Options{TargetID: targetID, Secrets: []string{monitorPassword, superPassword, restrictedPassword}}
}

// database is a PostgreSQL container started for one test, with a monitoring role in
// pg_monitor.
type database struct {
	container *harness.Container
	// port is where the database's port is published on this machine, at
	// harness.HostAddress. It is fixed, so it stays the same when the container is
	// stopped and started again.
	port int
	// serverArgs are the settings on the server's command line, which startServer gives
	// it again.
	serverArgs []string
}

// databaseOptions says how a test's PostgreSQL is started.
type databaseOptions struct {
	// DockerOptions are added to docker run, such as harness.ContainerHostOption.
	DockerOptions []string
	// ServerOptions are added to the server's command line.
	ServerOptions []string
	// KeepRunningAfterServerStops keeps the container running once PostgreSQL stops, as the
	// database's machine does, so that stopServer and startServer stop and start the
	// database while an agent runs beside it in there.
	KeepRunningAfterServerStops bool
}

// startDatabase starts PostgreSQL in a container, with pg_stat_statements loaded and its
// log written by the logging collector, waits until it accepts connections, and creates
// the monitoring role.
func startDatabase(t *testing.T, dir string, opts databaseOptions) *database {
	t.Helper()

	d := &database{port: harness.FreePort(t)}

	dockerOptions := append([]string{
		"-p", fmt.Sprintf("%s:%d:5432", harness.HostAddress(t), d.port),
		"-e", "POSTGRES_PASSWORD=" + superPassword,
	}, opts.DockerOptions...)
	command := append([]string{
		"-c", "shared_preload_libraries=pg_stat_statements",
		"-c", "logging_collector=on",
	}, opts.ServerOptions...)
	d.serverArgs = command

	if opts.KeepRunningAfterServerStops {
		// bash runs the image's entrypoint as its child rather than becoming it, and
		// goes on once the server has stopped.
		dockerOptions = append(dockerOptions, "--entrypoint", "bash")
		command = append([]string{"-c", `docker-entrypoint.sh postgres "$@"; exec sleep infinity`, "bash"}, command...)
	}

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

// stopServer stops PostgreSQL with a fast shutdown, as its service manager does, in a
// container started with KeepRunningAfterServerStops.
func (d *database) stopServer(t *testing.T) {
	t.Helper()

	d.container.Exec(t, "gosu", "postgres", "bash", "-c", `pg_ctl stop -D "$PGDATA" -m fast -w`)
}

// startServer starts PostgreSQL again with the settings it first had, and waits until it
// accepts connections. None of those settings holds a space.
func (d *database) startServer(t *testing.T) {
	t.Helper()

	d.container.Exec(t, "gosu", "postgres", "bash", "-c",
		`pg_ctl start -D "$PGDATA" -w -t 60 -l /tmp/pg_ctl.log -o "$1"`, "bash", strings.Join(d.serverArgs, " "))
	d.waitReady(t)
}

// faults opens a fault injector on d, connecting from this machine as the superuser; it
// logs each event, with its time, to faults.log in dir.
func (d *database) faults(t *testing.T, dir string) *dbfaults.Injector {
	t.Helper()

	log, err := os.Create(filepath.Join(dir, "faults.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })

	f, err := dbfaults.Open(t.Context(), dbfaults.Target{
		Host: harness.HostAddress(t), Port: d.port, User: "postgres", Password: superPassword,
	}, dbfaults.Options{Disposable: true, Log: log})
	require.NoError(t, err)
	t.Cleanup(f.Close)

	return f
}

// logStartMargin is how long a test waits, after the agent's connections are open, for
// its log tails to have opened at the log's end, before logging what they must copy.
const logStartMargin = 5 * time.Second

// exec runs a statement as the superuser and returns its output.
func (d *database) exec(t *testing.T, statement string) string {
	t.Helper()

	return d.container.Exec(t, "psql", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "postgres",
		"-Atq", "-c", statement)
}

// location is where the agent runs: where the config's host and port must lead.
type location int

const (
	// fromAnotherMachine is a container of its own (startAgentOnAnotherMachine), which
	// reaches the database through its published port.
	fromAnotherMachine location = iota
	// onTheHost is inside the database's container.
	onTheHost
)

// target is what a config says about the database: where the agent runs, and the
// settings a test changes.
type target struct {
	where location
	configFile
}

// config writes db.yaml into dir naming d as seen from tg.where, with options added
// under options:, and returns its name.
func (d *database) config(t *testing.T, dir string, tg target, options ...string) string {
	t.Helper()

	c := tg.configFile
	c.host, c.port = "host.docker.internal", d.port

	if tg.where == onTheHost {
		c.host, c.port = "127.0.0.1", 5432
	}

	return writeConfig(t, dir, c, options...)
}

// configFile is what a test's db.yaml says about the database.
type configFile struct {
	host string
	port int
	// database is postgres when empty.
	database string
	// user is the monitoring role when empty; its password is ${YC_PG_PASSWORD}.
	user string
	// tls are the lines under the target's tls: key; enabled: false when empty.
	tls []string
	// noTLSKey leaves the tls: key out, as a user who never wrote one: the agent then
	// encrypts without verifying.
	noTLSKey bool
	// captureDuration is a one-shot capture's window; 30s when empty.
	captureDuration string
	// agentOnDbHost declares that the agent runs on the database's machine.
	agentOnDbHost bool
	// explain is the explain: key's value; left out when empty.
	explain string
}

// writeConfig writes db.yaml into dir, readable by its owner alone, for the database c
// names, with options added under options:, and returns its name.
func writeConfig(t *testing.T, dir string, c configFile, options ...string) string {
	t.Helper()

	if c.database == "" {
		c.database = "postgres"
	}

	if c.user == "" {
		c.user = monitorUser
	}

	if len(c.tls) == 0 {
		c.tls = []string{"enabled: false"}
	}

	if c.captureDuration == "" {
		c.captureDuration = "30s"
	}

	var b strings.Builder

	b.WriteString("version: \"1\"\noptions:\n")

	for _, option := range options {
		b.WriteString("  " + option + "\n")
	}

	fmt.Fprintf(&b, `  db:
    - id: %s
      engine: postgres
      host: %s
      port: %d
      database: %s
      username: %s
      password: ${YC_PG_PASSWORD}
`, targetID, c.host, c.port, c.database, c.user)

	if !c.noTLSKey {
		b.WriteString("      tls:\n")

		for _, line := range c.tls {
			b.WriteString("        " + line + "\n")
		}
	}

	fmt.Fprintf(&b, "      captureDuration: %s\n      frequency: 10s\n", c.captureDuration)

	if c.agentOnDbHost {
		b.WriteString("      agentOnDbHost: true\n")
	}

	if c.explain != "" {
		b.WriteString("      explain: " + c.explain + "\n")
	}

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
// /ycrash-receiver, each once: the database's files, the run's metadata and the agent's
// own log. The database's image, which the agent runs in from another machine too, has
// no ping, so none is sent.
func databaseUploads() map[string]int {
	want := map[string]int{"meta": 1, "agentlog": 1}
	for dt := range files {
		want[dt] = 1
	}

	return want
}

// hostUploads is what a one-shot capture on the database's host sends besides
// databaseUploads: the host's files.
func hostUploads() map[string]int {
	want := databaseUploads()
	for _, dt := range []string{"top", "ps", "vmstat", "ns", "df", "dmesg", "kernel"} {
		want[dt] = 1
	}

	return want
}

// hasLine says whether one line of text holds every one of parts.
func hasLine(text string, parts ...string) bool {
	for line := range strings.Lines(text) {
		all := true
		for _, part := range parts {
			all = all && strings.Contains(line, part)
		}

		if all {
			return true
		}
	}

	return false
}

// requireSummaries fails the test unless the console says every file was sent, with a
// summary line for each; the metadata's gives the log access and the same-host answer.
func requireSummaries(t *testing.T, console string) {
	t.Helper()

	if !strings.Contains(console, "POSTGRES CAPTURE\nIs transmission completed: true") {
		t.Errorf("the console does not say the capture was sent")
	}

	for _, file := range files {
		if !strings.Contains(console, file+" written (") {
			t.Errorf("the console has no summary line for %s", file)
		}
	}
}

// startAgentOnAnotherMachine starts yc with args in a container of its own, as on a machine
// other than the database's: it sees none of the database's processes, as it would on any
// Linux machine that runs the database's container, and reaches the database through its
// published port and a fake started with StartServerForContainers. The container runs the
// database's image with no server in it.
func startAgentOnAnotherMachine(t *testing.T, dir string, env string, args []string) *harness.Agent {
	t.Helper()

	return harness.StartInContainer(t, anotherMachine(t, dir).Name, harness.Command{
		Bin: ycLinux, Dir: dir, Env: []string{env}, Args: args,
	})
}

// anotherMachine starts the container startAgentOnAnotherMachine runs yc in, for a test that
// changes it before yc starts.
func anotherMachine(t *testing.T, dir string) *harness.Container {
	t.Helper()

	return harness.StartContainer(t, dir, postgresImage,
		[]string{harness.ContainerHostOption, "--entrypoint", "sleep"}, "infinity")
}
