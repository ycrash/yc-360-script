package postgres

import (
	"context"
	"io"

	"yc-agent/internal/capture/dbcore"
)

// m3DatabaseSQL is the full capture's pg_stat_database read: at most 1,000
// databases, always keeping the shared-objects row and the connected database.
const m3DatabaseSQL = `SELECT datid, datname, blks_hit, blks_read, xact_commit, xact_rollback,
       temp_files, temp_bytes, deadlocks, sessions_fatal, stats_reset, databases_total
  FROM (SELECT datid, datname::text AS datname, blks_hit, blks_read, xact_commit, xact_rollback,
               temp_files, temp_bytes, deadlocks, sessions_fatal, stats_reset,
               count(*) OVER () AS databases_total
          FROM pg_catalog.pg_stat_database
         ORDER BY (datid <> 0 AND datname IS DISTINCT FROM current_database()), datid
         LIMIT 1000) d
 ORDER BY datid`

var m3DatabaseColumns = []column{
	{"datid", textValue},
	{"datname", textValue},
	{"blks_hit", intValue},
	{"blks_read", intValue},
	{"xact_commit", intValue},
	{"xact_rollback", intValue},
	{"temp_files", intValue},
	{"temp_bytes", intValue},
	{"deadlocks", intValue},
	{"sessions_fatal", intValue},
	{"stats_reset", timeValue},
	{"databases_total", intValue},
}

// m3ActivityCountsSQL counts the client backends by state and wait, leaving out the
// monitoring user's own. hidden counts the sessions the role cannot see the type of.
const m3ActivityCountsSQL = `SELECT count(*) FILTER (WHERE backend_type = 'client backend')                              AS total,
       count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active')         AS active,
       count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'idle')           AS idle,
       count(*) FILTER (WHERE backend_type = 'client backend'
                          AND state LIKE 'idle in transaction%')                            AS idle_in_txn,
       count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'starting')       AS starting,
       count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active'
                          AND wait_event_type IS NULL)                                      AS w_cpu,
       count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active'
                          AND wait_event_type = 'Lock')                                     AS w_lock,
       count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active'
                          AND wait_event_type = 'IO')                                       AS w_io,
       count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active'
                          AND wait_event_type IN ('LWLock','BufferPin'))                    AS w_latch,
       count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active'
                          AND wait_event_type = 'Client')                                   AS w_client,
       count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active'
                          AND wait_event_type NOT IN ('Lock','IO','LWLock','BufferPin','Client')) AS w_other,
       max(extract(epoch FROM clock_timestamp() - xact_start))
                FILTER (WHERE backend_type = 'client backend'
                          AND state IS DISTINCT FROM 'starting')                            AS oldest_txn_age_seconds,
       (array_agg(state ORDER BY xact_start)
                FILTER (WHERE backend_type = 'client backend' AND xact_start IS NOT NULL
                          AND state IS DISTINCT FROM 'starting'))[1]                        AS oldest_txn_state,
       max(extract(epoch FROM clock_timestamp() - query_start))
                FILTER (WHERE backend_type = 'client backend' AND state = 'active')         AS longest_query_seconds,
       count(*) FILTER (WHERE backend_type IS NULL
                          AND datid IS NOT NULL AND usesysid IS NOT NULL)                   AS hidden
  FROM pg_catalog.pg_stat_activity
 WHERE usename IS DISTINCT FROM current_user`

var m3ActivityCountsColumns = []column{
	{"total", intValue},
	{"active", intValue},
	{"idle", intValue},
	{"idle_in_txn", intValue},
	{"starting", intValue},
	{"w_cpu", intValue},
	{"w_lock", intValue},
	{"w_io", intValue},
	{"w_latch", intValue},
	{"w_client", intValue},
	{"w_other", intValue},
	{"oldest_txn_age_seconds", textValue},
	{"oldest_txn_state", textValue},
	{"longest_query_seconds", textValue},
	{"hidden", intValue},
}

// m3LockWaitsSQL counts the sessions waiting for a lock and the longest wait, from
// pg_locks' own waitstart.
const m3LockWaitsSQL = `SELECT count(DISTINCT l.pid)                                        AS blocked,
       extract(epoch FROM clock_timestamp() - min(l.waitstart))     AS max_block_wait_seconds
  FROM pg_catalog.pg_locks l
  LEFT JOIN pg_catalog.pg_stat_activity a ON a.pid = l.pid
 WHERE NOT l.granted
   AND a.usename IS DISTINCT FROM current_user
   AND (a.backend_type IS NULL OR a.backend_type = 'client backend')`

var m3LockWaitsColumns = []column{
	{"blocked", intValue},
	{"max_block_wait_seconds", textValue},
}

