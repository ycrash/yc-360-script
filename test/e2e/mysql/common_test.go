//go:build e2e

package mysql

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"yc-agent/internal/dbfaults"
	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

const (
	// mysqlImage is the server a test runs unless it names another.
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

// withPlantedValues adds the injector's prefix, and any other value the test plants, to
// what the fake must never receive, as written and as the hexadecimal an InnoDB record
// dump writes them in.
func withPlantedValues(opts fakeserver.Options, faults *dbfaults.MySQLInjector, more ...string) fakeserver.Options {
	for _, value := range append([]string{faults.Prefix()}, more...) {
		opts.Secrets = append(opts.Secrets, value, hex.EncodeToString([]byte(value)))
	}

	return opts
}

// plantedNumber returns a card number made for the test, to plant where a value is a
// number: the injector's planted values are text.
func plantedNumber() string {
	digits := make([]byte, 12)
	for i := range digits {
		digits[i] = byte('0' + rand.IntN(10))
	}

	return "4532" + string(digits)
}

// monitoringUserStatements create the monitoring user as the documentation gives it.
var monitoringUserStatements = []string{
	"CREATE USER '" + monitorUser + "'@'%' IDENTIFIED BY '" + monitorPassword +
		"' REQUIRE SSL WITH MAX_USER_CONNECTIONS 6",
	"GRANT PROCESS, REPLICATION CLIENT ON *.* TO '" + monitorUser + "'@'%'",
	"GRANT SELECT ON performance_schema.* TO '" + monitorUser + "'@'%'",
}

// setupActorsRow starts every connection of the monitoring user uninstrumented. The
// server forgets it at a restart, so an init_file adds it again at each start.
const setupActorsRow = "INSERT INTO performance_schema.setup_actors (HOST, USER, ROLE, ENABLED, HISTORY) " +
	"VALUES ('%', '" + monitorUser + "', '%', 'NO', 'NO')"

// documentedSettings are the documentation's my.cnf lines, as server options.
var documentedSettings = []string{
	"--performance-schema-consumer-events-waits-current=ON",
	"--performance-schema-instrument=wait/io/file/%=ON",
	"--performance-schema-instrument=wait/io/socket/%=ON",
}

// logSettings write every deadlock into the error log, and the log into errorLog.
var logSettings = []string{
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
	// server is the server's program: mysqld, or MariaDB's mariadbd.
	server string
	// serverArgs are the settings on the server's command line, which startServer gives
	// it again.
	serverArgs []string
	// root is a pool of connections as root from this machine.
	root *sql.DB
	// temporaryPassword is the password mysqld --initialize logged for root, with
	// InitializeWithTemporaryPassword.
	temporaryPassword string
}

// databaseOptions says how a test's server is started.
type databaseOptions struct {
	// Image is the server's image; mysqlImage when empty.
	Image string
	// DockerOptions are added to docker run, such as harness.ContainerHostOption.
	DockerOptions []string
	// ServerOptions are added to the server's command line.
	ServerOptions []string
	// WithoutDocumentedSettings leaves the documentation's my.cnf lines off the server's
	// command line.
	WithoutDocumentedSettings bool
	// WithoutMonitoringUser leaves the monitoring user, and its setup_actors row, to the
	// test.
	WithoutMonitoringUser bool
	// WithoutSetupActorsRow leaves out the setup_actors row, as a site that skipped that
	// step does. A server whose performance_schema is off refuses the row.
	WithoutSetupActorsRow bool
	// InitializeWithTemporaryPassword sets the data directory up with mysqld --initialize,
	// as a package's first start does, which logs a temporary password for root. The test
	// replaces it with rootPassword, and keeps it in temporaryPassword.
	InitializeWithTemporaryPassword bool
	// LogVolume is a Docker volume to keep the error log's directory in, so that another
	// container started with the volume reads the log. The directory is in memory
	// otherwise.
	LogVolume string
	// KeepRunningAfterServerStops keeps the container running once MySQL stops, as the
	// database's machine does, so that stopServer and startServer stop and start the
	// database while an agent runs beside it in there.
	KeepRunningAfterServerStops bool
}

// startScript makes the error log's directory, the server's where the script runs as
// root, then runs the image's entrypoint, which starts the server as the mysql user. Its
// arguments are the error log, the server's program and the server's options.
const startScript = `log_dir=$(dirname "$0"); server=$1; shift
mkdir -p "$log_dir"
if [ "$(id -u)" = 0 ]; then chown mysql:mysql "$log_dir"; fi
entrypoint=$(command -v docker-entrypoint.sh || echo /docker-entrypoint.sh)
`

// startDatabase starts a server in a container, MySQL unless opts.Image names another,
// with the documentation's settings, its error log in errorLog, waits until it accepts
// connections, and creates the monitoring user. Once the data directory exists, an
// init_file adds the setup_actors row at each start.
func startDatabase(t *testing.T, dir string, opts databaseOptions) *database {
	t.Helper()

	image := cmp.Or(opts.Image, mysqlImage)
	d := &database{port: harness.FreePort(t), server: "mysqld"}

	if strings.HasPrefix(image, "mariadb") {
		d.server = "mariadbd"
	}

	d.serverArgs = slices.Clone(logSettings)
	if !opts.WithoutDocumentedSettings {
		d.serverArgs = append(d.serverArgs, documentedSettings...)
	}

	d.serverArgs = append(d.serverArgs, opts.ServerOptions...)

	script := startScript
	if opts.InitializeWithTemporaryPassword {
		script += `[ -d /var/lib/mysql/mysql ] || gosu mysql "$server" --initialize "$@" || exit 1
`
	}

	// With KeepRunningAfterServerStops the script goes on once the server has stopped,
	// and docker-init reaps a server started again in the container.
	if opts.KeepRunningAfterServerStops {
		script += `"$entrypoint" "$server" "$@"; exec sleep infinity`
	} else {
		script += `exec "$entrypoint" "$server" "$@"`
	}

	logMount := []string{"--tmpfs", path.Dir(errorLog) + ":mode=1777"}
	if opts.LogVolume != "" {
		logMount = []string{"-v", opts.LogVolume + ":" + path.Dir(errorLog)}
	}

	dockerOptions := slices.Concat([]string{
		"-p", fmt.Sprintf("%s:%d:3306", harness.HostAddress(t), d.port),
		"-e", "MYSQL_ROOT_PASSWORD=" + rootPassword,
		"-e", "MYSQL_ROOT_HOST=%",
		"--entrypoint", "bash",
	}, logMount, opts.DockerOptions)

	if opts.KeepRunningAfterServerStops {
		dockerOptions = append(dockerOptions, "--init")
	}

	d.container = harness.StartContainer(t, dir, image, dockerOptions,
		append([]string{"-c", script, errorLog, d.server}, d.serverArgs...)...)

	d.root = d.open(t, "root", rootPassword)

	if opts.InitializeWithTemporaryPassword {
		d.temporaryPassword = d.takeOverRoot(t)
	}

	d.waitReady(t)

	if opts.WithoutMonitoringUser {
		return d
	}

	for _, statement := range monitoringUserStatements {
		d.exec(t, statement)
	}

	if !opts.WithoutSetupActorsRow {
		d.exec(t, setupActorsRow)
		d.runAtEachStart(t, setupActorsRow)
	}

	return d
}

// runAtEachStart has the server run statement at each start, from an init_file named in
// the image's directory of option files.
func (d *database) runAtEachStart(t *testing.T, statement string) {
	t.Helper()

	d.container.ExecAs(t, "0", "sh", "-c", `printf '%s;\n' "$1" > /etc/yc-init.sql && chmod 644 /etc/yc-init.sql && `+
		`conf=/etc/mysql/conf.d && if [ ! -d "$conf" ]; then conf=/etc/my.cnf.d; fi && `+
		`printf '[mysqld]\ninit_file=/etc/yc-init.sql\n' > "$conf/yc-init.cnf" && chmod 644 "$conf/yc-init.cnf"`,
		"sh", statement)
}

// takeOverRoot reads the temporary password mysqld --initialize logged for root, and
// replaces it with rootPassword, for root's connections from other machines too. It
// returns the temporary password.
func (d *database) takeOverRoot(t *testing.T) string {
	t.Helper()

	var temporary string

	harness.WaitUntil(t, 4*time.Minute, "the temporary password in the error log", func() bool {
		out, _ := d.container.TryExec("sed", "-n", "s/.*A temporary password is generated for root@localhost: //p", errorLog)
		temporary, _, _ = strings.Cut(strings.TrimSpace(out), "\n")

		return temporary != ""
	})

	statements := fmt.Sprintf("ALTER USER root@localhost IDENTIFIED BY '%[1]s'; "+
		"CREATE USER root@'%%' IDENTIFIED BY '%[1]s'; GRANT ALL ON *.* TO root@'%%' WITH GRANT OPTION;", rootPassword)

	harness.WaitUntil(t, 4*time.Minute, "root's temporary password replaced", func() bool {
		_, err := d.container.TryExec("sh", "-c", `MYSQL_PWD=$1 exec mysql --connect-expired-password -u root -e "$2"`,
			"sh", temporary, statements)

		return err == nil
	})

	return temporary
}

// open returns a pool of connections to d from this machine as user, over TLS where the
// server offers it.
func (d *database) open(t *testing.T, user, password string) *sql.DB {
	t.Helper()

	return d.openWith(t, d.connectionConfig(t, user, password))
}

// connectionConfig returns the driver's settings for a connection to d from this machine
// as user, over TLS where the server offers it.
func (d *database) connectionConfig(t *testing.T, user, password string) *gomysql.Config {
	t.Helper()

	cfg := gomysql.NewConfig()
	cfg.User, cfg.Passwd = user, password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(harness.HostAddress(t), strconv.Itoa(d.port))
	cfg.TLSConfig = "preferred"
	cfg.Timeout = 5 * time.Second

	return cfg
}

// openWith returns a pool of connections with the driver's settings cfg.
func (d *database) openWith(t *testing.T, cfg *gomysql.Config) *sql.DB {
	t.Helper()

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

	harness.WaitUntil(t, 4*time.Minute, "MySQL to accept connections", func() bool {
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

	d.container.Exec(t, append([]string{"gosu", "mysql", d.server, "--daemonize"}, d.serverArgs...)...)
	d.waitReady(t)
}

// rotateLog renames the error log to the name a rotation gives it and makes the server
// open a new one.
func (d *database) rotateLog(t *testing.T) {
	t.Helper()

	d.container.Exec(t, "mv", errorLog, errorLog+".1")
	d.exec(t, "FLUSH ERROR LOGS")
}

// errorLogText returns the server's error log as its container holds it, a rotated file
// included.
func (d *database) errorLogText(t *testing.T) string {
	t.Helper()

	return d.container.Exec(t, "sh", "-c", "cat "+errorLog+"*")
}

// waitForLog waits until the server's error log holds text.
func (d *database) waitForLog(t *testing.T, text string, timeout time.Duration) {
	t.Helper()

	harness.WaitUntil(t, timeout, fmt.Sprintf("%q in the error log", text), func() bool {
		_, err := d.container.TryExec("grep", "-qF", "--", text, errorLog)

		return err == nil
	})
}

// eventErrorInLog makes the event scheduler run an event named name that inserts a value
// the injector's table already holds, as faults.EventError does, and waits for its entry
// in the error log's file. EventError waits for it in performance_schema's copy of the
// log, which is empty with performance_schema off and does not exist in MariaDB.
func (d *database) eventErrorInLog(t *testing.T, faults *dbfaults.MySQLInjector, name string) {
	t.Helper()

	insert := fmt.Sprintf("INSERT INTO %[1]s.items (id, code) SELECT COALESCE(MAX(id), 0) + 1, '%[2]s' FROM %[1]s.items",
		dbfaults.Schema, faults.Prefix()+"-event-"+name)

	d.exec(t, insert)
	d.exec(t, fmt.Sprintf("CREATE EVENT %s.%s ON SCHEDULE AT CURRENT_TIMESTAMP ON COMPLETION NOT PRESERVE DO %s",
		dbfaults.Schema, name, insert))
	d.waitForLog(t, "["+dbfaults.Schema+"."+name+"]", time.Minute)
}

// crashWhileRunning runs statement in a session of its own and, once the server runs it,
// sends SIGSEGV to the thread running it, so that the crash report carries the statement
// on its Query line: a signal sent to the process goes to its main thread, which runs no
// statement. It waits for the server to exit, then starts it again as its service
// manager would.
func (d *database) crashWhileRunning(t *testing.T, statement string) {
	t.Helper()

	ctx := t.Context()

	// A Conn of its own, so that the statement is not sent again on a new connection once
	// the server has gone.
	conn, err := d.root.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		_, _ = conn.ExecContext(ctx, statement)
		_ = conn.Close()
	}()

	opening := statement[:min(len(statement), 40)]

	var thread string

	harness.WaitUntil(t, time.Minute, "the server to run the statement", func() bool {
		return d.root.QueryRowContext(ctx, "SELECT THREAD_OS_ID FROM performance_schema.threads "+
			"WHERE LEFT(PROCESSLIST_INFO, ?) = ?", len(opening), opening).Scan(&thread) == nil
	})

	pid := d.serverPID(t)

	arch := strings.NewReplacer("x86_64", "amd64", "aarch64", "arm64").Replace(strings.TrimSpace(d.container.Exec(t, "uname", "-m")))
	d.container.CopyTo(t, tgkill[arch], "/tmp/yc-tgkill")
	d.container.ExecAs(t, "0", "/tmp/yc-tgkill", pid, thread, strconv.Itoa(int(syscall.SIGSEGV)))

	d.waitForExit(t, pid)
	d.startServer(t)
}

// serverPID returns the id, in its container, of the server's process, found by its
// program's name: an emulated server's performance_schema may not give it.
func (d *database) serverPID(t *testing.T) string {
	t.Helper()

	pid := strings.TrimSpace(d.container.Exec(t, "sh", "-c",
		`for p in /proc/[0-9]*; do [ "$(cat "$p/comm" 2>/dev/null)" = "$1" ] && basename "$p"; done | head -1`,
		"sh", d.server))
	if pid == "" {
		t.Fatalf("no %s process in the container", d.server)
	}

	return pid
}

// waitForExit waits until the server's process pid has exited. A server writes its crash
// report before it exits, and still answers until then.
func (d *database) waitForExit(t *testing.T, pid string) {
	t.Helper()

	harness.WaitUntil(t, 5*time.Minute, "the server's process to exit", func() bool {
		return !d.running(pid)
	})
}

// running reports whether the server's process pid is running in its container.
func (d *database) running(pid string) bool {
	_, err := d.container.TryExec("test", "-d", "/proc/"+pid)

	return err == nil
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
	// fromAnotherMachine is a container of its own (startAgentOnAnotherMachine), which
	// reaches the database through its published port.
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

	return writeConfig(t, dir, "db.yaml", fmt.Sprintf(`version: "1"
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
`, m3Frequency, targetID, host, port, monitorUser, captureDuration))
}

// writeConfig writes a config file into dir, readable by its owner alone as the agent
// requires, and returns its name.
func writeConfig(t *testing.T, dir, name, text string) string {
	t.Helper()

	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	return name
}

// monitorArgs monitors the database the config file names.
func monitorArgs(config, server, key string) []string {
	return []string{"-c", config, "-k", key, "-s", server, "-m3"}
}

// anotherMachine starts a container of its own for an agent, as a machine other than the
// database's: it sees none of the database's processes, and reaches the database through
// its published port and a fake started with StartServerForContainers. It runs the
// database's image with no server in it; options are added to docker run.
func anotherMachine(t *testing.T, dir string, options ...string) *harness.Container {
	t.Helper()

	return harness.StartContainer(t, dir, mysqlImage,
		append([]string{harness.ContainerHostOption, "--entrypoint", "sleep"}, options...), "infinity")
}

// startAgentOnAnotherMachine starts yc with args on anotherMachine.
func startAgentOnAnotherMachine(t *testing.T, dir string, args []string) *harness.Agent {
	t.Helper()

	return startAgentIn(t, anotherMachine(t, dir), dir, args)
}

// startAgentOnTheHost starts yc with args inside the database's container.
func startAgentOnTheHost(t *testing.T, dir string, d *database, args []string) *harness.Agent {
	t.Helper()

	return startAgentIn(t, d.container, dir, args)
}

// startAgentIn starts yc with args inside container, the monitoring user's password in
// its environment, with dir as the run's directory.
func startAgentIn(t *testing.T, container *harness.Container, dir string, args []string) *harness.Agent {
	t.Helper()

	return harness.StartInContainer(t, container.Name, harness.Command{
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

// fullCaptureDataTypes are the data types of the database's files a full capture sends.
// Under -m3 the agent's own log is not sent.
var fullCaptureDataTypes = []string{
	"myMeta", "mySessions", "myLockWaits", "myDeadlocks", "myTimeouts", "myErrors", "mySlowQueries",
	"myPreparedStatements", "myExplain", "myTableStats", "myReplication", "myMemory", "myCapacity",
	"myBufferPool", "myStorage", "mySettings", "myLogHistory",
}

// fullCaptureUploads returns what a full capture from another machine sends to
// /ycrash-receiver, each once: the database's files and the run's metadata.
func fullCaptureUploads() map[string]int {
	want := map[string]int{"meta": 1}
	for _, dt := range fullCaptureDataTypes {
		want[dt] = 1
	}

	return want
}
