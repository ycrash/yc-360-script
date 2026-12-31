package mysql

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// The incident is the sample's time, so the window opens at 08:45.
var historyIncident = testAt

// An entry before the window, with a line of its own after it.
const entryBeforeWindow = "2026-10-27T08:40:00.000000Z 0 [Warning] [MY-010068] [Server] CA certificate ca.pem is self signed.\n" +
	"hist-before-the-window\n"

const (
	accessDenied = "2026-10-27T08:50:00.000000Z 15 [Note] [MY-010926] [Server] " +
		"Access denied for user 'hist_nouser'@'192.0.2.10' (using password: YES)\n"
	unsafeStatementEntry = "2026-10-27T08:50:01.000000Z 19 [Warning] [MY-010908] [Server] Unsafe statement written to " +
		"the binary log using statement format since BINLOG_FORMAT = STATEMENT. The statement is unsafe because it " +
		"uses a LIMIT clause. Statement: DELETE FROM histdb.acct WHERE holder = 'hist-holder' AND v > 4532015112830366 LIMIT 1\n"
	temporaryPasswordEntry = "2026-10-27T08:50:02.000000Z 6 [Note] [MY-010454] [Server] " +
		"A temporary password is generated for root@localhost: hist;Pw(4)x\n"
	signalEntry = "2026-10-27T08:50:03.000000Z 21 [ERROR] [MY-010045] [Server] Event Scheduler: [root@%][histdb.e1] " +
		"hist-signal-line1 hist-signal-line2\n"
	monitorReport = "\n=====================================\n" +
		"2026-10-27 08:51:00 0x7f2a INNODB MONITOR OUTPUT\n" +
		"=====================================\n" +
		"---TRANSACTION 1886, ACTIVE 3 sec\n" +
		"MySQL thread id 33, OS thread handle 2814, query id 95 192.0.2.10 root executing\n" +
		"SELECT SLEEP(22), 'hist-monitor-quoted', 778899\n" +
		"----------------------------\n" +
		"END OF INNODB MONITOR OUTPUT\n" +
		"============================\n"
	pageDump = "2026-10-27T08:53:00.000000Z 0 [ERROR] [MY-011906] [InnoDB] Database page corruption on disk or a failed " +
		"file read of page [page id: space=6, page number=4]. You may have to recover from a backup.\n" +
		"2026-10-27T08:53:00.000001Z 0 [Note] [MY-011876] [InnoDB] Page dump in ascii and hex (16384 bytes):\n" +
		" len 16384; hex 686973742d686f6c6465722d31; asc hist-holder-1;\n" +
		"InnoDB: End of page dump\n" +
		"InnoDB: Page may be an index page where index id is 162\n"
	savedCrashReport = "2026-10-27T08:52:30.000000Z 0 [System] [MY-013951] [Server] " +
		"2026-10-27T08:52:30Z UTC - mysqld got signal 11 ;\n" +
		"2026-10-27T08:52:30.000001Z 0 [System] [MY-013951] [Server] Query (7fff74038c48): " +
		"UPDATE yc_app.notes SET body = 'crash-test-value'  WHERE id = 4532015112830366\n" +
		"2026-10-27T08:52:30.000002Z 0 [System] [MY-013951] [Server] hist-split-statement-rest\n" +
		"2026-10-27T08:54:00.000000Z 0 [System] [MY-010116] [Server] /usr/sbin/mysqld (mysqld 8.4.13) starting as process 1\n" +
		"2026-10-27T08:54:00.000001Z 0 [System] [MY-013951] [Server] " + savedCrashReportNote + "\n"
)

// historyDeadlockReport is a report at verbosity 3 inside the window.
var historyDeadlockReport = strings.ReplaceAll(verbosity3Report, "T13:29:48", "T08:51:48")

// historyPlanted are the values the history must never write.
var historyPlanted = []string{
	"hist-before-the-window", "hist_nouser", "192.0.2.10", "hist-holder", "4532015112830366", "hist;Pw(4)x",
	"hist-monitor-quoted", "778899", "crash-test-value", "hist-split-statement-rest", "status='a'",
}

// historyLog writes text as the error log and returns its path and a server that names it.
func historyLog(t *testing.T, text string) (path string, server *fakeQuerier) {
	t.Helper()

	path = filepath.Join(t.TempDir(), "error.log")
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))

	return path, serverNamingLog(path)
}

// serverNamingLog returns a server whose variables name the error log at path.
func serverNamingLog(path string) *fakeQuerier {
	return (&fakeQuerier{}).on("SHOW GLOBAL VARIABLES", fakeResult{
		columns: []string{"Variable_name", "Value"},
		rows: [][]any{
			{"log_error", path}, {"datadir", "/var/lib/mysql/"},
			{"innodb_print_all_deadlocks", "ON"}, {"log_error_verbosity", "3"},
		},
	})
}

