//go:build e2e

package postgres

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestOnDemandPortNothingListensOnIsExplainedAndTheCaptureStillSent(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, serverOptions())
	port := harness.FreePort(t)
	config := writeConfig(t, dir, configFile{host: "127.0.0.1", port: port})

	started := time.Now()
	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, srv.URL(), srv.APIKey()),
	})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	// With no connection the run ends before the 30s window. ping.out alone can take 15s:
	// where no echo reply comes back, as on GitHub's runners, ping waits 10s after its sixth.
	assert.Less(t, time.Since(started), 30*time.Second, "the run's time, against the 30s window")
	requireConnectionError(t, res.Console, fmt.Sprintf("nothing is accepting connections at 127.0.0.1:%d. "+
		"Check port and host in the db: block, and that the database is running.", port))

	// Every file is still sent, and says why it holds no reading. ping.out checks the
	// internet, not the database, and is sent only where a ping gets a reply.
	uploads := harness.Uploads(srv, fakeserver.Receiver)
	delete(uploads, "ping")
	assert.Equal(t, databaseUploads(), uploads, "uploads to /ycrash-receiver by dt")
	for dt := range files {
		if dt != "pgMeta" {
			assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, dt)), "status=connect_failed",
				"%s as the server received it", dt)
		}
	}

	// The target as configured needs no connection; the server's block is replaced by what
	// the agent knows without one.
	meta := string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta"))
	for _, part := range []string{"source=pg_metadata_target", "source=pg_metadata_agent", "log_access,unknown\n", "connect_error="} {
		assert.Contains(t, meta, part, "pg_metadata.txt as the server received it")
	}
	assert.NotContains(t, meta, "source=pg_metadata_server", "pg_metadata.txt as the server received it")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "meta")), "tags=postgres",
		"meta-info.txt as the server received it")

	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}

func TestOnDemandWrongPasswordIsExplainedAndTheCaptureStillSent(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	opts := serverOptions()
	opts.Secrets = append(opts.Secrets, "not-the-password")
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, target{where: fromAnotherMachine})

	res := startAgentOnAnotherMachine(t, dir, "YC_PG_PASSWORD=not-the-password",
		captureArgs(config, server, srv.APIKey())).Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	requireConnectionError(t, res.Console,
		`the server rejected the login of user "yc_monitor": the username or the password is wrong`, "not-the-password")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
		"pg_sessions.txt as the server received it")
	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}

func TestOnDemandConnectionMistakesAreExplained(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	db.exec(t, "CREATE DATABASE yc_closed")
	db.exec(t, "REVOKE CONNECT ON DATABASE yc_closed FROM PUBLIC")
	db.exec(t, fmt.Sprintf("CREATE ROLE yc_nologin NOLOGIN PASSWORD '%s'", monitorPassword))
	silentPort := listenWithoutAnswering(t)

	tests := []struct {
		name string
		// config names the database; with host empty, it is the test's database, from
		// another machine.
		config configFile
		want   string
	}{
		{
			name:   "a host name that does not resolve",
			config: configFile{host: "no-such-host.invalid", port: 5432},
			want:   `the host name "no-such-host.invalid" could not be resolved. Check host in the db: block.`,
		},
		{
			name:   "a server that never answers",
			config: configFile{host: "127.0.0.1", port: silentPort},
			want:   fmt.Sprintf("127.0.0.1:%d did not answer within 5s", silentPort),
		},
		{
			name:   "a database that does not exist",
			config: configFile{database: "yc_missing"},
			want:   `database "yc_missing" does not exist on the server`,
		},
		{
			name:   "a database the role may not connect to",
			config: configFile{database: "yc_closed"},
			want:   `user "yc_monitor" may not connect to database "yc_closed" (no CONNECT privilege)`,
		},
		{
			name:   "a role that may not log in",
			config: configFile{user: "yc_nologin"},
			want:   `the server refused user "yc_nologin" on database "postgres": the user does not exist, may not log in`,
		},
		{
			name:   "no tls key, against a server without SSL",
			config: configFile{noTLSKey: true},
			want:   "tls is enabled for this target, but the server does not accept encrypted connections",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := harness.TestDir(t)

			var (
				res harness.Result
				srv *fakeserver.Server
			)

			if tt.config.host != "" {
				srv = harness.StartServer(t, dir, serverOptions())
				config := writeConfig(t, dir, tt.config)
				res = harness.Run(t, harness.Command{
					Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, srv.URL(), srv.APIKey()),
				})
			} else {
				var server string
				srv, server = harness.StartServerForContainers(t, dir, serverOptions())
				config := db.config(t, dir, target{where: fromAnotherMachine, configFile: tt.config})
				res = startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
					Wait(t, harness.RunTimeout)
			}

			assert.Equal(t, 0, res.ExitCode, "exit code")
			requireConnectionError(t, res.Console, tt.want)
			assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
				"pg_sessions.txt as the server received it")
			harness.RequireFinLast(t, srv)
			harness.RequireNoViolations(t, srv)
		})
	}
}

func TestOnDemandServerWithNoFreeConnectionIsExplained(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{ServerOptions: []string{"-c", "max_connections=20"}})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine})

	// Another application holds every connection the server has for roles like the agent's.
	release, _, err := db.faults(t, dir).FillConnections(t.Context())
	require.NoError(t, err)

	res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
		Wait(t, harness.RunTimeout)
	release()

	assert.Equal(t, 0, res.ExitCode, "exit code")
	requireConnectionError(t, res.Console, "the server has no free connection slot "+
		"(max_connections, or the role's or the database's CONNECTION LIMIT).")
	assert.Contains(t, res.Console, "Free a connection or raise the limit. No database data was captured. Details: ", "the console")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
		"pg_sessions.txt as the server received it")
	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}

// requireConnectionError fails the test unless the console gives the connection error
// once, as an error with want's cause and fix that says no database data was captured,
// and shows neither the test's passwords nor any of passwords.
func requireConnectionError(t *testing.T, console, want string, passwords ...string) {
	t.Helper()

	var lines []string

	for line := range strings.Lines(console) {
		if strings.Contains(line, "connection failed:") {
			lines = append(lines, line)
		}
	}

	if assert.Len(t, lines, 1, "the console's lines that give the connection error") {
		assert.Contains(t, lines[0], "ERR", "the connection error's level")
		assert.Contains(t, lines[0], "PostgreSQL connection failed: "+want, "the connection error")
		assert.Contains(t, lines[0], "No database data was captured. Details: ", "the connection error")
	}

	for _, password := range append(passwords, monitorPassword, superPassword, restrictedPassword) {
		assert.NotContains(t, console, password, "the console")
	}
}

// listenWithoutAnswering accepts connections on a port of this machine and never answers
// on them, as a server behind a firewall that drops what it is sent, and returns the port.
func listenWithoutAnswering(t *testing.T) int {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu   sync.Mutex
		held []net.Conn
	)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()

		mu.Lock()
		defer mu.Unlock()

		for _, conn := range held {
			_ = conn.Close()
		}
	})

	return ln.Addr().(*net.TCPAddr).Port
}
