//go:build e2e

package mysql

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// performanceSchemaOff finds the sample line of a block from source that read nothing
// because performance_schema is off.
func performanceSchemaOff(source string) *regexp.Regexp {
	return regexp.MustCompile(`^# sample_id=\S+ source=` + source + ` .*rows=0 .*reason=performance_schema_off`)
}

func TestM3WithPerformanceSchemaOffSaysSoInsteadOfAnIdleServer(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{
		DockerOptions:             []string{harness.ContainerHostOption},
		ServerOptions:             []string{"--performance-schema=OFF"},
		WithoutDocumentedSettings: true,
		WithoutSetupActorsRow:     true,
	})
	faults := db.faults(t, dir)

	opts := withPlantedValues(serverOptions(), faults)
	opts.FinReplies = fullCaptureInReply(3)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	db.eventErrorInLog(t, faults, "with_performance_schema_off")
	require.NoError(t, faults.Deadlock(t.Context()))

	agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")
	assertSamplesComplete(t, srv, 3)
	assertOnTheHost(t, srv)

	// The blocks that rest on performance_schema say it is off, with no rows; the others
	// go on.
	for _, sample := range samples(srv) {
		body := harness.RequestBody(t, sample)
		if harness.SampleStatus(body) != "complete" {
			continue
		}

		for _, source := range []string{
			"events_statements_summary_global_by_event_name", "wait_instruments", "threads_counts",
			"threads_by_application", "events_statements_summary_by_digest_overflow",
			"events_statements_summary_by_digest",
		} {
			assert.Regexp(t, performanceSchemaOff(source), harness.Block(body, source),
				"sample %d's %s block", sample.Seq, source)
		}
	}

	first := harness.RequestBody(t, samples(srv)[0])
	assert.Regexp(t, performanceSchemaOff("agent_statement_digests"), harness.Block(first, "agent_statement_digests"),
		"the first sample's agent_statement_digests block")
	assert.Regexp(t, `(?m)^performance_schema,OFF$`, first, "the first sample")
	assert.Contains(t, logErrorLines(t, samples(srv)), eventErrorLine("with_performance_schema_off"),
		"the samples' log_error_lines")

	assertFullCapture(t, srv, res.Console, hostUploads())
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory")), deadlockStatement,
		"my_log_history.txt as the server received it")
	assertConsoleClean(t, res.Console)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3WithoutTheSetupActorsRowListsTheAgentsOwnStatements(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{
		DockerOptions:         []string{harness.ContainerHostOption},
		WithoutSetupActorsRow: true,
	})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 4*hostPeriod, "three samples", func() bool { return len(samples(srv)) >= 3 })
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")
	assertSamplesComplete(t, srv, 3)
	assertAgentInstrumented(t, srv, "YES")

	// Each sample lists the digests of the agent's own statements, which the statement
	// list then holds, so that the server can tell them apart.
	complete := completeSamples(t, srv)
	for i, body := range complete {
		assert.NotEmpty(t, columnValues(harness.Block(body, "agent_statement_digests"), "digest"),
			"complete sample %d's agent_statement_digests", i+1)
	}

	require.NotEmpty(t, complete, "complete samples")

	own := columnValues(harness.Block(complete[0], "agent_statement_digests"), "digest")
	listed := columnValues(harness.Block(complete[len(complete)-1], "events_statements_summary_by_digest"), "digest")
	assert.True(t, slices.ContainsFunc(own, func(digest string) bool { return slices.Contains(listed, digest) }),
		"the last complete sample's statement list holds a digest of the agent's own statements")
	assertConsoleClean(t, res.Console)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

// docsBlocks returns the fenced blocks of the documentation's monitoring section, by
// their language, in order.
func docsBlocks(t *testing.T) map[string][]string {
	t.Helper()

	root, err := harness.ModuleRoot()
	require.NoError(t, err)

	docs, err := os.ReadFile(filepath.Join(root, "docs", "mysql-capture.md"))
	require.NoError(t, err)

	blocks := map[string][]string{}
	inSection := false
	language := ""

	var block strings.Builder

	for line := range strings.Lines(string(docs)) {
		line = strings.TrimSuffix(line, "\n")

		switch {
		case strings.HasPrefix(line, "## "):
			inSection = line == "## Monitoring a database with `-m3`"
		case !inSection:
		case language == "" && strings.HasPrefix(line, "```") && len(line) > 3:
			language = line[3:]
		case language != "" && line == "```":
			blocks[language] = append(blocks[language], block.String())
			language = ""
			block.Reset()
		case language != "":
			block.WriteString(line + "\n")
		}
	}

	return blocks
}

