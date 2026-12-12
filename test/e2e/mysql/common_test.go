//go:build e2e

package mysql

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"yc-agent/internal/dbfaults"
	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

const (
	// mysqlImage is the one MySQL every test runs; the capture package's matrix covers the
	// other versions.
	mysqlImage = "mysql:8.4"
	// targetID names the database in every config, and so in every request about it.
	targetID        = "e2e-db"
	monitorUser     = "yc_monitor"
	monitorPassword = "yc-e2e-monitor-pw"
	rootPassword    = "yc-e2e-root-pw"
	// errorLog is where the server writes its error log, as the distributions' packages
	// do: outside the data directory, which must be empty when the image first sets it up.
	errorLog = "/var/log/mysql/error.log"
	// period is the m3Frequency the tests run at from another machine: the shortest a
	// database allows.
	period = 40 * time.Second
	// hostPeriod is the m3Frequency on the database's host, where top runs beside the
	// reads and alone takes 40s.
	hostPeriod = time.Minute
)

// passwordEnv gives the config's ${YC_MY_PASSWORD} the monitoring user's password, so
// that it is on no command line.
const passwordEnv = "YC_MY_PASSWORD=" + monitorPassword

// serverOptions are what every test's fake checks: the database's id on its requests,
// and no password anywhere in what arrives.
func serverOptions() fakeserver.Options {
	return fakeserver.Options{TargetID: targetID, Secrets: []string{monitorPassword, rootPassword}}
}

// withPlantedValues adds the injector's prefix to what the fake must never receive, as
// written and as the hexadecimal an InnoDB record dump writes it in.
func withPlantedValues(opts fakeserver.Options, faults *dbfaults.MySQLInjector) fakeserver.Options {
	opts.Secrets = append(opts.Secrets, faults.Prefix(), hex.EncodeToString([]byte(faults.Prefix())))

	return opts
}

// monitoringUser is the monitoring user and its setup_actors row as the documentation
// gives them.
var monitoringUser = []string{
	"CREATE USER '" + monitorUser + "'@'%' IDENTIFIED BY '" + monitorPassword +
		"' REQUIRE SSL WITH MAX_USER_CONNECTIONS 6",
	"GRANT PROCESS, REPLICATION CLIENT ON *.* TO '" + monitorUser + "'@'%'",
	"GRANT SELECT ON performance_schema.* TO '" + monitorUser + "'@'%'",
	setupActorsRow,
}

// setupActorsRow starts every connection of the monitoring user uninstrumented. The
// server forgets it at a restart, so an init_file adds it again at each start.
const setupActorsRow = "INSERT INTO performance_schema.setup_actors (HOST, USER, ROLE, ENABLED, HISTORY) " +
	"VALUES ('%', '" + monitorUser + "', '%', 'NO', 'NO')"

// serverSettings are the documentation's my.cnf lines, and the error log's file.
var serverSettings = []string{
	"--performance-schema-consumer-events-waits-current=ON",
	"--performance-schema-instrument=wait/io/file/%=ON",
	"--performance-schema-instrument=wait/io/socket/%=ON",
	"--innodb-print-all-deadlocks=ON",
	"--log-error=" + errorLog,
}

// database is a MySQL container started for one test, with the monitoring user.
type database struct {
	container *harness.Container
	// port is where the database's port is published on this machine, at
	// harness.HostAddress. It is fixed, so it stays the same when the container is
	// stopped and started again.
	port int
	// serverArgs are the settings on the server's command line, which startServer gives
	// it again.
	serverArgs []string
	// root is a pool of connections as root from this machine.
	root *sql.DB
}

// databaseOptions says how a test's MySQL is started.
type databaseOptions struct {
	// DockerOptions are added to docker run, such as harness.ContainerHostOption.
	DockerOptions []string
	// ServerOptions are added to the server's command line.
	ServerOptions []string
	// KeepRunningAfterServerStops keeps the container running once MySQL stops, as the
	// database's machine does, so that stopServer and startServer stop and start the
	// database while an agent runs beside it in there.
	KeepRunningAfterServerStops bool
}

