package mysql

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactStatementKeepsTheStatementAndReplacesItsValues(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		want     string
		redacted int
	}{
		{"strings and numbers",
			"SELECT * FROM orders WHERE customer_id = 42 AND status = 'pending'",
			"SELECT * FROM orders WHERE customer_id = <redacted> AND status = '<redacted>'", 2},
		{"a double-quoted string, as the default sql_mode reads it",
			`UPDATE t SET note = "it's here" WHERE id = 7`,
			`UPDATE t SET note = "<redacted>" WHERE id = <redacted>`, 2},
		{"backtick names stay, digits in them too",
			"SELECT `order 1`.`total` FROM `order 1` WHERE `x2` = 3.5e10",
			"SELECT `order 1`.`total` FROM `order 1` WHERE `x2` = <redacted>", 1},
		{"escapes that end a literal at the same quote with or without NO_BACKSLASH_ESCAPES",
			`SELECT 'it''s', 'tab\\', 'a\nb' FROM t`,
			`SELECT '<redacted>', '<redacted>', '<redacted>' FROM t`, 3},
		{"an escaped quote ends the literal elsewhere under NO_BACKSLASH_ESCAPES, so it runs to the end",
			`UPDATE t SET name = 'O\'Brien' WHERE id = 7`,
			`UPDATE t SET name = '<redacted>`, 1},
		{"a backslash ending a literal under NO_BACKSLASH_ESCAPES does not leave the next value outside",
			`SELECT * FROM f WHERE path = 'C:\data\' OR status = 'CANARY'`,
			`SELECT * FROM f WHERE path = '<redacted>`, 1},
		{"the same with a prefixed literal",
			`SELECT * FROM f WHERE path = _utf8mb4'C:\data\' OR status = 'CANARY'`,
			`SELECT * FROM f WHERE path = _utf8mb4'<redacted>`, 1},
		{"a doubled quote at the end leaves a string open",
			"SELECT 'it''",
			"SELECT '<redacted>", 1},
		{"prefixed literals keep their prefix",
			"SELECT X'4D59', b'101', N'naïve', _utf8mb4'abc', _binary'\x01'",
			"SELECT X'<redacted>', b'<redacted>', N'<redacted>', _utf8mb4'<redacted>', _binary'<redacted>'", 5},
		{"hex and bit numbers",
			"SELECT 0xDEADBEEF, 0b1010, .5, 1e-3",
			"SELECT <redacted>, <redacted>, <redacted>, <redacted>", 4},
		{"a name that starts with a digit is a name",
			"SELECT 1st_quarter FROM t1 WHERE c = 1",
			"SELECT 1st_quarter FROM t1 WHERE c = <redacted>", 1},
		{"digits with an exponent are a number, whatever word follows them",
			"SELECT 12e0_x, 1E2abc FROM t WHERE id=34e0AND 1st_quarter=2 AND 5e=1ea",
			"SELECT <redacted>_x, <redacted>abc FROM t WHERE id=<redacted>AND 1st_quarter=<redacted> AND 5e=1ea", 4},
		{"right after an unquoted qualifier's dot they are a column's name",
			"SELECT t.2e3x, 0x1e5zz FROM t WHERE t.2e3x = 2e3x AND t . 2e3y = 1",
			"SELECT t.2e3x, 0x1e5zz FROM t WHERE t.2e3x = <redacted>x AND t . <redacted>y = <redacted>", 3},
		{"keywords, placeholders and variables stay",
			"SELECT NULL, TRUE, ?, @v, @@session.sql_mode FROM t WHERE a IS NOT NULL",
			"SELECT NULL, TRUE, ?, @v, @@session.sql_mode FROM t WHERE a IS NOT NULL", 0},
		{"a comment's text goes, its markers and the hints stay",
			"SELECT /*+ MAX_EXECUTION_TIME(1000) */ a /* note 5 */ FROM t # trailing 'x'\nWHERE b = 2 -- it's\n",
			"SELECT /*+ MAX_EXECUTION_TIME(1000) */ a /*<redacted>*/ FROM t #<redacted>\nWHERE b = <redacted> -- <redacted>\n", 4},
		{"a line comment keeps the whitespace that makes it one",
			"SELECT 1 --\tby alice\r\nFROM t",
			"SELECT <redacted> --\t<redacted>\r\nFROM t", 2},
		{"a comment left open runs to the end",
			"SELECT 1 /* user=alice",
			"SELECT <redacted> /*<redacted>", 2},
		{"so does a name left open, since what follows it may be a value",
			"SELECT * FROM t WHERE `ssn = '123-45-6789'",
			"SELECT * FROM t WHERE `<redacted>", 1},
		{"a doubled backtick at the end leaves the name open",
			"SELECT `a``",
			"SELECT `<redacted>", 1},
		{"comments with no text stay",
			"SELECT /**/ 1 /* */ #\nFROM t --\nWHERE a = ? --",
			"SELECT /**/ <redacted> /* */ #\nFROM t --\nWHERE a = ? --", 1},
		{"comment markers inside a string or a name are not comments",
			"SELECT '-- /* x', `a#b/*c` FROM t",
			"SELECT '<redacted>', `a#b/*c` FROM t", 1},
		{"a comment inside an executable comment",
			"SELECT /*!80000 a /* note */ */ FROM t",
			"SELECT /*!80000 a /*<redacted>*/ */ FROM t", 1},
		{"-- without a space is two minuses",
			"SELECT 5--3",
			"SELECT <redacted>--<redacted>", 2},
		{"an executable comment's body is SQL",
			"SELECT /*!80000 'secret', 9 */ a FROM t",
			"SELECT /*!80000 '<redacted>', <redacted> */ a FROM t", 2},
		{"a literal cut by the server's text limit is replaced to the end",
			"INSERT INTO t VALUES ('first', 'sec",
			"INSERT INTO t VALUES ('<redacted>', '<redacted>", 2},
		{"date literals",
			"SELECT * FROM t WHERE at > DATE '2026-10-27' - INTERVAL 1 DAY",
			"SELECT * FROM t WHERE at > DATE '<redacted>' - INTERVAL <redacted> DAY", 2},
		{"the agent's own marker stays",
			"/* yCrash-DB-Agent */ SELECT 1",
			"/* yCrash-DB-Agent */ SELECT <redacted>", 1},
		{"any other text in a comment goes",
			"/* yCrash-DB-Agent user=alice */ SELECT 1",
			"/*<redacted>*/ SELECT <redacted>", 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, n := redactStatement(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.redacted, n)
		})
	}
}

