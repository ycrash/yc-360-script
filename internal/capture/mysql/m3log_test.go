package mysql

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// Lines in the error log's format, as MySQL 8.4 writes them.
const (
	pageCorruptionLine = "2026-12-11T12:44:27.345645Z 11 [ERROR] [MY-011906] [InnoDB] Database page corruption on disk " +
		"or a failed file read of page [page id: space=2, page number=4]. You may have to recover from a backup."
	eventFailedNote    = "2026-12-11T12:44:00.181190Z 13 [Note] [MY-010046] [Server] Event Scheduler: [root@%].[rev.e] event execution failed."
	selfSignedWarning  = "2026-12-11T12:35:52.837822Z 0 [Warning] [MY-010068] [Server] CA certificate ca.pem is self signed."
	serverStartLine    = "2026-12-11T12:36:10.000000Z 0 [System] [MY-010116] [Server] /usr/sbin/mysqld (mysqld 8.4.13) starting as process 1"
	deadlockDumpLine   = "TRANSACTION 1817, ACTIVE 6 sec starting index read"
	datelessCrashLine  = "12:36:05 UTC - mysqld got signal 11 ;"
	crashStatementLine = "Query (7fff800057d8): SELECT 'rev-line2-quoted' AS a, 4532015112830366 AS card_no FROM DUAL"
)

// logValues are the values in the measured logs' statements and rows; none may be written
// but an event's SIGNAL text, which is written as read.
var logValues = []string{
	"rev-line2-quoted", "4532015112830366", "rev-line4", "778899", "20261211", "rev-crash-quoted", "rev-holder",
	"rev-comment-text", "774411", "774412", "bob.secret@example.com", "yc-src-secret",
}

func assertNoLogValue(t *testing.T, text string) {
	t.Helper()

	for _, value := range logValues {
		assert.NotContains(t, text, value)
	}
}

// testLog is an error log in a temporary directory and the log block whose settings give
// its path.
type testLog struct {
	t     *testing.T
	path  string
	block *m3LogBlock
}

// newTestLog returns an empty error log and its block, which has not read it yet.
func newTestLog(t *testing.T) *testLog {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	settings := &errorLogSettings{}
	settings.set(path, dir, "")

	block := &m3LogBlock{settings: settings}
	t.Cleanup(block.tail.close)

	return &testLog{t: t, path: path, block: block}
}

// openTestLog returns a test log whose block has read it once, opening it at its end.
func openTestLog(t *testing.T) *testLog {
	t.Helper()

	l := newTestLog(t)
	l.read()

	return l
}

func (l *testLog) append(lines ...string) {
	l.t.Helper()

	l.appendText(strings.Join(lines, "\n") + "\n")
}

func (l *testLog) appendText(text string) {
	l.t.Helper()

	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(l.t, err)

	_, err = f.WriteString(text)
	require.NoError(l.t, err)
	require.NoError(l.t, f.Close())
}

func (l *testLog) size() int64 {
	l.t.Helper()

	info, err := os.Stat(l.path)
	require.NoError(l.t, err)

	return info.Size()
}

// read runs one cycle's read of the block and returns its sample line and its text.
func (l *testLog) read() (dbcore.SampleHeader, string) {
	l.t.Helper()

	var body strings.Builder

	header, err := l.block.Read(context.Background(), MonitorCycle{}, &body)
	require.NoError(l.t, err)
	require.Equal(l.t, dbcore.StatusOK, header.Status)

	return header, body.String()
}

// blockKeys returns the block's own keys and values as its sample line writes them.
func blockKeys(h dbcore.SampleHeader) string {
	keys := make([]string, len(h.Fields))
	for i, f := range h.Fields {
		keys[i] = f.Key + "=" + f.Value
	}

	return strings.Join(keys, " ")
}

// headerValue returns the value of key on the block's sample line, empty where it has none.
func headerValue(h dbcore.SampleHeader, key string) string {
	for _, f := range h.Fields {
		if f.Key == key {
			return f.Value
		}
	}

	return ""
}

func measuredLog(t *testing.T, name string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("testdata", "logshapes", name))
	require.NoError(t, err)

	return string(data)
}

// crashReport returns the lines of log from its crash report's first line to its end.
func crashReport(t *testing.T, log string) []string {
	t.Helper()

	lines := strings.Split(strings.TrimSuffix(log, "\n"), "\n")

	for i, line := range lines {
		if isCrashReportStart(line) {
			return lines[i:]
		}
	}

	t.Fatal("the log has no crash report")

	return nil
}

