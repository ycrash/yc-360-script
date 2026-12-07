//go:build e2e

package postgres

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestAPortNothingListensOnIsExplainedAndTheCaptureStillSent(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, serverOptions())
	port := harness.FreePort(t)
	config := writeConfig(t, dir, configFile{host: "127.0.0.1", port: port})

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, srv.URL(), srv.APIKey()),
	})

	assert.Equal(t, 0, res.ExitCode, "exit code")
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
