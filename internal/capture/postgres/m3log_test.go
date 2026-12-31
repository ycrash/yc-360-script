package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// logBlockHarness reads the log block cycle after cycle, over a connection that
// answers with q, against a log of its own.
type logBlockHarness struct {
	t        *testing.T
	block    *m3LogBlock
	language *logLanguage
	q        *fakeLogQuerier
	dir      *logDir
	at       time.Time
}

// logBlockRead is one cycle's log block: its sample line, the sample line's own keys,
// and its body.
type logBlockRead struct {
	header dbcore.SampleHeader
	fields map[string]string
	body   string
}

// newLogBlockHarness starts a harness on a log in format, which the data directory's
// current_logfiles names, already holding seed. The log's messages are in English.
func newLogBlockHarness(t *testing.T, format logFormat, seed string) *logBlockHarness {
	t.Helper()

	dir := newLogDir(t)
	dir.format = format

	if format != logFormatStderr {
		dir.path = strings.TrimSuffix(dir.path, ".log") + formatExtension(format)
	}

	require.NoError(t, os.WriteFile(dir.path, []byte(seed), 0o644))
	dir.writeCurrentLogfiles(string(format) + " log/" + filepath.Base(dir.path))

	language := &logLanguage{}
	language.set("en_US.UTF-8", "configuration file")

	return &logBlockHarness{
		t:        t,
		block:    newM3LogBlock("ycrash_monitor", language),
		language: language,
		q:        &fakeLogQuerier{settings: dir.settings()},
		dir:      dir,
		at:       testCycleStart,
	}
}

// cycle reads the block in a cycle that holds a connection.
func (h *logBlockHarness) cycle() logBlockRead {
	h.t.Helper()

	return h.read(MonitorCycle{Querier: h.q})
}

// outage reads the block in a cycle that could not connect.
func (h *logBlockHarness) outage() logBlockRead {
	h.t.Helper()

	return h.read(MonitorCycle{ConnectErr: errors.New("connection refused")})
}

func (h *logBlockHarness) read(c MonitorCycle) logBlockRead {
	h.t.Helper()

	c.Sample = SampleContext{
		At:     h.at,
		Index:  1,
		Clock:  steppedStatements(h.at),
		Redact: func(err error) string { return errorText(err, "") },
	}
	h.at = h.at.Add(time.Minute)

	var body bytes.Buffer

	header, err := h.block.Read(context.Background(), c, &body)
	require.NoError(h.t, err)

	fields := map[string]string{}
	for _, f := range header.Fields {
		fields[f.Key] = f.Value
	}

	if size, ok := fields["bytes"]; ok {
		assert.Equal(h.t, size, strconv.Itoa(body.Len()), "bytes= is the body's length")
	}

	return logBlockRead{header: header, fields: fields, body: body.String()}
}

// size is the log file's current length, as an offset.
func (h *logBlockHarness) size() string {
	h.t.Helper()

	info, err := os.Stat(h.dir.path)
	require.NoError(h.t, err)

	return strconv.FormatInt(info.Size(), 10)
}

// stderrLogLine is one stderr log line under the server's default prefix.
func stderrLogLine(pid int, level, message string) string {
	return fmt.Sprintf("2026-11-16 09:12:41.204 UTC [%d] %s:  %s\n", pid, level, message)
}

func TestLogBlockOpensAtTheEndAndWritesTheFirstLineOfEachMatchedEntry(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)

	first := h.cycle()

	assert.Equal(t, dbcore.StatusOK, first.header.Status)
	assert.Equal(t, map[string]string{
		"log_format":      "stderr",
		"log_path":        h.dir.path,
		"log_resolved_by": resolvedByCurrentLogfiles,
		"log_access":      LogAccessDirect,
		"from_offset":     strconv.Itoa(len(priorTraffic)),
		"to_offset":       strconv.Itoa(len(priorTraffic)),
		"matched":         "0",
		"lines_dropped":   "0",
		"redacted":        "0",
		"bytes":           "0",
	}, first.fields, "the lines before the first cycle are not the agent's to send")
	assert.False(t, first.header.Reads.Start.IsZero(), "the block is timed by its work")

	h.dir.append(stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "4111 1111 1111 1111"`) +
		stderrLogLine(48211, "STATEMENT", `SELECT '4111 1111 1111 1111'::int`) +
		stderrLogLine(48230, "LOG", "checkpoint starting: time") +
		stderrLogLine(48244, "FATAL", `password authentication failed for user "app_rw"`) +
		stderrLogLine(48244, "DETAIL", `Connection matched file "pg_hba.conf" line 132: "host all all 0.0.0.0/0 scram-sha-256"`) +
		stderrLogLine(48250, "WARNING", "there is no transaction in progress") +
		stderrLogLine(48251, "PANIC", "could not locate a valid checkpoint record"))

	second := h.cycle()

	assert.Equal(t, stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "<redacted>"`)+
		stderrLogLine(48244, "FATAL", `password authentication failed for user "app_rw"`)+
		stderrLogLine(48251, "PANIC", "could not locate a valid checkpoint record"),
		second.body, "the first line of each entry at ERROR, FATAL or PANIC, and no other line")
	assert.Equal(t, 3, second.header.Rows)
	assert.False(t, second.header.Truncated)
	assert.Equal(t, "3", second.fields["matched"])
	assert.Equal(t, "1", second.fields["redacted"])
	assert.Equal(t, first.fields["to_offset"], second.fields["from_offset"])
	assert.Equal(t, h.size(), second.fields["to_offset"])
	assert.NotContains(t, second.fields, "monitoring_user_lines", "a stderr line names no user")
}