// readHistory runs the history's sample, closes the file it gives the deadlock tail and returns
// what it wrote.
func readHistory(t *testing.T, h *LogHistory, q Querier) string {
	t.Helper()

	var out bytes.Buffer

	require.NoError(t, h.Sample(context.Background(), q, &out, testSample(1, 1)))

	if h.start.file != nil {
		h.start.file.Close()
	}

	return out.String()
}

// historyFor returns what the history writes for an error log of text.
func historyFor(t *testing.T, text string) string {
	t.Helper()

	_, q := historyLog(t, text)

	return readHistory(t, newLogHistory(historyIncident), q)
}

// blockHeaderValue returns key's value in the n-th block header of text.
func blockHeaderValue(t *testing.T, text string, n int, key string) string {
	t.Helper()

	headers := regexp.MustCompile(`(?m)^# .*$`).FindAllString(text, -1)
	require.Greater(t, len(headers), n, "block %d", n)

	m := regexp.MustCompile(` ` + key + `=(\S*)`).FindStringSubmatch(headers[n])
	if m == nil {
		return ""
	}

	return m[1]
}

// assertNoPlantedValue fails where text holds one of planted, as text or as hex.
func assertNoPlantedValue(t *testing.T, text string, planted []string) {
	t.Helper()

	for _, value := range planted {
		assert.NotContains(t, text, value)
		assert.NotContains(t, strings.ToLower(text), hex.EncodeToString([]byte(value)), "%s as hex", value)
	}
}

func TestLogHistoryGolden(t *testing.T) {
	log := entryBeforeWindow + accessDenied + unsafeStatementEntry + temporaryPasswordEntry + signalEntry +
		monitorReport + historyDeadlockReport + "12:52:30 UTC - mysqld got signal 11 ;\n" + crashReportBody +
		savedCrashReport + pageDump + "2026-10-27T08:59:00.000000Z 0 [Note] [MY-010000] [Server] still being wri"

	path, q := historyLog(t, log)
	text := readHistory(t, newLogHistory(historyIncident), q)

	assertNoPlantedValue(t, text, historyPlanted)
	assert.Contains(t, text, "hist-signal-line1 hist-signal-line2", "text a function builds is written as read")
	assertGoldens(t, map[string]string{"my_log_history.txt": strings.ReplaceAll(text, path, "/var/lib/mysql/error.log")}, "planted")
}

func TestLogHistoryStartsAtTheFirstEntryAfterTheLastOneBeforeTheWindow(t *testing.T) {
	text := historyFor(t, entryBeforeWindow+accessDenied)

	assert.Equal(t, strconv.Itoa(len(entryBeforeWindow)), blockHeaderValue(t, text, 0, "from_offset"))
	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "matched"))
	assert.Empty(t, blockHeaderValue(t, text, 0, "window_start_reached"), "an entry older than the window was found")
	assert.NotContains(t, text, "CA certificate", "the entry before the window is left out with its lines")
	assert.NotContains(t, text, "<redacted>\n<redacted>", "a line of the entry before the window is not written")
}

func TestLogHistoryKeepsACrashReportWithoutADateAfterTheLastEntryBeforeTheWindow(t *testing.T) {
	text := historyFor(t, entryBeforeWindow+"12:52:30 UTC - mysqld got signal 11 ;\n"+crashReportBody+restartEntry)

	assert.Equal(t, strconv.Itoa(len(entryBeforeWindow)), blockHeaderValue(t, text, 0, "from_offset"),
		"a crash report is not placed with the entry before it")
	assert.Contains(t, text, "\n12:52:30 UTC - mysqld got signal 11 ;\n")
	assert.Contains(t, text, "Query (7fff74038c48): UPDATE yc_app.notes SET body = '<redacted>'  WHERE id = <redacted>\n")
}

func TestLogHistoryPlacesADeadlockDumpWithoutATimeWithTheEntryBeforeIt(t *testing.T) {
	text := historyFor(t, entryBeforeWindow+verbosity2Report)

	assert.Equal(t, "0", blockHeaderValue(t, text, 0, "matched"), "a dump after an entry before the window may be older")
	assert.NotContains(t, text, "TRANSACTION 2575")

	text = historyFor(t, entryBeforeWindow+accessDenied+verbosity2Report)

	assert.Equal(t, "2", blockHeaderValue(t, text, 0, "matched"), "the entry and the report after it")
	assert.Contains(t, text, "UPDATE yc_app.orders SET status='<redacted>' WHERE id=<redacted>\n")
	assert.Contains(t, text, " 4: len 1; hex <redacted>; asc <redacted>;;\n")
	assert.Empty(t, blockHeaderValue(t, text, 0, "untimed_lines_replaced"), "the report's lines are its own, not replaced")
}