func TestRedactStatementReplacesACredentialStatementWhole(t *testing.T) {
	tests := []struct {
		in, want string
		redacted int
	}{
		{"CREATE USER 'app'@'%' IDENTIFIED BY 's3cret'", "CREATE USER <redacted>", 1},
		{"alter user app identified with caching_sha2_password as '$A$005$x'", "alter user <redacted>", 1},
		{"  /* admin */ SET PASSWORD FOR 'app'@'%' = 'n3w'", "  /*<redacted>*/ SET PASSWORD <redacted>", 2},
		{"SET /* rotated */ PASSWORD = 'n3w'", "SET /*<redacted>*/ PASSWORD <redacted>", 2},
		{"CHANGE REPLICATION SOURCE TO SOURCE_PASSWORD='p'", "CHANGE REPLICATION <redacted>", 1},
		{"START REPLICA USER='r' PASSWORD='p'", "START REPLICA <redacted>", 1},
		{"CREATE SERVER s FOREIGN DATA WRAPPER mysql OPTIONS (PASSWORD 'p')", "CREATE SERVER <redacted>", 1},

		// The two words can sit in an executable comment, whose body MySQL runs (8.4.13 and
		// 9.7.4 accept each of these).
		{"CREATE /*!50000 USER */ app IDENTIFIED BY 's3cret' PASSWORD EXPIRE INTERVAL 90 DAY", "CREATE /*!50000 USER */ <redacted>", 1},
		{"/*!50000 CREATE USER app IDENTIFIED BY 's3cret' */", "/*!50000 CREATE USER <redacted>", 1},
		{"SET /*!50000 PASSWORD */ FOR app = 'n3w'", "SET /*!50000 PASSWORD */ <redacted>", 1},
		{"ALTER /*!80000 USER*/ app IDENTIFIED BY 's3cret'", "ALTER /*!80000 USER*/ <redacted>", 1},
		{"/* admin */ /*!50000 ALTER */ /* ops */ USER app IDENTIFIED BY 'p'", "/*<redacted>*/ /*!50000 ALTER */ /*<redacted>*/ USER <redacted>", 3},
	}

	for _, tt := range tests {
		got, n := redactStatement(tt.in)
		assert.Equal(t, tt.want, got)
		assert.Equal(t, tt.redacted, n)
	}

	got, _ := redactStatement("SELECT user FROM mysql.user WHERE user = 'create user'")
	assert.Equal(t, "SELECT user FROM mysql.user WHERE user = '<redacted>'", got,
		"the words count only as the statement's own")
}

