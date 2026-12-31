package postgres

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// historyIncident is the incident every history here is read for, so its window
// starts at 10:00:00.
var historyIncident = time.Date(2026, 8, 15, 10, 15, 0, 0, time.UTC)

// historyAt is when every history here reads the log's end.
var historyAt = time.Date(2026, 8, 15, 10, 16, 30, 0, time.UTC)

// beforeTheWindow is logged before 10:00:00, so no history here keeps it.
const beforeTheWindow = "2026-08-15 09:59:58.000 UTC [1] LOG:  database system is ready to accept connections\n"

// inTheWindow are entries the history keeps: a checkpoint and a unique violation, whose
// values it replaces.
const inTheWindow = "2026-08-15 10:00:01.221 UTC [25610] LOG:  checkpoint starting: time\n" +
	"2026-08-15 10:05:12.410 UTC [51022] ERROR:  duplicate key value violates unique constraint \"orders_pkey\"\n" +
	"2026-08-15 10:05:12.410 UTC [51022] DETAIL:  Key (id)=(42) already exists.\n" +
	"2026-08-15 10:05:12.410 UTC [51022] STATEMENT:  INSERT INTO orders VALUES (42, 'paid')\n" +
	"2026-08-15 10:12:30.000 UTC [25610] LOG:  checkpoint complete: wrote 12 buffers (0.1%)\n"

// lastEntry is the newest entry when the history reads, a timeout.
const lastEntry = "2026-08-15 10:16:20.000 UTC [51040] ERROR:  canceling statement due to statement timeout\n" +
	"2026-08-15 10:16:20.000 UTC [51040] STATEMENT:  SELECT pg_sleep(10)\n"

// lastEntryRedacted is lastEntry as the history and the timeouts file write it.
const lastEntryRedacted = "2026-08-15 10:16:20.000 UTC [51040] ERROR:  canceling statement due to statement timeout\n" +
	"2026-08-15 10:16:20.000 UTC [51040] STATEMENT:  SELECT pg_sleep(<redacted>)\n"

// inTheWindowRedacted is inTheWindow as the history writes it.
const inTheWindowRedacted = "2026-08-15 10:00:01.221 UTC [25610] LOG:  checkpoint starting: time\n" +
	"2026-08-15 10:05:12.410 UTC [51022] ERROR:  duplicate key value violates unique constraint \"orders_pkey\"\n" +
	"2026-08-15 10:05:12.410 UTC [51022] DETAIL:  Key (id)=(<redacted>) already exists.\n" +
	"2026-08-15 10:05:12.410 UTC [51022] STATEMENT:  INSERT INTO orders VALUES (<redacted>, '<redacted>')\n" +
	"2026-08-15 10:12:30.000 UTC [25610] LOG:  checkpoint complete: wrote 12 buffers (0.1%)\n"

// afterTheHistory is logged once the history has read: a timeout for the tails, and an
// entry after it that ends it.
const afterTheHistory = "2026-08-15 10:16:31.000 UTC [51041] ERROR:  canceling statement due to statement timeout\n" +
	"2026-08-15 10:16:31.000 UTC [51041] STATEMENT:  SELECT pg_sleep(20)\n" +
	"2026-08-15 10:16:32.000 UTC [25610] LOG:  checkpoint starting: time\n"

// unfinishedEntry is an entry the server is still writing when the history reads.
const unfinishedEntry = "2026-08-15 10:16:29.000 UTC [51042] ERROR:  canceling statement due to statement"

// historyLog is a data directory whose current_logfiles names one log file in format.
type historyLog struct {
	t *testing.T

	dataDirectory string
	path          string
	format        logFormat
	rotations     int
}

func newHistoryLog(t *testing.T, format logFormat, content string) *historyLog {
	t.Helper()

	dataDirectory := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dataDirectory, "log"), 0o755))

	name := "postgresql-2026-08-15_100224" + formatExtension(format)
	path := filepath.Join(dataDirectory, "log", name)

	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dataDirectory, "current_logfiles"),
		[]byte(string(format)+" log/"+name+"\n"), 0o644))

	return &historyLog{t: t, dataDirectory: dataDirectory, path: path, format: format}
}

func (l *historyLog) settings() logSettings {
	return logSettings{
		dataDirectory:    l.dataDirectory,
		logDirectory:     "log",
		logFilename:      "postgresql-%Y-%m-%d_%H%M%S.log",
		loggingCollector: "on",
		logDestination:   string(l.format),
		logLinePrefix:    testLogLinePrefix,
		lcMessages:       "en_US.UTF-8",
		lcMessagesSource: "configuration file",
		logTimezone:      "UTC",
		read:             true,
	}
}

// rotate makes the log file older, by mtime, than a new current file holding content.
func (l *historyLog) rotate(content string) {
	l.t.Helper()

	old := historyAt.Add(time.Duration(l.rotations-10) * time.Minute)
	require.NoError(l.t, os.Chtimes(l.path, old, old))

	name := fmt.Sprintf("postgresql-2026-08-15_1010%02d", l.rotations) + formatExtension(l.format)
	l.rotations++
	l.path = filepath.Join(l.dataDirectory, "log", name)

	require.NoError(l.t, os.WriteFile(l.path, []byte(content), 0o644))
	require.NoError(l.t, os.WriteFile(filepath.Join(l.dataDirectory, "current_logfiles"),
		[]byte(string(l.format)+" log/"+name+"\n"), 0o644))
}

func historySampleContext() SampleContext {
	return SampleContext{
		At:       historyAt,
		Index:    1,
		Total:    1,
		Database: "orders_db",
		Engine:   Facts{DBID: "16401"},
		Redact:   func(err error) string { return errorText(err, "") },
	}
}

// sampleHistory runs the history's one sample over q, which may be nil, and returns its
// blocks and what it wrote.
func sampleHistory(t *testing.T, history *LogHistory, q *fakeLogQuerier) ([]textBlock, string) {
	t.Helper()

	var querier RowQuerier
	if q != nil {
		querier = q
	}

	var buf bytes.Buffer
	require.NoError(t, history.Sample(context.Background(), querier, &buf, historySampleContext()))

	return parseTextArtifact(t, buf.String()), buf.String()
}

func TestLogHistoryKeepsTheWindowsEntriesToTheLogsEnd(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow+lastEntry)
	history := newLogHistory(historyIncident)

	blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)

	block := blocks[0]
	assert.Equal(t, log.path, block.fields["log_path"])
	assert.Equal(t, resolvedByCurrentLogfiles, block.fields["log_resolved_by"])
	assert.Equal(t, "2026-08-15T10:00:00.000Z", block.fields["window_start"])
	assert.Equal(t, "2026-08-15T10:16:30.000Z", block.fields["window_end"])
	assert.Equal(t, strconv.Itoa(len(beforeTheWindow)), block.fields["from_offset"])
	assert.Equal(t, strconv.Itoa(len(beforeTheWindow+inTheWindow+lastEntry)), block.fields["to_offset"])
	assert.Equal(t, "4", block.fields["matched"])
	assert.Equal(t, "4", block.fields["redacted"])
	assert.False(t, block.has("truncated"))
	assert.False(t, block.has("window_start_reached"))
	assert.Equal(t, inTheWindowRedacted+lastEntryRedacted, block.body)

	assert.Equal(t, logStart{path: log.path, format: logFormatStderr, offset: int64(len(beforeTheWindow + inTheWindow + lastEntry))},
		*history.start, "the tails begin at the log's end")
}

