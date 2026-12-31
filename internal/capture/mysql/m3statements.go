package mysql

// m3DigestsSource is the digest block's source=, and the key its refusal is remembered by.
const m3DigestsSource = "events_statements_summary_by_digest"

// m3DigestsSQL reads the 500 statement digests with the most time, and how many there
// were. Its text, cut at 1,000 characters, and whether it was cut go to the text block.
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

// m3DigestsBlock reads the digest list, and keeps its texts in list for the text block.
func m3DigestsBlock(list *m3DigestList) m3QueryBlock {
	return m3QueryBlock{
		source:       m3DigestsSource,
		query:        m3DigestsSQL,
		columns:      []string{"schema_name", "digest", "count_star", "sum_timer_wait", "first_seen"},
		counted:      true,
		instrumented: true,
		onRead:       list.keep,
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
