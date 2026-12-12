//go:build mysqlintegration

package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

func heldConnectionID(t *testing.T, cycle MonitorCycle) int64 {
	t.Helper()

	ctx, cancel := statementContext(context.Background())
	defer cancel()

	rows, err := cycle.Querier.Query(ctx, "SELECT CONNECTION_ID()")
	require.NoError(t, err)

	defer rows.Close()

	require.True(t, rows.Next())

	var connectionID int64
	require.NoError(t, rows.Scan(&connectionID))

	return connectionID
}

func TestMatrixMonitorHoldsOneConnectionForARun(t *testing.T) {
	restricted := matrixRoles[2]

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			ctx := context.Background()

			monitor := NewMonitor(matrixTarget(server, restricted))
			t.Cleanup(monitor.Close)

			first := monitor.Begin(ctx, time.Now(), 0, nil)
			require.True(t, first.Connected(), "%v", first.ConnectErr)
			firstID := heldConnectionID(t, first)
			assert.Equal(t, StatusComplete, monitor.End(first, true).Status)

			second := monitor.Begin(ctx, time.Now(), 0, nil)
			require.True(t, second.Connected())
			assert.Equal(t, first.Sample.CaptureID, second.Sample.CaptureID)
			assert.Equal(t, 2, second.Sample.Index)
			assert.Equal(t, firstID, heldConnectionID(t, second), "the same session: the connection is held")
			assert.True(t, second.Sample.Engine.Version.known(),
				"engine_version=%s, read by a user with no grants", second.Sample.EngineVersion)
			assert.Empty(t, second.Sample.Database, "no schema configured, so DATABASE() is NULL")
			monitor.End(second, true)

			_, err := rootDB(t, server).Exec(fmt.Sprintf("KILL CONNECTION %d", firstID))
			require.NoError(t, err)

			lost := monitor.Begin(ctx, time.Now(), 0, nil)
			require.True(t, lost.Connected(), "the cycle does not know yet")

			result := monitor.End(lost, false)
			assert.Equal(t, StatusConnectionLost, result.Status)
			assert.NotEmpty(t, result.ConnectionError)

			t.Logf("%s: connection_error=%q", server.service, result.ConnectionError)

			next := monitor.Begin(ctx, time.Now(), 0, nil)
			require.True(t, next.Connected(), "%v", next.ConnectErr)
			assert.NotEqual(t, first.Sample.CaptureID, next.Sample.CaptureID, "a new connection, a new run")
			assert.Equal(t, 1, next.Sample.Index)
			assert.NotEqual(t, firstID, heldConnectionID(t, next))
			assert.Equal(t, StatusComplete, monitor.End(next, true).Status)
		})
	}
}

func TestMatrixMonitorRefusedAtTheAccountsLimit(t *testing.T) {
	const (
		limited  = "yc_360_matrix_one_slot"
		password = "yc-one-slot-pw"
	)

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			root := rootDB(t, server)

			_, err := root.Exec("DROP USER IF EXISTS '" + limited + "'@'%'")
			require.NoError(t, err)

			_, err = root.Exec("CREATE USER '" + limited + "'@'%' IDENTIFIED BY '" + password + "' WITH MAX_USER_CONNECTIONS 1")
			require.NoError(t, err)

			t.Cleanup(func() { root.Exec("DROP USER IF EXISTS '" + limited + "'@'%'") })

			target := matrixTarget(server, matrixRole{user: limited, password: password})

			holder, err := Connect(context.Background(), target)
			require.NoError(t, err, "this connection uses up the account's limit of one")
			t.Cleanup(func() { holder.Close(context.Background()) })

			monitor := NewMonitor(target)
			t.Cleanup(monitor.Close)

			cycle := monitor.Begin(context.Background(), time.Now(), 0, nil)
			require.False(t, cycle.Connected())

			result := monitor.End(cycle, false)
			assert.Equal(t, StatusConnectFailed, result.Status)
			assert.Equal(t, "too_many_connections", result.ConnectError)
			assert.Equal(t, "Error 1226 (42000): User '"+limited+"' has exceeded the 'max_user_connections' resource "+
				"(current value: 1)", result.ConnectMessage)
			assert.NotContains(t, result.ConnectMessage, password)
			require.NotNil(t, cycle.Report)

			again := monitor.Begin(context.Background(), time.Now(), 0, nil)
			assert.Nil(t, again.Report, "the console says it once")
			assert.NotEqual(t, cycle.Sample.CaptureID, again.Sample.CaptureID, "each refused cycle is a run of its own")
		})
	}
}