func TestLogHistoryLeavesAnEntryTheServerIsStillWritingToTheTails(t *testing.T) {
	for _, content := range []string{
		beforeTheWindow + inTheWindow + unfinishedEntry,
		beforeTheWindow + inTheWindow + "2026-08-15 10:16:29.000 UTC [51042] ERROR:  canceling statement due to statement timeout\n" +
			"2026-08-15 10:16:29.000 UTC [51042] STATEMENT:  SELECT pg_sl",
	} {
		log := newHistoryLog(t, logFormatStderr, content)
		history := newLogHistory(historyIncident)

		blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
		require.Len(t, blocks, 1)

		assert.Equal(t, inTheWindowRedacted, blocks[0].body)
		assert.Equal(t, strconv.Itoa(len(beforeTheWindow+inTheWindow)), blocks[0].fields["to_offset"])
		assert.Equal(t, int64(len(beforeTheWindow+inTheWindow)), history.start.offset)
	}
}

func TestLogHistoryEndsAfterTheLastWholeLineWhereNoEntryIsInTheWindow(t *testing.T) {
	const unfinished = "2026-08-15 09:59:59.000 UTC [51042] LOG:  still wri"

	for _, whole := range []string{beforeTheWindow, ""} {
		log := newHistoryLog(t, logFormatStderr, whole+unfinished)
		history := newLogHistory(historyIncident)

		blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
		require.Len(t, blocks, 1)

		assert.Equal(t, "0", blocks[0].fields["matched"])
		assert.Equal(t, strconv.Itoa(len(whole)), blocks[0].fields["to_offset"])
		assert.Equal(t, int64(len(whole)), history.start.offset)
	}
}

// historyGolden is what pg_log_history.txt holds for a window that crosses a rotation.
func historyGolden(t *testing.T) string {
	t.Helper()

	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow)
	log.rotate("2026-08-15 10:14:00.000 UTC [25611] LOG:  automatic vacuum of table \"orders\": index scans: 0\n" +
		"2026-08-15 10:14:30.000 UTC [51039] LOG:  duration: 0.412 ms  execute S_1: UPDATE orders SET status = $1 WHERE id = $2 AND note <> 'gift'\n" +
		"2026-08-15 10:14:30.000 UTC [51039] DETAIL:  Parameters: $1 = 'shipped', $2 = '42'\n" +
		"2026-08-15 10:14:30.000 UTC [51039] LOG:  duration: 0.398 ms  plan:\n" +
		"\tQuery Text: UPDATE orders SET status = $1 WHERE id = $2 AND note <> 'gift'\n" +
		"\tQuery Parameters: $1 = 'shipped', $2 = '42'\n" +
		"\tUpdate on orders  (cost=0.15..8.17 rows=0 width=0)\n" +
		"\t  ->  Index Scan using orders_pkey on orders  (cost=0.15..8.17 rows=1 width=38)\n" +
		"\t        Index Cond: (id = 42)\n" +
		"\t        Filter: (note <> 'gift'::text)\n" +
		"2026-08-15 10:15:10.000 UTC [1] LOG:  parameter \"primary_conninfo\" changed to \"host=primary password=hunter2\"\n" +
		lastEntry)

	t.Chdir(t.TempDir())

	window := &Window{
		Target:         testTarget(),
		Duration:       DefaultLogTailInterval,
		Collectors:     WithLogHistory(nil, historyIncident),
		now:            steppingClock(historyAt),
		CaptureID:      testCaptureID,
		statementClock: steppedStatements,
		after:          firesAtOnce,
		connect:        connectTo(&fakeLogConn{fakeWindowConn: newFakeWindowConn(), q: deniedQuerier(log.settings())}),
	}

	results := window.Run(context.Background())
	require.Len(t, results, 1)

	return strings.ReplaceAll(artifactText(t, results[0]), log.dataDirectory, testDataDirectory)
}

// steppingClock reads start, then a millisecond later at each read. Safe for the
// timelines that share it.
func steppingClock(start time.Time) func() time.Time {
	var mu sync.Mutex

	now := start.Add(-time.Millisecond)

	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		now = now.Add(time.Millisecond)

		return now
	}
}

func firesAtOnce(time.Duration) <-chan time.Time {
	fired := make(chan time.Time, 1)
	fired <- time.Time{}

	return fired
}

func TestLogHistoryGolden(t *testing.T) {
	assert.Equal(t, bloatGolden(t, "pg_log_history.txt"), historyGolden(t))
}

func TestLogHistoryAndTheTailsShareNoEntryAndLoseNone(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow+lastEntry+unfinishedEntry)

	collectors := WithLogHistory([]Collector{NewTimeouts(), NewErrors()}, historyIncident)
	require.Len(t, collectors, 3)

	history, ok := collectors[0].(*LogHistory)
	require.True(t, ok, "the history reads before the first tail")

	blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
	assert.Equal(t, inTheWindowRedacted+lastEntryRedacted, blocks[0].body)

	timeouts := &tailHarness{t: t, collector: collectors[1].(*Timeouts), q: deniedQuerier(log.settings())}
	opened := timeouts.next()
	assert.Equal(t, strconv.Itoa(len(beforeTheWindow+inTheWindow+lastEntry)), opened.fields["from_offset"],
		"the tail opens where the history ended, not at the file's end")

	appendFile(t, log.path, " timeout\n"+afterTheHistory)

	read := timeouts.next()
	assert.Equal(t, "2026-08-15 10:16:29.000 UTC [51042] ERROR:  canceling statement due to statement timeout\n"+
		"2026-08-15 10:16:31.000 UTC [51041] ERROR:  canceling statement due to statement timeout\n"+
		"2026-08-15 10:16:31.000 UTC [51041] STATEMENT:  SELECT pg_sleep(<redacted>)\n", read.body,
		"the entry the history left, and what came after")

	missingRelation := "2026-08-15 10:16:33.000 UTC [51044] ERROR:  relation \"orders_archive\" does not exist at character 15\n"
	appendFile(t, log.path, missingRelation+"2026-08-15 10:16:34.000 UTC [25610] LOG:  checkpoint complete: wrote 1 buffers (0.0%)\n")

	errors := &tailHarness{t: t, collector: collectors[2].(*Errors), q: deniedQuerier(log.settings())}
	assert.Equal(t, missingRelation, errors.nextText(),
		"pg_errors.txt opens where the history ended too, and holds its one entry since, with no header line")
}