func TestLogHistoryReadsTheRotatedFileWhereTheCurrentOneBeginsInsideTheWindow(t *testing.T) {
	path, q := historyLog(t, accessDenied)
	require.NoError(t, os.WriteFile(path+".1", []byte(entryBeforeWindow+unsafeStatementEntry), 0o600))

	text := readHistory(t, newLogHistory(historyIncident), q)

	assert.Equal(t, path+".1", blockHeaderValue(t, text, 0, "log_path"), "the earlier file's block comes first")
	assert.Equal(t, strconv.Itoa(len(entryBeforeWindow)), blockHeaderValue(t, text, 0, "from_offset"))
	assert.Equal(t, strconv.Itoa(len(entryBeforeWindow+unsafeStatementEntry)), blockHeaderValue(t, text, 0, "to_offset"))
	assert.Equal(t, path, blockHeaderValue(t, text, 1, "log_path"))
	assert.Equal(t, "0", blockHeaderValue(t, text, 1, "from_offset"))
	assert.NotContains(t, text, "window_start_reached=false")
	assert.Less(t, strings.Index(text, "Unsafe statement"), strings.Index(text, "Access denied"), "oldest first")
}

func TestLogHistorySaysWhyItDidNotReachTheWindowStart(t *testing.T) {
	var compressed bytes.Buffer

	zw := gzip.NewWriter(&compressed)
	_, err := zw.Write([]byte(entryBeforeWindow))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	for _, c := range []struct {
		name    string
		earlier []byte
		block   int
		reason  string
		words   string
	}{
		{name: "no earlier file", block: 0, reason: notReachedNoEarlierFile, words: "the log has no earlier file"},
		{
			name: "a compressed earlier file", earlier: compressed.Bytes(), block: 0, reason: notReachedEarlierFileCompressed,
			words: "the earlier file is compressed",
		},
		{
			name: "an earlier file inside the window", earlier: []byte(unsafeStatementEntry), block: 0,
			reason: notReachedFileLimit, words: "it reads one earlier file at most",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, q := historyLog(t, accessDenied)
			if c.earlier != nil {
				require.NoError(t, os.WriteFile(path+".1", c.earlier, 0o600))
			}

			h := newLogHistory(historyIncident)
			text := readHistory(t, h, q)

			assert.Equal(t, "false", blockHeaderValue(t, text, c.block, "window_start_reached"))
			assert.Equal(t, c.reason, blockHeaderValue(t, text, c.block, "window_start_reached_reason"))
			assert.Equal(t, 1, strings.Count(text, "window_start_reached=false"), "only the oldest block says it")
			assert.Equal(t, "does not go back the full 15 minutes before the incident ("+c.words+")", h.summary.String())
		})
	}
}

func TestLogHistorySaysTheEarlierFileCannotBeRead(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file this user cannot open")
	}

	path, q := historyLog(t, accessDenied)
	require.NoError(t, os.WriteFile(path+".1", []byte(entryBeforeWindow), 0o000))

	text := readHistory(t, newLogHistory(historyIncident), q)

	assert.Equal(t, notReachedEarlierFileUnreadable, blockHeaderValue(t, text, 0, "window_start_reached_reason"))
	assert.Contains(t, text, "Access denied", "the current file is still written")
}

func TestLogHistoryStopsAtTheScanLimit(t *testing.T) {
	_, q := historyLog(t, entryBeforeWindow+accessDenied+unsafeStatementEntry)

	h := newLogHistory(historyIncident)
	h.maxScan, h.chunk = int64(len(unsafeStatementEntry)+10), 64

	text := readHistory(t, h, q)

	assert.Equal(t, "true", blockHeaderValue(t, text, 0, "scan_truncated"))
	assert.Equal(t, notReachedScanLimit, blockHeaderValue(t, text, 0, "window_start_reached_reason"))
	assert.Equal(t, blockHeaderValue(t, text, 0, "skipped_bytes"), strconv.Itoa(len(entryBeforeWindow+accessDenied)-10),
		"the bytes before where the scan stopped")
	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "matched"), "the entries from the first one the scan read whole")
	assert.NotContains(t, text, "Access denied")
}

func TestLogHistoryKeepsTheLatestEntriesTheLimitsAllow(t *testing.T) {
	_, q := historyLog(t, accessDenied+unsafeStatementEntry+signalEntry)

	h := newLogHistory(historyIncident)
	h.maxEntries = 2

	text := readHistory(t, h, q)

	assert.Equal(t, "true", blockHeaderValue(t, text, 0, "truncated"))
	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "lines_dropped"))
	assert.NotContains(t, text, "Access denied", "the oldest is dropped")
	assert.Contains(t, text, "Unsafe statement")
	assert.Equal(t, []int{2, 1}, []int{h.summary.Kept, h.summary.Dropped}, "entries kept and dropped")
	assert.Equal(t, h.summary, LogHistorySummary([]Collector{&Deadlocks{}, h}), "found among the collectors")
	assert.Equal(t, dbcore.HistorySummary{}, LogHistorySummary([]Collector{&Deadlocks{}}))

	h = newLogHistory(historyIncident)
	h.maxBytes = len(signalEntry) + len(accessDenied)

	text = readHistory(t, h, q)

	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "matched"))
	assert.Equal(t, "2", blockHeaderValue(t, text, 0, "lines_dropped"))
	assert.NotContains(t, text, "Access denied", "once an entry does not fit, an older one that would is not kept")

	h = newLogHistory(historyIncident)
	h.maxBytes = len(signalEntry)

	text = readHistory(t, h, q)

	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "matched"), "an entry the size left is kept")
}

