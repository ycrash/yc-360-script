package mysql

// m3GlobalStatusSQL reads the server's counters the sample tracks: throughput, row-lock
// waits, the restart marker, and what performance_schema could not take in.
const m3GlobalStatusSQL = `SELECT VARIABLE_NAME AS Variable_name, VARIABLE_VALUE AS Value
  FROM performance_schema.global_status
 WHERE VARIABLE_NAME IN ('Questions', 'Innodb_row_lock_waits', 'Innodb_row_lock_time',
                         'Uptime', 'Performance_schema_digest_lost',
                         'Performance_schema_thread_instances_lost')`

// m3StatementTotalsSQL sums the statements of instrumented threads, their errors and
// their time in picoseconds.
const m3StatementTotalsSQL = `SELECT SUM(COUNT_STAR)     AS count_star,
       SUM(SUM_ERRORS)     AS sum_errors,
       SUM(SUM_TIMER_WAIT) AS sum_timer_wait
  FROM performance_schema.events_statements_summary_global_by_event_name
 WHERE EVENT_NAME LIKE 'statement/sql/%'`

// m3InnoDBMetricsSQL reads InnoDB's own deadlock and lock-timeout counters, and whether
// each is enabled.
const m3InnoDBMetricsSQL = "SELECT NAME AS name, `COUNT` AS `count`, STATUS AS status\n" +
	"  FROM information_schema.INNODB_METRICS\n" +
	" WHERE NAME IN ('lock_deadlocks', 'lock_timeouts')"

func m3GlobalStatusBlock() m3QueryBlock {
	return m3QueryBlock{source: "global_status", query: m3GlobalStatusSQL, columns: globalStatusColumns}
}

func m3StatementTotalsBlock() m3QueryBlock {
	return m3QueryBlock{
		source:       "events_statements_summary_global_by_event_name",
		query:        m3StatementTotalsSQL,
		columns:      []string{"count_star", "sum_errors", "sum_timer_wait"},
		instrumented: true,
	}
}

func m3InnoDBMetricsBlock() m3QueryBlock {
	return m3QueryBlock{source: "innodb_metrics", query: m3InnoDBMetricsSQL, columns: []string{"name", "count", "status"}}
}