func TestRedactStatementKeepsAHintOnlyWhereMySQLReadsOne(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"after SELECT", "SELECT /*+ BKA(t) */ a FROM t", "SELECT /*+ BKA(t) */ a FROM t"},
		{"after INSERT, its values still go", "INSERT /*+ SET_VAR(sort_buffer_size = 16M) */ INTO t VALUES (7)",
			"INSERT /*+ SET_VAR(sort_buffer_size = 16M) */ INTO t VALUES (<redacted>)"},
		{"in a subquery", "SELECT a FROM t WHERE b IN (select /*+ NO_ICP(u) */ c FROM u)",
			"SELECT a FROM t WHERE b IN (select /*+ NO_ICP(u) */ c FROM u)"},
		{"anywhere else it is a comment", "SELECT id FROM t WHERE id = 7 /*+ customer=alice@example.com */",
			"SELECT id FROM t WHERE id = <redacted> /*<redacted>*/"},
		{"after anything but whitespace", "SELECT /* note */ /*+ BKA(t) */ a FROM t",
			"SELECT /*<redacted>*/ /*<redacted>*/ a FROM t"},
		{"left open, it runs to the end", "SELECT /*+ BKA(t) FROM t WHERE ssn = '123-45-6789'",
			"SELECT /*<redacted>"},
		{"before a credential statement", "/*+ ops */ ALTER USER app IDENTIFIED BY 'p'",
			"/*<redacted>*/ ALTER USER <redacted>"},
	}

	for _, tt := range tests {
		got, _ := redactStatement(tt.in)
		assert.Equal(t, tt.want, got, tt.name)
	}
}

func TestRedactMonitorTextKeepsInnoDBsCountersAndReplacesTheRows(t *testing.T) {
	report := `TRANSACTION 2575, ACTIVE 3 sec starting index read
mysql tables in use 1, locked 1
LOCK WAIT 3 lock struct(s), heap size 1128, 2 row lock(s), undo log entries 1
MySQL thread id 169, OS thread handle 281472159428352, query id 318 127.0.0.1 root updating
UPDATE yc_app.orders SET status='a' WHERE id=2
RECORD LOCKS space id 2 page no 6 n bits 464 index PRIMARY of table ` + "`yc_app`.`orders`" + ` trx id 2575 lock_mode X locks rec but not gap
Record lock, heap no 2 PHYSICAL RECORD: n_fields 5; compact format; info bits 0
 0: len 8; hex 8000000000000001; asc         ;;
 4: len 1; hex 61; asc a;;
 5: SQL NULL;
`

	got, n := redactMonitorText(report)

	assert.Equal(t, `TRANSACTION 2575, ACTIVE 3 sec starting index read
mysql tables in use 1, locked 1
LOCK WAIT 3 lock struct(s), heap size 1128, 2 row lock(s), undo log entries 1
MySQL thread id 169, OS thread handle 281472159428352, query id 318 127.0.0.1 root updating
UPDATE yc_app.orders SET status='<redacted>' WHERE id=<redacted>
RECORD LOCKS space id 2 page no 6 n bits 464 index PRIMARY of table `+"`yc_app`.`orders`"+` trx id 2575 lock_mode X locks rec but not gap
Record lock, heap no 2 PHYSICAL RECORD: n_fields 5; compact format; info bits 0
 0: len 8; hex <redacted>; asc <redacted>;;
 4: len 1; hex <redacted>; asc <redacted>;;
 5: SQL NULL;
`, got)
	assert.Equal(t, 4, n)
}

func TestRedactMonitorTextReadsAMultiLineStatementToTheNextStructure(t *testing.T) {
	status := `---TRANSACTION 421947, ACTIVE 3 sec
MySQL thread id 12, OS thread handle 140, query id 45 localhost root executing
SELECT *
FROM orders WHERE email = 'a@b.c'
------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:
---TRANSACTION 421948, not started
MySQL thread id 13, OS thread handle 141, query id 46 localhost root
---TRANSACTION 421949, ACTIVE 1 sec`

	got, n := redactMonitorText(status)

	assert.Contains(t, got, "FROM orders WHERE email = '<redacted>'\n------- TRX HAS BEEN WAITING 2 SEC")
	assert.Contains(t, got, "---TRANSACTION 421948, not started\nMySQL thread id 13, OS thread handle 141")
	assert.Equal(t, 1, n)
}

