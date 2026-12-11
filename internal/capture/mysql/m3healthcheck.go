package mysql

import (
	"context"

	"yc-agent/internal/capture/dbcore"
)

// healthCheckSQL is the statement each health check attempt runs on its connection.
const healthCheckSQL = "SELECT 1"

// monitoringUserSQL reads the monitoring user's sessions and its account's connection
// limit, so the server can tell that limit used up from a full server. The count goes
// by the user's name, so it takes every account of that name; the limit is the
// signed-in account's, or the global one, and 0 where neither is set.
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

// readMonitoringUser reads the monitoring user's sessions and limit over the cycle's
// held connection. A refusal is remembered for the run, so a user that may not read
// performance_schema is sent the statement once a run, and both values are empty in
// the cycles after it. With performance_schema off its threads table is empty, so the
// count is left empty rather than written as 0.
func readMonitoringUser(ctx context.Context, c MonitorCycle) dbcore.MonitoringUser {
	if c.Run.Refused[monitoringUserStatement] {
		return dbcore.MonitoringUser{}
	}

	res, err := read(ctx, c.Querier, c.Sample, block{query: monitoringUserSQL})
	if err != nil {
		if permissionDenied(err) {
			c.Run.MarkRefused(monitoringUserStatement)
		}

		return dbcore.MonitoringUser{Err: err, Status: readStatus(err)}
	}

	if len(res.rows) != 1 || len(res.rows[0]) != 2 {
		return dbcore.MonitoringUser{}
	}

	user := dbcore.MonitoringUser{Sessions: res.rows[0][0], Limit: res.rows[0][1]}
	if c.Sample.Engine.PerformanceSchemaOff {
		user.Sessions = ""
	}

	return user
}
