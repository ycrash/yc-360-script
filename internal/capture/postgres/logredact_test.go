package postgres

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactContextReplacesSQLAndDataAndKeepsNames(t *testing.T) {
	for _, tt := range []struct {
		name     string
		context  string
		want     string
		redacted int
	}{
		{
			name:    "a tuple and a relation",
			context: `while updating tuple (0,1) in relation "yc_dl"`,
			want:    `while updating tuple (0,1) in relation "yc_dl"`,
		},
		{
			name:    "a function frame names its statement type, not its text",
			context: "PL/pgSQL function inline_code_block line 1 at RAISE",
			want:    "PL/pgSQL function inline_code_block line 1 at RAISE",
		},
		{
			// measured on postgres:18, 2026-09-27
			name:     "the SQL a function ran keeps its shape",
			context:  "SQL statement \"INSERT INTO p VALUES (1)\"\nPL/pgSQL function inline_code_block line 1 at SQL statement",
			want:     "SQL statement \"INSERT INTO p VALUES (<redacted>)\"\nPL/pgSQL function inline_code_block line 1 at SQL statement",
			redacted: 1,
		},
		{
			// measured on postgres:18.6, 2026-10-13: a deadlock inside a function
			name: "SQL holding only names and variables stays",
			context: "while updating tuple (0,5) in relation \"accounts\"\n" +
				"SQL statement \"UPDATE accounts SET balance = balance + amt WHERE id = dst\"\n" +
				"PL/pgSQL function transfer(integer,integer,numeric) line 5 at SQL statement",
			want: "while updating tuple (0,5) in relation \"accounts\"\n" +
				"SQL statement \"UPDATE accounts SET balance = balance + amt WHERE id = dst\"\n" +
				"PL/pgSQL function transfer(integer,integer,numeric) line 5 at SQL statement",
		},
		{
			name: "SQL over several lines, up to the next frame",
			context: "SQL statement \"UPDATE t\n   SET note = 'a \"quoted\" word'\n WHERE id = 1\"\n" +
				"PL/pgSQL function f() line 3 at SQL statement",
			want: "SQL statement \"UPDATE t\n   SET note = '<redacted>'\n WHERE id = <redacted>\"\n" +
				"PL/pgSQL function f() line 3 at SQL statement",
			redacted: 2,
		},
		{
			name: "a comment in the SQL a function ran",
			context: "SQL statement \"UPDATE t SET v = v /* by alice */ WHERE id = id\"\n" +
				"PL/pgSQL function f() line 2 at SQL statement",
			want: "SQL statement \"UPDATE t SET v = v /*<redacted>*/ WHERE id = id\"\n" +
				"PL/pgSQL function f() line 2 at SQL statement",
			redacted: 1,
		},
		{
			name: "a string the two readings end apart runs to the frame's end",
			context: "SQL statement \"UPDATE t SET note = 'C:\\' WHERE id = 1\"\n" +
				"PL/pgSQL function f() line 2 at SQL statement",
			want: "SQL statement \"UPDATE t SET note = '<redacted>\"\n" +
				"PL/pgSQL function f() line 2 at SQL statement",
			redacted: 1,
		},
		{
			name:     "an expression PL/pgSQL evaluated",
			context:  "SQL expression \"x > 'secret'\"\nPL/pgSQL function f() line 4 at IF",
			want:     "SQL expression \"x > '<redacted>'\"\nPL/pgSQL function f() line 4 at IF",
			redacted: 1,
		},
		{
			name:     "an assignment PL/pgSQL made",
			context:  "PL/pgSQL assignment \"total := 99.50\"\nPL/pgSQL function f() line 5 at assignment",
			want:     "PL/pgSQL assignment \"total := <redacted>\"\nPL/pgSQL function f() line 5 at assignment",
			redacted: 1,
		},
		{
			// measured on postgres:18, 2026-09-27
			name:     "a COPY column's value",
			context:  `COPY c, line 2, column id: "x secret"`,
			want:     `COPY c, line 2, column id: "<redacted>"`,
			redacted: 1,
		},
		{
			// measured on postgres:18, 2026-09-27; the line's own TABs are in it
			name:     "a COPY line of input",
			context:  "COPY c, line 2: \"11\t1\tbad\t-7\"",
			want:     `COPY c, line 2: "<redacted>"`,
			redacted: 1,
		},
		{
			name:    "a COPY column with no value",
			context: "COPY c, line 2, column note: null input",
			want:    "COPY c, line 2, column note: null input",
		},
		{
			// measured on postgres:18, 2026-09-27
			name:     "the json parser's input",
			context:  `JSON data, line 1: {"card": 4111 secret...`,
			want:     `JSON data, line 1: <redacted>`,
			redacted: 1,
		},
		{
			// measured on postgres:18, 2026-09-27
			name:     "a bind value",
			context:  "unnamed portal parameter $1 = 'bind secret'",
			want:     "unnamed portal parameter $1 = '<redacted>'",
			redacted: 1,
		},
		{
			// measured on postgres:18, 2026-09-27
			name:     "a portal's bind values",
			context:  "unnamed portal with parameters: $1 = '5', $2 = 'param secret'",
			want:     "unnamed portal with parameters: $1 = '<redacted>', $2 = '<redacted>'",
			redacted: 2,
		},
		{
			name:     "a value holding a quote and what looks like the next parameter",
			context:  `portal "C_1" with parameters: $1 = 'it''s, $2 = no', $2 = NULL`,
			want:     `portal "C_1" with parameters: $1 = '<redacted>', $2 = NULL`,
			redacted: 1,
		},
		{
			// measured on postgres:18.6, 2026-10-13: a foreign table's pushed-down WHERE
			name: "the SQL postgres_fdw sent the remote server keeps its shape",
			context: "remote SQL command: SELECT id, email FROM public.yc_fdw_src " +
				"WHERE ((email = 'alice@example.com')) AND (((id / 0) = 1))",
			want: "remote SQL command: SELECT id, email FROM public.yc_fdw_src " +
				"WHERE ((email = '<redacted>')) AND (((id / <redacted>) = <redacted>))",
			redacted: 3,
		},
		{
			name: "remote SQL runs to the next frame, a value's newline included",
			context: "remote SQL command: SELECT id FROM public.t WHERE ((note = 'a\nb'))\n" +
				"SQL statement \"SELECT count(*) FROM t WHERE note = 'x'\"\n" +
				"PL/pgSQL function f() line 3 at SQL statement",
			want: "remote SQL command: SELECT id FROM public.t WHERE ((note = '<redacted>'))\n" +
				"SQL statement \"SELECT count(*) FROM t WHERE note = '<redacted>'\"\n" +
				"PL/pgSQL function f() line 3 at SQL statement",
			redacted: 2,
		},
		{
			name: "remote SQL closes the SQL frame before it, which keeps its shape",
			context: "SQL statement \"SELECT f('x')\"\n" +
				"remote SQL command: SELECT 1 FROM public.t WHERE ((id = 2))",
			want: "SQL statement \"SELECT f('<redacted>')\"\n" +
				"remote SQL command: SELECT <redacted> FROM public.t WHERE ((id = <redacted>))",
			redacted: 3,
		},
		{
			name:     "SQL not closed where its frame ends is replaced whole",
			context:  "SQL statement \"SELECT 1\"\nsomething no frame opens with",
			want:     "SQL statement \"<redacted>\"",
			redacted: 1,
		},
		{
			// measured on postgres:17.12, 2026-11-27
			name: "a line in a string that opens like a frame is still the SQL",
			context: "SQL statement \"INSERT INTO t (id, note) VALUES (1/0, 'Hello\n" +
				"while driving card 4111')\"\n" +
				"PL/pgSQL function inline_code_block line 1 at EXECUTE",
			want: "SQL statement \"INSERT INTO t (id, note) VALUES (<redacted>/<redacted>, '<redacted>')\"\n" +
				"PL/pgSQL function inline_code_block line 1 at EXECUTE",
			redacted: 3,
		},
		{
			// measured on postgres:18.7, 2026-11-28: 18's name for an expression's frame
			name: "an expression a function evaluated, as 18 names it",
			context: "PL/pgSQL expression \"length('alice@example.com') / 0 > 530906\"\n" +
				"PL/pgSQL function inline_code_block line 1 at IF",
			want: "PL/pgSQL expression \"length('<redacted>') / <redacted> > <redacted>\"\n" +
				"PL/pgSQL function inline_code_block line 1 at IF",
			redacted: 3,
		},
		{
			// measured on postgres:17.12, 2026-11-28: a second statement in the string EXECUTE ran
			name: "a line of the SQL that opens like a frame, outside any string, is still the SQL",
			context: "SQL statement \"SELECT 1/0;\nCOPY g_jobs TO PROGRAM 'echo alice@example.com'\"\n" +
				"PL/pgSQL function inline_code_block line 1 at EXECUTE",
			want: "SQL statement \"SELECT <redacted>/<redacted>;\nCOPY g_jobs TO PROGRAM '<redacted>'\"\n" +
				"PL/pgSQL function inline_code_block line 1 at EXECUTE",
			redacted: 3,
		},
		{
			name:     "and so is one in a bind value",
			context:  "unnamed portal parameter $1 = 'a\nwhile card 4111'\nSQL function \"f\" statement 1",
			want:     "unnamed portal parameter $1 = '<redacted>'\nSQL function \"f\" statement 1",
			redacted: 1,
		},
		{
			name:     "and in a COPY value, up to the line that closes it",
			context:  "COPY t, line 3, column note: \"a\nwhile card 4111\"\nSQL statement \"COPY t FROM STDIN\"",
			want:     "COPY t, line 3, column note: \"<redacted>\"\nSQL statement \"COPY t FROM STDIN\"",
			redacted: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, redacted := redactContext(tt.context)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.redacted, redacted)
		})
	}
}