func TestLogHistoryTailsReadTheFileTheHistoryReadAcrossARotation(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow+lastEntry)
	older := log.path

	collectors := WithLogHistory([]Collector{NewTimeouts()}, historyIncident)
	sampleHistory(t, collectors[0].(*LogHistory), deniedQuerier(log.settings()))

	appendFile(t, older, afterTheHistory)
	log.rotate("2026-08-15 10:16:40.000 UTC [51043] ERROR:  canceling statement due to statement timeout\n" +
		"2026-08-15 10:16:41.000 UTC [25610] LOG:  checkpoint complete: wrote 1 buffers (0.0%)\n")

	timeouts := &tailHarness{t: t, collector: collectors[1].(*Timeouts), q: deniedQuerier(log.settings())}
	read := timeouts.next()

	assert.Equal(t, log.path, read.fields["log_path"], "the tail moves on to the new file")
	assert.Equal(t, "true", read.fields["rotated"])
	assert.Equal(t, strconv.Itoa(len(beforeTheWindow+inTheWindow+lastEntry+afterTheHistory)), read.fields["previous_to_offset"],
		"the old file read to its end")
	assert.Contains(t, read.body, "[51041] ERROR:  canceling statement", "what the old file held after the history")
	assert.Contains(t, read.body, "[51043] ERROR:  canceling statement", "and what the new one holds")
	assert.NotContains(t, read.body, "[51040]", "not what the history holds")
}

func TestLogHistoryReadsTheFileBeforeARotationOldestFirst(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow)
	older := log.path

	later := "2026-08-15 10:14:00.000 UTC [25611] LOG:  automatic vacuum of table \"orders\": index scans: 0\n"
	log.rotate(later + lastEntry)

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 2)

	assert.Equal(t, older, blocks[0].fields["log_path"], "the file before the rotation comes first")
	assert.Equal(t, resolvedByGlob, blocks[0].fields["log_resolved_by"])
	assert.Equal(t, "3", blocks[0].fields["matched"])
	assert.Equal(t, strconv.Itoa(len(beforeTheWindow+inTheWindow)), blocks[0].fields["to_offset"])

	assert.Equal(t, log.path, blocks[1].fields["log_path"])
	assert.Equal(t, "0", blocks[1].fields["from_offset"])
	assert.Equal(t, later+lastEntryRedacted, blocks[1].body)
}

func TestLogHistoryReadsNoOlderFileWhereTheWindowBeginsInTheCurrentOne(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow)
	log.rotate(beforeTheWindow + inTheWindow + lastEntry)

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))

	require.Len(t, blocks, 1)
	assert.Equal(t, log.path, blocks[0].fields["log_path"])
}

func TestLogHistorySaysWhyItCannotFindTheFileBeforeARotation(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, inTheWindow+lastEntry)

	settings := log.settings()
	settings.logDirectory, settings.logFilename = "", ""

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(settings))
	require.Len(t, blocks, 2)

	assert.Equal(t, reasonUnresolved, blocks[0].fields["reason"], "a LOGIN-only role is not told the log's directory")
	assert.Equal(t, "0", blocks[0].fields["bytes"])
	assert.Equal(t, "4", blocks[1].fields["matched"])
	assert.Equal(t, "false", blocks[1].fields["window_start_reached"])
	assert.Equal(t, reasonUnresolved, blocks[1].fields["window_start_reached_reason"])
}

func TestLogHistorySummarySaysWhyItDoesNotGoBackFarEnough(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, inTheWindow+lastEntry)

	history := newLogHistory(historyIncident)
	sampleHistory(t, history, deniedQuerier(log.settings()))

	assert.Equal(t, "does not go back the full 15 minutes before the incident (the log has no earlier file)",
		history.summary.String())

	settings := log.settings()
	settings.logDirectory, settings.logFilename = "", ""

	history = newLogHistory(historyIncident)
	sampleHistory(t, history, deniedQuerier(settings))

	assert.Equal(t, "does not go back the full 15 minutes before the incident (the earlier files cannot be listed)",
		history.summary.String())
}

func TestLogHistorySummaryIsEmptyForAHistoryThatCoversItsTime(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow+lastEntry)

	history := newLogHistory(historyIncident)
	sampleHistory(t, history, deniedQuerier(log.settings()))

	assert.Equal(t, dbcore.HistorySummary{Before: historyBeforeIncident, Kept: 4}, history.summary)
	assert.Empty(t, history.summary.String())
}

func TestLogHistorySummaryFindsTheHistoryAmongTheCollectors(t *testing.T) {
	history := newLogHistory(historyIncident)
	history.summary = dbcore.HistorySummary{Kept: 3, Dropped: 1}

	assert.Equal(t, history.summary, LogHistorySummary([]Collector{NewErrors(), history}))
	assert.Equal(t, dbcore.HistorySummary{}, LogHistorySummary([]Collector{NewErrors()}))
}

func TestLogHistoryKeepsTheLatestEntriesWithinItsCaps(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow+lastEntry)

	history := newLogHistory(historyIncident)
	history.maxEntries = 2

	blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)

	assert.Equal(t, "2", blocks[0].fields["matched"])
	assert.Equal(t, "true", blocks[0].fields["truncated"])
	assert.Equal(t, "2", blocks[0].fields["lines_dropped"])
	assert.True(t, strings.HasPrefix(blocks[0].body, "2026-08-15 10:12:30.000 UTC [25610] LOG:  checkpoint complete"),
		"the oldest are the ones left out")
	assert.Equal(t, "2 entries kept, 2 older ones dropped", history.summary.String())

	const checkpointComplete = "2026-08-15 10:12:30.000 UTC [25610] LOG:  checkpoint complete: wrote 12 buffers (0.1%)\n"

	byBytes := newLogHistory(historyIncident)
	byBytes.maxBytes = len(lastEntryRedacted) + len(checkpointComplete) - 1

	blocks, _ = sampleHistory(t, byBytes, deniedQuerier(log.settings()))
	assert.Equal(t, lastEntryRedacted, blocks[0].body,
		"an older entry that would fit the room left is not kept once a newer one is dropped")
	assert.Equal(t, "3", blocks[0].fields["lines_dropped"])
}

func TestLogHistorySaysWhereItsScanStopped(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, inTheWindow)
	log.rotate(beforeTheWindow + inTheWindow + lastEntry)

	history := newLogHistory(historyIncident)
	history.maxScan = 1

	blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
	require.Len(t, blocks, 1, "no older file is looked for")

	assert.Equal(t, "true", blocks[0].fields["scan_truncated"])

	skipped, err := strconv.Atoi(blocks[0].fields["skipped_bytes"])
	require.NoError(t, err)
	assert.Equal(t, len(beforeTheWindow+inTheWindow+lastEntry), skipped)
	assert.Equal(t, blocks[0].fields["from_offset"], blocks[0].fields["to_offset"])
	assert.Equal(t, "false", blocks[0].fields["window_start_reached"])
	assert.Equal(t, notReachedScanLimit, blocks[0].fields["window_start_reached_reason"])
}