func TestLogBlockWritesTheLastEntryInTheCycleThatReadsIt(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	h.dir.append(stderrLogLine(48211, "PANIC", "could not write to file \"pg_wal/xlogtemp.48211\": No space left on device"))

	panicked := h.cycle()

	assert.Equal(t, "1", panicked.fields["matched"], "no later entry is waited for")
	assert.Contains(t, panicked.body, "PANIC:  could not write to file")
	assert.NotContains(t, panicked.fields, "partial_event")

	h.dir.append(stderrLogLine(48211, "CONTEXT", "writing block 0 of relation base/5/16384"))

	after := h.cycle()

	assert.Equal(t, "0", after.fields["matched"], "the rest of the entry is not a line of its own")
	assert.Empty(t, after.body)
}

func TestLogBlockRedactsAFirstLineAsCutWhereItsMessageGoesOn(t *testing.T) {
	tests := []struct {
		name    string
		written string
		want    string
	}{
		{
			name: "the next line goes on with the message",
			written: stderrLogLine(48211, "ERROR", `value "4111 1111" is wrong for this card`) +
				"\tsecond line of the message\n",
			want: stderrLogLine(48211, "ERROR", `value "<redacted>`),
		},
		{
			name: "the next line has begun with a TAB",
			written: stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "12`) +
				"\t3",
			want: stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "<redacted>`),
		},
		{
			name:    "no next line yet, and a quote left open",
			written: stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "12`),
			want:    stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "<redacted>`),
		},
		{
			name:    "no next line yet, and every quote closed",
			written: stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "1234"`),
			want:    stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "<redacted>"`),
		},
		{
			name: "the next line opens a field",
			written: stderrLogLine(48211, "ERROR", `duplicate key value violates unique constraint "orders_pkey"`) +
				stderrLogLine(48211, "DETAIL", "Key (id)=(42) already exists."),
			want: stderrLogLine(48211, "ERROR", `duplicate key value violates unique constraint "orders_pkey"`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
			h.cycle()

			h.dir.append(tt.written)

			read := h.cycle()

			assert.Equal(t, tt.want, read.body)
			assert.Equal(t, "1", read.fields["matched"])
		})
	}
}

func TestLogBlockTakesDeadlocksAndTimeoutsAmongTheErrors(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	h.dir.append(measuredDeadlock +
		stderrLogLine(48260, "ERROR", "canceling statement due to statement timeout") +
		stderrLogLine(48260, "STATEMENT", "SELECT pg_sleep(10)") +
		stderrLogLine(48261, "ERROR", "canceling statement due to lock timeout"))

	read := h.cycle()

	assert.Equal(t, "2026-08-15 10:00:34.543 UTC [25666] ERROR:  deadlock detected\n"+
		stderrLogLine(48260, "ERROR", "canceling statement due to statement timeout")+
		stderrLogLine(48261, "ERROR", "canceling statement due to lock timeout"),
		read.body, "every entry at the three levels, the ones the full capture files apart included")
	assert.NotContains(t, read.body, "UPDATE yc_dl", "a deadlock's report is not its first line")
}

func TestLogBlockWritesTheFirstTwoHundredLines(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	var written strings.Builder
	for i := range 205 {
		written.WriteString(stderrLogLine(48211+i, "ERROR", fmt.Sprintf(`invalid input syntax for type integer: "%d"`, i)))
	}

	h.dir.append(written.String())

	read := h.cycle()

	assert.Equal(t, 200, read.header.Rows)
	assert.True(t, read.header.Truncated)
	assert.Equal(t, "205", read.fields["matched"], "every matched entry is counted, the dropped ones too")
	assert.Equal(t, "5", read.fields["lines_dropped"])
	assert.Equal(t, "200", read.fields["redacted"], "only what is written is counted as replaced")
	assert.Equal(t, 200, strings.Count(read.body, "\n"))
	assert.Contains(t, read.body, "[48410] ERROR", "the first 200")
	assert.NotContains(t, read.body, "[48411] ERROR")
}

