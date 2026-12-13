//go:build e2e

package mysql

import (
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/test/e2e/harness"
)

// targetConfig returns a config file whose options are m3Options, then a db: block whose
// one target has the lines in target, indented beneath its dash.
func targetConfig(m3Options string, target ...string) string {
	config := "version: \"1\"\noptions:\n" + m3Options + "  db:\n"
	for i, line := range target {
		if i == 0 {
			config += "    - " + line + "\n"
		} else {
			config += "      " + line + "\n"
		}
	}

	return config
}

func TestM3RefusesAMistakeInTheConfigAtStartup(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		config  string
		message string
	}{
		{
			name: "an m3Frequency under 40s",
			config: targetConfig("  m3Frequency: 30s\n", "id: "+targetID, "engine: mysql", "host: 127.0.0.1",
				"username: "+monitorUser, "captureDuration: 60s"),
			message: "30s is too short an m3Frequency for database monitoring. With a db: target it must be at least 40s",
		},
		{
			name: "an m3Frequency not in whole seconds",
			config: targetConfig("  m3Frequency: 45.5s\n", "id: "+targetID, "engine: mysql", "host: 127.0.0.1",
				"username: "+monitorUser, "captureDuration: 60s"),
			message: "45.5s is not a whole number of seconds",
		},
		{
			name: "no captureDuration",
			config: targetConfig("  m3Frequency: 1m\n", "id: "+targetID, "engine: mysql", "host: 127.0.0.1",
				"username: "+monitorUser),
			message: "db.captureDuration is required: how long a full capture lasts, for example 2m (at most 2h)",
		},
		{
			name: "no id",
			config: targetConfig("  m3Frequency: 1m\n", "engine: mysql", "host: 127.0.0.1", "username: "+monitorUser,
				"captureDuration: 60s"),
			message: "db.id is required",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := harness.TestDir(t)
			srv, server := harness.StartServerForContainers(t, dir, serverOptions())
			config := writeConfig(t, dir, "db.yaml", tc.config)

			res := startAgentOnAnotherMachine(t, dir, monitorArgs(config, server, srv.APIKey())).Wait(t, time.Minute)

			assert.Equal(t, 1, res.ExitCode, "yc's exit code")
			assert.Contains(t, res.Console, tc.message, "the console")
			assert.Empty(t, samples(srv), "samples")
			harness.RequireNoViolations(t, srv)
		})
	}
}

func TestM3SamplesSayWhyTheServerRefusedTheAgent(t *testing.T) {
	t.Parallel()

	// Neither run signs in, so the server has not cached the monitoring user's password:
	// without TLS it asks for a key exchange, which the agent refuses over plaintext.
	const wrongPassword = "yc-e2e-wrong-pw"

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})

	for _, tc := range []struct {
		name         string
		tls          string
		password     string
		connectError string
		advice       string
	}{
		{
			name:         "TLS off for a user that requires it",
			tls:          "tls:\n        enabled: false",
			password:     monitorPassword,
			connectError: "connect_error=public_key_retrieval_refused ",
			advice:       "Set tls: enabled: true in the db: block",
		},
		{
			name:         "a wrong password",
			tls:          "tls:\n        enabled: true",
			password:     wrongPassword,
			connectError: `connect_error="Error 1045 (28000): Access denied for user '` + monitorUser + `'`,
			advice:       "Check username and password",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := harness.TestDir(t)
			opts := serverOptions()
			opts.Secrets = append(opts.Secrets, wrongPassword)
			srv, server := harness.StartServerForContainers(t, dir, opts)
			config := writeConfig(t, dir, "db.yaml", targetConfig("  m3Frequency: 40s\n", "id: "+targetID,
				"engine: mysql", "host: host.docker.internal", fmt.Sprintf("port: %d", db.port), "username: "+monitorUser,
				"password: ${YC_MY_PASSWORD}", "captureDuration: 60s", "frequency: 10s", tc.tls))

			agent := harness.StartInContainer(t, anotherMachine(t, dir).Name, harness.Command{
				Bin: yc, Dir: dir, Env: []string{"YC_MY_PASSWORD=" + tc.password},
				Args: monitorArgs(config, server, srv.APIKey()),
			})
			harness.WaitUntil(t, 3*period, "two samples", func() bool { return len(samples(srv)) >= 2 })
			res := agent.Stop(t, syscall.SIGTERM)

			// The run keeps sampling, each sample saying why it read nothing; the console
			// says so once, with what to change, and no password.
			for _, sample := range samples(srv) {
				closing := harness.ClosingLine(harness.RequestBody(t, sample))
				assert.Contains(t, closing, " status=connect_failed ", "sample %d's closing line", sample.Seq)
				assert.Contains(t, closing, tc.connectError, "sample %d's closing line", sample.Seq)
			}

			failures := consoleLines(res.Console, " ERR MySQL connection failed")
			if assert.Len(t, failures, 1, "the console's errors about the connection") {
				assert.Contains(t, failures[0], tc.advice, "the console's error")
			}

			assert.NotContains(t, res.Console, tc.password, "the console")
			harness.RequireEveryRequest(t, srv, 200)
			harness.RequireNoViolations(t, srv)
		})
	}
}

func TestM3RunsEveryThreeMinutesWithoutAnM3Frequency(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := writeConfig(t, dir, "db.yaml", targetConfig("", "id: "+targetID, "engine: mysql",
		"host: host.docker.internal", fmt.Sprintf("port: %d", db.port), "username: "+monitorUser,
		"password: ${YC_MY_PASSWORD}", "captureDuration: 60s", "frequency: 10s"))

	agent := startAgentOnAnotherMachine(t, dir, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, period, "the first sample", func() bool { return len(samples(srv)) >= 1 })
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	require.Len(t, sent, 1, "samples")

	body := harness.RequestBody(t, sent[0])
	assert.Equal(t, "complete", harness.SampleStatus(body), "the sample's status")
	assert.Regexp(t, `(?m)^# engine=mysql source=my_m3 .* status=started .* interval=180s `, body, "the sample's opening line")
	assert.Zero(t, res.ExitCode, "yc's exit code")
	assertConsoleClean(t, res.Console)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