func TestRedactMonitorTextReadsAStatementsLinesTogether(t *testing.T) {
	status := `---TRANSACTION 421947, ACTIVE 3 sec
MySQL thread id 12, OS thread handle 140, query id 45 localhost root executing
/* request 42
   by alice */ UPDATE notes SET body = 'first line
second line', n = 3
WHERE id = 7
------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:`

	got, n := redactMonitorText(status)

	assert.Equal(t, `---TRANSACTION 421947, ACTIVE 3 sec
MySQL thread id 12, OS thread handle 140, query id 45 localhost root executing
/*<redacted>*/ UPDATE notes SET body = '<redacted>', n = <redacted>
WHERE id = <redacted>
------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:`, got,
		"a comment's and a string's later lines go with them")
	assert.Equal(t, 4, n)
}

func TestRedactMonitorTextEndsAStatementOnlyAtALineInnoDBWrote(t *testing.T) {
	// As SHOW ENGINE INNODB STATUS prints a statement with line breaks (8.4.13).
	status := `---TRANSACTION 1816, ACTIVE 2 sec starting index read
mysql tables in use 1, locked 1
LOCK WAIT 2 lock struct(s), heap size 1128, 1 row lock(s)
MySQL thread id 12, OS thread handle 281472230543104, query id 23 localhost root updating
UPDATE app.accounts
SET balance = 100,
Holder_name = 'Alice Smith',
note = 'Hi team,
--------
TRANSACTION ref 9911'
WHERE id = 7
------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:
RECORD LOCKS space id 2 page no 4 n bits 72 index PRIMARY of table ` + "`app`.`accounts`" + ` trx id 1816 lock_mode X locks rec but not gap waiting
Record lock, heap no 2 PHYSICAL RECORD: n_fields 6; compact format; info bits 0
 0: len 4; hex 80000007; asc     ;;
--------
FILE I/O
--------`

	got, n := redactMonitorText(status)

	assert.Equal(t, `---TRANSACTION 1816, ACTIVE 2 sec starting index read
mysql tables in use 1, locked 1
LOCK WAIT 2 lock struct(s), heap size 1128, 1 row lock(s)
MySQL thread id 12, OS thread handle 281472230543104, query id 23 localhost root updating
UPDATE app.accounts
SET balance = <redacted>,
Holder_name = '<redacted>',
note = '<redacted>'
WHERE id = <redacted>
------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:
RECORD LOCKS space id 2 page no 4 n bits 72 index PRIMARY of table `+"`app`.`accounts`"+` trx id 1816 lock_mode X locks rec but not gap waiting
Record lock, heap no 2 PHYSICAL RECORD: n_fields 6; compact format; info bits 0
 0: len 4; hex <redacted>; asc <redacted>;;
--------
FILE I/O
--------`, got, "a line that only starts like InnoDB's stays in the statement")
	assert.Equal(t, 5, n)

	// The error log's deadlock dump, where a value's line opens with a timestamp.
	logged := `MySQL thread id 169, OS thread handle 2814, query id 318 127.0.0.1 root update
INSERT INTO app_logs (msg) VALUES ('retry
2026-10-27T13:06:05.623849Z card 4111111111111111 declined')
2026-10-27T13:06:05.701122Z 0 [Note] [MY-012469] [InnoDB] *** (1) HOLDS THE LOCK(S):
RECORD LOCKS space id 2 page no 6 n bits 464 index PRIMARY of table ` + "`app`.`app_logs`" + ` trx id 2575 lock_mode X`

	got, _ = redactMonitorText(logged)

	assert.NotContains(t, got, "4111111111111111")
	assert.Contains(t, got, "VALUES ('<redacted>')\n2026-10-27T13:06:05.701122Z 0 [Note] [MY-012469] [InnoDB] *** (1) HOLDS",
		"a logged entry still ends it")
}

