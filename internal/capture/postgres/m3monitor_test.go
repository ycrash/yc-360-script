package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

var testCycleStart = time.Date(2026, 11, 16, 9, 12, 0, 0, time.UTC)

// testMonitorWith returns a monitor whose cycles connect through dial.
func testMonitorWith(dial connectFunc) *Monitor {
	monitor := newMonitor(testTarget(), dial)
	monitor.NewCaptureID = func() string { return testCaptureID }

	return monitor
}

func TestMonitorRefusedForWantOfASlotForwardsTheServersMessage(t *testing.T) {
	tooMany := classifyConnectError(fmt.Errorf("failed to connect to `user=ycrash_monitor database=orders_db`: %w",
		errors.Join(
			fmt.Errorf("[::1]:5432: %w", &pgconn.PgError{Severity: "FATAL", Code: invalidAuthorization, Message: "no pg_hba.conf entry"}),
			fmt.Errorf("127.0.0.1:5432: %w", &pgconn.PgError{Severity: "FATAL", Code: "53300", Message: `too many connections for role "ycrash_monitor"`}),
		)))

	monitor := testMonitorWith(func(context.Context, Target) (windowConn, error) { return nil, tooMany })

	cycle := monitor.Begin(context.Background(), testCycleStart, 0, nil)
	require.False(t, cycle.Connected())

	assert.Equal(t, dbcore.CycleResult{
		Status:         StatusConnectFailed,
		ConnectError:   "too_many_connections",
		ConnectMessage: `FATAL: too many connections for role "ycrash_monitor" (SQLSTATE 53300)`,
	}, monitor.End(cycle, false), "the bare word, and beside it whose limit it was, in the server's words")

	require.NotNil(t, cycle.Report)
	assert.Equal(t, DescribeConnectFailure(tooMany, testTarget()), cycle.Report.ConnectFailure,
		"the console explains it as the full capture does")
	assert.Contains(t, cycle.Report.Detail, "SQLSTATE 53300")
}

func TestMonitorRefusedLoginWritesTheErrorWithNoMessage(t *testing.T) {
	refused := fmt.Errorf("failed to connect to `user=ycrash_monitor database=orders_db`: password %s: %w",
		testPassword, &pgconn.PgError{Severity: "FATAL", Code: invalidPassword, Message: `password authentication failed for user "ycrash_monitor"`})

	monitor := testMonitorWith(func(context.Context, Target) (windowConn, error) { return nil, refused })

	result := monitor.End(monitor.Begin(context.Background(), testCycleStart, 0, nil), false)

	assert.Equal(t, StatusConnectFailed, result.Status)
	assert.Contains(t, result.ConnectError, "(SQLSTATE 28P01)", "any other refusal is the error itself")
	assert.NotContains(t, result.ConnectError, testPassword)
	assert.Empty(t, result.ConnectMessage, "connect_message= is only for too_many_connections")
}

func TestMonitorNamesTheTargetAndTheConnectionsFactsEveryCycle(t *testing.T) {
	conn := newFakeWindowConn()
	dials := 0

	monitor := testMonitorWith(func(context.Context, Target) (windowConn, error) {
		dials++

		return conn, nil
	})

	first := monitor.Begin(context.Background(), testCycleStart, 0, nil)
	monitor.End(first, true)

	assert.Equal(t, "orders-primary", first.Sample.TargetID)
	assert.Equal(t, testCaptureID, first.Sample.CaptureID)
	assert.Equal(t, "orders_db", first.Sample.Database)
	assert.Equal(t, "16401", first.Sample.Engine.DBID)
	assert.Equal(t, "170004", first.Sample.EngineVersion)

	conn.engineVersion = "170005"

	second := monitor.Begin(context.Background(), testCycleStart.Add(time.Minute), 0, nil)

	assert.Equal(t, 1, dials, "the connection is held")
	assert.Equal(t, 2, second.Sample.Index)
	assert.Equal(t, "170005", second.Sample.EngineVersion, "read again, not remembered")
	assert.Same(t, conn, second.Querier)
}

func TestMonitorLostConnectionWritesTheFirstErrorItMet(t *testing.T) {
	conn := newFakeWindowConn()

	monitor := testMonitorWith(func(context.Context, Target) (windowConn, error) { return conn, nil })

	cycle := monitor.Begin(context.Background(), testCycleStart, 0, nil)

	conn.lost = true
	conn.lossErr = &pgconn.PgError{Severity: "FATAL", Code: "57P01", Message: "terminating connection due to administrator command"}

	assert.Equal(t, dbcore.CycleResult{
		Status:          StatusConnectionLost,
		ConnectionError: "FATAL: terminating connection due to administrator command (SQLSTATE 57P01)",
	}, monitor.End(cycle, false))

	assert.True(t, conn.closed)
}

func TestConnectMessageText(t *testing.T) {
	target := testTarget()

	assert.Empty(t, ConnectMessageText(nil, target))
	assert.Empty(t, ConnectMessageText(&pgconn.PgError{Severity: "FATAL", Code: invalidPassword, Message: "no"}, target))

	assert.Equal(t, "FATAL: sorry, too many clients already (SQLSTATE 53300)",
		ConnectMessageText(classifyConnectError(&pgconn.PgError{
			Severity: "FATAL", Code: "53300", Message: "sorry, too many clients already",
		}), target))

	assert.Equal(t, `FATAL: too many connections for role "<redacted>" (SQLSTATE 53300)`,
		ConnectMessageText(&pgconn.PgError{
			Severity: "FATAL", Code: "53300", Message: `too many connections for role "` + testPassword + `"`,
		}, target), "the password never leaves, whatever the message holds")
}
