//go:build mysqlintegration

package mysql

import (
	"context"
	"database/sql"
	"fmt"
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

	var id sql.NullString
	require.NoError(t, rows.Scan(&id))

	var connectionID int64

	_, err = fmt.Sscan(id.String, &connectionID)
	require.NoError(t, err)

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
			require.NoError(t, err, "the account's one slot")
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