// csvLogRecord is a csvlog record of user at level, whose message is quoted as csvlog
// quotes it.
func csvLogRecord(user, level, code, message string) string {
	return `2026-11-16 09:12:41.204 UTC,"` + user + `","orders_db",48211,"10.0.4.21:51234",6734a1b2.bc53,3,"SELECT",` +
		`2026-11-16 09:10:02 UTC,7/1201,0,` + level + `,` + code + `,"` + strings.ReplaceAll(message, `"`, `""`) + `",` +
		`"Key (id)=(42) already exists.","a hint",,,"while running a function","SELECT secret_value",8,,` +
		`"order-service","client backend",,0` + "\n"
}

// jsonLogRecord is a jsonlog record of user at level.
func jsonLogRecord(t *testing.T, user, level, code, message string) string {
	t.Helper()

	encoded, err := json.Marshal(map[string]any{
		"timestamp":        "2026-11-16 09:12:41.204 UTC",
		"user":             user,
		"dbname":           "orders_db",
		"pid":              48211,
		"error_severity":   level,
		"state_code":       code,
		"message":          message,
		"detail":           "Key (id)=(42) already exists.",
		"statement":        "SELECT secret_value",
		"application_name": "order-service",
		"backend_type":     "client backend",
		"query_id":         0,
	})
	require.NoError(t, err)

	return string(encoded) + "\n"
}

func TestLogBlockWritesACSVLogRecordsKeptFieldsAsOneRecord(t *testing.T) {
	h := newLogBlockHarness(t, logFormatCSV, "")
	h.cycle()

	h.dir.append(csvLogRecord("app_rw", "ERROR", "22P02", `invalid input syntax for type integer: "4111"`) +
		csvLogRecord("ycrash_monitor", "ERROR", "57014", "canceling statement due to statement timeout") +
		csvLogRecord("app_rw", "LOG", "00000", "checkpoint starting: time") +
		csvLogRecord("app_rw", "FATAL", "57P01", "terminating connection due to administrator command"))

	read := h.cycle()

	assert.Equal(t, `2026-11-16 09:12:41.204 UTC,ERROR,22P02,"invalid input syntax for type integer: ""<redacted>""",`+
		`"app_rw","orders_db","order-service","client backend"`+"\n"+
		`2026-11-16 09:12:41.204 UTC,FATAL,57P01,"terminating connection due to administrator command",`+
		`"app_rw","orders_db","order-service","client backend"`+"\n",
		read.body, "the time, level, code, message, user, database, application and process type")
	assert.Equal(t, "2", read.fields["matched"], "the monitoring user's record is left out before it is counted")
	assert.Equal(t, "1", read.fields["monitoring_user_lines"])
	assert.Equal(t, "1", read.fields["redacted"])
	assert.Equal(t, "csvlog", read.fields["log_format"])
}

func TestLogBlockWritesAJSONLogRecordsKeptFieldsAsOneLine(t *testing.T) {
	h := newLogBlockHarness(t, logFormatJSON, "")
	h.cycle()

	h.dir.append(jsonLogRecord(t, "app_rw", "ERROR", "22P02", `invalid input syntax for type integer: "4111"`) +
		jsonLogRecord(t, "ycrash_monitor", "FATAL", "57P01", "terminating connection due to administrator command"))

	read := h.cycle()

	assert.Equal(t, `{"timestamp":"2026-11-16 09:12:41.204 UTC","error_severity":"ERROR","state_code":"22P02",`+
		`"message":"invalid input syntax for type integer: \"<redacted>\"","user":"app_rw","dbname":"orders_db",`+
		`"application_name":"order-service","backend_type":"client backend"}`+"\n", read.body)
	assert.Equal(t, "1", read.fields["matched"])
	assert.Equal(t, "1", read.fields["monitoring_user_lines"])
}

func TestLogBlockLeavesOutAJSONLogKeyTheRecordLacks(t *testing.T) {
	h := newLogBlockHarness(t, logFormatJSON, "")
	h.cycle()

	h.dir.append(`{"timestamp":"2026-11-16 09:12:41.204 UTC","pid":48100,"error_severity":"PANIC",` +
		`"state_code":"XX000","message":"could not locate a valid checkpoint record","backend_type":"startup"}` + "\n")

	read := h.cycle()

	assert.Equal(t, `{"timestamp":"2026-11-16 09:12:41.204 UTC","error_severity":"PANIC","state_code":"XX000",`+
		`"message":"could not locate a valid checkpoint record","backend_type":"startup"}`+"\n", read.body)
	assert.Equal(t, "0", read.fields["monitoring_user_lines"], "a record without a user is counted with the rest")
}