func TestRedactMonitorTextReadsMariaDBsThreadLine(t *testing.T) {
	status := `---TRANSACTION 561, ACTIVE 4 sec starting index read
mysql tables in use 1, locked 1
LOCK WAIT 3 lock struct(s), heap size 1128, 2 row lock(s), undo log entries 1
MariaDB thread id 66, OS thread handle 123328656926272, query id 154 localhost root Updating
UPDATE customers SET ssn='111-22-3333' WHERE id=1
------- TRX HAS BEEN WAITING 806074 ns FOR THIS LOCK TO BE GRANTED:
---TRANSACTION (0x702ab0ce6d80), ACTIVE 4 sec
MariaDB thread id 62, OS thread handle 123328657233472, query id 133 localhost root User sleep
SELECT  SLEEP(2) FROM customers WHERE email = 'carol@secret.org'
Trx read view will not see trx with id >= 549, sees < 549`

	got, n := redactMonitorText(status)

	assert.Contains(t, got, "UPDATE customers SET ssn='<redacted>' WHERE id=<redacted>\n------- TRX HAS BEEN WAITING")
	assert.Contains(t, got, "SELECT  SLEEP(<redacted>) FROM customers WHERE email = '<redacted>'\nTrx read view")
	assert.NotContains(t, got, "111-22-3333")
	assert.NotContains(t, got, "carol@secret.org")
	assert.Equal(t, 4, n)
}

func TestRedactServerMessageReplacesWhatIsQuotedAndKeepsTheTemplate(t *testing.T) {
	// As my84-replica (8.4.13) wrote them.
	tests := []struct {
		name     string
		in       string
		want     string
		redacted int
	}{
		{"the parallel applier names the transaction, which is kept",
			"Coordinator stopped because there were error(s) in the worker(s). The most recent failure being: Worker 1 " +
				"failed executing transaction '6e9de8eb-d427-11f1-bfba-ea9351c6cd45:147' at source log binlog.000002, " +
				"end_log_pos 1102. See error log and/or performance_schema.replication_applier_status_by_worker table " +
				"for more details about this failure or others, if any.",
			"Coordinator stopped because there were error(s) in the worker(s). The most recent failure being: Worker 1 " +
				"failed executing transaction '6e9de8eb-d427-11f1-bfba-ea9351c6cd45:147' at source log binlog.000002, " +
				"end_log_pos 1102. See error log and/or performance_schema.replication_applier_status_by_worker table " +
				"for more details about this failure or others, if any.", 0},
		{"a row event's value goes, its table, code and position stay",
			"Could not execute Write_rows event on table yc_app.orders; Duplicate entry '774411' for key " +
				"'orders.PRIMARY', Error_code: 1062; handler error HA_ERR_FOUND_DUPP_KEY; the event's source log " +
				"binlog.000002, end_log_pos 1102",
			"Could not execute Write_rows event on table yc_app.orders; Duplicate entry '<redacted>', Error_code: 1062; " +
				"handler error HA_ERR_FOUND_DUPP_KEY; the event's source log binlog.000002, end_log_pos 1102", 1},
		{"a statement-based failure keeps its statement, values replaced",
			"Error 'Duplicate entry '774412' for key 'orders.PRIMARY'' on query. Default database: ''. Query: " +
				"'INSERT INTO yc_app.orders (id, customer_id, status) VALUES (774412, 2, 'yc-src-secret')'",
			"Error '<redacted>'. Query: 'INSERT INTO yc_app.orders (id, customer_id, status) VALUES " +
				"(<redacted>, <redacted>, '<redacted>')'", 4},
		{"an apostrophe inside a word is not a quote",
			"Could not execute Write_rows event on table app.users; Duplicate entry 'O'Brien' for key 'users.name', " +
				"Error_code: 1062; the event's source log binlog.000002",
			"Could not execute Write_rows event on table app.users; Duplicate entry '<redacted>', Error_code: 1062; " +
				"the event's source log binlog.000002", 1},
		{"an odd count, a quote the rule cannot place, is replaced to the end",
			"Could not execute Update_rows event on table app.notes; Incorrect string value: 'it' s' for column 'body'",
			"Could not execute Update_rows event on table app.notes; Incorrect string value: '<redacted>", 1},
		{"a statement cut short is replaced to its end",
			"Error 'Duplicate entry '7' for key 'PRIMARY'' on query. Default database: 'app'. Query: " +
				"'INSERT INTO t VALUES (7, 'alice@exam",
			"Error '<redacted>'. Query: 'INSERT INTO t VALUES (<redacted>, '<redacted>", 3},
		{"an applier without GTIDs, and a tagged GTID",
			"Worker 2 failed executing transaction 'ANONYMOUS' at source log binlog.000004, end_log_pos 88; " +
				"then transaction '6e9de8eb-d427-11f1-bfba-ea9351c6cd45:nightly:12'",
			"Worker 2 failed executing transaction 'ANONYMOUS' at source log binlog.000004, end_log_pos 88; " +
				"then transaction '6e9de8eb-d427-11f1-bfba-ea9351c6cd45:nightly:12'", 0},
		{"a GTID beside anything else is not kept",
			"transaction '6e9de8eb-d427-11f1-bfba-ea9351c6cd45:147' failed on 'alice@example.com'",
			"transaction '<redacted>'", 1},
		{"no quotes, nothing to replace",
			"Replica failed to initialize applier metadata structure from the repository, Error_code: MY-013124",
			"Replica failed to initialize applier metadata structure from the repository, Error_code: MY-013124", 0},
		{"empty", "", "", 0},
	}

	for _, tt := range tests {
		got, redacted := redactServerMessage(tt.in)
		assert.Equal(t, tt.want, got, tt.name)
		assert.Equal(t, tt.redacted, redacted, tt.name)
	}
}