func TestMatrixServersStartFromItsOwnClockMatchesTheAgentsAfterAFastRead(t *testing.T) {
	restricted := matrixRoles[2]

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			conn, err := Connect(context.Background(), matrixTarget(server, restricted))
			require.NoError(t, err)
			t.Cleanup(func() { conn.Close(context.Background()) })

			s := SampleContext{Clock: time.Now}

			if offset := clockOffset(t, conn, s); offset.Abs() > 500*time.Millisecond {
				t.Skipf("the server's clock is %s off the agent's, so the two starts cannot be compared", offset)
			}

			row, err := readSameHostRow(context.Background(), conn, s, VariantMySQL)
			require.NoError(t, err, "a user with no grants reads the statement")

			uptime, err := strconv.ParseInt(row.uptime, 10, 64)
			require.NoError(t, err, "Uptime=%q", row.uptime)

			facts := row.facts()
			statement := row.reads.End.Sub(row.reads.Start)
			byTheAgentsClock := row.reads.End.Add(-time.Duration(uptime) * time.Second)

			require.Less(t, statement, startTolerance)
			assert.WithinDuration(t, byTheAgentsClock, facts.serverStart, time.Second+statement,
				"the server's clock less Uptime, against the agent's clock less Uptime")
			assert.Equal(t, "/var/lib/mysql/", row.datadir)
			assert.NotEmpty(t, row.pidFile)
			assert.NotEmpty(t, row.socket)
			assert.NotEmpty(t, row.logError)

			t.Logf("%s: server start %s, by the agent's clock %s, statement %s", server.service,
				facts.serverStart.UTC().Format(time.RFC3339), byTheAgentsClock.UTC().Format(time.RFC3339Nano), statement)
		})
	}
}

// clockOffset is how far the server's clock is ahead of the agent's, measured at the
// middle of a read of the server's clock.
func clockOffset(t *testing.T, conn Querier, s SampleContext) time.Duration {
	t.Helper()

	res, err := read(context.Background(), conn, s, block{query: "SELECT UNIX_TIMESTAMP(NOW(6))"})
	require.NoError(t, err)
	require.Len(t, res.rows, 1)

	seconds, err := strconv.ParseFloat(res.rows[0][0], 64)
	require.NoError(t, err)

	middle := res.reads.Start.Add(res.reads.End.Sub(res.reads.Start) / 2)

	return time.Unix(0, int64(seconds*float64(time.Second))).Sub(middle)
}

func sampleMatrix(t *testing.T, sampler *Sampler) string {
	t.Helper()

	var file bytes.Buffer

	_, err := sampler.Sample(context.Background(), time.Now(), 0, &file, nil)
	require.NoError(t, err)

	return file.String()
}

func healthCheckLine(t *testing.T, file string) string {
	t.Helper()

	for _, line := range strings.Split(file, "\n") {
		if strings.Contains(line, " source=health_check ") {
			return line
		}
	}

	t.Fatalf("no health_check block in:\n%s", file)

	return ""
}

func TestMatrixSamplerWritesTheBlocksThatAreNotReads(t *testing.T) {
	monitor := matrixRoles[1]

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			sampler := NewSampler(matrixTarget(server, monitor), SamplerOptions{
				Interval: time.Minute, YC360Version: "matrix", Runner: "matrix-runner",
			})
			t.Cleanup(sampler.Monitor.Close)

			file := sampleMatrix(t, sampler)

			assert.Contains(t, file, " source=my_metadata_target ")
			assert.Contains(t, file, "target_username,yc_monitor\n")
			assert.Contains(t, file, " source=agent ")
			assert.Regexp(t, `agent_on_db_host,(yes|no)\n`, file, "the check reached an answer")

			line := healthCheckLine(t, file)
			assert.Contains(t, line, "status=OK")
			assert.Contains(t, line, "attempts_made=1 attempts_not_made=0")
			assert.Regexp(t, `monitoring_user_sessions=[1-9]\d* monitoring_user_limit=0 `, line,
				"the held connection is one of the user's sessions, and no limit is set")
			assert.Regexp(t, `\n1,\S+,[0-9.]+,[0-9.]+,,,\n`, file, "the attempt connected and answered")
		})
	}
}

func TestMatrixSamplerSendsARefusedMonitoringUserStatementOnceARun(t *testing.T) {
	restricted := matrixRoles[2]

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			sampler := NewSampler(matrixTarget(server, restricted), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			first := healthCheckLine(t, sampleMatrix(t, sampler))
			assert.Contains(t, first, "status=OK")
			assert.Contains(t, first, "monitoring_user_sessions= monitoring_user_limit= reason=permission_denied "+
				`error="Error 1142 (42000): SELECT command denied to user 'yc_restricted'@`)

			second := healthCheckLine(t, sampleMatrix(t, sampler))
			assert.Contains(t, second, "status=OK")
			assert.Contains(t, second, "monitoring_user_sessions= monitoring_user_limit= reason=permission_denied ts=",
				"remembered, not sent again")
		})
	}
}

// createMonitoringUser creates yc_m3 on server as the setup documentation has the
// monitoring user created, with its setup_actors row, and drops both when the test
// ends.
func createMonitoringUser(t *testing.T, root *sql.DB) matrixRole {
	t.Helper()

	user := matrixRole{user: "yc_m3", password: "yc-m3-pw", privileged: true}

	for _, statement := range []string{
		"DROP USER IF EXISTS 'yc_m3'@'%'",
		"DELETE FROM performance_schema.setup_actors WHERE USER = 'yc_m3'",
		"CREATE USER 'yc_m3'@'%' IDENTIFIED BY '" + user.password + "' REQUIRE SSL WITH MAX_USER_CONNECTIONS 6",
		"GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'yc_m3'@'%'",
		"GRANT SELECT ON performance_schema.* TO 'yc_m3'@'%'",
		"INSERT INTO performance_schema.setup_actors (HOST, USER, ROLE, ENABLED, HISTORY) VALUES ('%', 'yc_m3', '%', 'NO', 'NO')",
	} {
		_, err := root.Exec(statement)
		require.NoError(t, err, statement)
	}

	t.Cleanup(func() {
		root.Exec("DELETE FROM performance_schema.setup_actors WHERE USER = 'yc_m3'")
		root.Exec("DROP USER IF EXISTS 'yc_m3'@'%'")
	})

	return user
}