func TestLogBlockReplacesEveryMessageWhereTheLogIsNotInEnglish(t *testing.T) {
	tests := []struct {
		name     string
		format   logFormat
		language func(*logLanguage)
		written  func(t *testing.T) string
		want     string
	}{
		{
			name:     "German",
			format:   logFormatStderr,
			language: func(l *logLanguage) { l.set("de_DE.UTF-8", "configuration file") },
			written: func(*testing.T) string {
				return stderrLogLine(48244, "FATAL", "Passwort-Authentifizierung für Benutzer »app_rw« fehlgeschlagen") +
					stderrLogLine(48245, "FEHLER", "ungültige Eingabesyntax für Typ integer: »4111«")
			},
			want: stderrLogLine(48244, "FATAL", redactedValue),
		},
		{
			name:     "a code before the message",
			format:   logFormatStderr,
			language: func(l *logLanguage) { l.set("de_DE.UTF-8", "configuration file") },
			written: func(*testing.T) string {
				return stderrLogLine(48244, "FATAL", "28P01: Passwort-Authentifizierung für Benutzer »app_rw« fehlgeschlagen")
			},
			want: stderrLogLine(48244, "FATAL", "28P01: "+redactedValue),
		},
		{
			name:     "left to the environment",
			format:   logFormatStderr,
			language: func(l *logLanguage) { l.set("", "configuration file") },
			written: func(*testing.T) string {
				return stderrLogLine(48211, "ERROR", "relation \"orders\" does not exist")
			},
			want: stderrLogLine(48211, "ERROR", redactedValue),
		},
		{
			name:     "English set for the monitoring role alone",
			format:   logFormatStderr,
			language: func(l *logLanguage) { l.set("C", "user") },
			written: func(*testing.T) string {
				return stderrLogLine(48244, "FATAL", "Passwort-Authentifizierung für Benutzer »app_rw« fehlgeschlagen")
			},
			want: stderrLogLine(48244, "FATAL", redactedValue),
		},
		{
			name:   "not read in this process",
			format: logFormatStderr,
			written: func(*testing.T) string {
				return stderrLogLine(48211, "ERROR", "relation \"orders\" does not exist")
			},
			want: stderrLogLine(48211, "ERROR", redactedValue),
		},
		{
			name:     "csvlog",
			format:   logFormatCSV,
			language: func(l *logLanguage) { l.set("es_ES.UTF-8", "configuration file") },
			written: func(*testing.T) string {
				return csvLogRecord("app_rw", "ERROR", "22P02", "la sintaxis de entrada no es válida para tipo integer: «4111»")
			},
			want: `2026-11-16 09:12:41.204 UTC,ERROR,22P02,"<redacted>","app_rw","orders_db","order-service","client backend"` + "\n",
		},
		{
			name:     "jsonlog",
			format:   logFormatJSON,
			language: func(l *logLanguage) { l.set("ja_JP.UTF-8", "configuration file") },
			written: func(t *testing.T) string {
				return jsonLogRecord(t, "app_rw", "ERROR", "22P02", "型integerに対する無効な入力構文: \"4111\"")
			},
			want: `{"timestamp":"2026-11-16 09:12:41.204 UTC","error_severity":"ERROR","state_code":"22P02",` +
				`"message":"<redacted>","user":"app_rw","dbname":"orders_db",` +
				`"application_name":"order-service","backend_type":"client backend"}` + "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newLogBlockHarness(t, tt.format, "")
			*h.language = logLanguage{}

			if tt.language != nil {
				tt.language(h.language)
			}

			h.cycle()
			h.dir.append(tt.written(t))

			read := h.cycle()

			assert.Equal(t, tt.want, read.body)
			assert.Equal(t, "1", read.fields["redacted"])
		})
	}
}

func TestLogBlockFollowsARotation(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	previous := h.dir.path

	h.dir.append(stderrLogLine(48211, "ERROR", "division by zero"))
	previousSize := h.size()

	h.dir.rotate()
	h.dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)
	h.dir.append(stderrLogLine(48212, "FATAL", "terminating connection due to administrator command"))

	read := h.cycle()

	assert.Equal(t, stderrLogLine(48211, "ERROR", "division by zero")+
		stderrLogLine(48212, "FATAL", "terminating connection due to administrator command"), read.body,
		"the rest of the file before, then the new one")
	assert.Equal(t, "true", read.fields["rotated"])
	assert.Equal(t, previous, read.fields["log_path_previous"])
	assert.Equal(t, previousSize, read.fields["previous_to_offset"])
	assert.Equal(t, h.dir.path, read.fields["log_path"])
	assert.Equal(t, "0", read.fields["from_offset"], "offsets start again in the new file")
	assert.Equal(t, h.size(), read.fields["to_offset"])
}

func TestLogBlockSaysTheLogWasTruncated(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	first := h.cycle()

	written := stderrLogLine(48211, "ERROR", "division by zero")
	require.NoError(t, os.WriteFile(h.dir.path, []byte(written), 0o644))

	read := h.cycle()

	assert.Equal(t, "true", read.fields["file_truncated"])
	assert.Equal(t, first.fields["to_offset"], read.fields["previous_to_offset"])
	assert.Equal(t, "0", read.fields["from_offset"])
	assert.Equal(t, written, read.body)
}