func TestLogHistoryCountsTheEntriesItDroppedInTheFileTheyWereIn(t *testing.T) {
	path, q := historyLog(t, signalEntry)
	require.NoError(t, os.WriteFile(path+".1", []byte(entryBeforeWindow+accessDenied+unsafeStatementEntry), 0o600))

	h := newLogHistory(historyIncident)
	h.maxEntries = 2

	text := readHistory(t, h, q)

	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "lines_dropped"))
	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "matched"))
	assert.Empty(t, blockHeaderValue(t, text, 1, "lines_dropped"))
	assert.Contains(t, text, "Unsafe statement")
}

func TestLogHistoryTruncatesAnEntryOverItsLimit(t *testing.T) {
	statement := "UPDATE yc_app.notes SET body = 'crash-test-value' WHERE id IN (" +
		strings.Repeat("4532015112830366, ", 20_000) + "1)"
	crash := "2026-10-27T08:52:30Z UTC - mysqld got signal 11 ;\nThread pointer: 0x7fff7400bd90\n" +
		"Query (7fff74038c48): " + statement + "\nConnection ID (thread ID): 15\n"

	_, q := historyLog(t, entryBeforeWindow+accessDenied+crash+restartEntry)

	h := newLogHistory(historyIncident)
	h.chunk = 64 << 10

	text := readHistory(t, h, q)

	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "events_truncated"))
	assert.Equal(t, "3", blockHeaderValue(t, text, 0, "matched"), "the entries before and after the long one are kept")
	assert.Equal(t, strconv.Itoa(len(entryBeforeWindow)), blockHeaderValue(t, text, 0, "from_offset"),
		"the scan read back through a line longer than one read")
	assert.Contains(t, text, "Query (7fff74038c48): UPDATE yc_app.notes SET body = '<redacted>' WHERE id IN (<redacted>,")
	assert.Contains(t, text, "...\n"+restartEntry)
	assert.NotContains(t, text, "Connection ID", "what follows the truncation is left out")
	assertNoPlantedValue(t, text, historyPlanted)

	written := text[strings.Index(text, "2026-10-27T08:52:30Z"):strings.Index(text, restartEntry)]
	assert.LessOrEqual(t, len(written), maxHistoryEntryBytes+1)
}

func TestLogHistoryReplacesLinesWithoutATimeOutsideAReport(t *testing.T) {
	text := historyFor(t, pageDump)

	assert.Contains(t, text, "Page dump in ascii and hex (16384 bytes):\n<redacted>\nInnoDB: End of page dump\n"+
		"InnoDB: Page may be an index page where index id is 162\n")
	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "untimed_lines_replaced"))
	assertNoPlantedValue(t, text, historyPlanted)
}

func TestLogHistoryLeavesOutAMonitorReport(t *testing.T) {
	text := historyFor(t, accessDenied+monitorReport+monitorReport+verbosity2Report+signalEntry)

	assert.Equal(t, "2", blockHeaderValue(t, text, 0, "monitor_reports_omitted"))
	assert.Equal(t, "3", blockHeaderValue(t, text, 0, "matched"), "the entry, the dump after the reports and the last entry")
	assert.NotContains(t, text, "INNODB MONITOR")
	assert.NotContains(t, text, "=====")
	assert.Contains(t, text, "TRANSACTION 2575, ACTIVE 3 sec", "a dump right after a report is a report of its own")
	assert.Empty(t, blockHeaderValue(t, text, 0, "untimed_lines_replaced"))
	assertNoPlantedValue(t, text, historyPlanted)
}

func TestLogHistoryEndsADeadlockReportAtACrashReport(t *testing.T) {
	text := historyFor(t, accessDenied+verbosity3Report+"12:52:30 UTC - mysqld got signal 11 ;\n"+crashReportBody+
		accessDenied+verbosity2Report+"Query (7fff74038c48): UPDATE t SET a = 'crash-test-value'\n")

	assert.Contains(t, text, "WE ROLL BACK TRANSACTION (1)\n12:52:30 UTC - mysqld got signal 11 ;\n")
	assert.Contains(t, text, "Query (7fff74038c48): UPDATE yc_app.notes SET body = '<redacted>'  WHERE id = <redacted>\n")
	assert.Contains(t, text, "UPDATE yc_app.orders SET status='<redacted>' WHERE id=<redacted>\n<redacted>\n",
		"a statement line after a dump with no crash report before it is replaced")
	assertNoPlantedValue(t, text, historyPlanted)
}