func TestRedactDeadlockReport(t *testing.T) {
	waits := "Process 112 waits for ShareLock on transaction 754; blocked by process 105.\n" +
		"Process 105 waits for ShareLock on transaction 755; blocked by process 112."

	got, redacted := redactDeadlockReport(waits)
	assert.Equal(t, waits, got, "a report of lock waits alone carries no statement")
	assert.Zero(t, redacted)

	got, redacted = redactDeadlockReport(waits + "\nProcess 112: UPDATE t\n   SET v = 'a'\n WHERE id = 2;\nProcess 105: SELECT 1")
	assert.Equal(t, waits+"\nProcess 112: UPDATE t\n   SET v = '<redacted>'\n WHERE id = <redacted>;\nProcess 105: SELECT <redacted>", got,
		"a statement keeps its lines up to the next process, less its values")
	assert.Equal(t, 3, redacted)

	parameters := waits + "\nProcess 112: UPDATE t SET v = v + $1 WHERE id = $2\nProcess 105: COMMIT"
	got, redacted = redactDeadlockReport(parameters)
	assert.Equal(t, parameters, got, "statements with no values come back as they were")
	assert.Zero(t, redacted)

	got, redacted = redactDeadlockReport(waits + "\nProcess 112: /* job=nightly */ UPDATE t SET v = v\nProcess 105: COMMIT -- by alice")
	assert.Equal(t, waits+"\nProcess 112: /*<redacted>*/ UPDATE t SET v = v\nProcess 105: COMMIT --<redacted>", got,
		"a statement's comments lose their text")
	assert.Equal(t, 2, redacted)

	got, redacted = redactDeadlockReport(waits + "\nProcess 112: SELECT 'a\nProcess 7: b'\nProcess 105: SELECT 1")
	assert.Equal(t, waits+"\nProcess 112: SELECT '<redacted>'\nProcess 105: SELECT <redacted>", got,
		"only the next process's own opening ends a statement, so a value's line that looks like one stays inside it")
	assert.Equal(t, 2, redacted)

	got, redacted = redactDeadlockReport(waits + "\nProcess 112: UPDATE t SET a = 'note\nProcess 105: x' WHERE id = 1\n" +
		"Process 105: UPDATE t SET a = 'alice@example.com' WHERE id = 2")
	assert.Equal(t, waits+"\nProcess 112: UPDATE t SET a = '<redacted>' WHERE id = <redacted>\n"+
		"Process 105: UPDATE t SET a = '<redacted>' WHERE id = <redacted>", got,
		"nor does the next process's opening inside a value")
	assert.Equal(t, 4, redacted)

	got, redacted = redactDeadlockReport(waits + "\nProcess 112: UPDATE t SET note = 'cut off by track_activity_query_size\nProcess 105: SELECT 1")
	assert.Equal(t, waits+"\nProcess 112: UPDATE t SET note = '<redacted>\nProcess 105: SELECT <redacted>", got,
		"a statement cut inside a value loses the rest of it and not the next process")
	assert.Equal(t, 2, redacted)

	got, redacted = redactDeadlockReport(waits + "\nProcess 105: SELECT 1\nProcess 112: SELECT 2")
	assert.Equal(t, waits+"\nProcess 105: <redacted>\nProcess 112: <redacted>", got,
		"statements not in the waits' order are replaced whole")
	assert.Equal(t, 2, redacted)

	translated := "Prozess 112 wartet auf ShareLock auf Transaktion 754; blockiert von Prozess 105.\n" +
		"Prozess 105 wartet auf ShareLock auf Transaktion 755; blockiert von Prozess 112.\n" +
		"Prozess 112: UPDATE yc_dl SET v=2 WHERE id=2;\n" +
		"Prozess 105: UPDATE yc_dl SET v=1 WHERE id=1;"

	got, redacted = redactDeadlockReport(translated)
	assert.Equal(t, "<redacted>", got,
		"a report in no shape the agent reads hides everything, the statements with it")
	assert.Equal(t, 1, redacted)
}