func TestLogBlockReadsOnWithoutAConnection(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	h.dir.append(stderrLogLine(48100, "FATAL", "the database system is shutting down"))

	down := h.outage()

	assert.Equal(t, stderrLogLine(48100, "FATAL", "the database system is shutting down"), down.body)
	assert.Equal(t, dbcore.StatusOK, down.header.Status)
	assert.True(t, down.header.Reads.Start.IsZero(), "a block that ran no statement has no times")
	assert.Equal(t, 1, h.q.settingsReads, "no statement without a connection")

	h.dir.rotate()
	h.dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)
	h.dir.append(stderrLogLine(48120, "FATAL", "the database system is starting up"))

	restarted := h.outage()

	assert.Equal(t, "true", restarted.fields["rotated"],
		"current_logfiles is read from the data directory last named")
	assert.Equal(t, stderrLogLine(48120, "FATAL", "the database system is starting up"), restarted.body)
}

func TestLogBlockOpensTheLogWithoutAConnection(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	require.NoError(t, os.Remove(filepath.Join(h.dir.dataDirectory, "current_logfiles")))
	require.NoError(t, os.Remove(h.dir.path))

	h.q.settings.currentLogfileDenied = true
	h.q.settings.currentLogfileFormatDenied = true

	unresolved := h.cycle()

	assert.Equal(t, reasonUnresolved, unresolved.fields["reason"])
	assert.NotContains(t, unresolved.fields, "matched")

	require.NoError(t, os.WriteFile(h.dir.path, []byte(priorTraffic), 0o644))
	h.dir.writeCurrentLogfiles("stderr log/" + filepath.Base(h.dir.path))

	opened := h.outage()

	assert.Equal(t, resolvedByCurrentLogfiles, opened.fields["log_resolved_by"])
	assert.Equal(t, "true", opened.fields["resolved_late"], "the lines before it opened were never read")
	assert.Equal(t, strconv.Itoa(len(priorTraffic)), opened.fields["from_offset"])
}

func TestLogBlockAfterStartingWhileTheDatabaseIsDown(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	*h.language = logLanguage{}

	down := h.outage()

	assert.Equal(t, dbcore.StatusOK, down.header.Status)
	assert.Equal(t, map[string]string{
		"reason":     reasonSettingsUnread,
		"log_access": LogAccessUnknown,
		"bytes":      "0",
	}, down.fields, "nothing names the log yet")
	assert.True(t, down.header.Reads.Start.IsZero(), "nothing was read")
	assert.Zero(t, h.q.settingsReads)

	up := h.cycle()

	assert.Equal(t, "true", up.fields["resolved_late"])
	assert.Equal(t, strconv.Itoa(len(priorTraffic)), up.fields["from_offset"])

	h.dir.append(stderrLogLine(48211, "ERROR", "relation \"orders\" does not exist"))

	assert.Equal(t, stderrLogLine(48211, "ERROR", redactedValue), h.cycle().body,
		"until lc_messages is read, the messages count as not in English")

	h.language.set("en_US.UTF-8", "configuration file")
	h.dir.append(stderrLogLine(48212, "ERROR", "relation \"orders\" does not exist"))

	assert.Equal(t, stderrLogLine(48212, "ERROR", "relation \"orders\" does not exist"), h.cycle().body)
}

func TestLogBlockFindsALogTheCollectorStartedWritingMidRun(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.q.settings.loggingCollector = "off"

	off := h.cycle()

	assert.Equal(t, reasonCollectorOff, off.fields["reason"])
	assert.Equal(t, LogAccessNone, off.fields["log_access"])
	assert.Equal(t, logSource{reason: reasonCollectorOff}.unreadState(), h.block.LogState())

	h.q.settings.loggingCollector = "on"

	on := h.cycle()

	assert.Equal(t, LogAccessDirect, on.fields["log_access"], "the settings are read again every cycle")
	assert.Equal(t, dbcore.LogState{Read: true, Path: h.dir.path}, h.block.LogState())
	assert.Equal(t, "true", on.fields["resolved_late"])
	assert.Equal(t, 2, h.q.settingsReads)
}

func TestLogBlockKeepsTheSettingsLastReadWhenTheirReadFails(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	h.dir.append(stderrLogLine(48211, "ERROR", "division by zero"))
	h.dir.rotate()
	h.dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)
	h.dir.append(stderrLogLine(48212, "ERROR", "relation \"orders\" does not exist"))

	h.q.settingsErr = &pgconn.PgError{Severity: "ERROR", Code: queryCanceled,
		Message: "canceling statement due to statement timeout"}

	read := h.cycle()

	assert.Equal(t, statusTimeout, read.header.Status, "the block's statement ran into its time limit")
	assert.Equal(t, "ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", read.fields["error"])
	assert.Equal(t, "true", read.fields["rotated"], "the data directory last read still names the log")
	assert.Equal(t, stderrLogLine(48211, "ERROR", "division by zero")+
		stderrLogLine(48212, "ERROR", "relation \"orders\" does not exist"), read.body, "the log is still read")
}