func TestLogHistoryCannotPlaceEntriesWithoutTimes(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, "[25610] LOG:  checkpoint starting: time\n[25610] LOG:  checkpoint complete\n")

	settings := log.settings()
	settings.logLinePrefix = "[%p] "

	history := newLogHistory(historyIncident)

	blocks, _ := sampleHistory(t, history, deniedQuerier(settings))
	require.Len(t, blocks, 1)
	assert.Equal(t, reasonNoEntryTimes, blocks[0].fields["reason"])
	assert.Equal(t, LogAccessDirect, blocks[0].fields["log_access"], "the file was read; its entries cannot be placed")
	assert.Equal(t, "no entries written (log_line_prefix gives the entries no time)", history.summary.String())

	settings.logLinePrefix = ""

	blocks, _ = sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(settings))
	require.Len(t, blocks, 1)
	assert.Equal(t, reasonNoEntryTimes, blocks[0].fields["reason"], "where the prefix is not known, the entries say")
}

func TestLogHistoryCannotPlaceEntriesInAZoneItCannotLoad(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr,
		"2026-08-15 12:00:01.221 CEST [25610] LOG:  checkpoint starting: time\n"+lastEntry)

	settings := log.settings()
	settings.logTimezone = "Mars/Olympus_Mons"

	history := newLogHistory(historyIncident)

	blocks, _ := sampleHistory(t, history, deniedQuerier(settings))
	require.Len(t, blocks, 1)
	assert.Equal(t, reasonTimezoneUnknown, blocks[0].fields["reason"])
	assert.Equal(t, LogAccessDirect, blocks[0].fields["log_access"])
	assert.Empty(t, history.start.path, "the tails open at the file's end, as without a history")
}

func TestLogHistorySaysWhyItReadNoLog(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, inTheWindow)

	settings := log.settings()
	settings.dataDirectory = filepath.Join(log.dataDirectory, "missing")

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(settings))
	require.Len(t, blocks, 1)

	assert.Equal(t, reasonUnresolved, blocks[0].fields["reason"])
	assert.Equal(t, "2026-08-15T10:00:00.000Z", blocks[0].fields["window_start"])
	assert.Equal(t, "0", blocks[0].fields["bytes"])
}

func TestLogHistoryReadsEachRecordFormatWhole(t *testing.T) {
	tests := []struct {
		format         logFormat
		before, inside string
		last           string
	}{
		{
			format: logFormatCSV,
			before: `2026-08-15 09:59:58.000 UTC,,,1,,,,,,,,LOG,00000,"database system is ready to accept connections",,,,,,,,,,"postmaster",,0` + "\n",
			inside: `2026-08-15 10:05:12.410 UTC,"app","orders",51022,,,,,,,,ERROR,23505,"duplicate key value violates unique constraint ""orders_pkey""","Key (id)=(42)` +
				"\nalready exists.\",,,,,\"INSERT INTO orders VALUES (42, 'paid')\",,,\"psql\",\"client backend\",,0\n",
			last: `2026-08-15 10:16:20.000 UTC,,,25610,,,,,,,,LOG,00000,"checkpoint starting: time",,,,,,,,,,"checkpointer",,0` + "\n",
		},
		{
			format: logFormatJSON,
			before: `{"timestamp":"2026-08-15 09:59:58.000 UTC","pid":1,"error_severity":"LOG","message":"database system is ready to accept connections"}` + "\n",
			inside: `{"timestamp":"2026-08-15 10:05:12.410 UTC","user":"app","pid":51022,"error_severity":"ERROR","state_code":"23505",` +
				`"message":"duplicate key value violates unique constraint \"orders_pkey\"","detail":"Key (id)=(42) already exists.",` +
				`"statement":"INSERT INTO orders VALUES (42, 'paid')"}` + "\n",
			last: `{"timestamp":"2026-08-15 10:16:20.000 UTC","pid":25610,"error_severity":"LOG","message":"checkpoint starting: time"}` + "\n",
		},
	}

	for _, tt := range tests {
		t.Run(string(tt.format), func(t *testing.T) {
			log := newHistoryLog(t, tt.format, tt.before+tt.inside+tt.last)
			history := newLogHistory(historyIncident)

			blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
			require.Len(t, blocks, 1)

			assert.Equal(t, string(tt.format), blocks[0].fields["log_format"])
			assert.Equal(t, "2", blocks[0].fields["matched"])
			assert.Contains(t, blocks[0].body, "orders_pkey")
			assert.NotContains(t, blocks[0].body, "42", "its values replaced")
			assert.NotContains(t, blocks[0].body, "ready to accept connections")
			assert.Contains(t, blocks[0].body, "checkpoint starting")
			assert.False(t, blocks[0].has("events_unreadable"))
			assert.Equal(t, int64(len(tt.before+tt.inside+tt.last)), history.start.offset)

			unfinished := newHistoryLog(t, tt.format, tt.before+tt.inside+tt.last+tt.last[:40])
			history = newLogHistory(historyIncident)

			blocks, _ = sampleHistory(t, history, deniedQuerier(unfinished.settings()))
			assert.Equal(t, "2", blocks[0].fields["matched"])
			assert.Equal(t, int64(len(tt.before+tt.inside+tt.last)), history.start.offset,
				"a record the server is still writing is the tails'")
		})
	}
}

func TestLogHistoryWithoutAConnectionReadsTheCyclesLog(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow+lastEntry)

	history := newLogHistory(historyIncident)
	history.SetLastKnown(LastKnown{logSettings: log.settings()})
	require.True(t, history.SamplesWithoutConnection())

	blocks, _ := sampleHistory(t, history, nil)
	require.Len(t, blocks, 1)

	assert.Equal(t, "4", blocks[0].fields["matched"])
	assert.Equal(t, log.path, history.start.path)
}

func TestWithLogHistoryReadsBeforeTheTailsOnTheirConnection(t *testing.T) {
	errors := NewErrors()
	sessions := Sessions{Interval: time.Minute}

	collectors := WithLogHistory([]Collector{sessions, NewDeadlocks(), errors}, historyIncident)
	require.Len(t, collectors, 4)

	history, ok := collectors[1].(*LogHistory)
	require.True(t, ok)

	assert.Equal(t, NewDeadlocks().Artifact().Connection, history.Artifact().Connection)
	assert.Same(t, history.start, errors.tail.start)
	assert.Same(t, history.start, collectors[2].(*Deadlocks).tail.start)
}