// m3PreparedSQL counts the transactions left prepared, which no session holds.
const m3PreparedSQL = `SELECT count(*)                                              AS prepared,
       max(extract(epoch FROM clock_timestamp() - prepared)) AS oldest_prepared_age_seconds
  FROM pg_catalog.pg_prepared_xacts`

var m3PreparedColumns = []column{
	{"prepared", intValue},
	{"oldest_prepared_age_seconds", textValue},
}

// m3ByApplicationSQL groups the client backends by application, user and address:
// the 50 largest groups.
const m3ByApplicationSQL = `SELECT application_name,
       usename,
       host(client_addr)                                         AS client_addr,
       count(*) FILTER (WHERE state = 'active')                  AS active,
       count(*) FILTER (WHERE state = 'idle')                    AS idle,
       count(*) FILTER (WHERE state LIKE 'idle in transaction%') AS idle_in_txn,
       count(*)                                                  AS total,
       count(*) OVER ()                                          AS groups_total
  FROM pg_catalog.pg_stat_activity
 WHERE backend_type = 'client backend'
   AND state IS DISTINCT FROM 'starting'
   AND usename IS DISTINCT FROM current_user
 GROUP BY 1, 2, 3
 ORDER BY total DESC, 1, 2, 3
 LIMIT 50`

var m3ByApplicationColumns = []column{
	{"application_name", textValue},
	{"usename", textValue},
	{"client_addr", textValue},
	{"active", intValue},
	{"idle", intValue},
	{"idle_in_txn", intValue},
	{"total", intValue},
	{"groups_total", intValue},
}

func m3DatabaseBlock() m3QueryBlock {
	return m3QueryBlock{source: "pg_stat_database", sql: m3DatabaseSQL, columns: m3DatabaseColumns, countsPrefix: "databases"}
}

func m3ActivityCountsBlock() m3QueryBlock {
	return m3QueryBlock{source: "pg_stat_activity_counts", sql: m3ActivityCountsSQL, columns: m3ActivityCountsColumns}
}

func m3LockWaitsBlock() m3QueryBlock {
	return m3QueryBlock{source: "pg_locks_waits", sql: m3LockWaitsSQL, columns: m3LockWaitsColumns}
}

func m3PreparedBlock() m3QueryBlock {
	return m3QueryBlock{source: "pg_prepared_xacts", sql: m3PreparedSQL, columns: m3PreparedColumns}
}

func m3ByApplicationBlock() m3QueryBlock {
	return m3QueryBlock{
		source:       "pg_stat_activity_by_application",
		sql:          m3ByApplicationSQL,
		columns:      m3ByApplicationColumns,
		countsPrefix: "groups",
	}
}

// m3MonitoringUserSQL reads the monitoring user's sessions and its connection limit,
// so the server can tell that limit used up from a full server.
const m3MonitoringUserSQL = `SELECT (SELECT count(*) FROM pg_catalog.pg_stat_activity
         WHERE usename = current_user
           AND backend_type = 'client backend')               AS monitoring_user_sessions,
       (SELECT rolconnlimit FROM pg_catalog.pg_roles
         WHERE rolname = current_user)                        AS monitoring_user_limit`

// healthCheckColumns head the health_check block, one row per connection attempt.
var healthCheckColumns = []string{
	"attempt", "start_ts", "connect_ms", "query_ms", "connect_error", "connect_message", "query_error",
}

// m3HealthCheckBlock is the sample's health_check block, in every sample. Its sample
// line carries the monitoring user's sessions and limit, empty when they were not read.
type m3HealthCheckBlock struct{}

// Info implements dbcore.SampleBlock.
func (m3HealthCheckBlock) Info() dbcore.BlockInfo { return dbcore.BlockInfo{Source: "health_check"} }

// Read reads the monitoring user's sessions and limit where the cycle holds the
// connection and has not reached its deadline. A failed read leaves both empty and
// says why, as the agent block does.
func (m3HealthCheckBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	header := dbcore.SampleHeader{Status: statusOK}

	var (
		sessions, limit string
		err             error
	)

	if c.Connected() && !c.Lost() && !c.DeadlineExceeded() {
		var (
			reads span
			rows  [][]string
		)

		rows, err = timed(c, &reads, func() ([][]string, error) {
			return readTable(ctx, c.Querier, m3MonitoringUserSQL, []valueType{intValue, intValue})
		})

		header.Reads = dbcore.Span{Start: reads.start, End: reads.end}
		header.Status = readStatus(err)

		if err == nil && len(rows) == 1 {
			sessions, limit = rows[0][0], rows[0][1]
		}
	}

	header.Fields = []dbcore.HeaderField{
		{Key: "monitoring_user_sessions", Value: sessions},
		{Key: "monitoring_user_limit", Value: limit},
	}

	if err != nil {
		header.Fields = append(header.Fields, dbcore.HeaderField{Key: "error", Value: c.Sample.ErrorText(err)})
	}

	return header, writeRows(body, healthCheckColumns, nil)
}
