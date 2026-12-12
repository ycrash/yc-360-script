package mysql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

const (
	testCaptureID       = "9d1c7e20-55aa-4f0b-8c3e-2b7f6a1d4e88"
	testMonitorPassword = "m3-test-password"
)

var testCycleStart = time.Date(2026, 11, 16, 9, 12, 0, 0, time.UTC)

func testMonitorTarget() Target {
	return Target{
		ID:       "orders-primary",
		Host:     "db.internal",
		Port:     3306,
		Database: "orders_db",
		Username: "yc_monitor",
		Password: testMonitorPassword,
	}
}

// fakeHeldConn is M3's held connection: identify reads its fields, other statements
// go to its fakeQuerier, and a test can mark it lost as the driver does.
type fakeHeldConn struct {
	*fakeQuerier

	database          any
	version           string
	performanceSchema string

	// identifyErr, unless nil, fails identifySQL.
	identifyErr error

	closed  bool
	lost    bool
	lossErr error

	// digestsRead are the statements whose digest was read, which sent leaves out;
	// digestErr, unless nil, fails each digest read.
	digestsRead []string
	digestErr   error
}

func newFakeHeldConn() *fakeHeldConn {
	return &fakeHeldConn{fakeQuerier: &fakeQuerier{}, database: "orders_db", version: "8.4.13", performanceSchema: "1"}
}

func (c *fakeHeldConn) Query(ctx context.Context, query string) (Rows, error) {
	if statement, ok := digestReadStatement(query); ok {
		c.digestsRead = append(c.digestsRead, statement)

		if c.digestErr != nil {
			return nil, c.digestErr
		}

		return &fakeRows{columns: []string{"digest"}, rows: [][]any{{fakeDigest(statement)}}}, nil
	}

	if query != identifySQL {
		return c.fakeQuerier.Query(ctx, query)
	}

	c.sent = append(c.sent, query)

	if c.identifyErr != nil {
		return nil, c.identifyErr
	}

	return &fakeRows{
		columns: []string{"DATABASE()", "VERSION()", "@@version_comment", "@@performance_schema"},
		rows:    [][]any{{c.database, c.version, "MySQL Community Server - GPL", c.performanceSchema}},
	}, nil
}

// fakeDigest returns the fake's digest of statement, a different value for each statement.
func fakeDigest(statement string) string {
	sum := sha256.Sum256([]byte(statement))

	return hex.EncodeToString(sum[:])
}

// digestReadStatement returns the statement a digest read quotes, and whether query is one.
func digestReadStatement(query string) (string, bool) {
	quoted, ok := strings.CutPrefix(query, "SELECT STATEMENT_DIGEST('")
	if !ok {
		return "", false
	}

	quoted, ok = strings.CutSuffix(quoted, "') AS digest")

	return strings.ReplaceAll(quoted, "''", "'"), ok
}

func (c *fakeHeldConn) Close(context.Context) error {
	c.closed = true

	return nil
}

func (c *fakeHeldConn) Lost() bool { return c.lost }

func (c *fakeHeldConn) LossError() error { return c.lossErr }

func dialTo(conn *fakeHeldConn) dialFunc {
	return func(context.Context) (Querier, dbcore.Closer, error) { return conn, conn, nil }
}

// dialInTurn returns a dial that uses each of dials once, in order.
func dialInTurn(dials ...dialFunc) dialFunc {
	return func(ctx context.Context) (Querier, dbcore.Closer, error) {
		dial := dials[0]
		dials = dials[1:]

		return dial(ctx)
	}
}

func refuseWith(err error) dialFunc {
	return func(context.Context) (Querier, dbcore.Closer, error) { return nil, nil, err }
}

// testMonitorWith returns a monitor for target whose cycles connect through dial and
// whose runs are named run-1, run-2 and on.
func testMonitorWith(target Target, dial dialFunc) *Monitor {
	monitor := newMonitor(target, dial)
	runs := 0
	monitor.NewCaptureID = func() string {
		runs++

		return "run-" + strconv.Itoa(runs)
	}

	return monitor
}