// As 8.4.13 printed a locked row, with the report cut where the agent's cap on one value
// fell: inside the row's bytes, before the text form that normally follows them.
// A value of several lines can hold lines InnoDB writes itself, as a table of saved status
// reports does. While the statement is whole and its string is open they are the value's.
func TestRedactMonitorTextKeepsAnInnoDBLineInsideAValueWithIt(t *testing.T) {
	status := "---TRANSACTION 421, ACTIVE 3 sec inserting\n" +
		"MySQL thread id 12, OS thread handle 140, query id 45 localhost root update\n" +
		"INSERT INTO reports (body) VALUES ('first alice\n" +
		"------------------------\n" +
		"LATEST DETECTED DEADLOCK\n" +
		"------------------------\n" +
		"MySQL thread id 7, OS thread handle 139, query id 40 localhost root updating\n" +
		"UPDATE accounts SET owner = ''bob'' WHERE id = 42\n" +
		" 0: len 4; hex 80000007; asc carol;;\n" +
		"last dave'), (7)\n" +
		"------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:\n" +
		"RECORD LOCKS space id 2 page no 4 n bits 72 index PRIMARY of table `app`.`reports` trx id 421 lock_mode X\n"

	got, n := redactMonitorText(status)

	assert.Equal(t, "---TRANSACTION 421, ACTIVE 3 sec inserting\n"+
		"MySQL thread id 12, OS thread handle 140, query id 45 localhost root update\n"+
		"INSERT INTO reports (body) VALUES ('<redacted>'), (<redacted>)\n"+
		"------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:\n"+
		"RECORD LOCKS space id 2 page no 4 n bits 72 index PRIMARY of table `app`.`reports` trx id 421 lock_mode X\n", got)
	assert.Equal(t, 2, n)
}

// InnoDB cuts a long statement, and the cut can fall inside a string. The line after such a
// statement is InnoDB's, so the lock lines that follow are kept.
func TestRedactMonitorTextEndsAStatementInnoDBCutAtItsNextLine(t *testing.T) {
	const thread = "MySQL thread id 12, OS thread handle 281472230543104, query id 23 localhost root update"

	after := "\n------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:\n" +
		"RECORD LOCKS space id 2 page no 4 n bits 72 index PRIMARY of table `app`.`notes` trx id 1816 lock_mode X\n" +
		"MySQL thread id 13, OS thread handle 140, query id 24 localhost root updating\n" +
		"UPDATE notes SET body = 'erin' WHERE id = 5\n"

	for name, length := range map[string]int{
		"at the 3000 bytes InnoDB prints":                      monitorStatementBytes,
		"at the 600 an older server prints in its list":        monitorListBytes,
		"where an older server's buffer ends, thread line too": monitorBufferBytes - len(thread) - 1,
	} {
		t.Run(name, func(t *testing.T) {
			open := "INSERT INTO notes (body) VALUES ('alice "
			statement := open + strings.Repeat("v", length-len(open))

			got, n := redactMonitorText(thread + "\n" + statement + after)

			assert.Equal(t, thread+"\nINSERT INTO notes (body) VALUES ('<redacted>"+
				"\n------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:\n"+
				"RECORD LOCKS space id 2 page no 4 n bits 72 index PRIMARY of table `app`.`notes` trx id 1816 lock_mode X\n"+
				"MySQL thread id 13, OS thread handle 140, query id 24 localhost root updating\n"+
				"UPDATE notes SET body = '<redacted>' WHERE id = <redacted>\n", got)
			assert.Equal(t, 3, n)
		})
	}
}