func TestLogBlockOpensTheLogAtItsEndAndWritesTheErrorEntriesAddedAfter(t *testing.T) {
	l := newTestLog(t)
	l.append(pageCorruptionLine)

	header, text := l.read()

	end := l.size()
	assert.Equal(t, fmt.Sprintf("log_path=%s log_access=direct from_offset=%d to_offset=%d matched=0 lines_dropped=0 "+
		"redacted=0 bytes=0", l.path, end, end), blockKeys(header), "what the log contained before is not sent")
	assert.Empty(t, text)

	notAnError := "2026-12-11T12:45:00.000000Z 0 [Note] [MY-010000] [Server] a note that quotes [ERROR] [MY-011906]"
	l.append(eventFailedNote, pageCorruptionLine, selfSignedWarning, notAnError)

	header, text = l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text, "only the entry whose priority field is ERROR")
	assert.Equal(t, fmt.Sprintf("log_path=%s log_access=direct from_offset=%d to_offset=%d matched=1 lines_dropped=0 "+
		"redacted=0 bytes=%d", l.path, end, l.size(), len(text)), blockKeys(header))
	assert.Equal(t, 1, header.Rows)
	assert.False(t, header.Truncated)
	assert.True(t, header.Reads.Start.IsZero(), "the block runs no statement, so it has no times")
}

func TestLogBlockWritesACrashReportWithEachVersionsFirstLine(t *testing.T) {
	for _, version := range []string{"8.0.27", "8.0.46", "8.4.13", "9.7.4"} {
		t.Run(version, func(t *testing.T) {
			log := measuredLog(t, version+"-crash.log")
			report := crashReport(t, log)

			l := openTestLog(t)
			l.appendText(log)
			l.append(serverStartLine, deadlockDumpLine)

			header, text := l.read()

			written := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
			require.Len(t, written, len(report), "the report from its first line up to the restarted server's")
			assert.Equal(t, "1", headerValue(header, "matched"), "a crash report is one entry")
			assert.Equal(t, "7", headerValue(header, "redacted"), "the statement's seven values")

			for i, line := range report {
				if strings.HasPrefix(line, "Query (") {
					assert.Regexp(t, `^Query \([0-9a-f]+\): SELECT SLEEP\(<redacted>\),\s+'<redacted>' AS a,\s+<redacted> AS card_no,`+
						`\s+'<redacted>' AS c, <redacted> AS n4 FROM DUAL WHERE <redacted> = <redacted>$`, written[i])

					continue
				}

				assert.Equal(t, line, written[i])
			}

			assertNoLogValue(t, text)
		})
	}
}

func TestLogBlockWritesTheCrashReportAndNoDeadlockReportOfARecordedLog(t *testing.T) {
	log := measuredLog(t, "8.0.27-deadlock-then-crash.log")

	l := openTestLog(t)
	l.appendText(log)

	header, text := l.read()

	assert.True(t, strings.HasPrefix(text, "12:53:47 UTC - mysqld got signal 11 ;\n"), "the crash report's first line, with no date, starts the text")
	assert.Contains(t, text, "Query (7fff74038c48): SELECT SLEEP(<redacted>), '<redacted>' AS a, <redacted> AS card_no, "+
		"<redacted> AS pin FROM DUAL WHERE <redacted> = <redacted>\n")
	assert.NotContains(t, text, "TRANSACTION ", "a deadlock report is never written")
	assert.NotContains(t, text, "starting as process", "the restarted server's first line ends the report")
	assert.Equal(t, "1", headerValue(header, "matched"))
	assertNoLogValue(t, text)
}

func TestLogBlockWritesAnEventsSignalTextAsRead(t *testing.T) {
	log := measuredLog(t, "8.4.13-event-errors-then-crash.log")

	l := openTestLog(t)
	l.appendText(log)

	header, text := l.read()

	signal := "2026-12-11T12:44:00.181153Z 13 [ERROR] [MY-010045] [Server] Event Scheduler: [root@%][rev.e] " +
		"rev-sig-line1 rev-sig-line2 card 4532015112830366 pin 778899\n"
	assert.True(t, strings.HasPrefix(text, signal), "the application's own text, with no quotes, as read")
	assert.Equal(t, 5, strings.Count(text, "[MY-010045]"))
	assert.NotContains(t, text, "[MY-010046]", "the note after each failure is not an error")
	assert.Equal(t, "6", headerValue(header, "matched"), "five errors and the crash report")
	assert.Equal(t, "4", headerValue(header, "redacted"), "only the crashed statement's three values and its comment")

	query := "Query (ffff2013d2e0): SELECT SLEEP(<redacted>),        '<redacted>' AS a,   <redacted> AS card_no -- <redacted>\n"
	assert.Contains(t, text, query, "a comment runs to the line's end, the server having written each line break as a space")
	_, report, found := strings.Cut(text, "UTC - mysqld got signal")
	require.True(t, found, "the crash report is written")
	assertNoLogValue(t, report)
}