func mysqlError(number uint16, sqlState, message string) *gomysql.MySQLError {
	serverErr := &gomysql.MySQLError{Number: number, Message: message}
	copy(serverErr.SQLState[:], sqlState)

	return serverErr
}

func tooManyConnections() error {
	return classifyConnectError(mysqlError(errConCount, "08004", "Too many connections"), &keyRequestGuard{})
}

func TestMonitorRefusedForTooManyConnectionsWritesTheServersMessage(t *testing.T) {
	target := testMonitorTarget()
	refused := tooManyConnections()
	monitor := testMonitorWith(target, refuseWith(refused))

	cycle := monitor.Begin(context.Background(), testCycleStart, 0, nil)
	require.False(t, cycle.Connected())

	assert.Equal(t, dbcore.CycleResult{
		Status:         StatusConnectFailed,
		ConnectError:   "too_many_connections",
		ConnectMessage: "Error 1040 (08004): Too many connections",
	}, monitor.End(cycle, false), "too_many_connections, and beside it the server's error with its number")

	require.NotNil(t, cycle.Report)
	assert.Equal(t, DescribeConnectFailure(refused, target), cycle.Report.ConnectFailure,
		"the console explains it as the full capture does")
	assert.Contains(t, cycle.Report.Detail, "Error 1040")
}

func TestMonitorRefusedLoginWritesTheErrorWithNoMessage(t *testing.T) {
	refused := fmt.Errorf("login with password %s: %w", testMonitorPassword,
		mysqlError(errAccessDenied, "28000", "Access denied for user 'yc_monitor'@'10.0.0.5' (using password: YES)"))
	monitor := testMonitorWith(testMonitorTarget(), refuseWith(refused))

	result := monitor.End(monitor.Begin(context.Background(), testCycleStart, 0, nil), false)

	assert.Equal(t, StatusConnectFailed, result.Status)
	assert.Contains(t, result.ConnectError, "Error 1045 (28000)", "any other refusal is the error itself")
	assert.NotContains(t, result.ConnectError, testMonitorPassword)
	assert.Empty(t, result.ConnectMessage, "connect_message= is only for too_many_connections")
}

func TestMonitorNamesTheTargetAndTheConnectionsFactsEveryCycle(t *testing.T) {
	conn := newFakeHeldConn()
	dials := 0
	monitor := testMonitorWith(testMonitorTarget(), func(context.Context) (Querier, dbcore.Closer, error) {
		dials++

		return conn, conn, nil
	})

	first := monitor.Begin(context.Background(), testCycleStart, 0, nil)
	monitor.End(first, true)

	assert.Equal(t, "orders-primary", first.Sample.TargetID)
	assert.Equal(t, "run-1", first.Sample.CaptureID)
	assert.Equal(t, "orders_db", first.Sample.Database)
	assert.Equal(t, "8.4.13", first.Sample.EngineVersion)
	assert.Equal(t, Version{8, 4, 13}, first.Sample.Engine.Version)

	conn.version = "8.4.14"
	conn.database = "orders_archive"

	second := monitor.Begin(context.Background(), testCycleStart.Add(time.Minute), 0, nil)

	assert.Equal(t, 1, dials, "the connection is held")
	assert.Equal(t, 2, second.Sample.Index)
	assert.Equal(t, "8.4.14", second.Sample.EngineVersion, "read again, not remembered")
	assert.Equal(t, "orders_archive", second.Sample.Database, "read again, not remembered")
	assert.Same(t, conn, second.Querier)
}

func TestMonitorNamesTheConnectionsSchemaOrElseTheConfiguredOne(t *testing.T) {
	target := testMonitorTarget()
	target.Database = "Orders_DB"

	conn := newFakeHeldConn()
	conn.database = "orders_db"

	connected := testMonitorWith(target, dialTo(conn)).Begin(context.Background(), testCycleStart, 0, nil)
	assert.Equal(t, "orders_db", connected.Sample.Database,
		"DATABASE(), which a server with lower_case_table_names=1 lowercases")

	refused := testMonitorWith(target, refuseWith(tooManyConnections())).Begin(context.Background(), testCycleStart, 0, nil)
	assert.Equal(t, "Orders_DB", refused.Sample.Database, "as configured, where no connection says which schema it reached")
	assert.Empty(t, refused.Sample.EngineVersion)
}