// values are a key,value block's values by key.
func (b sampleBlock) values() map[string]string {
	values := map[string]string{}
	for _, record := range b.records[1:] {
		values[record[0]] = record[1]
	}

	return values
}

func intValue(t *testing.T, value string) int64 {
	t.Helper()

	n, err := strconv.ParseInt(value, 10, 64)
	require.NoError(t, err, "%q is a whole number", value)

	return n
}

// m3ReadSources are the blocks that read the database, other than the server's facts.
var m3ReadSources = []string{
	"global_status", "events_statements_summary_global_by_event_name", "innodb_metrics", "wait_instruments",
	"threads_counts", "threads_by_application", "events_statements_summary_by_digest_overflow",
	"events_statements_summary_by_digest", "replica_status",
}

// digestCount is how many times the server has counted statements of query's shape,
// as root reads it from the digest table.
func digestCount(t *testing.T, root *sql.DB, query string) int64 {
	t.Helper()

	var count int64
	require.NoError(t, root.QueryRow(`SELECT COALESCE(SUM(COUNT_STAR), 0)
  FROM performance_schema.events_statements_summary_by_digest
 WHERE DIGEST = STATEMENT_DIGEST(?)`, query).Scan(&count))

	return count
}

func assertClosesComplete(t *testing.T, file string) {
	t.Helper()

	assert.Regexp(t, `\n# engine=mysql source=my_m3 [^\n]* status=complete samples_expected=1 samples_written=1 `, file)
}

func TestMatrixSamplerReadsEveryBlockAsTheDocumentedMonitoringUser(t *testing.T) {
	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			root := rootDB(t, server)
			user := createMonitoringUser(t, root)

			_, err := root.Exec("SELECT COUNT(*) FROM yc_app.orders WHERE customer_id = 7")
			require.NoError(t, err)

			sampler := NewSampler(matrixTarget(server, user), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			first := sampleMatrix(t, sampler)
			before := digestCount(t, root, m3GlobalStatusSQL)
			file := sampleMatrix(t, sampler)

			assert.Equal(t, before, digestCount(t, root, m3GlobalStatusSQL),
				"the setup_actors row keeps the agent's statements out of the digest table")

			for _, sample := range []string{first, file} {
				assertClosesComplete(t, sample)
				assert.NotContains(t, sample, "reason=", "every block is read")
				assert.NotContains(t, sample, "error=")
				assert.NotContains(t, sample, "unavailable=")
			}

			facts := blockOf(t, file, "my_metadata_server")
			values := facts.values()
			assert.Contains(t, facts.line, "status=OK rows=14 ")
			assert.Equal(t, "/var/lib/mysql/", values["datadir"])
			assert.Equal(t, "ON", values["performance_schema"])
			assert.Equal(t, "NO", values["agent_instrumented"], "the setup_actors row")
			assert.NotEmpty(t, values["server_uuid"])

			for _, consumer := range m3Consumers {
				assert.Contains(t, []string{"yes", "no"}, values[consumer+"_consumer"], consumer)
			}

			assert.ElementsMatch(t, []string{
				"Questions", "Innodb_row_lock_waits", "Innodb_row_lock_time", "Uptime", "Performance_schema_digest_lost",
				"Performance_schema_thread_instances_lost",
			}, blockOf(t, file, "global_status").column("Variable_name"))

			totals := blockOf(t, file, "events_statements_summary_global_by_event_name").rows()
			require.Len(t, totals, 1)
			assert.Positive(t, intValue(t, totals[0]["count_star"]))

			assert.ElementsMatch(t, []string{"lock_deadlocks", "lock_timeouts"}, blockOf(t, file, "innodb_metrics").column("name"))
			assert.Equal(t, []string{"client", "io", "latch"}, blockOf(t, file, "wait_instruments").column("wait_group"))
			assert.Len(t, blockOf(t, file, "threads_counts").rows(), 1)
			assert.Contains(t, healthCheckLine(t, file), "monitoring_user_limit=6 ")

			applications := blockOf(t, file, "threads_by_application")
			assert.Regexp(t, ` rows_total=\d+ `, applications.line)
			assert.NotContains(t, applications.column("PROCESSLIST_USER"), "yc_m3")

			digests := blockOf(t, file, "events_statements_summary_by_digest")
			assert.Regexp(t, ` truncated=false scope=cluster rows_total=[1-9]\d* `, digests.line)
			assert.Contains(t, digests.column("schema_name"), "", "root's statement ran in no schema")

			assert.Contains(t, blockOf(t, file, "events_statements_summary_by_digest_overflow").line, "status=OK ")
			assert.Contains(t, blockOf(t, file, "replica_status").line,
				"status=OK rows=0 truncated=false scope=cluster replication_covered=async ts=", "not a replica")
		})
	}
}