// historyWriter is a collector that appends to path at its one sample, after the history
// and before the tails' first read, as the server goes on logging.
func historyWriter(t *testing.T, path, content string) *fakeCollector {
	writer := newFakeCollector("pg_log_writer")
	writer.artifact.Connection = ConnectionNormal
	writer.artifact.Schedule = Once()
	writer.sample = func(_ context.Context, s SampleContext, w io.Writer) error {
		appendFile(t, path, content)

		return writeBlockHeader(w, "pg_log_writer", "cluster", []headerField{{"sample", strconv.Itoa(s.Index)}}, s.At)
	}

	return writer
}

// runHistoryWindow runs the history and the timeouts tail over log in a window, with a
// writer between them that logs afterTheHistory, and returns the two files.
func runHistoryWindow(t *testing.T, log *historyLog, k LastKnown,
	connect func(context.Context, Target) (windowConn, error),
) (history, timeouts string) {
	t.Helper()
	t.Chdir(t.TempDir())

	collectors := WithLogHistory([]Collector{NewTimeouts()}, historyIncident)
	collectors = slices.Insert(collectors, 1, Collector(optionalCollector{historyWriter(t, log.path, afterTheHistory)}))
	SetLastKnown(collectors, k)

	window := &Window{
		Target:         testTarget(),
		Duration:       DefaultLogTailInterval,
		Collectors:     collectors,
		CaptureID:      testCaptureID,
		now:            steppingClock(historyAt),
		statementClock: steppedStatements,
		after:          firesAtOnce,
		connect:        connect,
	}

	results := window.Run(context.Background())

	return artifactText(t, results[0]), artifactText(t, results[2])
}

func TestLogHistoryEndsWhereTheTimeoutsFileBeginsInAWindow(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow+lastEntry)

	history, timeouts := runHistoryWindow(t, log, LastKnown{},
		connectTo(&fakeLogConn{fakeWindowConn: newFakeWindowConn(), q: deniedQuerier(log.settings())}))

	assert.Contains(t, history, "[51040] ERROR:  canceling statement due to statement timeout")
	assert.Equal(t, 1, strings.Count(timeouts, "canceling statement due to statement timeout"))
	assert.Contains(t, timeouts, "[51041] ERROR:  canceling statement", "the tail copies what came after the history")
}

func TestLogHistoryEndsWhereTheTimeoutsFileBeginsWithoutAConnection(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow+lastEntry)

	history, timeouts := runHistoryWindow(t, log, LastKnown{logSettings: log.settings()},
		func(context.Context, Target) (windowConn, error) { return nil, ErrTooManyConnections })

	assert.Contains(t, history, "[51040] ERROR:  canceling statement due to statement timeout")
	assert.Contains(t, history, "status=connect_failed")
	assert.Equal(t, 1, strings.Count(timeouts, "canceling statement due to statement timeout"))
	assert.Contains(t, timeouts, "[51041] ERROR:  canceling statement", "the tail copies what came after the history")
}

func TestLogHistoryReplacesTranslatedEntriesWhole(t *testing.T) {
	translated := "2026-08-15 10:05:12.410 UTC [51022] FEHLER:  doppelter Schlüsselwert verletzt Unique-Constraint »orders_pkey«\n" +
		"2026-08-15 10:05:12.410 UTC [51022] DETAIL:  Schlüssel »(id)=(42)« existiert bereits.\n" +
		"2026-08-15 10:05:12.410 UTC [51022] ANWEISUNG:  INSERT INTO orders VALUES (42, 'paid')\n" +
		"2026-08-15 10:12:30.000 UTC [25610] LOG:  Checkpoint beendet: 12 Puffer geschrieben (0.1%)\n"

	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+
		"2026-08-15 10:00:01.221 UTC [25610] LOG:  Checkpoint beginnt: time\n"+translated+lastEntry)

	settings := log.settings()
	settings.lcMessages = "de_DE.UTF-8"

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(settings))
	require.Len(t, blocks, 1)

	assert.NotContains(t, blocks[0].body, "42")
	assert.NotContains(t, blocks[0].body, "paid")
	assert.NotContains(t, blocks[0].body, "Checkpoint beginnt", "a message in another language is replaced whole")
	assert.Equal(t, strconv.Itoa(len(beforeTheWindow)), blocks[0].fields["from_offset"])
}

func TestLogHistorySaysWhyItCannotReadTheFileBeforeARotation(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow)
	older := log.path
	log.rotate(lastEntry)

	require.NoError(t, os.Chmod(older, 0))
	t.Cleanup(func() { os.Chmod(older, 0o644) })

	if f, err := os.Open(older); err == nil {
		f.Close()
		t.Skip("this user reads a file with no permissions")
	}

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 2)

	assert.Equal(t, reasonUnreadable, blocks[0].fields["reason"])
	assert.Equal(t, older, blocks[0].fields["log_path"])
	assert.Equal(t, "false", blocks[0].fields["log_readable"])
	assert.Equal(t, log.path, blocks[1].fields["log_path"])
}

func TestLogHistoryCutsAnEntryOverTheEventCap(t *testing.T) {
	long := "2026-08-15 10:05:12.410 UTC [51022] LOG:  " + strings.Repeat("x", MaxEventBytes) + "\n"
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+long+lastEntry)

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)

	assert.Equal(t, "2", blocks[0].fields["matched"])
	assert.Equal(t, "1", blocks[0].fields["events_truncated"])
	assert.Equal(t, long[:MaxEventBytes-len(eventTruncationMark)]+eventTruncationMark+"\n"+lastEntryRedacted, blocks[0].body)
}

func TestLogHistoryCountsTheOlderFilesEntriesTheCapsLeaveNoRoomFor(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow)
	log.rotate("2026-08-15 10:14:00.000 UTC [25611] LOG:  automatic vacuum of table \"orders\": index scans: 0\n" + lastEntry)

	history := newLogHistory(historyIncident)
	history.maxEntries = 2

	blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
	require.Len(t, blocks, 2)

	assert.Equal(t, "0", blocks[0].fields["matched"])
	assert.Equal(t, "3", blocks[0].fields["lines_dropped"])
	assert.Equal(t, blocks[0].fields["to_offset"], blocks[0].fields["from_offset"], "nothing was read from it")
	assert.Equal(t, "2", blocks[1].fields["matched"])
	assert.False(t, blocks[1].has("lines_dropped"))

	const vacuum = "2026-08-15 10:14:00.000 UTC [25611] LOG:  automatic vacuum of table \"orders\": index scans: 0\n"

	byBytes := newLogHistory(historyIncident)
	byBytes.maxBytes = len(lastEntryRedacted) + len(vacuum) - 1

	blocks, _ = sampleHistory(t, byBytes, deniedQuerier(log.settings()))
	require.Len(t, blocks, 2)

	assert.Equal(t, "0", blocks[0].fields["matched"], "the room the current file leaves is not given to an older one")
	assert.Equal(t, "3", blocks[0].fields["lines_dropped"])
	assert.Equal(t, lastEntryRedacted, blocks[1].body)
}