// startDatabase starts MySQL in a container with the documentation's settings, its error
// log in errorLog, waits until it accepts connections, and creates the monitoring user.
// Once the data directory exists, an init_file adds the setup_actors row at each start.
func startDatabase(t *testing.T, dir string, opts databaseOptions) *database {
	t.Helper()

	d := &database{port: harness.FreePort(t)}
	d.serverArgs = append(append([]string(nil), serverSettings...), opts.ServerOptions...)

	// bash makes the log's directory, then runs the image's entrypoint, which starts the
	// server as the mysql user; with KeepRunningAfterServerStops it goes on once the server
	// has stopped.
	script := `mkdir -p "$(dirname "$0")" && chown mysql:mysql "$(dirname "$0")" && exec docker-entrypoint.sh mysqld "$@"`
	if opts.KeepRunningAfterServerStops {
		script = `mkdir -p "$(dirname "$0")" && chown mysql:mysql "$(dirname "$0")"; docker-entrypoint.sh mysqld "$@"; ` +
			`exec sleep infinity`
	}

	dockerOptions := append([]string{
		"-p", fmt.Sprintf("%s:%d:3306", harness.HostAddress(t), d.port),
		"-e", "MYSQL_ROOT_PASSWORD=" + rootPassword,
		"--entrypoint", "bash",
	}, opts.DockerOptions...)

	d.container = harness.StartContainer(t, dir, mysqlImage, dockerOptions,
		append([]string{"-c", script, errorLog}, d.serverArgs...)...)

	d.root = d.open(t, "root", rootPassword)
	d.waitReady(t)

	for _, statement := range monitoringUser {
		d.exec(t, statement)
	}

	d.container.Exec(t, "bash", "-c", `printf '%s;\n' "$1" > /etc/mysql/yc-setup-actors.sql && `+
		`printf '[mysqld]\ninit_file=/etc/mysql/yc-setup-actors.sql\n' > /etc/mysql/conf.d/yc-init.cnf`,
		"bash", setupActorsRow)

	return d
}

// open returns a pool of connections to d from this machine as user, over TLS where the
// server offers it.
func (d *database) open(t *testing.T, user, password string) *sql.DB {
	t.Helper()

	cfg := gomysql.NewConfig()
	cfg.User, cfg.Passwd = user, password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(harness.HostAddress(t), strconv.Itoa(d.port))
	cfg.TLSConfig = "preferred"
	cfg.Timeout = 5 * time.Second

	connector, err := gomysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}

	db := sql.OpenDB(connector)
	t.Cleanup(func() { _ = db.Close() })

	return db
}

// waitReady waits until the server accepts connections over TCP, which the image's own
// setup server, with networking off, never does.
func (d *database) waitReady(t *testing.T) {
	t.Helper()

	harness.WaitUntil(t, 3*time.Minute, "MySQL to accept connections", func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		return d.root.PingContext(ctx) == nil
	})
}