func TestMatrixSamplerStatementsReachTheDigestTableWithoutTheSetupActorsRow(t *testing.T) {
	monitor := matrixRoles[1]

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			root := rootDB(t, server)

			sampler := NewSampler(matrixTarget(server, monitor), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			sampleMatrix(t, sampler)
			before := digestCount(t, root, m3GlobalStatusSQL)
			file := sampleMatrix(t, sampler)

			assert.Equal(t, before+1, digestCount(t, root, m3GlobalStatusSQL), "one more count each cycle")
			assert.Equal(t, "YES", blockOf(t, file, "my_metadata_server").values()["agent_instrumented"])
			assert.NotContains(t, file, "reason=")
			assertClosesComplete(t, file)
		})
	}
}

func TestMatrixSamplerSendsEachRefusedReadOnceARun(t *testing.T) {
	restricted := matrixRoles[2]

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			sampler := NewSampler(matrixTarget(server, restricted), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			first := sampleMatrix(t, sampler)
			later := sampleMatrix(t, sampler)

			for _, file := range []string{first, later} {
				assertClosesComplete(t, file)

				variables := blockOf(t, file, "my_metadata_server")
				assert.Contains(t, variables.line, "status=OK rows=14 truncated=false scope=cluster reason=permission_denied ")
				assert.Equal(t, "/var/lib/mysql/", variables.values()["datadir"], "any user reads the variables")
				assert.Empty(t, variables.values()["agent_instrumented"])
				assert.Empty(t, variables.values()["statements_digest_consumer"])

				assert.Contains(t, blockOf(t, file, "global_status").line, "status=OK rows=6 truncated=false scope=cluster ts=")
			}

			assert.Contains(t, blockOf(t, first, "my_metadata_server").line, `reason=permission_denied error="Error 1142 (42000): `)
			assert.Regexp(t, `start_ts=\S+ end_ts=\S+ duration_ms=\d+ status=OK rows=14 truncated=false scope=cluster `+
				`reason=permission_denied ts=`, blockOf(t, later, "my_metadata_server").line,
				"the variables are read again; the refused statements are not sent")

			for _, source := range m3ReadSources[1:] {
				assert.Regexp(t, `start_ts=\S+ end_ts=\S+ duration_ms=\d+ status=OK rows=0 truncated=false scope=cluster `+
					`(replication_covered=async )?reason=permission_denied error="Error (1142|1227) \(42000\): `,
					blockOf(t, first, source).line, source)
				assert.Regexp(t, `start_ts= end_ts= duration_ms= status=OK rows=0 truncated=false scope=cluster `+
					`(replication_covered=async )?reason=permission_denied ts=`, blockOf(t, later, source).line,
					"%s is not sent again in the run", source)
			}
		})
	}
}

// clientSessions counts the server's client connections other than user's, as the
// session counts take them, on root's one connection.
func clientSessions(t *testing.T, root *sql.Conn, user string) int64 {
	t.Helper()

	var count int64
	require.NoError(t, root.QueryRowContext(context.Background(), `SELECT COUNT(*)
  FROM performance_schema.threads
 WHERE NAME = 'thread/sql/one_connection' AND PROCESSLIST_USER IS NOT NULL AND PROCESSLIST_USER <> ?
   AND PROCESSLIST_COMMAND NOT IN ('Binlog Dump', 'Binlog Dump GTID')`, user).Scan(&count))

	return count
}

// openIdleSessions opens n idle connections to server as root, closed when the test ends.
func openIdleSessions(t *testing.T, server matrixServer, n int) {
	t.Helper()

	app := rootDBOn(t, server, "yc_app")

	for range n {
		conn, err := app.Conn(context.Background())
		require.NoError(t, err)
		require.NoError(t, conn.PingContext(context.Background()))
		t.Cleanup(func() { conn.Close() })
	}
}

func TestMatrixSamplerCountsNoSessionOfTheMonitoringUser(t *testing.T) {
	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			root := rootDB(t, server)
			user := createMonitoringUser(t, root)
			openIdleSessions(t, server, 3)

			counter, err := root.Conn(context.Background())
			require.NoError(t, err)
			t.Cleanup(func() { counter.Close() })

			sampler := NewSampler(matrixTarget(server, user), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			sampleMatrix(t, sampler)

			before := clientSessions(t, counter, user.user)
			file := sampleMatrix(t, sampler)
			require.Equal(t, before, clientSessions(t, counter, user.user), "no client came or went during the cycle")

			counts := blockOf(t, file, "threads_counts").rows()[0]
			starting := intValue(t, counts["starting"])
			assert.LessOrEqual(t, starting, int64(1), "at most the health check's own login, which has no user yet")
			assert.Equal(t, before, intValue(t, counts["total"])-starting)
			assert.Regexp(t, `monitoring_user_sessions=[1-9]\d* `, healthCheckLine(t, file), "the held connection is the user's")

			var byApplication int64
			for _, row := range blockOf(t, file, "threads_by_application").rows() {
				assert.NotEqual(t, user.user, row["PROCESSLIST_USER"])
				byApplication += intValue(t, row["total"])
			}

			assert.Equal(t, before, byApplication)
		})
	}
}