func TestLogHistoryCountsEveryEntryOfAFileLargerThanOneRead(t *testing.T) {
	var content strings.Builder

	start := time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC)

	const entries = 30_000
	for i := range entries {
		at := start.Add(time.Duration(i) * 10 * time.Millisecond).Format("2006-01-02 15:04:05.000")
		fmt.Fprintf(&content, "%s UTC [%d] LOG:  entry %05d of the history\n", at, 20000+i%7, i)

		if i%3 == 0 {
			content.WriteString("\tcontinued on a second line\n")
		}
	}

	require.Greater(t, content.Len(), 2*historyChunk)

	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+content.String())

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)

	assert.Equal(t, strconv.Itoa(maxHistoryEntries), blocks[0].fields["matched"])
	assert.Equal(t, strconv.Itoa(entries-maxHistoryEntries), blocks[0].fields["lines_dropped"],
		"every entry is kept or counted once")
	assert.Contains(t, blocks[0].body[:200], fmt.Sprintf("entry %05d of", entries-maxHistoryEntries))
	assert.Contains(t, blocks[0].body[len(blocks[0].body)-200:], fmt.Sprintf("entry %05d of", entries-1))
}

func TestLogHistoryReadsTheSameEntriesWhateverItsReadSizes(t *testing.T) {
	continued := "2026-08-15 10:08:00.000 UTC [51030] LOG:  duration: 3.2 ms\n\tsecond line\n\tthird line\n"
	longFirst := "2026-08-15 10:09:00.000 UTC [51031] LOG:  " + strings.Repeat("a", 100<<10) + "\n"
	longLater := "2026-08-15 10:10:00.000 UTC [51032] LOG:  plan:\n\t" + strings.Repeat("b", 100<<10) + "\n"

	tests := []struct {
		name    string
		content string
		chunks  []int64
	}{
		{name: "short lines", content: beforeTheWindow + inTheWindow + continued + lastEntry + unfinishedEntry, chunks: []int64{1, 7, 64}},
		{name: "lines longer than the scan keeps", content: beforeTheWindow + longFirst + longLater + lastEntry, chunks: []int64{4096, 50_000}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := newHistoryLog(t, logFormatStderr, tt.content)

			_, want := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
			require.Contains(t, want, "matched=")

			for _, chunk := range tt.chunks {
				for _, segment := range []int64{1, 200, historySegment} {
					history := newLogHistory(historyIncident)
					history.chunk, history.segment = chunk, segment

					_, got := sampleHistory(t, history, deniedQuerier(log.settings()))
					assert.Equal(t, want, got, "chunk %d, segment %d", chunk, segment)
				}
			}
		})
	}
}

func TestLogHistoryReadsOlderFilesUpToItsFileLimit(t *testing.T) {
	entry := func(minute int) string {
		return fmt.Sprintf("2026-08-15 10:%02d:00.000 UTC [25610] LOG:  checkpoint starting: time\n", minute)
	}

	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+entry(1))
	first := log.path

	log.rotate(entry(2))
	second := log.path

	log.rotate(entry(3))
	third := log.path

	log.rotate(entry(4))

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 4)

	for i, path := range []string{first, second, third, log.path} {
		assert.Equal(t, path, blocks[i].fields["log_path"], "oldest first")
		assert.Equal(t, entry(i+1), blocks[i].body)
	}

	assert.False(t, blocks[0].has("window_start_reached"), "the first file holds an entry older than the window")

	limited := newLogHistory(historyIncident)
	limited.maxFiles = 2

	blocks, _ = sampleHistory(t, limited, deniedQuerier(log.settings()))
	require.Len(t, blocks, 3)

	assert.Equal(t, second, blocks[0].fields["log_path"])
	assert.Equal(t, "false", blocks[0].fields["window_start_reached"])
	assert.Equal(t, notReachedFileLimit, blocks[0].fields["window_start_reached_reason"])
}

func TestLogHistorySaysItFoundNoFileOlderThanTheWindow(t *testing.T) {
	log := newHistoryLog(t, logFormatStderr, inTheWindow+lastEntry)

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)

	assert.Equal(t, "false", blocks[0].fields["window_start_reached"])
	assert.Equal(t, notReachedNoEarlierFile, blocks[0].fields["window_start_reached_reason"])
}

func TestLogHistoryScansNoMoreThanItsLimitAcrossFiles(t *testing.T) {
	const checkpointComplete = "2026-08-15 10:12:30.000 UTC [25610] LOG:  checkpoint complete: wrote 12 buffers (0.1%)\n"

	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow)
	older := log.path

	current := "2026-08-15 10:14:00.000 UTC [25611] LOG:  automatic vacuum of table \"orders\": index scans: 0\n" + lastEntry
	log.rotate(current)

	history := newLogHistory(historyIncident)
	history.maxScan = int64(len(current) + len(checkpointComplete) + 10)

	blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
	require.Len(t, blocks, 2)

	assert.Equal(t, older, blocks[0].fields["log_path"])
	assert.Equal(t, checkpointComplete, blocks[0].body, "what is left of the limit after the current file")
	assert.Equal(t, "true", blocks[0].fields["scan_truncated"])
	assert.Equal(t, strconv.Itoa(len(beforeTheWindow+inTheWindow)-len(checkpointComplete)), blocks[0].fields["skipped_bytes"])
	assert.Equal(t, notReachedScanLimit, blocks[0].fields["window_start_reached_reason"])
	assert.False(t, blocks[1].has("scan_truncated"))
}

func TestLogHistoryCapsWhatItKeepsByTheEntriesAsWritten(t *testing.T) {
	var shortened, lengthened, lengthenedRedacted strings.Builder

	for i := range 20 {
		fmt.Fprintf(&shortened, "2026-08-15 10:%02d:00.000 UTC [%d] ERROR:  syntax error\n", i+1, 30000+i)
		fmt.Fprintf(&shortened, "2026-08-15 10:%02d:00.000 UTC [%d] STATEMENT:  SELECT '%s'\n", i+1, 30000+i, strings.Repeat("s", 2000))

		fmt.Fprintf(&lengthened, "2026-08-15 10:%02d:00.000 UTC [%d] ERROR:  syntax error\n", i+1, 31000+i)
		fmt.Fprintf(&lengthened, "2026-08-15 10:%02d:00.000 UTC [%d] STATEMENT:  SELECT 1,2,3,4,5,6,7,8,9\n", i+1, 31000+i)
	}

	for _, line := range strings.SplitAfter(lengthened.String(), "\n") {
		lengthenedRedacted.WriteString(strings.ReplaceAll(line, "1,2,3,4,5,6,7,8,9",
			strings.TrimSuffix(strings.Repeat("<redacted>,", 9), ",")))
	}

	t.Run("an entry its values shorten", func(t *testing.T) {
		log := newHistoryLog(t, logFormatStderr, beforeTheWindow+shortened.String())

		history := newLogHistory(historyIncident)
		history.maxBytes = 20 * 200

		blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
		assert.Equal(t, "20", blocks[0].fields["matched"], "measured after redaction, every entry fits")
		assert.False(t, blocks[0].has("truncated"))
	})

	t.Run("an entry its values lengthen", func(t *testing.T) {
		log := newHistoryLog(t, logFormatStderr, beforeTheWindow+lengthened.String())

		history := newLogHistory(historyIncident)
		history.maxBytes = lengthenedRedacted.Len()

		blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
		require.Equal(t, lengthenedRedacted.String(), blocks[0].body)

		history = newLogHistory(historyIncident)
		history.maxBytes = lengthenedRedacted.Len() - 1

		blocks, _ = sampleHistory(t, history, deniedQuerier(log.settings()))
		assert.Equal(t, "19", blocks[0].fields["matched"])
		assert.Equal(t, "1", blocks[0].fields["lines_dropped"])
	})
}