func TestLogRedactionStderrFields(t *testing.T) {
	r := &logRedaction{}

	for _, tt := range []struct {
		name     string
		event    string
		want     string
		redacted int
	}{
		{
			name:  "nothing to replace comes back as it was",
			event: "2026-09-27 01:49:46.933 UTC [12402] FATAL:  database \"yc_no_such_database\" does not exist\n",
			want:  "2026-09-27 01:49:46.933 UTC [12402] FATAL:  database \"yc_no_such_database\" does not exist\n",
		},
		{
			// measured on postgres:18, 2026-09-27: %l numbers every line of an entry
			name: "each line numbered apart by %l",
			event: "2026-09-27 04:37:42.252 UTC [53174] 1 ERROR:  yc prefix probe\n" +
				"2026-09-27 04:37:42.252 UTC [53174] 2 DETAIL:  probe detail\n" +
				"2026-09-27 04:37:42.252 UTC [53174] 3 HINT:  probe hint\n" +
				"2026-09-27 04:37:42.252 UTC [53174] 4 CONTEXT:  PL/pgSQL function inline_code_block line 1 at RAISE\n" +
				"2026-09-27 04:37:42.252 UTC [53174] 5 STATEMENT:  DO $$ BEGIN RAISE EXCEPTION 'yc prefix probe'; END $$\n",
			want: "2026-09-27 04:37:42.252 UTC [53174] 1 ERROR:  yc prefix probe\n" +
				"2026-09-27 04:37:42.252 UTC [53174] 2 DETAIL:  probe detail\n" +
				"2026-09-27 04:37:42.252 UTC [53174] 3 HINT:  probe hint\n" +
				"2026-09-27 04:37:42.252 UTC [53174] 4 CONTEXT:  PL/pgSQL function inline_code_block line 1 at RAISE\n" +
				"2026-09-27 04:37:42.252 UTC [53174] 5 STATEMENT:  DO $$<redacted>$$\n",
			redacted: 1,
		},
		{
			name:     "a Windows line ending is kept",
			event:    "ERROR:  boom\r\nSTATEMENT:  SELECT 'a'\r\n\tFROM t\r\n",
			want:     "ERROR:  boom\r\nSTATEMENT:  SELECT '<redacted>'\r\n\tFROM t\r\n",
			redacted: 1,
		},
		{
			name: "a line of no entry after a field is replaced whole",
			event: "2026-08-15 10:00:34.543 UTC [25666] ERROR:  boom\n" +
				"2026-08-15 10:00:34.543 UTC [25666] STATEMENT:  SELECT 'a'\n" +
				"a line from nowhere that names 42\n",
			want: "2026-08-15 10:00:34.543 UTC [25666] ERROR:  boom\n" +
				"2026-08-15 10:00:34.543 UTC [25666] STATEMENT:  SELECT '<redacted>'\n" +
				"\t<redacted>\n",
			redacted: 2,
		},
		{
			name: "a replaced field that ran over lines is written on their lines, TAB first",
			event: "ERROR:  boom\n" +
				"CONTEXT:  SQL statement \"SELECT 'a'\n\tFROM t\"\n" +
				"\tPL/pgSQL function f() line 3 at SQL statement\n",
			want: "ERROR:  boom\n" +
				"CONTEXT:  SQL statement \"SELECT '<redacted>'\n\tFROM t\"\n" +
				"\tPL/pgSQL function f() line 3 at SQL statement\n",
			redacted: 1,
		},
		{
			name:     "an internal query keeps its shape and loses its values",
			event:    "ERROR:  syntax error at or near \"SELEC\" at character 1\nQUERY:  SELEC 'exec secret'\n",
			want:     "ERROR:  syntax error at or near \"SELEC\" at character 1\nQUERY:  SELEC '<redacted>'\n",
			redacted: 1,
		},
		{
			name:  "a statement with no values comes back as it was",
			event: "ERROR:  boom\nSTATEMENT:  SELECT $1::int\n",
			want:  "ERROR:  boom\nSTATEMENT:  SELECT $1::int\n",
		},
		{
			// measured on 17.12: a csvlog record written into the stderr file at a log_destination change
			name: "a line of no entry that holds a field's keyword is replaced whole",
			event: "2026-12-06 05:37:03.747 EST [42] ERROR:  boom\n" +
				"2026-12-06 05:37:03.747 EST,,,1,,6b0f4a7b.1,136,,2026-12-01 22:30:19 UTC,,0,LOG,00000," +
				"\"parameter \"\"primary_conninfo\"\" changed to \"\"password=hunter2 LOCATION: x\"\"\",,,,,,,,,\"\",\"postmaster\",,0\n",
			want: "2026-12-06 05:37:03.747 EST [42] ERROR:  boom\n" +
				"\t<redacted>\n",
			redacted: 1,
		},
		{
			// measured on 17.12 with backtrace_functions
			name: "a backtrace is kept as written",
			event: "2026-12-06 12:26:40.763 UTC [176] ERROR:  invalid input syntax for type integer: \"paid\" at character 8\n" +
				"2026-12-06 12:26:40.763 UTC [176] BACKTRACE:  \n" +
				"\tpostgres: app postgres [local] SELECT(errsave_finish+0x174) [0xaaaac4526a54]\n" +
				"\tpostgres: app postgres [local] SELECT(int4in+0x18) [0xaaaac4434318]\n" +
				"2026-12-06 12:26:40.763 UTC [176] STATEMENT:  SELECT 'paid'::int\n",
			want: "2026-12-06 12:26:40.763 UTC [176] ERROR:  invalid input syntax for type integer: \"<redacted>\" at character 8\n" +
				"2026-12-06 12:26:40.763 UTC [176] BACKTRACE:  \n" +
				"\tpostgres: app postgres [local] SELECT(errsave_finish+0x174) [0xaaaac4526a54]\n" +
				"\tpostgres: app postgres [local] SELECT(int4in+0x18) [0xaaaac4434318]\n" +
				"2026-12-06 12:26:40.763 UTC [176] STATEMENT:  SELECT '<redacted>'::int\n",
			redacted: 2,
		},
		{
			name:     "an event held back before its end was proven has no last newline",
			event:    "ERROR:  boom\nSTATEMENT:  SELECT 'a'",
			want:     "ERROR:  boom\nSTATEMENT:  SELECT '<redacted>'",
			redacted: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, redacted := r.event([]byte(tt.event), logFormatStderr)

			assert.Equal(t, tt.want, string(got))
			assert.Equal(t, tt.redacted, redacted)
		})
	}
}