// preparedTransaction is the XA transaction openLockWaitAndPreparedTransaction leaves
// prepared with no session.
const preparedTransaction = "yc_m3_matrix"

// openLockWaitAndPreparedTransaction leaves on server a transaction prepared and detached
// from its session, then, at least three seconds later, one session holding a row lock
// and another waiting for it, all undone when the test ends.
func openLockWaitAndPreparedTransaction(t *testing.T, server matrixServer) {
	t.Helper()

	ctx := context.Background()
	root := rootDB(t, server)

	// A run killed before its cleanups leaves the transaction prepared, holding its row lock.
	root.Exec("XA ROLLBACK '" + preparedTransaction + "'")

	xa := rootDBOn(t, server, "yc_app")
	for _, statement := range []string{
		"XA START '" + preparedTransaction + "'",
		"UPDATE orders SET status = 'prepared' WHERE id = 2",
		"XA END '" + preparedTransaction + "'",
		"XA PREPARE '" + preparedTransaction + "'",
	} {
		_, err := xa.Exec(statement)
		require.NoError(t, err, statement)
	}

	t.Cleanup(func() { root.Exec("XA ROLLBACK '" + preparedTransaction + "'") })
	require.NoError(t, xa.Close(), "the transaction stays prepared after its session ends")

	time.Sleep(3 * time.Second)

	app := rootDBOn(t, server, "yc_app")

	holder, err := app.Begin()
	require.NoError(t, err)
	t.Cleanup(func() { holder.Rollback() })

	_, err = holder.Exec("UPDATE orders SET status = 'held' WHERE id = 1")
	require.NoError(t, err)

	waiter, err := app.Conn(ctx)
	require.NoError(t, err)

	_, err = waiter.ExecContext(ctx, "SET SESSION innodb_lock_wait_timeout = 30")
	require.NoError(t, err)

	waited := make(chan error, 1)

	go func() {
		tx, err := waiter.BeginTx(ctx, nil)
		if err == nil {
			_, err = tx.Exec("UPDATE orders SET status = 'waiting' WHERE id = 1")
			tx.Rollback()
		}

		waited <- err
	}()

	t.Cleanup(func() {
		holder.Rollback()
		assert.NoError(t, <-waited, "the waiting update goes through once the lock is released")
		waiter.Close()
	})

	require.Eventually(t, func() bool {
		var waiting int
		require.NoError(t, root.QueryRow("SELECT COUNT(*) FROM information_schema.INNODB_TRX WHERE trx_state = 'LOCK WAIT'").Scan(&waiting))

		return waiting == 1
	}, 10*time.Second, 100*time.Millisecond, "the second update waits for the row lock")
}

// assertLockWaitAndPreparedTransaction checks the session counts of a cycle read while
// openLockWaitAndPreparedTransaction's transactions are open.
func assertLockWaitAndPreparedTransaction(t *testing.T, server matrixServer, user matrixRole) {
	t.Helper()

	sampler := NewSampler(matrixTarget(server, user), SamplerOptions{Interval: time.Minute})
	t.Cleanup(sampler.Monitor.Close)

	counts := blockOf(t, sampleMatrix(t, sampler), "threads_counts").rows()[0]

	assert.Equal(t, "1", counts["blocked"])
	assert.Equal(t, "1", counts["w_lock"], "a row lock wait is a lock wait whatever the consumers")
	assert.Equal(t, "1", counts["active"])
	assert.Equal(t, "1", counts["idle_in_txn"], "the session holding the lock")

	blockWait := intValue(t, counts["max_block_wait_seconds"])
	assert.GreaterOrEqual(t, blockWait, int64(0))
	assert.Less(t, blockWait, int64(60), "counted in UTC on both sides")

	oldest := intValue(t, counts["oldest_txn_age_seconds"])
	assert.GreaterOrEqual(t, oldest, int64(3), "the prepared transaction, which has no session")
	assert.Less(t, oldest, int64(60), "counted in UTC on both sides")

	t.Logf("%s: max_block_wait_seconds=%d oldest_txn_age_seconds=%d", server.service, blockWait, oldest)
}

func TestMatrixSamplerCountsALockWaitAndATransactionWithNoSession(t *testing.T) {
	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			user := createMonitoringUser(t, rootDB(t, server))

			openLockWaitAndPreparedTransaction(t, server)
			assertLockWaitAndPreparedTransaction(t, server, user)
		})
	}
}

// my84-tz, my84 with its system time zone at America/New_York; skipped unless up:
//
//	docker compose -f compose.mysql.yaml --profile tz up -d --wait my84-tz
var timezoneServer = matrixServer{service: "my84-tz", port: 13387, variant: VariantMySQL}

func TestMatrixSamplerAgesTransactionsOnAServerOutsideUTC(t *testing.T) {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", timezoneServer.port), time.Second)
	if err != nil {
		t.Skip("the tz profile is not up")
	}

	conn.Close()

	root := rootDB(t, timezoneServer)

	var zone string
	require.NoError(t, root.QueryRow("SELECT @@system_time_zone").Scan(&zone))
	require.Contains(t, []string{"EST", "EDT"}, zone)

	user := createMonitoringUser(t, root)

	openLockWaitAndPreparedTransaction(t, timezoneServer)
	assertLockWaitAndPreparedTransaction(t, timezoneServer, user)
}