func TestLogHistoryReplacesTheTemporaryRootPassword(t *testing.T) {
	text := historyFor(t, temporaryPasswordEntry)

	assert.Contains(t, text, "A temporary password is generated for root@localhost: <redacted>\n")
	assert.NotContains(t, text, "hist;Pw(4)x")
}

func TestLogHistoryRedactsTheStatementOfAnUnsafeStatementWarning(t *testing.T) {
	text := historyFor(t, unsafeStatementEntry)

	assert.Contains(t, text, "Statement: DELETE FROM histdb.acct WHERE holder = '<redacted>' AND v > <redacted> LIMIT <redacted>\n")
}

func TestLogHistoryKeepsAnEntryAtTheWindowStart(t *testing.T) {
	atStart := "2026-10-27T08:45:00.000000Z 7 [Warning] [MY-010055] [Server] IP address could not be resolved\n"

	text := historyFor(t, entryBeforeWindow+atStart+accessDenied)

	assert.Equal(t, "2", blockHeaderValue(t, text, 0, "matched"))
	assert.Contains(t, text, atStart)
}

func TestLogHistoryEndsAMonitorReportTheServerStoppedWriting(t *testing.T) {
	unfinished := "=====================================\n" +
		"2026-10-27 08:51:00 0x7f2a INNODB MONITOR OUTPUT\n" +
		"=====================================\n" +
		"---TRANSACTION 1886, ACTIVE 3 sec\n"
	crash := "2026-10-27T08:52:30Z UTC - mysqld got signal 11 ;\n" +
		"Query (7fff74038c48): UPDATE yc_app.notes SET body = 'crash-test-value'  WHERE id = 1\n"
	restart := "2026-10-27T08:54:00.000000Z 0 [System] [MY-010116] [Server] /usr/sbin/mysqld (mysqld 8.4.13) starting as process 1\n"
	later := "2026-10-27T08:58:00.000000Z 0 [ERROR] [MY-012592] [InnoDB] Operating system error number 28 in a file operation.\n"

	text := historyFor(t, accessDenied+unfinished+crash+restart+later)

	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "monitor_reports_omitted"))
	assert.Equal(t, "4", blockHeaderValue(t, text, 0, "matched"), "the entries after the report are kept")
	assert.Contains(t, text, "\n2026-10-27T08:52:30Z UTC - mysqld got signal 11 ;\n")
	assert.Contains(t, text, restart+later)
	assert.NotContains(t, text, "crash-test-value")

	interleaved := strings.Replace(monitorReport, "---TRANSACTION", strings.TrimSuffix(accessDenied, "\n")+"\n---TRANSACTION", 1)

	text = historyFor(t, interleaved)

	assert.Contains(t, text, "Access denied for user '<redacted>'", "another thread's entry inside a report")
	assert.NotContains(t, text, "hist-monitor-quoted")
	assert.NotContains(t, text, "778899")
}

func TestLogHistoryReplacesMariaDBsEntriesAfterADeadlockDump(t *testing.T) {
	mariaDB := "TRANSACTION 30, ACTIVE 5 sec starting index read\n" +
		"MariaDB thread id 4, OS thread handle 140, query id 33 localhost root Updating\n" +
		"UPDATE t SET v = 4532015112830366 WHERE id = 778899\n" +
		"*** WE ROLL BACK TRANSACTION (2)\n" +
		"2026-10-27  8:52:00 15 [Warning] Access denied for user 'hist_nouser'@'192.0.2.10' (using password: YES)\n" +
		"2026-10-27  8:52:01 16 [Note] Unsafe statement written to the binary log. Statement: " +
		"DELETE FROM t WHERE holder = 'hist-holder'\n"

	text := historyFor(t, mariaDB)

	assert.Contains(t, text, "*** WE ROLL BACK TRANSACTION (2)\n<redacted>\n<redacted>\n")
	assertNoPlantedValue(t, text, historyPlanted)
}

func TestLogHistoryReadsTheEarlierFileOnlyWhereItIsAnotherFile(t *testing.T) {
	path, q := historyLog(t, accessDenied)
	require.NoError(t, os.Link(path, path+".1"))

	text := readHistory(t, newLogHistory(historyIncident), q)

	assert.Equal(t, 1, strings.Count(text, "Access denied"), "a file renamed since it was opened is read once")
	assert.Equal(t, notReachedNoEarlierFile, blockHeaderValue(t, text, 0, "window_start_reached_reason"))
}