func TestEnglishLocale(t *testing.T) {
	for name, want := range map[string]bool{
		"C":                          true,
		"C.UTF-8":                    true,
		"c.utf8":                     true,
		"POSIX":                      true,
		"en":                         true,
		"en_US.UTF-8":                true,
		"en_GB":                      true,
		"en-US":                      true,
		"en_US@euro":                 true,
		"English_United States.1252": true,
		"":                           false,
		"de_DE.UTF-8":                false,
		"es_ES":                      false,
		"Cantonese":                  false,
		"enx_US":                     false,
	} {
		assert.Equal(t, want, englishLocale(name), "lc_messages=%q", name)
	}
}

func TestLogRedactionStderrFieldsInAnotherLanguage(t *testing.T) {
	r := &logRedaction{translated: true}

	for _, tt := range []struct {
		name     string
		event    string
		want     string
		redacted int
	}{
		{
			name: "a verbose entry keeps its code, and its LOCATION goes whole",
			event: "2026-12-05 10:00:00.000 UTC [7] ERROR:  22P02: invalid input syntax for type integer: \"abc secret\"\n" +
				"2026-12-05 10:00:00.000 UTC [7] LOCATION:  int4in, numutils.c:617\n" +
				"2026-12-05 10:00:00.000 UTC [7] STATEMENT:  SELECT 'abc secret'::int\n",
			want: "2026-12-05 10:00:00.000 UTC [7] ERROR:  22P02: <redacted>\n" +
				"2026-12-05 10:00:00.000 UTC [7] LOCATION:  <redacted>\n" +
				"2026-12-05 10:00:00.000 UTC [7] STATEMENT:  SELECT '<redacted>'::int\n",
			redacted: 3,
		},
		{
			name: "a QUERY over several lines keeps its SQL, and a translated CONTEXT after it goes whole",
			event: "2026-12-05 10:00:00.000 UTC [7] ERROR:  boom\n" +
				"2026-12-05 10:00:00.000 UTC [7] QUERY:  SELECT 'query secret'\n" +
				"\tFROM t WHERE id = 4021\n" +
				"2026-12-05 10:00:00.000 UTC [7] CONTESTO:  funzione PL/pgSQL f() riga 3 a »context secret«\n",
			want: "2026-12-05 10:00:00.000 UTC [7] ERROR:  <redacted>\n" +
				"2026-12-05 10:00:00.000 UTC [7] QUERY:  SELECT '<redacted>'\n" +
				"\tFROM t WHERE id = <redacted>\n" +
				"\t<redacted>\n",
			redacted: 4,
		},
		{
			name: "a QUERY keeps its SQL, and the line of another entry after it goes whole",
			event: "2026-12-05 10:00:00.000 UTC [7] ERROR:  boom\n" +
				"2026-12-05 10:00:00.000 UTC [7] QUERY:  SELECT 'query secret'\n" +
				"2026-12-05 10:00:00.000 UTC [8] ERRORE:  sintassi di input non valida per il tipo integer: \"other secret\"\n",
			want: "2026-12-05 10:00:00.000 UTC [7] ERROR:  <redacted>\n" +
				"2026-12-05 10:00:00.000 UTC [7] QUERY:  SELECT '<redacted>'\n" +
				"\t<redacted>\n",
			redacted: 3,
		},
		{
			name: "a HINT and a CONTEXT go whole",
			event: "ERROR:  la sintaxis de entrada no es válida para tipo integer: «hint secret»\n" +
				"HINT:  try «hint secret»\n" +
				"CONTEXT:  SQL statement \"INSERT INTO t VALUES ('frame secret')\"\n" +
				"\tPL/pgSQL function f() line 3 at SQL statement\n",
			want: "ERROR:  <redacted>\n" +
				"HINT:  <redacted>\n" +
				"CONTEXT:  <redacted>\n",
			redacted: 3,
		},
		{
			name: "a STATEMENT keeps its own lines as SQL, and the lines of other entries after it go whole",
			event: "2026-12-05 10:00:00.000 UTC [7] ERROR:  division by zero\n" +
				"2026-12-05 10:00:00.000 UTC [7] STATEMENT:  SELECT 1/0\n" +
				"\tWHERE 'x' <> ''\n" +
				"2026-12-05 10:00:00.000 UTC [8] FEHLER:  ungültige Eingabesyntax für Typ integer: »other secret«\n" +
				"2026-12-05 10:00:00.000 UTC [8] TIPP:  »hint secret«\n",
			want: "2026-12-05 10:00:00.000 UTC [7] ERROR:  <redacted>\n" +
				"2026-12-05 10:00:00.000 UTC [7] STATEMENT:  SELECT <redacted>/<redacted>\n" +
				"\tWHERE '<redacted>' <> '<redacted>'\n" +
				"\t<redacted>\n",
			redacted: 6,
		},
		{
			name: "a line from another user's session opens no field, even with a keyword inside it",
			event: "2026-12-05 10:00:00.000 UTC [7] alice@shop FATAL:  Passwort-Authentifizierung fehlgeschlagen\n" +
				"2026-12-05 10:00:00.000 UTC [8] bob@shop ANWEISUNG:  INSERT INTO t VALUES ('card secret HINT: call back')\n",
			want:     "2026-12-05 10:00:00.000 UTC [7] alice@shop FATAL:  <redacted>\n",
			redacted: 1,
		},
		{
			name:  "an empty message stays",
			event: "2026-12-05 10:00:00.000 UTC [7] FATAL:  \n",
			want:  "2026-12-05 10:00:00.000 UTC [7] FATAL:  \n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, redacted := r.event([]byte(tt.event), logFormatStderr)

			assert.Equal(t, tt.want, string(got))
			assert.Equal(t, tt.redacted, redacted)
		})
	}
}