// setWaitConsumer sets events_waits_current's ENABLED on server to enabled, and puts back
// what it was when the test ends.
func setWaitConsumer(t *testing.T, root *sql.DB, enabled string) {
	t.Helper()

	var was string
	require.NoError(t, root.QueryRow("SELECT ENABLED FROM performance_schema.setup_consumers WHERE NAME = 'events_waits_current'").Scan(&was))

	t.Cleanup(func() {
		root.Exec("UPDATE performance_schema.setup_consumers SET ENABLED = ? WHERE NAME = 'events_waits_current'", was)
	})

	_, err := root.Exec("UPDATE performance_schema.setup_consumers SET ENABLED = ? WHERE NAME = 'events_waits_current'", enabled)
	require.NoError(t, err)
}

// startSleepingSession runs SELECT SLEEP on its own connection to server until the test
// ends.
func startSleepingSession(t *testing.T, server matrixServer) {
	t.Helper()

	ctx := context.Background()
	root := rootDB(t, server)

	conn, err := rootDB(t, server).Conn(ctx)
	require.NoError(t, err)

	var id int64
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id))

	done := make(chan struct{})

	go func() {
		defer close(done)

		conn.ExecContext(ctx, "SELECT SLEEP(60)")
	}()

	t.Cleanup(func() {
		root.Exec(fmt.Sprintf("KILL QUERY %d", id))
		<-done
		conn.Close()
	})

	require.Eventually(t, func() bool {
		var state sql.NullString
		require.NoError(t, root.QueryRow("SELECT PROCESSLIST_STATE FROM performance_schema.threads WHERE PROCESSLIST_ID = ?", id).Scan(&state))

		return state.String == "User sleep"
	}, 10*time.Second, 100*time.Millisecond)
}

func TestMatrixSamplerCountsAnActiveSessionAsUnknownUntilTheWaitConsumerIsOn(t *testing.T) {
	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			root := rootDB(t, server)
			user := createMonitoringUser(t, root)
			startSleepingSession(t, server)

			sampler := NewSampler(matrixTarget(server, user), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			for _, tt := range []struct {
				enabled, consumer string
				cpu, unknown      string
			}{
				{enabled: "YES", consumer: "yes", cpu: "1", unknown: "0"},
				{enabled: "NO", consumer: "no", cpu: "0", unknown: "1"},
			} {
				setWaitConsumer(t, root, tt.enabled)

				file := sampleMatrix(t, sampler)
				counts := blockOf(t, file, "threads_counts").rows()[0]

				assert.Equal(t, tt.consumer, blockOf(t, file, "my_metadata_server").values()["events_waits_current_consumer"])
				assert.Equal(t, "1", counts["active"], "the sleeping session")
				assert.Equal(t, tt.cpu, counts["w_cpu"], "events_waits_current %s", tt.enabled)
				assert.Equal(t, tt.unknown, counts["w_unknown"], "events_waits_current %s", tt.enabled)
			}
		})
	}
}

// digestKeys are the schema_name/digest keys of a digest or digest text block's rows.
func digestKeys(block sampleBlock) []string {
	var keys []string
	for _, row := range block.rows() {
		keys = append(keys, row["schema_name"]+"/"+row["digest"])
	}

	return keys
}

func TestMatrixSamplerSendsEachDigestTextUntilAnUploadOfItIsAnswered200(t *testing.T) {
	conditions := make([]string, 400)
	for i := range conditions {
		conditions[i] = fmt.Sprintf("id = %d", i)
	}

	long := "SELECT SLEEP(1) AS yc_m3_cut_in_name FROM yc_app.orders WHERE " + strings.Join(conditions, " OR ") + " LIMIT 1"

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			ctx := context.Background()
			root := rootDB(t, server)

			var digest string
			require.NoError(t, root.QueryRow("SELECT STATEMENT_DIGEST(?)", long).Scan(&digest))

			rows, err := root.QueryContext(ctx, long)
			require.NoError(t, err)

			for rows.Next() {
			}

			require.NoError(t, rows.Close())

			sampler := NewSampler(matrixTarget(server, matrixRoles[1]), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			var file bytes.Buffer

			first, err := sampler.Sample(ctx, time.Now(), 0, &file, nil)
			require.NoError(t, err)

			listed := digestKeys(blockOf(t, file.String(), m3DigestsSource))
			texts := blockOf(t, file.String(), digestTextSource)

			assert.Equal(t, listed, digestKeys(texts), "the first cycle sends the text of every listed digest")
			assert.Regexp(t, ` redacted=\d+ text_cut=[1-9]\d* ts=`, texts.line)

			var whole string
			require.NoError(t, root.QueryRow(`SELECT DIGEST_TEXT FROM performance_schema.events_statements_summary_by_digest
 WHERE DIGEST = ?`, digest).Scan(&whole))
			require.Greater(t, len(whole), 1000)
			require.Equal(t, 1, strings.Count(string([]rune(whole)[:1000]), "`")%2, "the cut falls inside a name")

			var written string
			for _, row := range texts.rows() {
				if row["digest"] == digest {
					written = row["digest_text"]
				}
			}

			assert.Equal(t, string([]rune(whole)[:1000])+"...", written, "the read's 1,000 characters and three dots")

			sampler.Uploaded(first, false)
			file.Reset()

			second, err := sampler.Sample(ctx, time.Now(), 0, &file, nil)
			require.NoError(t, err)

			listed = digestKeys(blockOf(t, file.String(), m3DigestsSource))
			assert.Subset(t, digestKeys(blockOf(t, file.String(), digestTextSource)), digestKeys(texts),
				"an upload not answered 200 acknowledges nothing")

			sampler.Uploaded(second, true)

			third := sampleMatrix(t, sampler)
			if !strings.Contains(third, " source="+digestTextSource+" ") {
				return
			}

			for _, key := range digestKeys(blockOf(t, third, digestTextSource)) {
				assert.NotContains(t, listed, key, "a text acknowledged in the run is not sent again")
			}
		})
	}
}