func TestLogHistorySaysTheScanCouldNotReadTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "error.log")
	require.NoError(t, os.WriteFile(path, []byte(entryBeforeWindow+accessDenied), 0o600))

	file, err := os.Open(path)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	r := newLogHistory(historyIncident).newReader(historyWindow{start: historyIncident.Add(-historyBeforeIncident)})
	f := r.scanFile(file, path, int64(len(entryBeforeWindow+accessDenied)))

	assert.Equal(t, notReachedReadError, f.notReachedReason)
	assert.Equal(t, 1, f.readErrors)
	assert.Empty(t, f.entries)
}

func TestLogHistoryCountsAnEntryItCouldNotRead(t *testing.T) {
	path, q := historyLog(t, accessDenied+unsafeStatementEntry)

	h := newLogHistory(historyIncident)

	var out bytes.Buffer

	require.NoError(t, h.Sample(context.Background(), q, &out, testSample(1, 1)))
	h.start.file.Close()

	file, err := os.Open(path)
	require.NoError(t, err)

	r := newLogHistory(historyIncident).newReader(historyWindow{start: historyIncident.Add(-historyBeforeIncident)})
	f := r.scanFile(file, path, int64(len(accessDenied+unsafeStatementEntry)))
	require.Len(t, f.entries, 2)
	require.NoError(t, file.Close())

	r.collect([]*historyFile{f})

	assert.Equal(t, 2, f.readErrors, "each entry the forward read could not read")
}

func TestLogHistoryReadsALogWithWindowsLineBreaks(t *testing.T) {
	text := historyFor(t, strings.ReplaceAll(accessDenied+pageDump, "\n", "\r\n"))

	assert.Contains(t, text, "InnoDB: End of page dump\nInnoDB: Page may be an index page where index id is 162\n")
	assert.Equal(t, "1", blockHeaderValue(t, text, 0, "untimed_lines_replaced"))
	assertNoPlantedValue(t, text, historyPlanted)
}

func TestLogHistoryReplacesALineLikeADeadlockDumpInsideACrashReport(t *testing.T) {
	crash := "2026-10-27T08:52:30Z UTC - mysqld got signal 11 ;\n" +
		"Query (7fff74038c48): UPDATE yc_app.notes SET body = 'a\n" +
		"TRANSACTION 5, ACTIVE crash-test-value 4532015112830366'\n"

	text := historyFor(t, accessDenied+crash)

	assert.Contains(t, text, "\n<redacted>\n")
	assertNoPlantedValue(t, text, historyPlanted)
}

func TestLogHistoryKeepsTheEntriesItMayWriteFromALogOfMoreThanItMayKeep(t *testing.T) {
	_, q := historyLog(t, strings.Repeat(accessDenied, 25)+signalEntry)

	h := newLogHistory(historyIncident)
	h.maxEntries = 4

	text := readHistory(t, h, q)

	assert.Equal(t, "4", blockHeaderValue(t, text, 0, "matched"))
	assert.Equal(t, "22", blockHeaderValue(t, text, 0, "lines_dropped"))
	assert.Contains(t, text, signalEntry)
}

func TestLogHistoryRedactsTheCrashReportARestartedServerWritesAgain(t *testing.T) {
	text := historyFor(t, savedCrashReport)

	assert.Contains(t, text, "[MY-013951] [Server] 2026-10-27T08:52:30Z UTC - mysqld got signal 11 ;\n")
	assert.Contains(t, text, "[MY-013951] [Server] Query (7fff74038c48): "+
		"UPDATE yc_app.notes SET body = '<redacted>'  WHERE id = <redacted>\n")
	assert.Contains(t, text, "[MY-013951] [Server] <redacted>\n", "a line in no known shape is replaced")
	assert.Contains(t, text, "[MY-013951] [Server] "+savedCrashReportNote+"\n")
	assertNoPlantedValue(t, text, historyPlanted)
}

func TestLogHistoryWritesWhyItCannotReadTheLog(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.log")

	for _, c := range []struct {
		name   string
		q      *fakeQuerier
		fields string
	}{
		{
			name:   "variables unread",
			q:      (&fakeQuerier{}).on("SHOW GLOBAL VARIABLES", fakeResult{err: errors.New("lost")}),
			fields: "reason=settings_unread log_access=unknown window_start=",
		},
		{
			name:   "log to stderr",
			q:      (&fakeQuerier{}).on("SHOW GLOBAL VARIABLES", variablesNaming("stderr")),
			fields: "reason=stderr log_access=none window_start=",
		},
		{
			name:   "log not found",
			q:      serverNamingLog(missing),
			fields: "reason=unreadable log_access=none log_open_error=not_found log_path=" + missing + " window_start=",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLogHistory(historyIncident)
			text := readHistory(t, h, c.q)

			assert.Contains(t, text, "sample=1 "+c.fields+"2026-10-27T08:45:00.000Z window_end=")
			assert.Contains(t, text, " bytes=0 ")
			assert.Nil(t, h.start.file, "nothing is given to the deadlock tail")
		})
	}
}

