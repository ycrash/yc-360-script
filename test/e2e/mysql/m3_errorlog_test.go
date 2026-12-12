//go:build e2e

package mysql

import (
	"encoding/hex"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/dbfaults"
	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// pageCorruption is in the [ERROR] InnoDB logs for a page it cannot use.
const pageCorruption = "Database page corruption"

func TestM3SendsACorruptPageReportWithoutItsRows(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{
		DockerOptions:               []string{harness.ContainerHostOption},
		KeepRunningAfterServerStops: true,
	})
	faults := db.faults(t, dir)
	number := plantedNumber()

	// 60 rows of planted values, all on the table's first page of data.
	rows := make([]string, 60)
	for i := range rows {
		rows[i] = fmt.Sprintf("(%d, '%s-holder-%d', '%s')", i+1, faults.Prefix(), i+1, number)
	}

	db.exec(t, "CREATE TABLE "+dbfaults.Schema+".cards (id INT PRIMARY KEY, holder VARCHAR(100), card VARCHAR(32))")
	db.exec(t, "INSERT INTO "+dbfaults.Schema+".cards VALUES "+strings.Join(rows, ", "))

	opts := withPlantedValues(serverOptions(), faults, number)
	opts.FinReplies = fullCaptureInReply(5)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// A slow shutdown writes every change into the table's file, so that the page read
	// back is the one overwritten. InnoDB then logs the page's bytes, rows included, in
	// lines of tens of kilobytes with no time. A read of the table stops the server, which
	// is started again, as its service manager would.
	db.exec(t, "SET GLOBAL innodb_fast_shutdown = 0")
	db.stopServer(t)
	db.container.ExecAs(t, "0", "sh", "-c", "printf XXXXXXXX | dd of=/var/lib/mysql/"+dbfaults.Schema+
		"/cards.ibd bs=1 seek=$((16384 * 4 + 300)) conv=notrunc")
	db.startServer(t)

	pid := db.serverPID(t)
	_, _ = db.root.ExecContext(t.Context(), "SELECT COUNT(*), MAX(holder) FROM "+dbfaults.Schema+".cards")

	if stillRunning := waitWhile(time.Minute, func() bool { return db.running(pid) }); !stillRunning {
		db.startServer(t)
	}

	agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")

	raw := db.errorLogText(t)
	assert.Contains(t, raw, pageCorruption, "the raw error log")
	assert.Contains(t, raw, hex.EncodeToString([]byte(faults.Prefix())), "the raw error log holds the page's planted rows")

	assert.Contains(t, logErrorLines(t, samples(srv)), pageCorruption, "the samples' log_error_lines")
	assertFullCapture(t, srv, res.Console, uploadsAfterRestart(t, srv))

	history := string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory"))
	assert.Contains(t, history, pageCorruption, "my_log_history.txt as the server received it")
	assert.Regexp(t, `untimed_lines_replaced=[1-9]`, history, "my_log_history.txt as the server received it")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

// waitWhile checks cond once a second while it holds, at most for timeout, and reports
// whether it still held.
func waitWhile(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for cond() {
		if time.Now().After(deadline) {
			return true
		}

		time.Sleep(time.Second)
	}

	return false
}

func TestM3SendsAnEventsSignalTextAsItsQuotesAllow(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{DockerOptions: []string{harness.ContainerHostOption}})
	faults := db.faults(t, dir)

	opts := withPlantedValues(serverOptions(), faults)
	opts.FinReplies = fullCaptureInReply(4)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// Two events fail every 5 seconds with an application's SIGNAL text, which the server
	// logs as an [ERROR]: one quotes planted values, one after a newline, and one quotes
	// nothing. What is outside the quotes is sent as written.
	const unquoted = "e2e-signal-unquoted-text 4111"

	prefix := faults.Prefix()
	db.exec(t, fmt.Sprintf("CREATE EVENT %s.signal_quoted ON SCHEDULE EVERY 5 SECOND DO SIGNAL SQLSTATE '45000' "+
		`SET MESSAGE_TEXT = 'payment for ''%[2]s-quoted'' failed\nsee ''%[2]s-after-newline'''`, dbfaults.Schema, prefix))
	db.exec(t, fmt.Sprintf("CREATE EVENT %s.signal_unquoted ON SCHEDULE EVERY 5 SECOND DO SIGNAL SQLSTATE '45000' "+
		"SET MESSAGE_TEXT = '%s'", dbfaults.Schema, unquoted))
	db.waitForLog(t, "["+dbfaults.Schema+".signal_unquoted]", time.Minute)

	afterEvents := len(samples(srv))
	harness.WaitUntil(t, 2*hostPeriod, "a sample after the events failed", func() bool {
		return len(samples(srv)) > afterEvents
	})
	db.exec(t, "DROP EVENT "+dbfaults.Schema+".signal_quoted")
	db.exec(t, "DROP EVENT "+dbfaults.Schema+".signal_unquoted")

	agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")
	assert.Contains(t, db.errorLogText(t), prefix+"-quoted", "the raw error log holds the planted value")

	quoted := "[" + dbfaults.Schema + ".signal_quoted] payment for '<redacted>'"
	lines := logErrorLines(t, samples(srv))
	assert.Contains(t, lines, quoted, "the samples' log_error_lines")
	assert.Contains(t, lines, "["+dbfaults.Schema+".signal_unquoted] "+unquoted, "the samples' log_error_lines")

	assertFullCapture(t, srv, res.Console, hostUploads())
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory")), quoted,
		"my_log_history.txt as the server received it")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3HistoryReplacesTheTemporaryPasswordAndAnUnsafeStatementsValues(t *testing.T) {
	t.Parallel()

	// The data directory set up with mysqld --initialize logs a temporary password for
	// root, unquoted; the binary log in statement format logs an unsafe statement with its
	// text as a [Warning]. Both are below [ERROR], so only the history reads them.
	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{
		DockerOptions:                   []string{harness.ContainerHostOption},
		ServerOptions:                   []string{"--binlog-format=STATEMENT"},
		InitializeWithTemporaryPassword: true,
	})
	faults := db.faults(t, dir)

	db.exec(t, fmt.Sprintf("UPDATE %s.items SET note = '%s-unsafe' WHERE id > 0 LIMIT 1", dbfaults.Schema, faults.Prefix()))
	db.waitForLog(t, "MY-010908", time.Minute)

	opts := withPlantedValues(serverOptions(), faults, db.temporaryPassword)
	opts.FinReplies = fullCaptureInReply(2)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
	agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")

	raw := db.errorLogText(t)
	assert.Contains(t, raw, "A temporary password is generated for root@localhost: "+db.temporaryPassword, "the raw error log")
	assert.Contains(t, raw, faults.Prefix()+"-unsafe", "the raw error log")

	assertFullCapture(t, srv, res.Console, hostUploads())

	history := string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory"))
	for _, line := range []string{
		"A temporary password is generated for root@localhost: <redacted>",
		"Statement: UPDATE " + dbfaults.Schema + ".items SET note = '<redacted>' WHERE id > <redacted> LIMIT <redacted>",
	} {
		assert.Contains(t, history, line, "my_log_history.txt as the server received it")
	}

	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestM3OnAReplicaSendsItsApplierError(t *testing.T) {
	t.Parallel()

	// A GTID replica, both servers writing the binary log in statement format, monitored on
	// the replica's host.
	const replicationPassword = "yc-e2e-repl-pw"

	dir := harness.TestDir(t)
	network := harness.CreateNetwork(t)
	gtid := []string{"--gtid-mode=ON", "--enforce-gtid-consistency=ON", "--binlog-format=STATEMENT"}

	primary := startDatabase(t, dir, databaseOptions{
		DockerOptions: []string{"--network", network},
		ServerOptions: append([]string{"--server-id=1"}, gtid...),
	})
	replica := startDatabase(t, dir, databaseOptions{
		DockerOptions: []string{"--network", network, harness.ContainerHostOption},
		ServerOptions: append([]string{"--server-id=2", "--log-replica-updates=ON"}, gtid...),
	})

	primary.exec(t, "CREATE USER 'repl'@'%' IDENTIFIED BY '"+replicationPassword+"'")
	primary.exec(t, "GRANT REPLICATION SLAVE ON *.* TO 'repl'@'%'")

	var executed string
	require.NoError(t, primary.root.QueryRowContext(t.Context(), "SELECT @@GLOBAL.gtid_executed").Scan(&executed))

	// Each server created its own monitoring user, so the replica starts from where the
	// primary is.
	for _, statement := range []string{
		"RESET BINARY LOGS AND GTIDS",
		"SET GLOBAL gtid_purged = '" + strings.ReplaceAll(executed, "\n", "") + "'",
		"CHANGE REPLICATION SOURCE TO SOURCE_HOST = '" + primary.container.Name + "', SOURCE_USER = 'repl', " +
			"SOURCE_PASSWORD = '" + replicationPassword + "', SOURCE_AUTO_POSITION = 1, GET_SOURCE_PUBLIC_KEY = 1",
		"START REPLICA",
	} {
		replica.exec(t, statement)
	}

	faults := primary.faults(t, dir)

	harness.WaitUntil(t, time.Minute, "the injector's table on the replica", func() bool {
		var n int

		return replica.root.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+dbfaults.Schema+".items").Scan(&n) == nil && n >= 10
	})

	opts := withPlantedValues(serverOptions(), faults, replicationPassword)
	opts.FinReplies = fullCaptureInReply(4)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := replica.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, replica, monitorArgs(config, server, srv.APIKey()))
	harness.WaitUntil(t, 2*hostPeriod, "the first sample", func() bool { return len(samples(srv)) >= 1 })

	// A row inserted on the replica by hand conflicts with the same row inserted on the
	// primary, so the replica's applier stops and logs the statement it failed on.
	insert := "INSERT INTO " + dbfaults.Schema + ".items VALUES (100, '%[1]s-%[2]s-code', '%[1]s-%[2]s-note')"
	replica.exec(t, fmt.Sprintf(insert, faults.Prefix(), "replica"))
	primary.exec(t, fmt.Sprintf(insert, faults.Prefix(), "primary"))
	replica.waitForLog(t, "Error_code", time.Minute)

	agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")
	assert.Contains(t, replica.errorLogText(t), faults.Prefix()+"-primary-note", "the replica's raw error log")
	assertSamplesComplete(t, srv, 3)
	assertOnTheHost(t, srv)

	lines := logErrorLines(t, samples(srv))
	assert.Contains(t, lines, "Replica SQL for channel", "the samples' log_error_lines")
	assert.Contains(t, lines, "Error_code: MY-001062", "the samples' log_error_lines")

	sent := samples(srv)
	assert.Equal(t, []string{"1062"},
		columnValues(harness.Block(harness.RequestBody(t, sent[len(sent)-1]), "replica_status"), "Last_SQL_Errno"),
		"the last sample's replica_status")

	assertFullCapture(t, srv, res.Console, hostUploads())
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "myReplication")), "1062",
		"my_replication.txt as the server received it")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "myLogHistory")), "Replica SQL for channel",
		"my_log_history.txt as the server received it")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