func TestLogBlockWritesNoPageDumpButTheCrashReportAfterAnAssertion(t *testing.T) {
	log := measuredLog(t, "8.4.13-corrupt-page-crash.log")

	l := openTestLog(t)
	l.appendText(log)

	header, text := l.read()

	assert.Equal(t, 5, strings.Count(text, " [ERROR] "))
	assert.NotContains(t, text, "hex 0b0b5f37", "a page dump has no time and is not part of a crash report")
	assert.NotContains(t, text, "InnoDB: We intentionally generate a memory trap.", "logged before the crash report's first line, so not part of it")
	assert.Contains(t, text, "\nQuery (ffff48016c30): SELECT COUNT(*), MAX(holder) FROM rev.cards\n")
	assert.Equal(t, "6", headerValue(header, "matched"))
	assert.Equal(t, "0", headerValue(header, "lines_dropped"))
}

func TestLogBlockReplacesTheValuesAReplicaAndAnEventQuote(t *testing.T) {
	rowConflict := "2026-11-15T22:27:49.620005Z 12 [ERROR] [MY-010584] [Repl] Replica SQL for channel '': Worker 1 " +
		"failed executing transaction 'bfd292d9-e143-11f1-b72d-eae81f6bb5c4:10' at source log binlog.000003, " +
		"end_log_pos 1462; Could not execute Write_rows event on table app.orders; Duplicate entry '774411' for key " +
		"'orders.PRIMARY', Error_code: 1062; handler error HA_ERR_FOUND_DUPP_KEY; the event's source log " +
		"binlog.000003, end_log_pos 1462, Error_code: MY-001062"
	statementConflict := "2026-11-15T22:27:55.763698Z 21 [ERROR] [MY-010584] [Repl] Replica SQL for channel '': " +
		"Worker 1 failed executing transaction 'bfd292d9-e143-11f1-b72d-eae81f6bb5c4:11' at source log " +
		"binlog.000003, end_log_pos 1802; Error 'Duplicate entry '774412' for key 'orders.PRIMARY'' on query. " +
		"Default database: ''. Query: 'INSERT INTO app.orders VALUES (774412, 'bob.secret@example.com', " +
		"'yc-src-secret')', Error_code: MY-001062"
	eventConflict := "2026-11-15T22:27:59.829171Z 14 [ERROR] [MY-010045] [Server] Event Scheduler: [root@%][app.ev1] " +
		"Duplicate entry '774411' for key 'orders.PRIMARY'"

	l := openTestLog(t)
	l.append(rowConflict, statementConflict, eventConflict)

	header, text := l.read()

	assert.Equal(t, strings.Join([]string{
		"2026-11-15T22:27:49.620005Z 12 [ERROR] [MY-010584] [Repl] Replica SQL for channel '<redacted>', Error_code: " +
			"1062; handler error HA_ERR_FOUND_DUPP_KEY; the event's source log binlog.000003, end_log_pos 1462, " +
			"Error_code: MY-001062",
		"2026-11-15T22:27:55.763698Z 21 [ERROR] [MY-010584] [Repl] Replica SQL for channel '<redacted>'. Query: " +
			"'INSERT INTO app.orders VALUES (<redacted>, '<redacted>', '<redacted>')', Error_code: MY-001062",
		"2026-11-15T22:27:59.829171Z 14 [ERROR] [MY-010045] [Server] Event Scheduler: [root@%][app.ev1] Duplicate " +
			"entry '<redacted>'",
		"",
	}, "\n"), text, "the statement's closing quote is found past the error code the applier writes after it")
	assert.Equal(t, "6", headerValue(header, "redacted"))
	assertNoLogValue(t, text)
}

func TestLogBlockWritesNoStatementLineOutsideACrashReport(t *testing.T) {
	l := openTestLog(t)
	l.append(crashStatementLine, "Connection ID (thread ID): 11", "Status: NOT_KILLED")

	header, text := l.read()

	assert.Empty(t, text)
	assert.Equal(t, "0", headerValue(header, "matched"))
}

func TestLogBlockOpenedInsideACrashReportWritesNoneOfItsRest(t *testing.T) {
	l := newTestLog(t)
	l.append(datelessCrashLine, "Thread pointer: 0x7fff80012a40")
	l.appendText("Query (7fff800057d8): SELECT 'rev-line2-quoted' AS a, '")
	l.read()

	l.append(pageCorruptionLine[:60]+" rev-line4' AS b FROM DUAL", "Connection ID (thread ID): 11", pageCorruptionLine)

	_, text := l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text,
		"the rest of the line the log ended inside is dropped though it looks like an entry, and no report is open")
	assertNoLogValue(t, text)
}