func TestMonitorWritesNoDatabaseWhereTheTargetNamesNone(t *testing.T) {
	target := testMonitorTarget()
	target.Database = ""

	conn := newFakeHeldConn()
	conn.database = nil

	connected := testMonitorWith(target, dialTo(conn)).Begin(context.Background(), testCycleStart, 0, nil)
	assert.Empty(t, connected.Sample.Database, "DATABASE() is NULL on a connection opened with no schema")

	refused := testMonitorWith(target, refuseWith(tooManyConnections())).Begin(context.Background(), testCycleStart, 0, nil)
	assert.Empty(t, refused.Sample.Database)
}

func TestMonitorStartsANewRunAfterALostConnection(t *testing.T) {
	first := newFakeHeldConn()
	second := newFakeHeldConn()
	conns := []*fakeHeldConn{first, second}
	monitor := testMonitorWith(testMonitorTarget(), func(context.Context) (Querier, dbcore.Closer, error) {
		conn := conns[0]
		conns = conns[1:]

		return conn, conn, nil
	})

	cycle := monitor.Begin(context.Background(), testCycleStart, 0, nil)
	cycle.Run.MarkRefused("replica_status")
	monitor.End(cycle, true)

	cycle = monitor.Begin(context.Background(), testCycleStart.Add(3*time.Minute), 2, nil)
	assert.Equal(t, "run-1", cycle.Sample.CaptureID)
	assert.Equal(t, 4, cycle.Sample.Index, "inside a run a skipped cycle uses up its sample_id")
	assert.True(t, cycle.Run.Refused["replica_status"], "a refusal is remembered for the run")

	first.lost = true
	first.lossErr = mysqlError(4031, "HY000", "The client was disconnected by the server because of inactivity.")

	assert.Equal(t, dbcore.CycleResult{
		Status:          StatusConnectionLost,
		SamplesWritten:  1,
		ConnectionError: "Error 4031 (HY000): The client was disconnected by the server because of inactivity.",
	}, monitor.End(cycle, true))
	assert.True(t, first.closed)

	cycle = monitor.Begin(context.Background(), testCycleStart.Add(4*time.Minute), 0, nil)
	assert.Equal(t, "run-2", cycle.Sample.CaptureID, "a new connection, a new run")
	assert.Equal(t, 1, cycle.Sample.Index)
	assert.Same(t, second, cycle.Querier)
	assert.Empty(t, cycle.Run.Refused, "a new run tries every refused statement again")
}

func TestConnectMessageText(t *testing.T) {
	target := testMonitorTarget()
	guard := &keyRequestGuard{}

	assert.Empty(t, ConnectMessageText(nil, target))
	assert.Empty(t, ConnectMessageText(mysqlError(errAccessDenied, "28000", "Access denied"), target))
	assert.Empty(t, ConnectMessageText(mysqlError(errConCount, "08004", "Too many connections"), target),
		"only beside too_many_connections, which Connect's classification gives")

	assert.Equal(t, "Error 1040 (08004): Too many connections", ConnectMessageText(tooManyConnections(), target))
	assert.Equal(t, "Error 1203 (42000): User yc_monitor already has more than 'max_user_connections' active connections",
		ConnectMessageText(classifyConnectError(mysqlError(errTooManyUserConns, "42000",
			"User yc_monitor already has more than 'max_user_connections' active connections"), guard), target))
	assert.Equal(t, "Error 1226 (42000): User '<redacted>' has exceeded the 'max_user_connections' resource (current value: 2)",
		ConnectMessageText(classifyConnectError(mysqlError(errUserLimit, "42000",
			"User '"+testMonitorPassword+"' has exceeded the 'max_user_connections' resource (current value: 2)"), guard), target),
		"the password never leaves, whatever the message holds")
}