func TestLogBlockStopsReadingTheLogOnceTheCollectorIsOff(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	h.dir.append(stderrLogLine(48100, "LOG", "received fast shutdown request") +
		stderrLogLine(48105, "FATAL", "terminating connection due to administrator command"))
	h.q.settings.loggingCollector = "off"

	last := h.cycle()

	assert.Equal(t, LogAccessDirect, last.fields["log_access"])
	assert.Equal(t, stderrLogLine(48105, "FATAL", "terminating connection due to administrator command"), last.body,
		"what the file holds is read before it is closed")

	off := h.cycle()

	assert.Equal(t, reasonCollectorOff, off.fields["reason"], "not a log that reads as quiet")
	assert.Equal(t, LogAccessNone, off.fields["log_access"])
	assert.NotContains(t, off.fields, "matched")

	h.q.settings.loggingCollector = "on"
	h.dir.rotate()
	h.dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)

	on := h.cycle()

	assert.Equal(t, LogAccessDirect, on.fields["log_access"])
	assert.Equal(t, h.dir.path, on.fields["log_path"])
	assert.Equal(t, "true", on.fields["resolved_late"])
}

func TestLogBlockDecidesWhereAFirstLineEndsAcrossTheChunksOfARead(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	errorLine := stderrLogLine(48211, "ERROR", `value "4111 1111" is wrong for this card`)
	empty := stderrLogLine(48230, "LOG", "")
	filler := stderrLogLine(48230, "LOG", strings.Repeat("x", logReadChunk-len(errorLine)-len(empty)))

	h.dir.append(filler + errorLine + "\tsecond line of the message\n")

	read := h.cycle()

	assert.Equal(t, stderrLogLine(48211, "ERROR", `value "<redacted>`), read.body,
		"a line that ends where a chunk does is read with the line after it")
}

func TestLogBlockCutsAFirstLineLongerThanAnEventMayBe(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	h.dir.append(stderrLogLine(48211, "ERROR", "relation \""+strings.Repeat("o", MaxEventBytes)+"\" does not exist"))

	read := h.cycle()

	assert.Equal(t, "1", read.fields["events_truncated"])
	assert.Equal(t, "1", read.fields["matched"])
	assert.Len(t, read.body, MaxEventBytes+1, "the cut line and its line break")
}

func TestLogBlockSaysAnUnfinishedLineWasDroppedAtARotation(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	h.dir.append(strings.TrimSuffix(stderrLogLine(48230, "LOG", "checkpoint starting: time"), "\n"))
	h.cycle()

	h.dir.rotate()
	h.dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)

	read := h.cycle()

	assert.Equal(t, "true", read.fields["carry_dropped"])
	assert.NotContains(t, read.fields, "partial_event", "no matched line was written as partial")
	assert.Empty(t, read.body)
}

func TestLogBlockCountsAPartialLineTheCapLeftOut(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	var written strings.Builder
	for i := range m3MaxLogLines {
		written.WriteString(stderrLogLine(48211+i, "ERROR", "division by zero"))
	}

	written.WriteString(strings.TrimSuffix(stderrLogLine(48900, "PANIC", "could not write to file"), "\n"))
	h.dir.append(written.String())
	h.dir.rotate()
	h.dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)

	read := h.cycle()

	assert.Equal(t, m3MaxLogLines, read.header.Rows)
	assert.Equal(t, "1", read.fields["lines_dropped"])
	assert.NotContains(t, read.fields, "partial_event", "the partial line is not in the block")
}

func TestLogBlockLeavesOutTheMonitoringUsersRecordsBeforeItsCap(t *testing.T) {
	h := newLogBlockHarness(t, logFormatCSV, "")
	h.cycle()

	var written strings.Builder
	for range m3MaxLogLines + 2 {
		written.WriteString(csvLogRecord("app_rw", "ERROR", "57014", "canceling statement due to statement timeout"))
		written.WriteString(csvLogRecord("ycrash_monitor", "ERROR", "57014", "canceling statement due to statement timeout"))
	}

	h.dir.append(written.String())

	read := h.cycle()

	assert.Equal(t, m3MaxLogLines, read.header.Rows)
	assert.Equal(t, strconv.Itoa(m3MaxLogLines+2), read.fields["matched"])
	assert.Equal(t, strconv.Itoa(m3MaxLogLines+2), read.fields["monitoring_user_lines"])
	assert.Equal(t, "2", read.fields["lines_dropped"])
	assert.NotContains(t, read.body, "ycrash_monitor")
}

func TestErrorLineRedactionReplacesARecordItCannotSplit(t *testing.T) {
	redaction := &errorLineRedaction{english: true}

	for _, format := range []logFormat{logFormatCSV, logFormatJSON} {
		line, redacted := redaction.endedEvent([]byte(`2026-11-16 09:12:41.204 UTC,"app_rw`), format, endWhole)

		assert.Equal(t, redactedValue+"\n", string(line), "%s", format)
		assert.Equal(t, 1, redacted, "%s", format)
	}
}