// variablesNaming returns the server's answer naming logError as the error log.
func variablesNaming(logError string) fakeResult {
	return fakeResult{
		columns: []string{"Variable_name", "Value"},
		rows:    [][]any{{"log_error", logError}, {"datadir", "/var/lib/mysql/"}},
	}
}

func TestLogHistoryReadsTheFileTheCyclesNameWithoutAConnection(t *testing.T) {
	path, _ := historyLog(t, accessDenied)

	h := newLogHistory(historyIncident)
	assert.False(t, h.SamplesWithoutConnection(), "no settings from the cycles")

	h.SetLastKnown(LastKnown{logSettings: errorLogSettings{logError: path, datadir: "/var/lib/mysql/", read: true}})
	require.True(t, h.SamplesWithoutConnection())

	text := readHistory(t, h, nil)

	assert.Contains(t, text, "log_path="+path+" log_access=direct ")
	assert.Contains(t, text, "Access denied")

	h.SetLastKnown(LastKnown{logSettings: errorLogSettings{logError: "stderr", datadir: "/var/lib/mysql/", read: true}})
	assert.False(t, h.SamplesWithoutConnection(), "settings that name no file")
}

func TestLogHistoryLeavesALineTheServerIsStillWritingToTheDeadlockTail(t *testing.T) {
	text := historyFor(t, accessDenied+"2026-10-27T08:59:00.000000Z 0 [Note] [MY-010000] [Server] still being wri")

	assert.Equal(t, strconv.Itoa(len(accessDenied)), blockHeaderValue(t, text, 0, "to_offset"))
	assert.NotContains(t, text, "still being")
}

func TestWithLogHistoryPutsTheHistoryBeforeTheDeadlockTail(t *testing.T) {
	collectors := WithLogHistory(Collectors(NewMetadata(goldenTarget("root"), "golden", goldenStart, ""), "",
		time.Second, time.Minute, time.Hour), historyIncident)

	var names []string
	for _, c := range collectors {
		names = append(names, c.Artifact().Name)
	}

	history := strings.Index(strings.Join(names, " "), "my_log_history my_deadlocks")
	assert.GreaterOrEqual(t, history, 0, "the history samples first on the tail's connection: %v", names)
	assert.Equal(t, ConnectionNormal, (&LogHistory{}).Artifact().Connection)
	assert.Equal(t, ConnectionNormal, (&Deadlocks{}).Artifact().Connection)
}

// historyAndTail is a log the history has read and the deadlock tail it gave the file to.
type historyAndTail struct {
	path    string
	server  *fakeQuerier
	tail    *Deadlocks
	history string
}

// readHistoryForTail runs the history over text and gives a deadlock tail the file it read.
func readHistoryForTail(t *testing.T, text string) historyAndTail {
	t.Helper()

	path, q := historyLog(t, text)
	h := newLogHistory(historyIncident)

	var out bytes.Buffer

	require.NoError(t, h.Sample(context.Background(), q, &out, testSample(1, 1)))

	return historyAndTail{path: path, server: q, tail: &Deadlocks{Interval: time.Minute, start: h.start}, history: out.String()}
}

// sampleTail runs the tail's one sample and its closing read and returns what they wrote.
func (r historyAndTail) sampleTail(t *testing.T) string {
	t.Helper()

	var out bytes.Buffer

	require.NoError(t, r.tail.Sample(context.Background(), r.server, &out, testSample(1, 2)))
	require.NoError(t, r.tail.WriteClosing(&out, testSample(2, 2)))

	return out.String()
}

func TestDeadlocksReadOnFromWhereTheHistoryEnded(t *testing.T) {
	r := readHistoryForTail(t, accessDenied+verbosity3Report)

	appendLog(t, r.path, verbosity2Report+signalEntry)

	tail := r.sampleTail(t)

	assert.Contains(t, r.history, "TRANSACTION 2582")
	assert.NotContains(t, r.history, "TRANSACTION 2575")
	assert.Contains(t, tail, "from_offset="+blockHeaderValue(t, r.history, 0, "to_offset")+" ")
	assert.Contains(t, tail, "TRANSACTION 2575")
	assert.NotContains(t, tail, "TRANSACTION 2582", "a report the history wrote is not copied again")
}

func TestDeadlocksReadOnFromTheHistoryInTheirFirstSample(t *testing.T) {
	r := readHistoryForTail(t, accessDenied)

	appendLog(t, r.path, verbosity2Report)

	var out bytes.Buffer

	require.NoError(t, r.tail.Sample(context.Background(), r.server, &out, testSample(1, 2)))

	assert.Contains(t, out.String(), "from_offset="+strconv.Itoa(len(accessDenied))+" ")
	assert.Contains(t, out.String(), "TRANSACTION 2575")

	require.NoError(t, r.tail.WriteClosing(&out, testSample(2, 2)))
}