// 'O\'Brien' is one string or a string and a word, by the session's sql_mode. Read the
// second way the statement is closed where InnoDB's line follows it, so it ends there.
func TestRedactMonitorTextEndsAStatementEitherReadingCloses(t *testing.T) {
	status := "MySQL thread id 12, OS thread handle 140, query id 45 localhost root updating\n" +
		"UPDATE people SET name = 'O\\'Brien' WHERE id = 7\n" +
		"------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:\n" +
		"RECORD LOCKS space id 2 page no 4 n bits 72 index PRIMARY of table `app`.`people` trx id 9 lock_mode X\n"

	got, n := redactMonitorText(status)

	assert.Equal(t, "MySQL thread id 12, OS thread handle 140, query id 45 localhost root updating\n"+
		"UPDATE people SET name = '<redacted>\n"+
		"------- TRX HAS BEEN WAITING 2 SEC FOR THIS LOCK TO BE GRANTED:\n"+
		"RECORD LOCKS space id 2 page no 4 n bits 72 index PRIMARY of table `app`.`people` trx id 9 lock_mode X\n", got)
	assert.Equal(t, 1, n)
}

func TestRedactMonitorTextReplacesARowFieldTheCapCut(t *testing.T) {
	head := "Record lock, heap no 2 PHYSICAL RECORD: n_fields 4; compact format; info bits 0\n" +
		" 0: len 4; hex 80000010; asc     ;;\n" +
		" 1: len 6; hex 0000000007b2; asc       ;;\n" +
		" 2: len 7; hex 0100000137036d; asc     7 m;;\n"

	redactedHead := "Record lock, heap no 2 PHYSICAL RECORD: n_fields 4; compact format; info bits 0\n" +
		" 0: len 4; hex <redacted>; asc <redacted>;;\n" +
		" 1: len 6; hex <redacted>; asc <redacted>;;\n" +
		" 2: len 7; hex <redacted>; asc <redacted>;;\n"

	for name, tc := range map[string]struct{ last, want string }{
		"in the hex":            {" 3: len 30; hex 67713533302d73322d726f77", " 3: len 30; hex <redacted>"},
		"right after the hex":   {" 3: len 30; hex 67713533302d73322d726f772d31362d41414141;", " 3: len 30; hex <redacted>"},
		"in the text form":      {" 3: len 30; hex 67713533302d7332; asc alice@exam", " 3: len 30; hex <redacted>; asc <redacted>"},
		"before any byte":       {" 3: len 30; hex ", " 3: len 30; hex "},
		"a whole field":         {" 3: len 5; hex 616c696365; asc alice;;", " 3: len 5; hex <redacted>; asc <redacted>;;"},
		"a field cut by InnoDB": {" 3: len 30; hex 6771; asc gq; (total 76 bytes);", " 3: len 30; hex <redacted>; asc <redacted>;;"},
	} {
		got, _ := redactMonitorText(head + tc.last)

		assert.Equal(t, redactedHead+tc.want, got, name)
	}
}

// The whole path: a status report longer than the cap on one value, cut inside a row's bytes.
func TestBufferPoolRedactsAReportTheCapCut(t *testing.T) {
	report := strings.Repeat("-", DefaultMaxText-40) + "\n 3: len 30; hex 67713533302d73322d726f772d31362d4141414141414141; asc gq530-s2-row;;\n"

	q := (&fakeQuerier{}).on("SHOW ENGINE INNODB STATUS", fakeResult{columns: bufferPoolColumns, rows: [][]any{{"InnoDB", "", report}}})

	var out bytes.Buffer

	require.NoError(t, (&BufferPool{Interval: time.Minute}).Sample(context.Background(), q, &out, testSample(1, 2)))

	assert.NotContains(t, out.String(), "67713533")
	assert.Contains(t, out.String(), "\n 3: len 30; hex <redacted>...\n", "the cut field's bytes go, and the cap's mark stays")
	assert.Contains(t, out.String(), " text_cut=1 redacted=1 ")
}