func TestLogBlockWaitsForTheLineBreakOfALineTheReadEndsInside(t *testing.T) {
	l := openTestLog(t)
	l.append(datelessCrashLine)
	l.appendText("Query (7fff800057d8): SELECT 'rev-line2-quoted' AS a, 4532")

	_, first := l.read()

	assert.Equal(t, datelessCrashLine+"\n", first)

	l.append("015112830366 AS card_no FROM DUAL", serverStartLine)

	header, second := l.read()

	assert.Equal(t, "Query (7fff800057d8): SELECT '<redacted>' AS a, <redacted> AS card_no FROM DUAL\n", second,
		"the line whole once its line break is read, the report continued from the cycle before")
	assert.Equal(t, "0", headerValue(header, "matched"), "the report was counted in the cycle that read its first line")
	assert.Empty(t, headerValue(header, "partial_event"))
}

func TestLogBlockCutsALineOverTheLimitAndRedactsWhatItKeeps(t *testing.T) {
	cases := map[string]string{
		"inside a string": "Query (7fff800057d8): SELECT 1, '" + strings.Repeat("rev-line2-quoted ", 20000) + "' FROM DUAL",
		"inside a number": "Query (7fff800057d8): SELECT " + strings.Repeat("4532015112830366, ", 20000) + "1 FROM DUAL",
	}

	for name, query := range cases {
		t.Run(name, func(t *testing.T) {
			l := openTestLog(t)
			l.append(datelessCrashLine)
			l.appendText(query[:200000])

			_, first := l.read()
			assert.Equal(t, datelessCrashLine+"\n", first)

			l.append(query[200000:], serverStartLine, pageCorruptionLine)

			header, second := l.read()

			lines := strings.Split(strings.TrimSuffix(second, "\n"), "\n")
			require.Len(t, lines, 2, "the cut line's rest is not a line of its own")
			assert.True(t, strings.HasSuffix(lines[0], "<redacted>..."), "the cut value replaced, then the mark")
			assert.LessOrEqual(t, len(lines[0]), m3MaxLineBytes)
			assert.Equal(t, pageCorruptionLine, lines[1])
			assert.Equal(t, "1", headerValue(header, "events_truncated"))
			assertNoLogValue(t, second)
		})
	}
}

func TestLogBlockDropsTheRestOfALineLongerThanTheScanCap(t *testing.T) {
	l := openTestLog(t)
	l.append(datelessCrashLine)
	l.appendText("Query (7fff800057d8): SELECT " + strings.Repeat("4532015112830366, ", MaxScanBytes/18+1))

	header, first := l.read()

	assert.Empty(t, first)
	assert.Equal(t, "true", headerValue(header, "scan_truncated"))
	assert.Equal(t, strconv.FormatInt(l.size(), 10), headerValue(header, "to_offset"))
	assert.Equal(t, strconv.FormatInt(l.size(), 10), headerValue(header, "skipped_bytes"))
	assert.Empty(t, headerValue(header, "partial_event"), "no report was open: its first line was skipped too")
	assert.Equal(t, "0", headerValue(header, "matched"))

	l.append(pageCorruptionLine[:60]+" 778899 FROM DUAL", "Connection ID (thread ID): 11", pageCorruptionLine)

	_, second := l.read()

	assert.Equal(t, pageCorruptionLine+"\n", second,
		"the skip ended inside the statement's line, whose rest is dropped though it looks like an entry")
	assertNoLogValue(t, second)
}

func TestLogBlockSaysPartialEventForACrashReportTheScanCapSkips(t *testing.T) {
	l := openTestLog(t)
	l.append(datelessCrashLine)
	l.read()

	frame := "/usr/sbin/mysqld(handle_fatal_signal+0x32b) [0x5555566e469b]\n"
	l.appendText(strings.Repeat(frame, MaxScanBytes/len(frame)+1))

	header, text := l.read()

	assert.Empty(t, text)
	assert.Equal(t, "true", headerValue(header, "scan_truncated"))
	assert.Equal(t, "true", headerValue(header, "partial_event"))
}

func TestLogBlockReplacesTheRestOfAStatementSplitByAnotherEntry(t *testing.T) {
	report := crashReport(t, measuredLog(t, "8.4.13-crash-statement-split.log"))

	l := openTestLog(t)
	l.append(report...)
	l.append(serverStartLine)

	header, text := l.read()

	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	require.Len(t, lines, len(report))
	assert.NotContains(t, text, "91000000", "no value of the statement")
	assert.NotContains(t, text, "rev-il")

	for i, line := range report {
		switch {
		case strings.HasPrefix(line, "Query ("):
			assert.True(t, strings.HasPrefix(lines[i], "Query (ffff4164f160): SELECT SLEEP(<redacted>) "), lines[i])
		case strings.HasPrefix(line, "97, "), strings.HasPrefix(line, "00468137, "):
			assert.Equal(t, "<redacted>", lines[i], "the rest of the statement, on a line of its own, is replaced whole")
		default:
			assert.Equal(t, line, lines[i], "a known line of the report is written as read")
		}
	}

	assert.Equal(t, "1", headerValue(header, "matched"), "the entries written inside the statement's line start no line of their own")
}