func TestLogBlockWritesAFirstLineCutAtARotationAsAPartialEntry(t *testing.T) {
	h := newLogBlockHarness(t, logFormatStderr, priorTraffic)
	h.cycle()

	h.dir.append(strings.TrimSuffix(stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "4111`), "\n"))

	unfinished := h.cycle()

	assert.Equal(t, "0", unfinished.fields["matched"], "a line is written once it is whole")
	assert.Equal(t, unfinished.fields["from_offset"], unfinished.fields["to_offset"])

	h.dir.rotate()
	h.dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)

	rotated := h.cycle()

	assert.Equal(t, "true", rotated.fields["partial_event"])
	assert.Equal(t, "1", rotated.fields["matched"])
	assert.Equal(t, stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "<redacted>`), rotated.body)
}

// onHostLog returns a log in format, in a data directory of its own that both of
// conn's settings reads name. A stderr log already holds priorTraffic.
func onHostLog(t *testing.T, conn *fakeM3Conn, format logFormat) *logDir {
	t.Helper()

	dir := newLogDir(t)
	dir.format = format

	if format != logFormatStderr {
		dir.path = strings.TrimSuffix(dir.path, ".log") + formatExtension(format)
	}

	seed := priorTraffic
	if format != logFormatStderr {
		seed = ""
	}

	require.NoError(t, os.WriteFile(dir.path, []byte(seed), 0o644))
	dir.writeCurrentLogfiles(string(format) + " log/" + filepath.Base(dir.path))

	settings := m3Settings()
	settings["data_directory"] = dir.dataDirectory
	settings["log_destination"] = string(format)
	conn.answers[m3ServerSettingsSQL] = fakeAnswer{rows: settingRows(settings)}

	conn.log = &fakeLogQuerier{settings: dir.settings()}

	return dir
}

// logBlockOf returns the log block of an M3 sample as written: its capture line, its
// sample line and its body, which bytes= measures.
func logBlockOf(t *testing.T, file string) string {
	t.Helper()

	sample := strings.Index(file, " source="+m3LogSource+" ")
	require.Positive(t, sample, "the sample has a log block")

	sampleLine := strings.LastIndex(file[:sample], "\n")
	captureLine := strings.LastIndex(file[:sampleLine], "\n") + 1
	bodyStart := sample + strings.Index(file[sample:], "\n") + 1

	size, err := strconv.Atoi(headerFields(t, file[sampleLine+1:bodyStart-1])["bytes"])
	require.NoError(t, err)

	return file[captureLine : bodyStart+size]
}

// testDataDirectory is where the goldens say the database keeps its data.
const testDataDirectory = "/var/lib/postgresql/17/main"

// loggedDeadlock is a deadlock's stderr entry: its first line, then its report.
const loggedDeadlock = "2026-11-16 09:12:52.310 UTC [48266] ERROR:  deadlock detected\n" +
	"2026-11-16 09:12:52.310 UTC [48266] DETAIL:  Process 48266 waits for ShareLock on transaction 9120; blocked by process 48263.\n" +
	"\tProcess 48263 waits for ShareLock on transaction 9121; blocked by process 48266.\n" +
	"\tProcess 48266: UPDATE orders SET status = 'paid' WHERE id = 42\n" +
	"\tProcess 48263: UPDATE orders SET status = 'void' WHERE id = 43\n" +
	"2026-11-16 09:12:52.310 UTC [48266] HINT:  See server log for query details.\n" +
	"2026-11-16 09:12:52.310 UTC [48266] CONTEXT:  while updating tuple (0,7) in relation \"orders\"\n" +
	"2026-11-16 09:12:52.310 UTC [48266] STATEMENT:  UPDATE orders SET status = 'paid' WHERE id = 42\n"

func TestSamplerLogBlockInEachFormat(t *testing.T) {
	tests := []struct {
		format  logFormat
		golden  string
		written func(t *testing.T) string
	}{
		{
			format: logFormatStderr,
			golden: "pg_m3_log_stderr.txt",
			written: func(*testing.T) string {
				return stderrLogLine(48211, "ERROR", `invalid input syntax for type integer: "4111 1111 1111 1111"`) +
					stderrLogLine(48211, "STATEMENT", `SELECT '4111 1111 1111 1111'::int`) +
					stderrLogLine(48244, "FATAL", `password authentication failed for user "app_rw"`) +
					stderrLogLine(48244, "DETAIL", `Connection matched file "pg_hba.conf" line 132: "host all all 0.0.0.0/0 scram-sha-256"`) +
					stderrLogLine(48250, "ERROR", `malformed array literal: "{1,2`) +
					"\t3}\"\n" +
					stderrLogLine(48250, "DETAIL", `Unexpected "}" character.`) +
					loggedDeadlock +
					stderrLogLine(48270, "ERROR", "canceling statement due to statement timeout") +
					stderrLogLine(48270, "STATEMENT", "SELECT pg_sleep(10)") +
					stderrLogLine(48271, "LOG", "checkpoint starting: time")
			},
		},
		{
			format: logFormatCSV,
			golden: "pg_m3_log_csvlog.txt",
			written: func(*testing.T) string {
				return csvLogRecord("app_rw", "ERROR", "22P02", `invalid input syntax for type integer: "4111 1111 1111 1111"`) +
					csvLogRecord("app_rw", "FATAL", "28P01", `password authentication failed for user "app_rw"`) +
					csvLogRecord("app_rw", "ERROR", "22P02", "malformed array literal: \"{1,2\n3}\"") +
					csvLogRecord("app_rw", "ERROR", "40P01", "deadlock detected") +
					csvLogRecord("ycrash_monitor", "ERROR", "57014", "canceling statement due to statement timeout") +
					csvLogRecord("app_rw", "LOG", "00000", "checkpoint starting: time")
			},
		},
		{
			format: logFormatJSON,
			golden: "pg_m3_log_jsonlog.txt",
			written: func(t *testing.T) string {
				return jsonLogRecord(t, "app_rw", "ERROR", "22P02", `invalid input syntax for type integer: "4111 1111 1111 1111"`) +
					jsonLogRecord(t, "app_rw", "FATAL", "28P01", `password authentication failed for user "app_rw"`) +
					jsonLogRecord(t, "app_rw", "ERROR", "22P02", "malformed array literal: \"{1,2\n3}\"") +
					jsonLogRecord(t, "app_rw", "ERROR", "40P01", "deadlock detected") +
					jsonLogRecord(t, "ycrash_monitor", "ERROR", "57014", "canceling statement due to statement timeout") +
					jsonLogRecord(t, "app_rw", "LOG", "00000", "checkpoint starting: time")
			},
		},
	}

	for _, tt := range tests {
		t.Run(string(tt.format), func(t *testing.T) {
			conn := newFakeM3Conn()
			dir := onHostLog(t, conn, tt.format)

			sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), onTheDatabasesHost())

			first, _ := sampleCycle(t, sampler, 0, 0)
			sampler.Uploaded(first, true)

			dir.append(tt.written(t))

			_, file := sampleCycle(t, sampler, 1, 0)

			assert.Equal(t, golden(t, tt.golden), strings.ReplaceAll(logBlockOf(t, file), dir.dataDirectory, testDataDirectory))
		})
	}
}

