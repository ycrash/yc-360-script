package mysql

import (
	"context"

	"yc-agent/internal/capture/dbcore"
)

// healthCheckSQL is the statement each health check attempt runs on its connection.
const healthCheckSQL = "SELECT 1"

// monitoringUserSQL reads the monitoring user's sessions, by name across its accounts,
// and the signed-in account's connection limit, or the global one, 0 where none is set.
const monitoringUserSQL = `WITH me AS (SELECT COALESCE((SELECT PROCESSLIST_USER FROM performance_schema.threads
                              WHERE PROCESSLIST_ID = CONNECTION_ID()),
                             LEFT(USER(), CHAR_LENGTH(USER()) - CHAR_LENGTH(SUBSTRING_INDEX(USER(), '@', -1)) - 1)) AS usr)
SELECT (SELECT COUNT(*) FROM performance_schema.threads
         WHERE TYPE = 'FOREGROUND'
           AND PROCESSLIST_USER = (SELECT usr FROM me)) AS monitoring_user_sessions,
       @@session.max_user_connections                  AS monitoring_user_limit`

// monitoringUserStatement is the monitoring user's read in RunState.Refused.
const monitoringUserStatement = "monitoring_user"

// m3HealthCheckBlock returns the sample's health_check block.
func m3HealthCheckBlock() *dbcore.HealthCheckBlock[Querier, Facts] {
	return &dbcore.HealthCheckBlock[Querier, Facts]{Ping: ping, ReadMonitoringUser: readMonitoringUser}
}

// ping runs healthCheckSQL on a health check attempt's connection and reads its row.
func ping(ctx context.Context, q Querier) error {
	stmtCtx, cancel := statementContext(ctx)
	defer cancel()

	rows, err := q.Query(stmtCtx, healthCheckSQL)
	if err != nil {
		return err
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}

		return errNoRows
	}

	return rows.Err()
}

// readMonitoringUser reads the monitoring user's sessions and limit over the held
// connection. A refusal is written as the full capture writes one and sent once a run.
func readMonitoringUser(ctx context.Context, c MonitorCycle) dbcore.MonitoringUser {
	if c.Run.Refused[monitoringUserStatement] {
		return dbcore.MonitoringUser{Reason: reasonPermissionDenied}
	}

	res, err := read(ctx, c.Querier, c.Sample, block{query: monitoringUserSQL})

	switch {
	case err != nil && permissionDenied(err):
		c.Run.MarkRefused(monitoringUserStatement)

		return dbcore.MonitoringUser{Reason: reasonPermissionDenied, Err: err, Status: dbcore.StatusOK}

	case err != nil:
		return dbcore.MonitoringUser{Err: err, Status: readStatus(err)}
	}

	if len(res.rows) != 1 || len(res.rows[0]) != 2 {
		return dbcore.MonitoringUser{}
	}

	// With performance_schema off its threads table is empty: no count, rather than 0.
	user := dbcore.MonitoringUser{Sessions: res.rows[0][0], Limit: res.rows[0][1]}
	if c.Sample.Engine.PerformanceSchemaOff {
		user.Sessions = ""
	}

	return user
}