func TestLogHistoryReadsACSVRecordWhoseQueryHasALineThatBeginsWithATime(t *testing.T) {
	const before = `2026-08-15 09:59:58.000 UTC,,,1,,,,,,,,LOG,00000,"database system is ready to accept connections",,,,,,,,,,"postmaster",,0` + "\n"
	const record = `2026-08-15 10:05:12.410 UTC,"app","orders",51022,,,,,,,,ERROR,42601,"syntax error at or near ""AND""",,,,,,` +
		`"SELECT * FROM orders WHERE created >` + "\n" + `2026-08-15 10:03:00 UTC AND id = 42",,,"psql","client backend",,0` + "\n"
	const last = `2026-08-15 10:16:20.000 UTC,,,25610,,,,,,,,LOG,00000,"checkpoint starting: time",,,,,,,,,,"checkpointer",,0` + "\n"

	for name, content := range map[string]string{
		"before another record": before + record + last,
		"the newest record":     before + record,
	} {
		t.Run(name, func(t *testing.T) {
			log := newHistoryLog(t, logFormatCSV, content)
			history := newLogHistory(historyIncident)

			blocks, _ := sampleHistory(t, history, deniedQuerier(log.settings()))
			require.Len(t, blocks, 1)

			assert.Equal(t, strconv.Itoa(strings.Count(content, "\n")-2), blocks[0].fields["matched"])
			assert.Contains(t, blocks[0].body, `"SELECT * FROM orders WHERE created >`+"\n", "the record kept as a record")
			assert.NotContains(t, blocks[0].body, "id = 42")
			assert.False(t, blocks[0].has("events_unreadable"))
			assert.Equal(t, int64(len(content)), history.start.offset)
		})
	}
}

func TestLogHistoryCutsOnlyAnEntryOverTheEventCap(t *testing.T) {
	prefix := "2026-08-15 10:05:12.410 UTC [51022] LOG:  "

	for size, cut := range map[int]bool{MaxEventBytes: false, MaxEventBytes + 1: true} {
		entry := prefix + strings.Repeat("x", size-len(prefix)-1) + "\n"
		log := newHistoryLog(t, logFormatStderr, beforeTheWindow+entry+lastEntry)

		blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
		require.Len(t, blocks, 1)

		assert.Equal(t, cut, blocks[0].has("events_truncated"), "an entry of %d bytes", size)
		assert.Equal(t, !cut, strings.Contains(blocks[0].body, entry), "an entry of %d bytes", size)
	}
}

func TestLogHistoryKeepsAnEntryOfManyLinesWhole(t *testing.T) {
	entry := "2026-08-15 10:05:12.410 UTC [51022] LOG:  plan:\n" + strings.Repeat("\t->  Seq Scan on orders\n", 2*MaxEventLines)
	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+entry+lastEntry)

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)

	assert.Equal(t, entry+lastEntryRedacted, blocks[0].body)
	assert.False(t, blocks[0].has("events_truncated"))
}

func TestLogHistoryReadsOnlyTheHeadOfAnEntryLongerThanOneRead(t *testing.T) {
	head := "2026-08-15 10:05:12.410 UTC [51022] LOG:  plan:\n"
	entry := head + strings.Repeat("\t->  Seq Scan on orders  (cost=0.00..35.50 rows=2550 width=4)\n", 3*maxEntryRead/64)

	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+inTheWindow+entry+lastEntry)

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)

	assert.Equal(t, "5", blocks[0].fields["matched"])
	assert.Equal(t, "1", blocks[0].fields["events_truncated"])
	assert.True(t, strings.HasPrefix(blocks[0].body, inTheWindowRedacted+head))
	assert.True(t, strings.HasSuffix(blocks[0].body, eventTruncationMark+"\n"+lastEntryRedacted))
	assert.Less(t, len(blocks[0].body), len(inTheWindow)+MaxEventBytes+len(lastEntry))
}

func TestLogHistoryCannotPlaceAnOlderFilesEntries(t *testing.T) {
	tests := []struct {
		name, older string
		settings    func(*logSettings)
		reason      string
	}{
		{
			name:     "a zone it cannot load",
			older:    "2026-08-15 12:01:00.000 CEST [25610] LOG:  checkpoint starting: time\n",
			settings: func(s *logSettings) { s.logTimezone = "Mars/Olympus_Mons" },
			reason:   reasonTimezoneUnknown,
		},
		{
			name:     "entries without times",
			older:    "[25610] LOG:  checkpoint starting: time\n[25610] LOG:  checkpoint complete\n",
			settings: func(*logSettings) {},
			reason:   reasonNoEntryTimes,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := newHistoryLog(t, logFormatStderr, tt.older)
			older := log.path
			log.rotate(lastEntry)

			settings := log.settings()
			tt.settings(&settings)

			blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(settings))
			require.Len(t, blocks, 2)

			assert.Equal(t, tt.reason, blocks[0].fields["reason"])
			assert.Equal(t, older, blocks[0].fields["log_path"])
			assert.Equal(t, lastEntryRedacted, blocks[1].body)
			assert.Equal(t, tt.reason, blocks[1].fields["window_start_reached_reason"])
		})
	}
}

func TestLogHistoryStopsAtALongRunOfEntriesWithoutTimes(t *testing.T) {
	untimed := func(n int) string {
		return strings.Repeat("[25610] LOG:  written before the prefix was read\n", n)
	}

	log := newHistoryLog(t, logFormatStderr, beforeTheWindow+untimed(maxUntimedEntries)+inTheWindow)

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)
	assert.Equal(t, strconv.Itoa(3+maxUntimedEntries), blocks[0].fields["matched"], "placed with the entry after them")
	assert.False(t, blocks[0].has("window_start_reached"))

	log = newHistoryLog(t, logFormatStderr, beforeTheWindow+untimed(maxUntimedEntries+1)+inTheWindow)

	blocks, _ = sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)
	assert.Equal(t, inTheWindowRedacted, blocks[0].body)
	assert.Equal(t, notReachedEntriesWithoutTime, blocks[0].fields["window_start_reached_reason"])
}

