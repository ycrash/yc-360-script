package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSamplerCountedReadCutAtItsLimit(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3ByApplicationSQL] = fakeAnswer{rows: [][]any{
		append([]any{ptr("order-service"), ptr("app_rw"), ptr("10.0.4.21")}, int64s(7, 22, 6, 35, 63)...),
		append([]any{ptr("reporting-job"), nil, nil}, int64s(2, 8, 0, 10, 63)...),
	}}

	header, body, ok := sampleBlockOf(t, sampleWith(t, conn), "pg_stat_activity_by_application")
	require.True(t, ok)

	assert.Equal(t, "true", header["truncated"])
	assert.Equal(t, "2", header["groups_written"])
	assert.Equal(t, "63", header["groups_total"])
	assert.Equal(t, []string{
		"application_name,usename,client_addr,active,idle,idle_in_txn,total",
		"order-service,app_rw,10.0.4.21,7,22,6,35",
		"reporting-job,,,2,8,0,10",
	}, body, "the count of groups is not a column")
}

func TestSamplerCountedReadThatFails(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3DatabaseSQL] = fakeAnswer{err: statementTimedOut()}

	header, body, ok := sampleBlockOf(t, sampleWith(t, conn), "pg_stat_database")
	require.True(t, ok)

	assert.Equal(t, statusTimeout, header["status"])
	assert.Equal(t, "0", header["rows"])
	assert.Contains(t, header, "databases_written", "not read, so written empty")
	assert.Empty(t, header["databases_written"])
	assert.Empty(t, header["databases_total"])
	assert.Equal(t, "ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", header["error"])
	assert.Len(t, body, 1, "the column line alone")
}

func TestSamplerHealthCheckMonitoringUserUnread(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3MonitoringUserSQL] = fakeAnswer{err: statementTimedOut()}

	header, _, ok := sampleBlockOf(t, sampleWith(t, conn), "health_check")
	require.True(t, ok)

	assert.Equal(t, statusTimeout, header["status"])
	assert.Contains(t, header, "monitoring_user_sessions")
	assert.Empty(t, header["monitoring_user_sessions"])
	assert.Empty(t, header["monitoring_user_limit"])
	assert.Equal(t, "ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", header["error"])
}

func TestPingEndsByTheStatementDeadline(t *testing.T) {
	conn := &fakeAttemptConn{attempts: &testAttempts{}}

	sent := time.Now()
	require.NoError(t, ping(context.Background(), conn))

	assert.WithinDuration(t, sent.Add(StatementDeadline), conn.deadline, time.Second,
		"a connection that stops answering after the connect does not hold the cycle")
}