func TestLogBlockReplacesAnUnknownLineInACrashReport(t *testing.T) {
	l := openTestLog(t)
	l.append(datelessCrashLine, "Thread pointer: 0x7fff80012a40 rev-line4", deadlockDumpLine, "Status: NOT_KILLED", serverStartLine)

	header, text := l.read()

	assert.Equal(t, datelessCrashLine+"\n<redacted>\n<redacted>\nStatus: NOT_KILLED\n", text)
	assert.Equal(t, "2", headerValue(header, "redacted"))
}

func TestLogBlockReplacesTheRecordAnInnoDBEntryPrints(t *testing.T) {
	prefix := "2026-12-11T12:50:00.000000Z 9 [ERROR] [MY-011825] [InnoDB] Record in index `idx_email` of table " +
		"`shop`.`users` was not found on update: "
	cases := map[string]string{
		"a tuple and a record": "TUPLE (info_bits=0, 2 fields): {[22]bob.secret@example.com(0x626f622e736563726574)," +
			"[4]    (0x800BD7BB)} at: COMPACT RECORD(info_bits=0, 2 fields): {[22]bob.secret@example.com(0x626f62)," +
			"[4]    (0x800BD7BB)}",
		"a physical record": "PHYSICAL RECORD: n_fields 2; compact format; info bits 0  0: len 22; hex 626f622e; " +
			"asc bob.secret@example.com;; 1: len 4; hex 800bd7bb; asc     ;;",
		"a data tuple": "DATA TUPLE: 2 fields;  0: len 22; hex 626f622e; asc bob.secret@example.com;;",
	}

	for name, record := range cases {
		t.Run(name, func(t *testing.T) {
			l := openTestLog(t)
			l.append(prefix + record)

			header, text := l.read()

			assert.Equal(t, prefix+"<redacted>\n", text, "the record's fields replaced to the line's end")
			assert.Equal(t, "1", headerValue(header, "redacted"))
		})
	}
}

func TestLogBlockCutsALineTheReplacementsMadeLongerThanTheLimit(t *testing.T) {
	query := "Query (7fff800057d8): SELECT " + strings.Repeat("1,", 100000) + "1 FROM DUAL"
	require.Less(t, len(query), m3MaxLineBytes)

	l := openTestLog(t)
	l.append(datelessCrashLine, query, serverStartLine)

	header, text := l.read()

	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	require.Len(t, lines, 2)
	assert.Len(t, lines[1], m3MaxLineBytes, "no line the block writes is longer than the limit")
	assert.True(t, strings.HasSuffix(lines[1], lineCutMark))
	assert.Equal(t, "1", headerValue(header, "events_truncated"))
}

func TestLogBlockReadsLinesThatEndWithACarriageReturn(t *testing.T) {
	longest := pageCorruptionLine + " " + strings.Repeat("x", m3MaxLineBytes-len(pageCorruptionLine)-1)
	require.Len(t, longest, m3MaxLineBytes)

	l := openTestLog(t)
	l.appendText(pageCorruptionLine + "\r\n" + longest + "\r\n")

	header, text := l.read()

	assert.Equal(t, pageCorruptionLine+"\n"+longest+"\n", text, "the carriage return is not part of the line")
	assert.Empty(t, headerValue(header, "events_truncated"), "a line of the limit's length is not cut for its carriage return")
}

func TestLogBlockSaysPartialEventForAnUnfinishedErrorLineItDrops(t *testing.T) {
	drops := map[string]func(l *testLog){
		"a rotation": func(l *testLog) {
			require.NoError(t, os.Rename(l.path, l.path+".1"))
			require.NoError(t, os.WriteFile(l.path, []byte(serverStartLine+"\n"), 0o600))
		},
		"a truncation": func(l *testLog) {
			require.NoError(t, os.Truncate(l.path, 0))
			l.append(serverStartLine, selfSignedWarning, serverStartLine)
		},
		"a skip": func(l *testLog) {
			l.appendText("\n" + strings.Repeat(selfSignedWarning+"\n", MaxScanBytes/len(selfSignedWarning)+1))
		},
	}

	unfinished := []struct{ name, line, want string }{
		{"an error entry", pageCorruptionLine[:60], "true"},
		{"a warning", selfSignedWarning[:60], ""},
	}

	for name, drop := range drops {
		for _, u := range unfinished {
			t.Run(name+" after "+u.name, func(t *testing.T) {
				l := openTestLog(t)
				l.appendText(u.line)
				l.read()

				drop(l)

				header, _ := l.read()

				assert.Equal(t, u.want, headerValue(header, "partial_event"), "only a line the block would write is partial")
			})
		}
	}
}