// digestsSince returns the digests of the statements the server counted under schema at or
// after since, a time serverTime returned.
func digestsSince(t *testing.T, root *sql.DB, schema, since string) []string {
	t.Helper()

	rows, err := root.Query(`SELECT DIGEST
  FROM performance_schema.events_statements_summary_by_digest
 WHERE SCHEMA_NAME = ? AND DIGEST IS NOT NULL AND UNIX_TIMESTAMP(LAST_SEEN) >= ?`, schema, since)
	require.NoError(t, err)
	defer rows.Close()

	var digests []string

	for rows.Next() {
		var digest string
		require.NoError(t, rows.Scan(&digest))

		digests = append(digests, digest)
	}

	require.NoError(t, rows.Err())

	return digests
}

// serverTime returns the server's clock as UNIX_TIMESTAMP(NOW(6)) gives it.
func serverTime(t *testing.T, root *sql.DB) string {
	t.Helper()

	var now string
	require.NoError(t, root.QueryRow("SELECT UNIX_TIMESTAMP(NOW(6))").Scan(&now))

	return now
}

func TestMatrixSamplerListsTheDigestOfEachStatementItsCyclesSend(t *testing.T) {
	monitor := matrixRoles[1]

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			root := rootDB(t, server)

			target := matrixTarget(server, monitor)
			target.Database = "performance_schema"

			sampler := NewSampler(target, SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			since := serverTime(t, root)
			first := sampleMatrix(t, sampler)

			listed := blockOf(t, first, m3OwnDigestsSource)
			digests := listed.column("digest")

			assert.Len(t, digests, len(ownStatements(Facts{})), "one row for each statement")
			assert.ElementsMatch(t, slices.Compact(slices.Sorted(slices.Values(digests))),
				digestsSince(t, root, target.Database, since),
				"the listed digests are exactly the rows the first cycle's statements made")
			assert.Equal(t, slices.Repeat([]string{target.Database}, len(digests)), listed.column("schema_name"))

			since = serverTime(t, root)
			later := sampleMatrix(t, sampler)

			assert.Equal(t, listed.rows(), blockOf(t, later, m3OwnDigestsSource).rows(), "the run writes the list it read")
			assert.Subset(t, digests, digestsSince(t, root, target.Database, since), "a later cycle sends only listed statements")

			assertClosesComplete(t, first)
			assertClosesComplete(t, later)
		})
	}
}

// querierWithHook is a held connection that calls before with each statement before
// sending it.
type querierWithHook struct {
	Querier

	before func(query string)
}

func (q querierWithHook) Query(ctx context.Context, query string) (Rows, error) {
	q.before(query)

	return q.Querier.Query(ctx, query)
}

// beforeEachStatement makes sampler's held connection call before with each statement
// before sending it.
func beforeEachStatement(sampler *Sampler, before func(query string)) {
	dial := sampler.Monitor.Engine.Dial

	sampler.Monitor.Engine.Dial = func(ctx context.Context) (Querier, dbcore.Closer, error) {
		q, closer, err := dial(ctx)
		if err != nil {
			return nil, nil, err
		}

		return querierWithHook{Querier: q, before: before}, closer, nil
	}
}

func TestMatrixSamplerStoppedDuringAReadFinishesThatReadAndKeepsItsConnection(t *testing.T) {
	monitor := matrixRoles[1]

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			sampler := NewSampler(matrixTarget(server, monitor), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			stopping, stop := context.WithCancel(context.Background())
			defer stop()

			var sentAfterStop []string

			beforeEachStatement(sampler, func(query string) {
				if stopping.Err() != nil {
					sentAfterStop = append(sentAfterStop, query)
				}

				if query == m3GlobalStatusSQL {
					stop()
				}
			})

			var file bytes.Buffer

			first, err := sampler.Sample(stopping, time.Now(), 0, &file, nil)
			require.NoError(t, err)

			assert.Equal(t, StatusCancelled, first.Status)
			assert.Empty(t, sentAfterStop, "no read starts after the stop")
			require.NotEmpty(t, first.BlocksNotRead)
			assert.Equal(t, "events_statements_summary_global_by_event_name", first.BlocksNotRead[0],
				"the next read is the first listed as not read")
			assert.Contains(t, blockOf(t, file.String(), "global_status").line, " status=OK rows=6 ",
				"the read running at the stop runs to its end")

			second := sampleMatrix(t, sampler)

			assert.Contains(t, second, "\n# sample_id=2 source=my_metadata_server ", "the connection was kept, so the run goes on")
			assertClosesComplete(t, second)
		})
	}
}

