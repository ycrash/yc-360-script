package mysql

// m3DigestsSQL reads the 500 statement digests with the most time, and how many there
// were. The block does not write the text it also selects, nor whether it was cut.
const m3DigestsSQL = `SELECT SCHEMA_NAME    AS schema_name,
       DIGEST         AS digest,
       COUNT_STAR     AS count_star,
       SUM_TIMER_WAIT AS sum_timer_wait,
       FIRST_SEEN     AS first_seen,
       LEFT(DIGEST_TEXT, 1000)          AS digest_text,
       CHAR_LENGTH(DIGEST_TEXT) > 1000  AS digest_text_cut,
       COUNT(*) OVER ()                 AS rows_total
  FROM performance_schema.events_statements_summary_by_digest
 WHERE DIGEST IS NOT NULL
 ORDER BY SUM_TIMER_WAIT DESC, SCHEMA_NAME, DIGEST
 LIMIT 500`

// m3DigestOverflowSQL reads the digest table's row for the statements that no longer
// fit it.
const m3DigestOverflowSQL = `SELECT COUNT_STAR AS count_star, SUM_TIMER_WAIT AS sum_timer_wait
  FROM performance_schema.events_statements_summary_by_digest
 WHERE DIGEST IS NULL`

func m3DigestsBlock() m3QueryBlock {
	return m3QueryBlock{
		source:       "events_statements_summary_by_digest",
		query:        m3DigestsSQL,
		columns:      []string{"schema_name", "digest", "count_star", "sum_timer_wait", "first_seen"},
		counted:      true,
		instrumented: true,
	}
}

func m3DigestOverflowBlock() m3QueryBlock {
	return m3QueryBlock{
		source:       "events_statements_summary_by_digest_overflow",
		query:        m3DigestOverflowSQL,
		columns:      []string{"count_star", "sum_timer_wait"},
		instrumented: true,
	}
}