func TestLogTailsRedactInTheLanguageTheirSettingsGive(t *testing.T) {
	for _, tail := range []logTail{NewErrors().tail, NewTimeouts().tail, NewDeadlocks().tail} {
		rules, ok := tail.readRedaction().(*logRedaction)
		require.True(t, ok, tail.name)
		assert.True(t, rules.translated, "%s: settings not read say no language", tail.name)

		tail.settings = logSettings{lcMessages: "C", lcMessagesSource: "configuration file", read: true}
		assert.False(t, tail.readRedaction().(*logRedaction).translated, tail.name)

		tail.settings = logSettings{lcMessages: "fr_FR.UTF-8", read: true}
		assert.True(t, tail.readRedaction().(*logRedaction).translated, tail.name)

		for _, source := range []string{"default", "configuration file", "command line"} {
			tail.settings = logSettings{lcMessages: "C", lcMessagesSource: source, read: true}
			assert.False(t, tail.readRedaction().(*logRedaction).translated,
				"%s: English set for the whole server at %q", tail.name, source)
		}

		for _, source := range []string{
			"user", "database", "database user", "global", "client", "session",
			"environment variable", "override", "",
		} {
			tail.settings = logSettings{lcMessages: "C", lcMessagesSource: source, read: true}
			assert.True(t, tail.readRedaction().(*logRedaction).translated,
				"%s: English set at %q says nothing of the other sessions' language", tail.name, source)
		}

		assert.False(t, tail.redaction.(*logRedaction).translated, "%s: a read's rules are its own copy", tail.name)
	}

	assert.Equal(t, &errorLineRedaction{}, newM3LogBlock("", &logLanguage{}).tail.readRedaction(),
		"the M3 block's language comes from its own sample, not from the tail's settings")
}

func TestLoggedStderrPlanInAnotherLanguageReplacesTheLinesOfOtherEntries(t *testing.T) {
	plan, _, _ := strings.Cut(measuredAutoExplain, "2026-09-27 04:56:49.971 UTC")
	log := plan +
		"2026-09-27 04:56:49.970 UTC [57793] ZUSAMMENHANG:  SQL-Anweisung »SELECT 1 FROM o WHERE note <> 'context secret'«\n" +
		"2026-09-27 04:56:49.975 UTC [57800] FEHLER:  ungültige Eingabesyntax für Typ integer: »other secret«\n" +
		"2026-09-27 04:56:49.975 UTC [57800] ANWEISUNG:  SELECT 'statement secret'::int\n" +
		unrelatedTraffic

	events, _, _, matched := matchEvents([]byte(log), logFormatStderr, explainMatch, &tailRead{})
	require.Equal(t, 1, matched)

	got, redacted := loggedPlanRedaction.inLanguage(logSettings{lcMessages: "de_DE.UTF-8", read: true}).
		event(events[0], logFormatStderr)

	english, englishRedacted := loggedPlanRedaction.event([]byte(plan), logFormatStderr)

	assert.Equal(t, string(english)+"\t<redacted>\n", string(got),
		"the plan is redacted as in English, and the lines after it go as one")
	assert.Equal(t, englishRedacted+1, redacted)
	assert.NotContains(t, string(got), "secret")
}

func TestLoggedPlanKeepsThePlanRulesInAnotherLanguage(t *testing.T) {
	first, _, _ := strings.Cut(measuredAutoExplainJSON, "\n")
	entry := strings.Replace(first, `,"application_name"`,
		`,"context":"SQL-Anweisung »SELECT 'frame secret'«","application_name"`, 1) + "\n"

	got, redacted := loggedPlanRedaction.inLanguage(logSettings{lcMessages: "de_DE.UTF-8", read: true}).
		event([]byte(entry), logFormatJSON)

	assert.Contains(t, string(got), "Bitmap Heap Scan on public.o", "auto_explain's text is never translated")
	assert.Contains(t, string(got), `"context":"<redacted>"`)
	assert.NotContains(t, string(got), "secret")
	assert.NotContains(t, string(got), "pending")
	assert.Equal(t, 8, redacted, "the plan's seven values, as in English, and the CONTEXT")
}

func TestLogRedactionCSVRecord(t *testing.T) {
	r := &logRedaction{}

	got, redacted := r.event([]byte(measuredMissingDatabaseCSV), logFormatCSV)
	assert.Equal(t, measuredMissingDatabaseCSV, string(got), "unquoted empty columns are NULL and stay")
	assert.Zero(t, redacted)

	appended := strings.TrimSuffix(measuredTimeoutBesideCSV, "\n") + `,"a column a later version appended"` + "\n"

	got, redacted = r.event([]byte(appended), logFormatCSV)
	assert.Equal(t, strings.Replace(appended, `"SELECT pg_sleep(2);"`, `"SELECT pg_sleep(<redacted>);"`, 1), string(got))
	assert.Equal(t, 1, redacted)

	got, redacted = r.event([]byte(`2026-09-27 01:49:46.564 UTC,"postgres","an open quote`+"\n"), logFormatCSV)
	assert.Equal(t, "<redacted>\n", string(got), "a record the agent cannot split is written as nothing")
	assert.Equal(t, 1, redacted)
}

func TestLogRedactionJSONRecord(t *testing.T) {
	r := &logRedaction{}

	escaped := `{"pid":1,"error_severity":"ERROR","message":"café \"quoted\"",` +
		`"context":"while updating tuple (0,1) in relation \"yc_` + string([]byte{0xff}) + `\"",` +
		`"statement":"SELECT '\\\\', E'\t', '\u0001'","nested":{"statement":"SELECT 2"},"query_id":0}` + "\n"

	got, redacted := r.event([]byte(escaped), logFormatJSON)
	assert.Equal(t,
		strings.Replace(escaped, `"statement":"SELECT '\\\\', E'\t', '\u0001'"`,
			`"statement":"SELECT '<redacted>', E'<redacted>', '<redacted>'"`, 1),
		string(got),
		"only the top-level statement is re-encoded; the relation's name keeps its bytes")
	assert.Equal(t, 3, redacted)

	got, redacted = r.event([]byte(`{"message":"cut short`+"\n"), logFormatJSON)
	assert.Equal(t, "<redacted>\n", string(got), "a line the agent cannot split is written as nothing")
	assert.Equal(t, 1, redacted)
}

func TestEscapeJSONIsJsonlogsEncoding(t *testing.T) {
	for _, value := range []string{
		`plain`,
		`a \"quote\" and a \\ backslash`,
		`\b\f\n\r\t`,
		`\u0001\u001f`,
		`café, and bytes ` + string([]byte{0xff, 0xfe}),
	} {
		assert.Equal(t, `"`+value+`"`, escapeJSON(unescapeJSON([]byte(value))),
			"what the server escaped reads back and is escaped again the same")
	}

	assert.Equal(t, "\U0001F600", unescapeJSON([]byte(`😀`)), "a surrogate pair is one character")
}