func TestLogBlockSaysNoPartialEventForACrashReportReadToTheEndOfARotatedFile(t *testing.T) {
	l := openTestLog(t)
	l.append(datelessCrashLine, "Thread pointer: 0x7fff80012a40", "Status: NOT_KILLED")
	l.read()

	require.NoError(t, os.Rename(l.path, l.path+".1"))
	require.NoError(t, os.WriteFile(l.path, []byte(serverStartLine+"\n"), 0o600))

	header, _ := l.read()

	assert.Equal(t, "true", headerValue(header, "rotated"))
	assert.Empty(t, headerValue(header, "partial_event"), "the old file was read to its end, so none of the report was lost")
}

func TestLogBlockWritesTheFirst200LinesOfACycle(t *testing.T) {
	l := openTestLog(t)

	lines := make([]string, 250)
	for i := range lines {
		lines[i] = pageCorruptionLine
	}

	l.append(lines...)

	header, text := l.read()

	assert.Equal(t, 200, strings.Count(text, "\n"))
	assert.Equal(t, 200, header.Rows)
	assert.True(t, header.Truncated)
	assert.Equal(t, "250", headerValue(header, "matched"), "the entries the cap left out are counted")
	assert.Equal(t, "50", headerValue(header, "lines_dropped"))
}

func TestLogBlockFollowsARotationToTheNewFilesStart(t *testing.T) {
	l := openTestLog(t)
	l.append(pageCorruptionLine)

	rotated := l.path + ".1"
	require.NoError(t, os.Rename(l.path, rotated))

	beforeFlush := strings.Replace(pageCorruptionLine, "12:44:27.345645Z", "12:44:28.000000Z", 1)
	old := &testLog{t: t, path: rotated}
	old.append(beforeFlush)

	require.NoError(t, os.WriteFile(l.path, nil, 0o600))
	l.append(serverStartLine, pageCorruptionLine)

	header, text := l.read()

	assert.Equal(t, pageCorruptionLine+"\n"+beforeFlush+"\n"+pageCorruptionLine+"\n", text,
		"the renamed file read to its end, then the new file from its start")
	assert.Equal(t, fmt.Sprintf("log_path=%s log_access=direct from_offset=0 to_offset=%d rotated=true "+
		"previous_to_offset=%d matched=3 lines_dropped=0 redacted=0 bytes=%d", l.path, l.size(), old.size(), len(text)),
		blockKeys(header))
}

func TestLogBlockSaysWhyItCannotReadALogRotatedToAFileItMayNotOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any file")
	}

	l := openTestLog(t)
	l.append(pageCorruptionLine)
	require.NoError(t, os.Rename(l.path, l.path+".1"))
	require.NoError(t, os.WriteFile(l.path, []byte(serverStartLine+"\n"), 0))

	header, text := l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text, "the renamed file read to its end")
	assert.Empty(t, headerValue(header, "rotated"))

	header, _ = l.read()

	assert.Equal(t, "reason=unreadable log_access=none log_open_error=permission_denied log_path="+l.path+" bytes=0",
		blockKeys(header), "not a quiet log: the server writes the file the agent may not open")

	require.NoError(t, os.Chmod(l.path, 0o600))

	header, _ = l.read()

	assert.Equal(t, strconv.FormatInt(l.size(), 10), headerValue(header, "from_offset"), "opened at its end once readable")
}

func TestLogBlockReadsOnInARenamedLogUntilTheServerOpensANewOne(t *testing.T) {
	l := openTestLog(t)
	require.NoError(t, os.Rename(l.path, l.path+".1"))

	old := &testLog{t: t, path: l.path + ".1"}
	old.append(pageCorruptionLine)

	header, text := l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text, "MySQL writes on in the renamed file until FLUSH ERROR LOGS")
	assert.Empty(t, headerValue(header, "rotated"))
}

func TestLogBlockReadsALogTruncatedAndGrownBackPastItsPosition(t *testing.T) {
	l := newTestLog(t)
	l.append(eventFailedNote)
	l.read()

	position := l.size()
	require.NoError(t, os.Truncate(l.path, 0))
	l.append(serverStartLine, selfSignedWarning, pageCorruptionLine)
	require.Greater(t, l.size(), position, "the file grew back past the position, on the same inode")

	header, text := l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text, "read from the file's start")
	assert.Equal(t, fmt.Sprintf("log_path=%s log_access=direct from_offset=0 to_offset=%d file_truncated=true "+
		"previous_to_offset=%d matched=1 lines_dropped=0 redacted=0 bytes=%d", l.path, l.size(), position, len(text)),
		blockKeys(header))
}

