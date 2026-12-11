//go:build mysqlintegration

package mysql

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