func TestLogRedactionReEncodesOnlyTheFieldsItChanged(t *testing.T) {
	r := &logRedaction{deadlockReport: true}

	t.Run("csvlog", func(t *testing.T) {
		before := readCSVRecord(t, measuredDeadlockInFunctionCSV)

		got, _ := r.event([]byte(measuredDeadlockInFunctionCSV), logFormatCSV)
		after := readCSVRecord(t, string(got))

		require.Len(t, after, len(before))

		for i := range before {
			switch i {
			case csvDetailIndex, csvContextIndex, csvStatementIndex:
				assert.NotEqual(t, before[i], after[i], "column %d", i)
			default:
				assert.Equal(t, before[i], after[i], "column %d", i)
			}
		}
	})

	t.Run("jsonlog", func(t *testing.T) {
		var before, after map[string]any

		require.NoError(t, json.Unmarshal([]byte(measuredDeadlockInFunctionJSON), &before))

		got, _ := r.event([]byte(measuredDeadlockInFunctionJSON), logFormatJSON)
		require.NoError(t, json.Unmarshal(got, &after))

		require.Len(t, after, len(before))

		for key := range before {
			switch key {
			case "detail", "context", "statement":
				assert.NotEqual(t, before[key], after[key], key)
			default:
				assert.Equal(t, before[key], after[key], key)
			}
		}
	})
}

// matchWritten is matchBody through a collector's redaction: what its file gets.
func matchWritten(format logFormat, m eventMatch, redaction eventRedaction, data string) (body string, matched, redacted int) {
	read := &tailRead{redaction: redaction}

	events, _, _, matched := matchEvents([]byte(data), format, m, read)

	return string(bytes.Join(events, nil)), matched, read.redacted
}

func readCSVRecord(t *testing.T, record string) []string {
	t.Helper()

	reader := csv.NewReader(bytes.NewReader([]byte(record)))
	reader.FieldsPerRecord = -1

	fields, err := reader.Read()
	require.NoError(t, err)

	return fields
}

func TestRedactParameterValuesClosesOnlyAValueTheTextCloses(t *testing.T) {
	got, redacted := redactParameterValues("$1 = 'it''s', $2 = NULL, $3 = '42'")
	assert.Equal(t, "$1 = '<redacted>', $2 = NULL, $3 = '<redacted>'", got)
	assert.Equal(t, 2, redacted)

	got, redacted = redactParameterValues("$1 = 'cut off by log_parameter_max_length_on")
	assert.Equal(t, "$1 = '<redacted>", got, "a value the text leaves open gets no closing quote")
	assert.Equal(t, 1, redacted)
}