func TestDeadlocksReadTheLineTheHistoryLeftUnfinished(t *testing.T) {
	opening, rest, _ := strings.Cut(historyDeadlockReport, "dumping detailed")

	r := readHistoryForTail(t, accessDenied+opening)

	appendLog(t, r.path, "dumping detailed"+rest)

	tail := r.sampleTail(t)

	assert.NotContains(t, r.history, "deadlock detected")
	assert.Contains(t, tail, opening+"dumping detailed information.\n")
	assert.Contains(t, tail, "TRANSACTION 2582")
}

func TestDeadlocksReadALogTruncatedAfterTheHistoryFromItsStart(t *testing.T) {
	r := readHistoryForTail(t, accessDenied+unsafeStatementEntry)

	// Emptied and written again past where the history ended, with other first bytes.
	require.NoError(t, os.WriteFile(r.path, []byte(signalEntry+signalEntry+signalEntry+verbosity3Report), 0o600))

	tail := r.sampleTail(t)

	assert.Contains(t, tail, "rotated=true")
	assert.Contains(t, tail, "TRANSACTION 2582")
}

func TestDeadlocksReadEachReportOnceAcrossARotationAfterTheHistory(t *testing.T) {
	r := readHistoryForTail(t, accessDenied)

	// A report in the file the history read, then the file renamed and a new one at its path.
	appendLog(t, r.path, verbosity2Report)
	require.NoError(t, os.Rename(r.path, r.path+".1"))
	require.NoError(t, os.WriteFile(r.path, []byte(verbosity3Report), 0o600))

	tail := r.sampleTail(t)

	assert.NotContains(t, r.history, "TRANSACTION")
	assert.Equal(t, 1, strings.Count(tail, "TRANSACTION 2575"), "the report written before the rotation")
	assert.Equal(t, 1, strings.Count(tail, "TRANSACTION 2582"), "the report in the new file")
	assert.Contains(t, tail, "rotated=true")
}

func TestDeadlocksCloseTheFileTheHistoryGaveThemWithoutASample(t *testing.T) {
	r := readHistoryForTail(t, accessDenied)
	file := r.tail.start.file

	var out bytes.Buffer

	require.NoError(t, r.tail.WriteClosing(&out, testSample(1, 1)))

	_, err := file.Stat()
	assert.ErrorIs(t, err, os.ErrClosed)
}

func TestLogHistoryLeavesNoValueFromTheMeasuredLogs(t *testing.T) {
	planted := []string{"hist-crash-quoted", "hist-holder", "hist-dl-", "hist-monitor", "hist-unsafe",
		"hist-repl-value", "hist-bulk", "hist_nouser", "hist_nodb", "4532015112830366", "778899", "20261211"}

	for name, counts := range map[string]string{
		"8.4.13-history-v3.log":         "monitor_reports_omitted=1 untimed_lines_replaced=2 matched=129",
		"8.0.27-history-v2.log":         "monitor_reports_omitted=2 untimed_lines_replaced=1 matched=28",
		"8.4.13-history-replica.log":    "matched=13",
		"8.4.13-history-v2-restart.log": "untimed_lines_replaced= matched=53",
	} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "logshapes", name))
			require.NoError(t, err)

			text := historyFor(t, string(data))

			// An event's SIGNAL text is written as read; the rest of each line must hold no value.
			rest := regexp.MustCompile(`hist-signal-line1 hist-signal-line2 card 4532015112830366 pin 778899`).
				ReplaceAllString(text, "")
			assertNoPlantedValue(t, rest, planted)

			for _, field := range strings.Fields(counts) {
				key, want, _ := strings.Cut(field, "=")
				assert.Equal(t, want, blockHeaderValue(t, text, 0, key), key)
			}
		})
	}
}

func TestLogHistoryGivesTheDeadlockTailItsFileInAWindowWithoutAConnection(t *testing.T) {
	datadir, path := newErrorLog(t)
	appendLog(t, path, accessDenied+historyDeadlockReport)

	k := LastKnown{logSettings: errorLogSettings{logError: path, datadir: datadir, read: true}}
	writer := &logWriter{t: t, path: path, writes: []string{verbosity2Report, "", ""}}

	// The writer appends between the history's read and the tail's first sample.
	h := newLogHistory(historyIncident)
	results := runRefusedWindow(t, &goldenClock{now: historyIncident}, k,
		h, writer, &Deadlocks{Interval: LogTailInterval, start: h.start})

	history, tail := fileText(t, results[0]), fileText(t, results[2])

	assert.Contains(t, history, "log_path="+path+" log_access=direct ")
	assert.Contains(t, history, "TRANSACTION 2582")
	assert.Contains(t, history, "status=connect_failed samples_expected=1 samples_written=1 ")
	assert.NotContains(t, tail, "TRANSACTION 2582", "a report the history wrote is not copied again")
	assert.Equal(t, 1, strings.Count(tail, "TRANSACTION 2575"), "the report logged after the history read")
}