func TestLogBlockReadsALogThatShrank(t *testing.T) {
	l := newTestLog(t)
	l.append(eventFailedNote, selfSignedWarning)
	l.read()

	position := l.size()
	require.NoError(t, os.Truncate(l.path, 0))
	l.append(pageCorruptionLine[:40])

	header, _ := l.read()

	assert.Equal(t, "true", headerValue(header, "file_truncated"))
	assert.Equal(t, strconv.FormatInt(position, 10), headerValue(header, "previous_to_offset"))
	assert.Equal(t, "0", headerValue(header, "from_offset"))
}

func TestLogBlockReadsALogCutShorterWithItsFirstBytesKept(t *testing.T) {
	l := newTestLog(t)
	l.append(eventFailedNote, selfSignedWarning, eventFailedNote)
	l.read()

	position := l.size()
	require.NoError(t, os.Truncate(l.path, int64(len(eventFailedNote)+1)))
	l.append(pageCorruptionLine)
	require.Less(t, l.size(), position)

	header, text := l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text, "read from the file's start")
	assert.Equal(t, "true", headerValue(header, "file_truncated"))
	assert.Equal(t, strconv.FormatInt(position, 10), headerValue(header, "previous_to_offset"))
}

func TestLogBlockFindsATruncationOfALogFirstOpenedEmpty(t *testing.T) {
	l := openTestLog(t)
	l.append(eventFailedNote)
	l.read()

	position := l.size()
	require.NoError(t, os.Truncate(l.path, 0))
	l.append(serverStartLine, pageCorruptionLine)
	require.Greater(t, l.size(), position)

	header, text := l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text, "the first bytes it keeps grew as the file did")
	assert.Equal(t, "true", headerValue(header, "file_truncated"))
}

func TestLogBlockSaysWhyItCannotReadTheLog(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.log")

	cases := []struct {
		name     string
		settings errorLogSettings
		want     string
	}{
		{"settings never read", errorLogSettings{}, "reason=settings_unread log_access=unknown bytes=0"},
		{"stderr", errorLogSettings{logError: "stderr", datadir: dir, read: true}, "reason=stderr log_access=none bytes=0"},
		{
			"a relative path with no data directory", errorLogSettings{logError: "./error.log", read: true},
			"reason=relative_path_no_datadir log_access=none bytes=0",
		},
		{
			"no such file", errorLogSettings{logError: missing, datadir: dir, read: true},
			"reason=unreadable log_access=none log_open_error=not_found log_path=" + missing + " bytes=0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			block := &m3LogBlock{settings: &tc.settings}

			var body strings.Builder

			header, err := block.Read(context.Background(), MonitorCycle{}, &body)
			require.NoError(t, err)

			assert.Equal(t, tc.want, blockKeys(header))
			assert.Equal(t, dbcore.StatusOK, header.Status)
			assert.Empty(t, body.String())
		})
	}
}

func TestLogBlockSaysPermissionDeniedForALogItMayNotOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any file")
	}

	l := newTestLog(t)
	require.NoError(t, os.Chmod(l.path, 0))

	header, _ := l.read()

	assert.Equal(t, "reason=unreadable log_access=none log_open_error=permission_denied log_path="+l.path+" bytes=0",
		blockKeys(header))
	assert.Equal(t, unreadLogState(logReasonUnreadable, l.path, logOpenPermissionDenied), l.block.LogState())

	require.NoError(t, os.Chmod(l.path, 0o600))
	l.read()

	assert.Equal(t, dbcore.LogState{Read: true, Path: l.path}, l.block.LogState())
}

func TestUnreadLogStateSaysWhyAndWhatWouldLetTheLogBeRead(t *testing.T) {
	const path = "/var/log/mysql/error.log"

	for _, tc := range []struct {
		name, reason, openError string
		why, fix                string
	}{
		{name: "settings not read", reason: logReasonSettingsUnread, why: "the server's log settings could not be read"},
		{
			name: "stderr", reason: logReasonStderr,
			why: "MySQL writes its error log to stderr, not to a file (log_error = stderr)",
			fix: "Set log_error to a file path and restart MySQL.",
		},
		{
			name: "a relative path with no data directory", reason: logReasonNoDatadir,
			why: "log_error is a relative path, and the server did not give the data directory it is in",
		},
		{
			name: "no such file", reason: logReasonUnreadable, openError: logOpenNotFound,
			why: path + " does not exist on this machine",
			fix: "Run the agent on the database's machine to read the log.",
		},
		{
			name: "a file the agent may not read", reason: logReasonUnreadable, openError: logOpenPermissionDenied,
			why: "the agent's account may not read " + path,
			fix: "Run the agent in the file's group: adm with Ubuntu's and Oracle's Debian packages, mysql with Oracle's RPMs.",
		},
		{
			name: "any other failure to open", reason: logReasonUnreadable, openError: logOpenOther,
			why: "the agent cannot open " + path,
		},
		{name: "no reason", why: "the error log could not be found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, dbcore.LogState{Path: path, Why: tc.why, Fix: tc.fix}, unreadLogState(tc.reason, path, tc.openError))
		})
	}
}