func TestLogRedactionAtEveryLevel(t *testing.T) {
	r := &logRedaction{allLevels: true}

	for _, tt := range []struct {
		name     string
		kind     logField
		text     string
		cut      bool
		want     string
		redacted int
	}{
		{
			name:     "a statement",
			kind:     fieldMessage,
			text:     "statement: SELECT * FROM t WHERE secret = 'paid'",
			want:     "statement: SELECT * FROM t WHERE secret = '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a statement after its duration",
			kind:     fieldMessage,
			text:     "duration: 0.159 ms  statement: SELECT 'paid'",
			want:     "duration: 0.159 ms  statement: SELECT '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a statement over several lines",
			kind:     fieldMessage,
			text:     "statement: UPDATE t\nSET note = 'line one\nline two'\nWHERE id = 7",
			want:     "statement: UPDATE t\nSET note = '<redacted>'\nWHERE id = <redacted>",
			redacted: 2,
		},
		{
			name:     "a parse with its duration",
			kind:     fieldMessage,
			text:     "duration: 0.239 ms  parse <unnamed>: SELECT * FROM t WHERE a = $1 OR b = 'paid'",
			want:     "duration: 0.239 ms  parse <unnamed>: SELECT * FROM t WHERE a = $1 OR b = '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a bind of a portal",
			kind:     fieldMessage,
			text:     "duration: 0.527 ms  bind S_1/C_2: SELECT id FROM t WHERE b <> 'paid'",
			want:     "duration: 0.527 ms  bind S_1/C_2: SELECT id FROM t WHERE b <> '<redacted>'",
			redacted: 1,
		},
		{
			name:     "an execute of a portal",
			kind:     fieldMessage,
			text:     "execute S_1/C_2: SELECT id FROM t WHERE b <> 'paid'",
			want:     "execute S_1/C_2: SELECT id FROM t WHERE b <> '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a fetch from a portal",
			kind:     fieldMessage,
			text:     "execute fetch from S_1/C_2: SELECT id FROM t WHERE b <> 'paid'",
			want:     "execute fetch from S_1/C_2: SELECT id FROM t WHERE b <> '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a statement name that holds a colon",
			kind:     fieldMessage,
			text:     "execute a:b: SELECT 'paid'",
			want:     "execute a:b: SELECT '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a statement name that holds a colon and a space",
			kind:     fieldMessage,
			text:     "execute a: b: SELECT 'paid'",
			want:     "execute a: b: SELECT '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a statement cut inside a string",
			kind:     fieldMessage,
			text:     "statement: SELECT 'paid and more",
			cut:      true,
			want:     "statement: SELECT '<redacted>",
			redacted: 1,
		},
		{
			name: "a duration alone",
			kind: fieldMessage,
			text: "duration: 0.159 ms",
			want: "duration: 0.159 ms",
		},
		{
			name: "a message in no shape",
			kind: fieldMessage,
			text: "connection authorized: user=app database=orders application_name=psql",
			want: "connection authorized: user=app database=orders application_name=psql",
		},
		{
			name:     "a plan",
			kind:     fieldMessage,
			text:     "duration: 0.006 ms  plan:\nQuery Text: SELECT * FROM t WHERE b = 'paid'\nSeq Scan on t  (cost=0.00..25.88 rows=6 width=36)\n  Filter: (b = 'paid'::text)",
			want:     "duration: 0.006 ms  plan:\nQuery Text: SELECT * FROM t WHERE b = '<redacted>'\nSeq Scan on t  (cost=0.00..25.88 rows=6 width=36)\n  Filter: (b = '<redacted>'::text)",
			redacted: 2,
		},
		{
			name:     "a changed setting",
			kind:     fieldMessage,
			text:     `parameter "primary_conninfo" changed to "host=primary password=paid"`,
			want:     `parameter "primary_conninfo" changed to "<redacted>"`,
			redacted: 1,
		},
		{
			name:     "a changed setting that holds a quote",
			kind:     fieldMessage,
			text:     `parameter "application_name" changed to "a" and "b"`,
			want:     `parameter "application_name" changed to "<redacted>"`,
			redacted: 1,
		},
		{
			name: "a setting reset",
			kind: fieldMessage,
			text: `parameter "primary_conninfo" removed from configuration file, reset to default`,
			want: `parameter "primary_conninfo" removed from configuration file, reset to default`,
		},
		{
			name:     "bind values",
			kind:     fieldDetail,
			text:     "Parameters: $1 = 'paid', $2 = NULL, $3 = '7'",
			want:     "Parameters: $1 = '<redacted>', $2 = NULL, $3 = '<redacted>'",
			redacted: 2,
		},
		{
			name:     "bind values in lower case",
			kind:     fieldDetail,
			text:     "parameters: $1 = 'paid'",
			want:     "parameters: $1 = '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a bind value that holds the list's separator",
			kind:     fieldDetail,
			text:     "Parameters: $1 = 'a'', $2 = ''b', $2 = 'c'",
			want:     "Parameters: $1 = '<redacted>', $2 = '<redacted>'",
			redacted: 2,
		},
		{
			name:     "a function's variables",
			kind:     fieldDetail,
			text:     "parameters: v_id = '7', v_note = 'paid'",
			want:     "parameters: v_id = '<redacted>', v_note = '<redacted>'",
			redacted: 2,
		},
		{
			name:     "a prepared statement's text",
			kind:     fieldDetail,
			text:     "prepare: PREPARE p(text) AS SELECT * FROM t WHERE b = $1 OR b = 'paid';",
			want:     "prepare: PREPARE p(text) AS SELECT * FROM t WHERE b = $1 OR b = '<redacted>';",
			redacted: 1,
		},
		{
			name:     "a conflict's rows on one line",
			kind:     fieldDetail,
			text:     "Could not find the row to be updated: Remote row (2, paid), replica identity (id)=(2).",
			want:     "Could not find the row to be updated: Remote row (<redacted>).",
			redacted: 1,
		},
		{
			name: "a conflict's rows on the line after it",
			kind: fieldDetail,
			text: "Key already exists in unique index \"c_pkey\", modified locally in transaction 764 at 2026-12-06 10:26:07.214322+00.\n" +
				"Key (id)=(1); existing local row (1, paid); remote row (1, due).",
			want:     "Key already exists in unique index \"c_pkey\", modified locally in transaction 764 at 2026-12-06 10:26:07.214322+00.\nKey (id)=(<redacted>).",
			redacted: 1,
		},
		{
			name:     "a conflict's row that holds a parenthesis and a line break",
			kind:     fieldDetail,
			text:     "Could not find the row to be updated: remote row (2, a)\nKey (b); replica identity (id)=(2).",
			want:     "Could not find the row to be updated: remote row (<redacted>).",
			redacted: 1,
		},
		{
			name:     "a conflict's row cut",
			kind:     fieldDetail,
			text:     "Could not find the row to be updated: remote row (2, paid), replica identity (id)=(2, pa",
			cut:      true,
			want:     "Could not find the row to be updated: remote row (<redacted>",
			redacted: 1,
		},
		{
			name: "a conflict that shows no row",
			kind: fieldDetail,
			text: "Could not apply remote change.",
			want: "Could not apply remote change.",
		},
		{
			name:     "a key the error rules read",
			kind:     fieldDetail,
			text:     "Key (id)=(42) already exists.",
			want:     "Key (id)=(<redacted>) already exists.",
			redacted: 1,
		},
		{
			name:     "a conflict's replica identity keeps its column names",
			kind:     fieldDetail,
			text:     "Could not find the row to be deleted: replica identity (id)=(3).",
			want:     "Could not find the row to be deleted: replica identity (id)=(<redacted>).",
			redacted: 1,
		},
		{
			name:     "a conflict's row under replica identity full",
			kind:     fieldDetail,
			text:     "Could not find the row to be deleted: replica identity full (1, paid).",
			want:     "Could not find the row to be deleted: replica identity full (<redacted>).",
			redacted: 1,
		},
		{
			name:     "a statement in a verbose log",
			kind:     fieldMessage,
			text:     "00000: statement: SELECT 'paid'",
			want:     "00000: statement: SELECT '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a plan in a verbose log",
			kind:     fieldMessage,
			text:     "00000: duration: 0.051 ms  plan:\nQuery Text: SELECT 'paid'\nResult  (cost=0.00..0.01 rows=1 width=32)",
			want:     "00000: duration: 0.051 ms  plan:\nQuery Text: SELECT '<redacted>'\nResult  (cost=0.00..0.01 rows=1 width=32)",
			redacted: 1,
		},
		{
			name:     "a changed setting in a verbose log",
			kind:     fieldMessage,
			text:     `00000: parameter "primary_conninfo" changed to "password=hunter2"`,
			want:     `00000: parameter "primary_conninfo" changed to "<redacted>"`,
			redacted: 1,
		},
		{
			name:     "a statement name over two lines",
			kind:     fieldMessage,
			text:     "execute zz\nname: SELECT 'paid'",
			want:     "execute zz\nname: SELECT '<redacted>'",
			redacted: 1,
		},
		{
			name:     "a statement name that holds a quote",
			kind:     fieldMessage,
			text:     "execute zz: ': SELECT 'paid'",
			want:     "execute zz: <redacted>",
			redacted: 1,
		},
		{
			name:     "a statement whose text holds the name's separator",
			kind:     fieldMessage,
			text:     `execute S_1: SELECT '{"a": 1}', 'paid'`,
			want:     "execute S_1: SELECT '<redacted>', '<redacted>'",
			redacted: 2,
		},
		{
			name:     "a configuration file's token",
			kind:     fieldMessage,
			text:     `syntax error in file "/etc/postgresql/postgresql.conf" line 851, near token "paid"`,
			want:     `syntax error in file "/etc/postgresql/postgresql.conf" line 851, near token "<redacted>"`,
			redacted: 1,
		},
		{
			name:     "an audit entry's statement",
			kind:     fieldMessage,
			text:     "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,SELECT * FROM t WHERE secret = 'paid',<none>,0",
			want:     "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,SELECT * FROM t WHERE secret = '<redacted>',<none>,0",
			redacted: 1,
		},
		{
			name:     "an audit entry's statement quoted as csv",
			kind:     fieldMessage,
			text:     `AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,"SELECT id, 'paid', '""q""'` + "\nFROM t\",<none>,2",
			want:     `AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,"SELECT id, '<redacted>', '<redacted>'` + "\nFROM t\",<none>,2",
			redacted: 2,
		},
		{
			name:     "an audit entry's parameters",
			kind:     fieldMessage,
			text:     `AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,SELECT * FROM t WHERE a = $1 OR b = $2,"paid,""a,b""",0`,
			want:     "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,SELECT * FROM t WHERE a = $1 OR b = $2,<redacted>,0",
			redacted: 1,
		},
		{
			name: "an audit entry with nothing logged",
			kind: fieldMessage,
			text: "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,<not logged>,<not logged>",
			want: "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,<not logged>,<not logged>",
		},
		{
			name: "an audit entry whose statement was logged before",
			kind: fieldMessage,
			text: "AUDIT: SESSION,1,2,READ,SELECT,TABLE,public.t,<previously logged>,<previously logged>,0",
			want: "AUDIT: SESSION,1,2,READ,SELECT,TABLE,public.t,<previously logged>,<previously logged>,0",
		},
		{
			name: "an audit entry whose parameter was too long to log",
			kind: fieldMessage,
			text: "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,SELECT * FROM t WHERE a = $1,<long param suppressed>,0",
			want: "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,SELECT * FROM t WHERE a = $1,<long param suppressed>,0",
		},
		{
			name:     "an audit entry cut after its statement",
			kind:     fieldMessage,
			text:     "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,SELECT 'paid'",
			want:     "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,<redacted>",
			redacted: 1,
		},
		{
			name:     "an audit entry cut inside its statement",
			kind:     fieldMessage,
			text:     `AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,"SELECT 'paid', 'du`,
			want:     "AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,<redacted>",
			redacted: 1,
		},
		{
			name:     "an audit entry whose object name is quoted",
			kind:     fieldMessage,
			text:     `AUDIT: SESSION,1,1,READ,SELECT,TABLE,"public.""a,b""","SELECT * FROM ""a,b"" WHERE c = 'paid'",<none>,0`,
			want:     `AUDIT: SESSION,1,1,READ,SELECT,TABLE,"public.""a,b""","SELECT * FROM ""a,b"" WHERE c = '<redacted>'",<none>,0`,
			redacted: 1,
		},
		{
			name:     "an audit entry cut inside its statement after a quoted object name",
			kind:     fieldMessage,
			text:     `AUDIT: SESSION,1,1,READ,SELECT,TABLE,"public.""a,b""","SELECT * FROM ""a,b"" WHERE c = 'pa`,
			want:     "AUDIT: <redacted>",
			redacted: 1,
		},
		{
			name:     "an audit entry in a verbose log",
			kind:     fieldMessage,
			text:     "00000: AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,SELECT 'paid',<none>,0",
			want:     "00000: AUDIT: SESSION,1,1,READ,SELECT,TABLE,public.t,SELECT '<redacted>',<none>,0",
			redacted: 1,
		},
		{
			name:     "a scheduled job's command",
			kind:     fieldMessage,
			text:     "cron job 1 starting: UPDATE t\nSET secret = 'paid' WHERE id = 2",
			want:     "cron job 1 starting: UPDATE t\nSET secret = '<redacted>' WHERE id = <redacted>",
			redacted: 2,
		},
		{
			name: "a deadlock report",
			kind: fieldDetail,
			text: "Process 42 waits for ShareLock on transaction 7; blocked by process 43.\n" +
				"Process 43 waits for ShareLock on transaction 8; blocked by process 42.\n" +
				"Process 42: UPDATE dl SET v = 'one' WHERE id = 2\n" +
				"Process 43: UPDATE dl SET v = 'two' WHERE id = 1",
			want: "Process 42 waits for ShareLock on transaction 7; blocked by process 43.\n" +
				"Process 43 waits for ShareLock on transaction 8; blocked by process 42.\n" +
				"Process 42: UPDATE dl SET v = '<redacted>' WHERE id = <redacted>\n" +
				"Process 43: UPDATE dl SET v = '<redacted>' WHERE id = <redacted>",
			redacted: 4,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			redact := r.field
			if tt.cut {
				redact = r.cutField
			}

			got, n := redact("", tt.kind, tt.text)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.redacted, n, "values replaced")
		})
	}
}