func TestSamplerCountsTheLogFileAsEvidenceOnceTheLogBlockHasItOpen(t *testing.T) {
	conn := newFakeM3Conn()
	onHostLog(t, conn, logFormatStderr)

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), onTheDatabasesHost())

	evidence := func(file string) string {
		t.Helper()

		_, body, ok := sampleBlockOf(t, file, "agent")
		require.True(t, ok)

		for _, row := range body {
			if value, found := strings.CutPrefix(row, "agent_on_db_host_evidence,"); found {
				return value
			}
		}

		return ""
	}

	_, first := sampleCycle(t, sampler, 0, 0)

	assert.NotContains(t, evidence(first), evidenceLogFile, "the log block reads after the same-host check")
	assert.Contains(t, first, "log_access=direct")

	_, second := sampleCycle(t, sampler, 1, 0)

	assert.Contains(t, evidence(second), evidenceLogFile)
}

func TestSamplerLogBlockReadsMessagesInTheLanguageItsCycleRead(t *testing.T) {
	conn := newFakeM3Conn()
	dir := onHostLog(t, conn, logFormatStderr)

	inLanguage := func(lcMessages, source string) {
		settings := m3Settings()
		settings["data_directory"] = dir.dataDirectory
		settings["lc_messages"] = lcMessages

		rows := settingRows(settings)
		for _, row := range rows {
			if *row[0].(*string) == "lc_messages" {
				row[2] = ptr(source)
			}
		}

		conn.answers[m3ServerSettingsSQL] = fakeAnswer{rows: rows}
	}

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), onTheDatabasesHost())

	inLanguage("de_DE.UTF-8", "configuration file")
	sampleCycle(t, sampler, 0, 0)

	dir.append(stderrLogLine(48244, "FATAL", "Passwort-Authentifizierung für Benutzer »app_rw« fehlgeschlagen"))

	_, german := sampleCycle(t, sampler, 1, 0)

	assert.Contains(t, logBlockOf(t, german), "FATAL:  <redacted>\n")

	inLanguage("en_US.UTF-8", "configuration file")
	dir.append(stderrLogLine(48245, "FATAL", `password authentication failed for user "app_rw"`))

	_, english := sampleCycle(t, sampler, 2, 0)

	assert.Contains(t, logBlockOf(t, english), `FATAL:  password authentication failed for user "app_rw"`,
		"the cycle's own pg_metadata_server is read before the log")

	inLanguage("C", "user")
	dir.append(stderrLogLine(48246, "FATAL", "Passwort-Authentifizierung für Benutzer »app_rw« fehlgeschlagen"))

	_, roleOwn := sampleCycle(t, sampler, 3, 0)

	assert.Contains(t, logBlockOf(t, roleOwn), "FATAL:  <redacted>\n",
		"English set for the monitoring role says nothing of the other sessions' language")
}
