package mysql

// m3WaitInstrumentsSQL counts, for each wait group the session counts tell apart, the
// instruments behind it and how many are on.
const m3WaitInstrumentsSQL = `SELECT CASE WHEN NAME LIKE 'wait/io/file/%'   THEN 'io'
            WHEN NAME LIKE 'wait/io/socket/%' THEN 'client'
            ELSE 'latch' END                   AS wait_group,
       SUM(ENABLED = 'YES')                    AS instruments_enabled,
       COUNT(*)                                AS instruments_total
  FROM performance_schema.setup_instruments
 WHERE NAME LIKE 'wait/io/file/%' OR NAME LIKE 'wait/io/socket/%' OR NAME LIKE 'wait/synch/%'
 GROUP BY wait_group
 ORDER BY wait_group`

// monitoringUserCTE names the monitoring user: from its connection's own row of
// threads, or where that row is missing from USER(), up to its last @.
const monitoringUserCTE = `WITH me AS (SELECT COALESCE((SELECT PROCESSLIST_USER FROM performance_schema.threads
                              WHERE PROCESSLIST_ID = CONNECTION_ID()),
                             LEFT(USER(), CHAR_LENGTH(USER()) - CHAR_LENGTH(SUBSTRING_INDEX(USER(), '@', -1)) - 1)) AS usr)`

// m3ThreadsCountsSQL counts the client connections other than the monitoring user's by
// state and wait group, with the oldest transaction, longest lock wait and statement.
const m3ThreadsCountsSQL = monitoringUserCTE + `,
     chain AS (SELECT COUNT(*) = 3 AS recorded
                 FROM performance_schema.setup_consumers
                WHERE NAME IN ('global_instrumentation', 'thread_instrumentation', 'events_waits_current')
                  AND ENABLED = 'YES')
SELECT SUM(is_client OR is_starting)                                  AS total,
       SUM(is_client AND cmd <> 'Sleep')                              AS active,
       SUM(is_client AND cmd = 'Sleep' AND trx_thread IS NULL)        AS idle,
       SUM(is_client AND cmd = 'Sleep' AND trx_thread IS NOT NULL)    AS idle_in_txn,
       SUM(is_starting)                                               AS ` + "`starting`" + `,
       SUM(is_client AND wait_group = 'cpu')                          AS w_cpu,
       SUM(is_client AND wait_group = 'lock')                         AS w_lock,
       SUM(is_client AND wait_group = 'io')                           AS w_io,
       SUM(is_client AND wait_group = 'latch')                        AS w_latch,
       SUM(is_client AND wait_group = 'client')                       AS w_client,
       SUM(is_client AND wait_group = 'unknown')                      AS w_unknown,
       SUM(is_client AND instrumented = 'YES')                        AS instrumented,
       SUM(is_client AND trx_state = 'LOCK WAIT')                     AS blocked,
       MAX(CASE WHEN is_client AND trx_state = 'LOCK WAIT'
                THEN wait_age END)                                    AS max_block_wait_seconds,
       (SELECT MAX(GREATEST(0, TIMESTAMPDIFF(SECOND, CONVERT_TZ(x.trx_started, 'SYSTEM', '+00:00'),
                                             UTC_TIMESTAMP())))
          FROM information_schema.INNODB_TRX x
         WHERE NOT EXISTS (SELECT 1 FROM performance_schema.threads m
                            WHERE m.PROCESSLIST_ID = x.trx_mysql_thread_id
                              AND m.PROCESSLIST_USER = (SELECT usr FROM me))) AS oldest_txn_age_seconds,
       MAX(CASE WHEN is_client AND cmd <> 'Sleep' THEN ptime END)     AS longest_query_seconds,
       COUNT(*)                                                       AS foreground_threads
  FROM (
    SELECT (t.NAME = 'thread/sql/one_connection' AND t.PROCESSLIST_USER IS NOT NULL
            AND t.PROCESSLIST_COMMAND NOT IN ('Binlog Dump', 'Binlog Dump GTID')) AS is_client,
           (t.NAME = 'thread/sql/one_connection' AND t.PROCESSLIST_USER IS NULL)  AS is_starting,
           t.PROCESSLIST_COMMAND AS cmd, t.PROCESSLIST_TIME AS ptime,
           t.INSTRUMENTED AS instrumented,
           trx.trx_mysql_thread_id AS trx_thread, trx.trx_state,
           GREATEST(0, TIMESTAMPDIFF(SECOND, CONVERT_TZ(trx.trx_wait_started, 'SYSTEM', '+00:00'),
                                     UTC_TIMESTAMP()))                AS wait_age,
           CASE
             WHEN t.PROCESSLIST_COMMAND = 'Sleep' THEN NULL
             WHEN trx.trx_state = 'LOCK WAIT'
               OR t.PROCESSLIST_STATE LIKE 'Waiting for % lock'
               OR t.PROCESSLIST_STATE IN ('Waiting for table flush', 'User lock')
               OR w.EVENT_NAME LIKE 'wait/lock/%'       THEN 'lock'
             WHEN t.INSTRUMENTED = 'NO'
               OR NOT (SELECT recorded FROM chain)      THEN 'unknown'
             WHEN w.EVENT_NAME LIKE 'wait/io/file/%'    THEN 'io'
             WHEN w.EVENT_NAME LIKE 'wait/io/socket/%'  THEN 'client'
             WHEN w.EVENT_NAME LIKE 'wait/synch/%'      THEN 'latch'
             ELSE 'cpu'
           END AS wait_group
      FROM performance_schema.threads t
      LEFT JOIN information_schema.INNODB_TRX trx
             ON trx.trx_mysql_thread_id = t.PROCESSLIST_ID
      LEFT JOIN (SELECT THREAD_ID,
                        SUBSTRING_INDEX(GROUP_CONCAT(EVENT_NAME ORDER BY EVENT_ID DESC), ',', 1) AS EVENT_NAME
                   FROM performance_schema.events_waits_current
                  WHERE END_EVENT_ID IS NULL
                  GROUP BY THREAD_ID) w
             ON w.THREAD_ID = t.THREAD_ID
     WHERE t.TYPE = 'FOREGROUND'
       AND (t.PROCESSLIST_USER IS NULL
            OR t.PROCESSLIST_USER <> (SELECT usr FROM me))
  ) s`