func TestLogRedactionAtEveryLevelReplacesTheLinesOfOtherEntries(t *testing.T) {
	r := &logRedaction{allLevels: true}

	for _, tt := range []struct {
		name     string
		event    string
		want     string
		redacted int
	}{
		{
			// measured on postgres:17 when log_destination changed to csvlog
			name: "a csvlog record written before its file opened",
			event: "2026-12-06 05:37:03.747 EST [1] LOG:  parameter \"log_timezone\" changed to \"America/New_York\"\n" +
				"2026-12-06 05:37:03.747 EST,,,1,,6b0f4a7b.1,135,,2026-12-01 22:30:19 UTC,,0,LOG,00000," +
				"\"parameter \"\"primary_conninfo\"\" changed to \"\"password=hunter2\"\"\",,,,,,,,,\"\",\"postmaster\",,0\n",
			want: "2026-12-06 05:37:03.747 EST [1] LOG:  parameter \"log_timezone\" changed to \"<redacted>\"\n" +
				"\t<redacted>\n",
			redacted: 2,
		},
		{
			name: "a command's output after a statement",
			event: "2026-12-06 05:37:03.747 EST [42] LOG:  statement: SELECT 'paid'\n" +
				"\tFROM orders\n" +
				"cp: cannot stat '/archive/000000010000000000000042': No such file or directory\n",
			want: "2026-12-06 05:37:03.747 EST [42] LOG:  statement: SELECT '<redacted>'\n" +
				"\tFROM orders\n" +
				"\t<redacted>\n",
			redacted: 2,
		},
		{
			name: "a csvlog record that holds a field's keyword",
			event: "2026-12-06 05:37:03.747 EST [1] LOG:  checkpoint starting: time\n" +
				"2026-12-06 05:37:03.747 EST,,,1,,6b0f4a7b.1,136,,2026-12-01 22:30:19 UTC,,0,LOG,00000," +
				"\"statement: SELECT 'paid', 'LOCATION: Paris'\",,,,,,,,,\"\",\"client backend\",,0\n",
			want: "2026-12-06 05:37:03.747 EST [1] LOG:  checkpoint starting: time\n" +
				"\t<redacted>\n",
			redacted: 1,
		},
		{
			name: "an entry's own lines",
			event: "2026-12-06 05:37:03.747 EST [42] LOG:  checkpoint starting: time\n" +
				"2026-12-06 05:37:03.747 EST [42] DETAIL:  first line\n" +
				"\tsecond line\n",
			want: "2026-12-06 05:37:03.747 EST [42] LOG:  checkpoint starting: time\n" +
				"2026-12-06 05:37:03.747 EST [42] DETAIL:  first line\n" +
				"\tsecond line\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, n := r.stderrEvent([]byte(tt.event), endWhole)
			assert.Equal(t, tt.want, string(got))
			assert.Equal(t, tt.redacted, n, "values replaced")
		})
	}
}