func TestLogHistoryCountsTheJSONLinesItCannotRead(t *testing.T) {
	content := `{"timestamp":"2026-08-15 09:59:58.000 UTC","pid":1,"error_severity":"LOG","message":"ready"}` + "\n" +
		`{"timestamp":"2026-08-15 10:05:12.410 UTC","pid":51022,"error_severity":"LOG","message":"checkpoint starting: time"}` + "\n" +
		"not a record\n" +
		`{"timestamp":"2026-08-15 10:06:00.000 UTC","pid":51023,"error_severity":"LOG","mess` + "\n" +
		`{"timestamp":"2026-08-15 10:16:20.000 UTC","pid":25610,"error_severity":"LOG","message":"checkpoint complete"}` + "\n"

	log := newHistoryLog(t, logFormatJSON, content)

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)

	assert.Equal(t, "2", blocks[0].fields["matched"])
	assert.Equal(t, "2", blocks[0].fields["events_unreadable"])
}

type failingReader struct{}

func (failingReader) ReadAt([]byte, int64) (int, error) { return 0, os.ErrPermission }

func TestLogHistoryScanSaysWhereAReadFailed(t *testing.T) {
	window := historyWindow{start: historyIncident.Add(-historyBeforeIncident), end: historyAt}
	read := newLogHistory(historyIncident).newReader(logFormatStderr, logSettings{logTimezone: "UTC"}, window, nil)

	scan := read.scanBackward(failingReader{}, 1000)

	assert.Equal(t, stopReadError, scan.stop)
	assert.Equal(t, int64(1000), scan.skipped)
	assert.Equal(t, os.ErrPermission.Error(), scan.readErr)
	assert.Equal(t, notReachedReadError, scan.notReachedReason())
}

func TestOlderLogFilesOrdersFilesWrittenInTheSameSecondByName(t *testing.T) {
	dir := t.TempDir()
	at := historyAt.Add(-time.Hour)

	for _, name := range []string{"postgresql-a.log", "postgresql-b.log", "postgresql-c.log", "postgresql-d.log"} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, nil, 0o644))
		require.NoError(t, os.Chtimes(path, at, at))
	}

	earlier := filepath.Join(dir, "postgresql-z.log")
	require.NoError(t, os.WriteFile(earlier, nil, 0o644))
	require.NoError(t, os.Chtimes(earlier, at.Add(-time.Minute), at.Add(-time.Minute)))

	settings := logSettings{logDirectory: dir, logFilename: "postgresql-%a.log"}
	current := logSource{path: filepath.Join(dir, "postgresql-c.log"), format: logFormatStderr}

	older, listed := olderLogFiles(settings, current)
	require.True(t, listed)

	assert.Equal(t, []string{filepath.Join(dir, "postgresql-b.log"), filepath.Join(dir, "postgresql-a.log"), earlier}, older)
}

func TestLogHistoryCountsTheCSVStretchesItCannotRead(t *testing.T) {
	record := func(minute int) string {
		return fmt.Sprintf(`2026-08-15 10:%02d:00.000 UTC,,,25610,,,,,,,,LOG,00000,"checkpoint starting: time",,,,,,,,,,"checkpointer",,0`+"\n", minute)
	}

	log := newHistoryLog(t, logFormatCSV, record(1)+"2026-08-15 10:02:00.000 UTC,not a record\n"+record(3)+record(4))

	blocks, _ := sampleHistory(t, newLogHistory(historyIncident), deniedQuerier(log.settings()))
	require.Len(t, blocks, 1)

	assert.Equal(t, record(1)+record(3)+record(4), blocks[0].body)
	assert.Equal(t, "1", blocks[0].fields["events_unreadable"])
}

func TestLogHistorySaysWhereReadingTheEntriesFailed(t *testing.T) {
	content := beforeTheWindow + inTheWindow
	window := historyWindow{start: historyIncident.Add(-historyBeforeIncident), end: historyAt}

	history := newLogHistory(historyIncident)
	reader := history.newReader(logFormatStderr, logSettings{logTimezone: "UTC"}, window, nil)

	scan := reader.scanBackward(strings.NewReader(content), int64(len(content)))
	require.Len(t, scan.entries, 3)

	block := reader.collect(failingReader{}, logSource{format: logFormatStderr, path: "/var/log/postgresql.log"}, scan, false)

	var buf bytes.Buffer
	require.NoError(t, history.writeHistoryBlock(&buf, historySampleContext(), window, block))

	blocks := parseTextArtifact(t, buf.String())
	require.Len(t, blocks, 1)

	assert.Equal(t, os.ErrPermission.Error(), blocks[0].fields["error"])
	assert.Equal(t, "0", blocks[0].fields["matched"])
}

// measuredLogValue is a value planted in the logs of testdata/logshapes, which its
// README describes; entryLine opens an entry or a field in each of their formats.
var (
	measuredLogValue = regexp.MustCompile(`secret-[a-z-]+`)
	entryLine        = regexp.MustCompile(`(?m)^(?:\d{4}-\d{2}-\d{2} |\{)`)
)

func TestLogHistoryReplacesEveryValueInTheMeasuredLogs(t *testing.T) {
	files, err := filepath.Glob("testdata/logshapes/*")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	formats := map[string]logFormat{".log": logFormatStderr, ".csv": logFormatCSV, ".json": logFormatJSON}

	for _, path := range files {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Regexp(t, measuredLogValue, string(data))

			settings := logSettings{lcMessages: "en_US.UTF-8", lcMessagesSource: "configuration file", read: true}
			if strings.Contains(path, "-de") {
				settings.lcMessages = "de_DE.UTF-8"
			}

			format := formats[filepath.Ext(path)]
			rules := newLogHistory(historyIncident).tail.redaction.(*logRedaction).inLanguage(settings)
			read := readEntries(bytes.NewReader(data), 0, int64(len(data)), format, rules, readWhole)
			written := string(bytes.Join(read.events, nil))

			assert.Empty(t, measuredLogValue.FindAllString(written, -1), "no planted value is left")

			if !settings.english() {
				return
			}

			assert.Len(t, entryLine.FindAllString(written, -1), len(entryLine.FindAll(data, -1)),
				"every entry and field keeps its first line")

			if !strings.Contains(path, "subscriber") && !strings.Contains(path, "extensions") {
				assert.Contains(t, written, "raised shown-raise-log", "text a function builds is written as read")
				assert.Contains(t, written, "execute fetch from named_stmt/named_portal: SELECT id, secret FROM t WHERE secret <> $1 ORDER BY id")
				assert.Regexp(t, `parameter \\?"+primary_conninfo\\?"+ changed to \\?"+<redacted>\\?"+`, written)
			}
		})
	}
}
