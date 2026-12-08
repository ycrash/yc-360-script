//go:build e2e

package postgres

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestAPortNothingListensOnIsExplainedAndTheCaptureStillSent(t *testing.T) {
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
	// The window is 30s; with no connection there is nothing to wait for.
	assert.Less(t, time.Since(started), 15*time.Second, "the run's time")
	assert.Contains(t, res.Console,
		fmt.Sprintf("PostgreSQL connection failed: nothing is accepting connections at 127.0.0.1:%d.", port),
		"the console")
	assert.Contains(t, res.Console, "Check port and host in the postgres: block", "the console")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
		"pg_sessions.txt as the server received it")
	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}

func TestAWrongPasswordIsExplainedAndTheCaptureStillSent(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	opts := serverOptions()
	opts.Secrets = append(opts.Secrets, "not-the-password")
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, target{where: fromAnotherMachine})

	res := startAgentElsewhere(t, dir, "YC_PG_PASSWORD=not-the-password",
		captureArgs(config, server, srv.APIKey())).Wait(t, harness.RunTimeout)

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console,
		`PostgreSQL connection failed: the server rejected the login of user "yc_monitor": the username or the password is wrong`,
		"the console")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
		"pg_sessions.txt as the server received it")
	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}

func TestConnectionMistakesAreExplained(t *testing.T) {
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
			want:   `the host name "no-such-host.invalid" could not be resolved`,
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
				res = startAgentElsewhere(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).Wait(t, harness.RunTimeout)
			}

			assert.Equal(t, 0, res.ExitCode, "exit code")
			assert.Contains(t, res.Console, "PostgreSQL connection failed: "+tt.want, "the console")
			assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
				"pg_sessions.txt as the server received it")
			harness.RequireFinLast(t, srv)
			harness.RequireNoViolations(t, srv)
		})
	}
}

func TestAServerWithNoFreeConnectionIsExplained(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{ServerOptions: []string{"-c", "max_connections=20"}})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromAnotherMachine})

	// Another application holds every connection the server has for roles like the agent's.
	release, _, err := db.faults(t, dir).FillConnections(t.Context())
	require.NoError(t, err)

	res := startAgentElsewhere(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).Wait(t, harness.RunTimeout)
	release()

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "PostgreSQL connection failed: the server has no free connection slot "+
		"(max_connections, or the role's or the database's CONNECTION LIMIT).", "the console")
	assert.Contains(t, res.Console, "Free a connection or raise the limit, then run the capture again", "the console")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
		"pg_sessions.txt as the server received it")
	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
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