func TestMatrixSamplerPastItsDeadlineStartsNoDigestReadAndKeepsItsConnection(t *testing.T) {
	monitor := matrixRoles[1]

	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			sampler := NewSampler(matrixTarget(server, monitor), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			start := time.Now()

			var pastDeadline atomic.Bool

			beforeEachStatement(sampler, func(query string) {
				if query == m3DigestOverflowSQL {
					pastDeadline.Store(true)
				}
			})

			sampler.Now = func() time.Time {
				if pastDeadline.Load() {
					return start.Add(time.Minute - dbcore.DeadlineMargin(time.Minute))
				}

				return time.Now()
			}

			var file bytes.Buffer

			first, err := sampler.Sample(context.Background(), start, 0, &file, nil)
			require.NoError(t, err)

			assert.Equal(t, StatusDeadlineExceeded, first.Status)
			assert.Equal(t, []string{m3DigestsSource, m3OwnDigestsSource, "replica_status"}, first.BlocksNotRead)
			assert.NotContains(t, file.String(), " source=events_statements_summary_by_digest_text ",
				"no digest read, so no text to send")
			assert.Contains(t, blockOf(t, file.String(), "events_statements_summary_by_digest_overflow").line, " status=OK ")

			sampler.Now = nil
			second := sampleMatrix(t, sampler)

			assert.Contains(t, second, "\n# sample_id=2 source=my_metadata_server ", "the connection was kept, so the run goes on")
			assertClosesComplete(t, second)
		})
	}
}

// logBlockOf returns the log_error_lines block's sample line and its text.
func logBlockOf(t *testing.T, file string) (line, text string) {
	t.Helper()

	lines := strings.Split(file, "\n")

	for i, l := range lines {
		if !strings.HasPrefix(l, "# sample_id=") || !strings.Contains(l, " source=log_error_lines ") {
			continue
		}

		end := i + 1
		for end < len(lines) && !strings.HasPrefix(lines[end], "# capture_id=") && !strings.HasPrefix(lines[end], "# engine=") {
			end++
		}

		return l, strings.Join(lines[i+1:end], "\n")
	}

	t.Fatalf("no log_error_lines block in:\n%s", file)

	return "", ""
}

// causeDuplicateKeyError creates an event that inserts a row whose key already exists, which
// the server logs as an [ERROR] entry quoting the key, and drops the schema when the test
// ends.
func causeDuplicateKeyError(t *testing.T, root *sql.DB) {
	t.Helper()

	for _, statement := range []string{
		"DROP DATABASE IF EXISTS yc_logtest",
		"CREATE DATABASE yc_logtest",
		"CREATE TABLE yc_logtest.orders (id INT PRIMARY KEY)",
		"INSERT INTO yc_logtest.orders VALUES (774411)",
		"SET GLOBAL event_scheduler = ON",
		"CREATE EVENT yc_logtest.duplicate_insert ON SCHEDULE AT CURRENT_TIMESTAMP ON COMPLETION NOT PRESERVE " +
			"DO INSERT INTO yc_logtest.orders VALUES (774411)",
	} {
		_, err := root.Exec(statement)
		require.NoError(t, err, statement)
	}

	t.Cleanup(func() { root.Exec("DROP DATABASE IF EXISTS yc_logtest") })
}

func TestMatrixSamplerWritesAnErrorTheServerLogsWithItsValuesReplaced(t *testing.T) {
	for _, server := range selectedServers(t) {
		t.Run(server.service, func(t *testing.T) {
			sampler := NewSampler(matrixTarget(server, matrixRoles[1]), SamplerOptions{Interval: time.Minute})
			t.Cleanup(sampler.Monitor.Close)

			first, _ := logBlockOf(t, sampleMatrix(t, sampler))
			require.Contains(t, first, " log_access=direct ", "the matrix's logs are readable from the host")
			require.Contains(t, first, " matched=0 ", "the first cycle opens the log at its end")

			causeDuplicateKeyError(t, rootDB(t, server))

			deadline := time.Now().Add(15 * time.Second)

			for {
				line, text := logBlockOf(t, sampleMatrix(t, sampler))

				if strings.Contains(text, "[MY-010045]") {
					assert.Regexp(t, `\[ERROR\] \[MY-010045\] \[Server\] Event Scheduler: \[root@%\]\[yc_logtest\.duplicate_insert\] `+
						`Duplicate entry '<redacted>'\n?$`, text)
					assert.NotContains(t, text, "774411")
					assert.Regexp(t, ` matched=[1-9]\d* `, line)
					assert.Regexp(t, ` redacted=[1-9]\d* `, line)

					return
				}

				require.True(t, time.Now().Before(deadline), "no event error within 15s; the last block:\n%s\n%s", line, text)
				time.Sleep(500 * time.Millisecond)
			}
		})
	}
}