var m3ThreadsCountsColumns = []string{
	"total", "active", "idle", "idle_in_txn", "starting",
	"w_cpu", "w_lock", "w_io", "w_latch", "w_client", "w_unknown",
	"instrumented", "blocked", "max_block_wait_seconds", "oldest_txn_age_seconds", "longest_query_seconds",
	"foreground_threads",
}

// m3ThreadsByApplicationSQL counts the client connections other than the monitoring
// user's by program, user and host: the 50 largest groups, and how many there were.
const m3ThreadsByApplicationSQL = monitoringUserCTE + `
SELECT a.ATTR_VALUE                                             AS program_name,
       t.PROCESSLIST_USER,
       t.PROCESSLIST_HOST,
       SUM(t.PROCESSLIST_COMMAND <> 'Sleep')                    AS active,
       SUM(t.PROCESSLIST_COMMAND = 'Sleep' AND trx.trx_mysql_thread_id IS NULL)     AS idle,
       SUM(t.PROCESSLIST_COMMAND = 'Sleep' AND trx.trx_mysql_thread_id IS NOT NULL) AS idle_in_txn,
       COUNT(*)                                                 AS total,
       COUNT(*) OVER ()                                         AS rows_total
  FROM performance_schema.threads t
  LEFT JOIN performance_schema.session_connect_attrs a
         ON a.PROCESSLIST_ID = t.PROCESSLIST_ID AND a.ATTR_NAME = 'program_name'
  LEFT JOIN information_schema.INNODB_TRX trx
         ON trx.trx_mysql_thread_id = t.PROCESSLIST_ID
 WHERE t.NAME = 'thread/sql/one_connection'
   AND t.PROCESSLIST_COMMAND NOT IN ('Binlog Dump', 'Binlog Dump GTID')
   AND t.PROCESSLIST_USER <> (SELECT usr FROM me)
 GROUP BY a.ATTR_VALUE, t.PROCESSLIST_USER, t.PROCESSLIST_HOST
 ORDER BY total DESC, program_name, t.PROCESSLIST_USER, t.PROCESSLIST_HOST
 LIMIT 50`

var m3ThreadsByApplicationColumns = []string{
	"program_name", "PROCESSLIST_USER", "PROCESSLIST_HOST", "active", "idle", "idle_in_txn", "total",
}

func m3WaitInstrumentsBlock() m3QueryBlock {
	return m3QueryBlock{
		source:       "wait_instruments",
		query:        m3WaitInstrumentsSQL,
		columns:      []string{"wait_group", "instruments_enabled", "instruments_total"},
		instrumented: true,
	}
}

func m3ThreadsCountsBlock() m3QueryBlock {
	return m3QueryBlock{
		source:       "threads_counts",
		query:        m3ThreadsCountsSQL,
		columns:      m3ThreadsCountsColumns,
		instrumented: true,
	}
}

func m3ThreadsByApplicationBlock() m3QueryBlock {
	return m3QueryBlock{
		source:       "threads_by_application",
		query:        m3ThreadsByApplicationSQL,
		columns:      m3ThreadsByApplicationColumns,
		counted:      true,
		instrumented: true,
	}
}