// exec runs a statement as root, and fails the test if it fails.
func (d *database) exec(t *testing.T, statement string) {
	t.Helper()

	if _, err := d.root.ExecContext(t.Context(), statement); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

// stopServer shuts MySQL down, as its service manager does, in a container started with
// KeepRunningAfterServerStops, and waits until it no longer accepts connections.
func (d *database) stopServer(t *testing.T) {
	t.Helper()

	d.exec(t, "SHUTDOWN")
	harness.WaitUntil(t, time.Minute, "MySQL to stop", func() bool {
		_, err := d.container.TryExec("test", "-e", "/var/run/mysqld/mysqld.pid")

		return err != nil
	})
}

// startServer starts MySQL again with the settings it first had, and the init_file, and
// waits until it accepts connections.
func (d *database) startServer(t *testing.T) {
	t.Helper()

	d.container.Exec(t, append([]string{"gosu", "mysql", "mysqld", "--daemonize"}, d.serverArgs...)...)
	d.waitReady(t)
}

// rotateLog renames the error log to the name a rotation gives it and makes the server
// open a new one.
func (d *database) rotateLog(t *testing.T) {
	t.Helper()

	d.container.Exec(t, "mv", errorLog, errorLog+".1")
	d.exec(t, "FLUSH ERROR LOGS")
}

// faults opens a fault injector on d, connecting from this machine as root; it logs each
// event, with its time, to faults.log in dir.
func (d *database) faults(t *testing.T, dir string) *dbfaults.MySQLInjector {
	t.Helper()

	log, err := os.Create(filepath.Join(dir, "faults.log"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = log.Close() })

	f, err := dbfaults.OpenMySQL(t.Context(), dbfaults.Target{
		Host: harness.HostAddress(t), Port: d.port, User: "root", Password: rootPassword,
	}, dbfaults.Options{Disposable: true, Log: log})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(f.Close)

	return f
}

// location is where the agent runs: where the config's host and port must lead.
type location int

const (
	// fromAnotherMachine is a container of its own (startAgentElsewhere), which reaches
	// the database through its published port.
	fromAnotherMachine location = iota
	// onTheHost is inside the database's container.
	onTheHost
)

// config writes db.yaml into dir naming d as seen from where, with m3Frequency and a
// full capture of captureDuration, and returns its name.
func (d *database) config(t *testing.T, dir string, where location, m3Frequency, captureDuration time.Duration) string {
	t.Helper()

	host, port := "host.docker.internal", d.port
	if where == onTheHost {
		host, port = "127.0.0.1", 3306
	}

	config := fmt.Sprintf(`version: "1"
options:
  m3Frequency: %s
  db:
    - id: %s
      engine: mysql
      host: %s
      port: %d
      username: %s
      password: ${YC_MY_PASSWORD}
      captureDuration: %s
      frequency: 10s
`, m3Frequency, targetID, host, port, monitorUser, captureDuration)

	if err := os.WriteFile(filepath.Join(dir, "db.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	return "db.yaml"
}

// monitorArgs monitors the database db.yaml names.
func monitorArgs(config, server, key string) []string {
	return []string{"-c", config, "-k", key, "-s", server, "-m3"}
}

// startAgentElsewhere starts yc with args in a container of its own, as on another
// machine than the database's: it sees none of the database's processes, and reaches the
// database through its published port and a fake started with StartServerForContainers.
// The container runs the database's image with no server in it.
func startAgentElsewhere(t *testing.T, dir string, args []string) *harness.Agent {
	t.Helper()

	machine := harness.StartContainer(t, dir, mysqlImage,
		[]string{harness.ContainerHostOption, "--entrypoint", "sleep"}, "infinity")

	return harness.StartInContainer(t, machine.Name, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: args,
	})
}

// startAgentOnTheHost starts yc with args inside the database's container.
func startAgentOnTheHost(t *testing.T, dir string, d *database, args []string) *harness.Agent {
	t.Helper()

	return harness.StartInContainer(t, d.container.Name, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: args,
	})
}

// samples are the M3 samples the server has received, oldest first.
func samples(srv *fakeserver.Server) []fakeserver.Request {
	return harness.Samples(srv, "myM3")
}

// digestTexts returns the digests of an M3 sample's statement texts.
func digestTexts(sample string) []string {
	return columnValues(harness.Block(sample, "events_statements_summary_by_digest_text"), "digest")
}

// columnValues returns the named column's value in each row of a CSV block, nil where the
// block has no rows or no such column.
func columnValues(block, name string) []string {
	var text strings.Builder

	for line := range strings.Lines(block) {
		if !strings.HasPrefix(line, "#") {
			text.WriteString(line)
		}
	}

	records, err := csv.NewReader(strings.NewReader(text.String())).ReadAll()
	if err != nil || len(records) < 2 {
		return nil
	}

	i := slices.Index(records[0], name)
	if i < 0 {
		return nil
	}

	values := make([]string, 0, len(records)-1)
	for _, record := range records[1:] {
		values = append(values, record[i])
	}

	return values
}

// fullCaptureFiles maps the data type of each file a full capture sends to the file's
// name. Under -m3 the agent's own log is not sent.
var fullCaptureFiles = map[string]string{
	"myMeta":               "my_metadata.txt",
	"mySessions":           "my_sessions.txt",
	"myLockWaits":          "my_lock_waits.txt",
	"myDeadlocks":          "my_deadlocks.txt",
	"myTimeouts":           "my_timeouts.txt",
	"myErrors":             "my_errors.txt",
	"mySlowQueries":        "my_slow_queries.txt",
	"myPreparedStatements": "my_prepared_statements.txt",
	"myExplain":            "my_explain.txt",
	"myTableStats":         "my_table_stats.txt",
	"myReplication":        "my_replication.txt",
	"myMemory":             "my_memory.txt",
	"myCapacity":           "my_capacity.txt",
	"myBufferPool":         "my_buffer_pool.txt",
	"myStorage":            "my_storage.txt",
	"mySettings":           "my_nondefault_settings.txt",
	"myLogHistory":         "my_log_history.txt",
}

// fullCaptureUploads is what a full capture from another machine sends to
// /ycrash-receiver, each once: the database's files and the run's metadata.
func fullCaptureUploads() map[string]int {
	want := map[string]int{"meta": 1}
	for dt := range fullCaptureFiles {
		want[dt] = 1
	}

	return want
}