func TestLogBlockOpensALogThatAppearsInALaterCycleAtItsEnd(t *testing.T) {
	l := newTestLog(t)
	require.NoError(t, os.Remove(l.path))

	header, _ := l.read()
	require.Equal(t, "not_found", headerValue(header, "log_open_error"))

	require.NoError(t, os.WriteFile(l.path, []byte(pageCorruptionLine+"\n"), 0o600))

	header, text := l.read()

	assert.Empty(t, text, "tried again, and opened at its end like any log opened the first time")
	assert.Equal(t, strconv.FormatInt(l.size(), 10), headerValue(header, "from_offset"))
	assert.Equal(t, "0", headerValue(header, "matched"))

	l.append(pageCorruptionLine)

	_, text = l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text)
}

func TestLogBlockOpensTheNewPathWhenTheSettingsChange(t *testing.T) {
	l := openTestLog(t)

	moved := filepath.Join(filepath.Dir(l.path), "moved.log")
	require.NoError(t, os.WriteFile(moved, []byte(pageCorruptionLine+"\n"), 0o600))
	l.block.settings.set(moved, filepath.Dir(moved), "")

	header, text := l.read()

	assert.Empty(t, text)
	assert.Equal(t, moved, headerValue(header, "log_path"))
	assert.Equal(t, strconv.Itoa(len(pageCorruptionLine)+1), headerValue(header, "from_offset"), "at its end")
}

func TestLogBlockOpensTheLogAtANewPathWithNoCrashReportOpen(t *testing.T) {
	l := openTestLog(t)
	l.append(datelessCrashLine, "Thread pointer: 0x7fff80012a40")
	l.read()

	moved := &testLog{t: t, path: filepath.Join(filepath.Dir(l.path), "moved.log")}
	require.NoError(t, os.WriteFile(moved.path, nil, 0o600))
	l.block.settings.set(moved.path, filepath.Dir(moved.path), "")
	l.read()

	moved.append("Thread pointer: 0x7fff80012a40", pageCorruptionLine)

	_, text := l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text, "the report open in the old file does not continue in the new one")
}

func TestLogBlockReopensTheLogAtItsEndAfterAFailedRead(t *testing.T) {
	l := openTestLog(t)
	l.append(pageCorruptionLine)
	require.NoError(t, l.block.tail.file.Close())

	header, text := l.read()

	assert.Empty(t, text)
	assert.Equal(t, "1", headerValue(header, "read_errors"))
	assert.Equal(t, "0", headerValue(header, "matched"))

	header, _ = l.read()

	assert.Equal(t, strconv.FormatInt(l.size(), 10), headerValue(header, "from_offset"), "opened again, at its end")
	assert.Empty(t, headerValue(header, "read_errors"))

	l.append(pageCorruptionLine)

	_, text = l.read()

	assert.Equal(t, pageCorruptionLine+"\n", text)
}

func TestSamplerReadsTheLogOnInACycleWithoutAConnection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	conn := newM3HeldConn()
	conn.override("performance_schema.global_variables", m3Variables(map[string]string{"log_error": path}))

	sampler := testSamplerWith(dialInTurn(dialTo(conn), refuseWith(tooManyConnections())), onAnotherMachine)

	sampleOnce(t, sampler, testCycleStart)

	conn.lost = true

	l := &testLog{t: t, path: path}
	l.append(eventFailedNote, pageCorruptionLine)

	result, file := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))

	assert.Equal(t, StatusConnectFailed, result.Status)
	assert.Contains(t, file, " source=log_error_lines start_ts= end_ts= duration_ms= status=OK rows=1 truncated=false "+
		"scope=cluster log_path="+path+" log_access=direct from_offset=0 to_offset=")
	assert.Contains(t, file, "\n"+pageCorruptionLine+"\n")
}

func TestSamplerWritesTheLogsNewErrorLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	require.NoError(t, os.WriteFile(path, []byte(selfSignedWarning+"\n"), 0o600))

	conn := newM3HeldConn()
	conn.override("performance_schema.global_variables", m3Variables(map[string]string{"log_error": path}))

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	sampleOnce(t, sampler, testCycleStart)

	l := &testLog{t: t, path: path}
	l.append(eventFailedNote, pageCorruptionLine, datelessCrashLine, "Thread pointer: 0x7fff80012a40", crashStatementLine,
		"Connection ID (thread ID): 11", serverStartLine)

	_, file := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))

	assertGoldens(t, map[string]string{M3FileName: strings.ReplaceAll(file, dir, "/srv/mysql/log")}, "log_lines")
}