func TestM3AsTheDocumentationSetsItUp(t *testing.T) {
	t.Parallel()

	const password = "yc-e2e-docs-pw"

	blocks := docsBlocks(t)
	for _, language := range []string{"ini", "sql", "yaml"} {
		require.NotEmpty(t, blocks[language], "the monitoring section's %s blocks", language)
	}

	// The documentation's my.cnf lines go into the server's directory of option files.
	dir := harness.TestDir(t)
	options := filepath.Join(dir, "conf.d")
	require.NoError(t, os.Mkdir(options, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(options, "yc-monitoring.cnf"), []byte(blocks["ini"][0]), 0o644))

	db := startDatabase(t, dir, databaseOptions{
		DockerOptions:             []string{harness.ContainerHostOption, "-v", options + ":/etc/mysql/conf.d"},
		WithoutDocumentedSettings: true,
		WithoutMonitoringUser:     true,
	})

	// The documentation's statements, its password given; then its INSERT again at each
	// start from an init_file, and a restart.
	statements := strings.Replace(blocks["sql"][0], "IDENTIFIED BY '...'", "IDENTIFIED BY '"+password+"'", 1)

	for statement := range strings.SplitSeq(statements, ";\n") {
		if statement = strings.TrimSpace(statement); statement != "" {
			db.exec(t, statement)
		}

		if i := strings.Index(statement, "INSERT INTO performance_schema.setup_actors"); i >= 0 {
			require.NoError(t, os.WriteFile(filepath.Join(options, "yc-init.sql"), []byte(statement[i:]+";\n"), 0o644))
		}
	}

	settings, err := os.OpenFile(filepath.Join(options, "yc-monitoring.cnf"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = settings.WriteString("init_file = /etc/mysql/conf.d/yc-init.sql\n")
	require.NoError(t, err)
	require.NoError(t, settings.Close())

	db.container.Stop(t)
	db.container.Start(t)
	db.waitReady(t)

	var actors int
	require.NoError(t, db.root.QueryRowContext(t.Context(),
		"SELECT COUNT(*) FROM performance_schema.setup_actors WHERE USER = '"+monitorUser+"'").Scan(&actors))
	assert.Equal(t, 1, actors, "setup_actors rows for the monitoring user after the restart")

	// The documentation's YAML, its host being this server, and its command.
	config := strings.Replace(blocks["yaml"][0], "host: db.internal", "host: 127.0.0.1", 1)
	id := regexp.MustCompile(`(?m)^\s*- id: (\S+)$`).FindStringSubmatch(config)
	require.NotNil(t, id, "the id in the documentation's YAML:\n%s", config)
	passwordVariable := regexp.MustCompile(`password: \$\{(\w+)\}`).FindStringSubmatch(config)
	require.NotNil(t, passwordVariable, "the password variable in the documentation's YAML:\n%s", config)

	srv, server := harness.StartServerForContainers(t, dir, fakeserver.Options{
		TargetID: id[1], Secrets: []string{password, rootPassword},
	})

	agent := harness.StartInContainer(t, db.container.Name, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordVariable[1] + "=" + password},
		Args: []string{"-c", writeConfig(t, dir, "db.yaml", config), "-m3", "-s", server, "-k", srv.APIKey()},
	})
	harness.WaitUntil(t, 4*hostPeriod, "three samples", func() bool { return len(samples(srv)) >= 3 })
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")
	assertSamplesComplete(t, srv, 3)
	assertOnTheHost(t, srv)
	assertAgentInstrumented(t, srv, "NO")

	first := harness.RequestBody(t, samples(srv)[0])
	assert.Contains(t, harness.Block(first, "my_metadata_server"), "\nevents_waits_current_consumer,yes\n",
		"the first sample's server block")
	io := regexp.MustCompile(`(?m)^io,(\d+),(\d+)$`).FindStringSubmatch(harness.Block(first, "wait_instruments"))
	if assert.NotNil(t, io, "the first sample's I/O wait instruments") {
		assert.Equal(t, io[1], io[2], "the I/O wait instruments on, of those there are")
	}

	assert.Empty(t, consoleLines(res.Console, ".frequency"), "the console's warnings about the documentation's frequency")
	assertConsoleClean(t, res.Console)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3WithAMonitoringUserLimitedToOneConnection(t *testing.T) {
	t.Parallel()

	// The connection held from cycle to cycle takes the one; the health check and the
	// full capture are refused.
	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
	db.exec(t, "ALTER USER '"+monitorUser+"'@'%' WITH MAX_USER_CONNECTIONS 1")
	faults := db.faults(t, dir)

	opts := withPlantedValues(serverOptions(), faults)
	opts.FinReplies = fullCaptureInReply(3)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })
	require.NoError(t, faults.Deadlock(t.Context()))

	agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	const limitReached = "has exceeded the 'max_user_connections' resource"

	assert.Zero(t, res.ExitCode, "yc's exit code")
	assertSamplesComplete(t, srv, 3)
	assert.Regexp(t, `(?m)^1,[^,]*,[^,]*,,too_many_connections,Error 1226 \(42000\): User '`+monitorUser+`' `+
		regexp.QuoteMeta(limitReached), harness.Block(harness.RequestBody(t, samples(srv)[0]), "health_check"),
		"the first sample's health check")

	// The full capture's connections are refused; it still reads the log the cycles named.
	assertFullCapture(t, srv, res.Console, hostUploads())
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "mySessions")),
		"connect_error=too_many_connections", "the full capture's my_sessions.txt")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory")), deadlockStatement,
		"my_log_history.txt as the server received it")
	refused := consoleLines(res.Console, "MySQL connection failed")
	if assert.Len(t, refused, 1, "the full capture's connection error") {
		assert.Contains(t, refused[0], "Raise the limit that was reached; the details at the end say which. "+
			"Only the server log was read, from its file. Details: Error 1226 (42000): User '"+monitorUser+"' "+limitReached, "the full capture's connection error")
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3TwoInstallationsCountEachOthersSessions(t *testing.T) {
	t.Parallel()

	// A site that installs the agent twice for one database, on its host and on another
	// machine, with the one monitoring user: each health check counts the user's sessions
	// of both against its limit.
	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
	srv, server := harness.StartServerForContainers(t, dir, serverOptions())

	onHost := filepath.Join(dir, "on-the-host")
	elsewhere := filepath.Join(dir, "another-machine")

	for _, sub := range []string{onHost, elsewhere} {
		require.NoError(t, os.Mkdir(sub, 0o700))
	}

	hostAgent := startAgentOnTheHost(t, onHost, db,
		monitorArgs(db.config(t, onHost, onTheHost, hostPeriod, time.Minute), server, srv.APIKey()))
	harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	otherAgent := startAgentOnAnotherMachine(t, elsewhere,
		monitorArgs(db.config(t, elsewhere, fromAnotherMachine, hostPeriod, time.Minute), server, srv.APIKey()))
	harness.WaitUntil(t, 5*hostPeriod, "eight samples", func() bool { return len(samples(srv)) >= 8 })

	hostResult := hostAgent.Stop(t, syscall.SIGTERM)
	otherResult := otherAgent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, hostResult.ExitCode, "the exit code of yc on the database's host")
	assert.Zero(t, otherResult.ExitCode, "the exit code of yc on another machine")

	sessions := regexp.MustCompile(` monitoring_user_sessions=(\d+) `)
	onHostSamples, elsewhereSamples, bothRunning := 0, 0, 0

	for _, sample := range samples(srv) {
		body := harness.RequestBody(t, sample)
		if sameHostMeasured.MatchString(harness.Block(body, "agent")) {
			onHostSamples++
		} else {
			elsewhereSamples++
		}

		check := harness.Block(body, "health_check")
		assert.Contains(t, check, " monitoring_user_limit=6 ", "sample %d's health check", sample.Seq)

		// From the second installation's second sample on, both have long held a connection.
		if elsewhereSamples < 2 {
			continue
		}

		bothRunning++

		if m := sessions.FindStringSubmatch(check); assert.NotNil(t, m, "sample %d's monitoring_user_sessions", sample.Seq) {
			n, _ := strconv.Atoi(m[1])
			assert.GreaterOrEqual(t, n, 2, "the monitoring user's sessions sample %d counted", sample.Seq)
		}
	}

	assert.GreaterOrEqual(t, onHostSamples, 3, "samples from the database's host")
	assert.GreaterOrEqual(t, elsewhereSamples, 2, "samples from another machine")
	assert.GreaterOrEqual(t, bothRunning, 2, "samples taken while both installations ran")
	assertConsoleClean(t, hostResult.Console)
	assertConsoleClean(t, otherResult.Console)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
