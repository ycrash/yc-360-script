package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errFunctionDenied = errors.New("ERROR: permission denied for function pg_current_logfile (SQLSTATE 42501)")

// measuredDeadlock: byte-for-byte from a postgres:18 container, 2026-08-15.
const measuredDeadlock = "2026-08-15 10:00:34.543 UTC [25666] ERROR:  deadlock detected\n" +
	"2026-08-15 10:00:34.543 UTC [25666] DETAIL:  Process 25666 waits for ShareLock on transaction 948; blocked by process 25651.\n" +
	"\tProcess 25651 waits for ShareLock on transaction 949; blocked by process 25666.\n" +
	"\tProcess 25666: BEGIN; UPDATE yc_dl SET v=2 WHERE id=2; SELECT pg_sleep(2); UPDATE yc_dl SET v=2 WHERE id=1; COMMIT;\n" +
	"\tProcess 25651: BEGIN; UPDATE yc_dl SET v=1 WHERE id=1; SELECT pg_sleep(2); UPDATE yc_dl SET v=1 WHERE id=2; COMMIT;\n" +
	"2026-08-15 10:00:34.543 UTC [25666] HINT:  See server log for query details.\n" +
	"2026-08-15 10:00:34.543 UTC [25666] CONTEXT:  while updating tuple (0,1) in relation \"yc_dl\"\n" +
	"2026-08-15 10:00:34.543 UTC [25666] STATEMENT:  BEGIN; UPDATE yc_dl SET v=2 WHERE id=2; SELECT pg_sleep(2); UPDATE yc_dl SET v=2 WHERE id=1; COMMIT;\n"

// writtenDeadlock is measuredDeadlock as pg_deadlocks.txt writes it: the values in
// each process's statement and in the STATEMENT line replaced, the rest kept.
const writtenDeadlock = "2026-08-15 10:00:34.543 UTC [25666] ERROR:  deadlock detected\n" +
	"2026-08-15 10:00:34.543 UTC [25666] DETAIL:  Process 25666 waits for ShareLock on transaction 948; blocked by process 25651.\n" +
	"\tProcess 25651 waits for ShareLock on transaction 949; blocked by process 25666.\n" +
	"\tProcess 25666: BEGIN; UPDATE yc_dl SET v=<redacted> WHERE id=<redacted>; SELECT pg_sleep(<redacted>); UPDATE yc_dl SET v=<redacted> WHERE id=<redacted>; COMMIT;\n" +
	"\tProcess 25651: BEGIN; UPDATE yc_dl SET v=<redacted> WHERE id=<redacted>; SELECT pg_sleep(<redacted>); UPDATE yc_dl SET v=<redacted> WHERE id=<redacted>; COMMIT;\n" +
	"2026-08-15 10:00:34.543 UTC [25666] HINT:  See server log for query details.\n" +
	"2026-08-15 10:00:34.543 UTC [25666] CONTEXT:  while updating tuple (0,1) in relation \"yc_dl\"\n" +
	"2026-08-15 10:00:34.543 UTC [25666] STATEMENT:  BEGIN; UPDATE yc_dl SET v=<redacted> WHERE id=<redacted>; SELECT pg_sleep(<redacted>); UPDATE yc_dl SET v=<redacted> WHERE id=<redacted>; COMMIT;\n"

const unrelatedTraffic = "2026-08-15 10:00:24.101 UTC [25640] LOG:  checkpoint starting: time\n" +
	"2026-08-15 10:00:24.980 UTC [25640] LOG:  checkpoint complete: wrote 12 buffers (0.1%)\n"

func nullable(s string) *string {
	if s == "" {
		return nil
	}

	return &s
}

type fakeLogQuerier struct {
	settings    logSettings
	settingsErr error

	logfiles    map[string]string
	functionErr error

	settingsReads int
	sql           []string
	args          []any
}

func (f *fakeLogQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	f.sql = append(f.sql, sql)
	f.args = append(f.args, args...)

	switch sql {
	case logSettingsSQL:
		f.settingsReads++

		if f.settingsErr != nil {
			return fakeRow{err: f.settingsErr}
		}

		s := f.settings

		return fakeRow{values: []any{
			nullable(s.dataDirectory), nullable(s.logDirectory), nullable(s.logFilename),
			nullable(s.loggingCollector), nullable(s.logDestination), nullable(s.logLinePrefix),
			nullable(s.lcMessages), nullable(s.lcMessagesSource), nullable(s.logTimezone), nullable(s.serverAddr),
			ptr(!s.currentLogfileDenied), ptr(!s.currentLogfileFormatDenied),
		}}

	case logLocationSQL:
		if f.functionErr != nil {
			return fakeRow{err: f.functionErr}
		}

		return fakeRow{values: []any{nullable(f.logfiles[""])}}

	case logLocationFormatSQL:
		if f.functionErr != nil {
			return fakeRow{err: f.functionErr}
		}

		format, _ := args[0].(string)

		return fakeRow{values: []any{nullable(f.logfiles[format])}}
	}

	return fakeRow{err: fmt.Errorf("unexpected query: %s", sql)}
}

func (f *fakeLogQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return nil, errors.New("the log tail reads no row sets")
}

func (f *fakeLogQuerier) Close(ctx context.Context) error { return nil }

func deniedQuerier(settings logSettings) *fakeLogQuerier {
	return &fakeLogQuerier{settings: settings, functionErr: errFunctionDenied}
}

type tailHarness struct {
	t *testing.T

	collector interface {
		Sample(ctx context.Context, q RowQuerier, w io.Writer, s SampleContext) error
		WriteClosing(w io.Writer, s SampleContext) error
	}

	q *fakeLogQuerier

	index int
}

func (h *tailHarness) sampleContext() SampleContext {
	return SampleContext{
		At:       testWindowStart.Add(time.Duration(h.index) * DefaultLogTailInterval),
		Index:    h.index,
		Total:    12,
		Database: "orders_db",
		Engine:   Facts{DBID: "16401"},
		Redact:   func(err error) string { return errorText(err, "") },
	}
}

func (h *tailHarness) next() textBlock {
	h.t.Helper()

	blocks := parseTextArtifact(h.t, h.nextText())
	require.Len(h.t, blocks, 1, "one sample writes exactly one block")

	return blocks[0]
}

// nextText is one sample as written, for a tail with no header lines.
func (h *tailHarness) nextText() string {
	h.t.Helper()

	h.index++

	// Set only when given, so that no h.q is a nil RowQuerier, not one holding a nil pointer.
	var q RowQuerier
	if h.q != nil {
		q = h.q
	}

	var buf bytes.Buffer
	require.NoError(h.t, h.collector.Sample(context.Background(), q, &buf, h.sampleContext()))

	return buf.String()
}

func (h *tailHarness) drain() []textBlock {
	h.t.Helper()

	var buf bytes.Buffer
	require.NoError(h.t, h.collector.WriteClosing(&buf, h.sampleContext()))

	return parseTextArtifact(h.t, buf.String())
}

func newDeadlockHarness(t *testing.T, q *fakeLogQuerier) *tailHarness {
	return &tailHarness{t: t, collector: NewDeadlocks(), q: q}
}

// textBlock's header is both of a sample block's header lines, and fields holds the keys of both.
type textBlock struct {
	header string
	fields map[string]string
	body   string
}

func (b textBlock) has(key string) bool {
	_, ok := b.fields[key]

	return ok
}

func parseTextArtifact(t *testing.T, artifact string) []textBlock {
	t.Helper()

	var blocks []textBlock

	for data := artifact; data != ""; {
		var capture string

		if strings.HasPrefix(data, "# capture_id=") {
			end := strings.IndexByte(data, '\n')
			require.GreaterOrEqual(t, end, 0, "an unterminated capture line")

			capture, data = data[:end+1], data[end+1:]
			require.True(t, strings.HasPrefix(data, "# sample_id="), "a capture line is followed by its sample line")
		} else {
			require.True(t, strings.HasPrefix(data, "# engine=postgres "),
				"a block begins with its header, and the one before it ended exactly where bytes= said: %.80q", data)
		}

		end := strings.IndexByte(data, '\n')
		require.GreaterOrEqual(t, end, 0, "an unterminated block header")

		block := textBlock{header: capture + data[:end], fields: headerFields(t, data[:end])}
		if capture != "" {
			for key, value := range headerFields(t, strings.TrimSuffix(capture, "\n")) {
				block.fields[key] = value
			}
		}

		data = data[end+1:]

		if raw, ok := block.fields["bytes"]; ok {
			size, err := strconv.Atoi(raw)
			require.NoError(t, err)
			require.LessOrEqual(t, size, len(data), "bytes= promises more than the file holds")

			block.body = data[:size]
			data = data[size:]
		}

		blocks = append(blocks, block)
	}

	return blocks
}

func headerFields(t *testing.T, header string) map[string]string {
	t.Helper()

	fields := map[string]string{}

	for _, token := range headerTokens(strings.TrimPrefix(header, "# ")) {
		key, value, found := strings.Cut(token, "=")
		if !found {
			continue
		}

		if strings.HasPrefix(value, `"`) {
			unquoted, err := strconv.Unquote(value)
			require.NoError(t, err, "a quoted header value must round-trip through strconv.Unquote")
			value = unquoted
		}

		fields[key] = value
	}

	return fields
}

func headerTokens(header string) []string {
	var (
		tokens  []string
		current strings.Builder
		quoted  bool
		escaped bool
	)

	for _, r := range header {
		switch {
		case escaped:
			current.WriteRune(r)
			escaped = false

		case quoted && r == '\\':
			current.WriteRune(r)
			escaped = true

		case r == '"':
			current.WriteRune(r)
			quoted = !quoted

		case r == ' ' && !quoted:
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}

		default:
			current.WriteRune(r)
		}
	}

	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}

	return tokens
}

type logDir struct {
	t *testing.T

	dataDirectory string
	logDirectory  string
	path          string
	format        logFormat
}

func newLogDir(t *testing.T) *logDir {
	t.Helper()

	dataDirectory := t.TempDir()
	logDirectory := filepath.Join(dataDirectory, "log")
	require.NoError(t, os.Mkdir(logDirectory, 0o755))

	d := &logDir{
		t:             t,
		dataDirectory: dataDirectory,
		logDirectory:  logDirectory,
		path:          filepath.Join(logDirectory, "postgresql-2026-08-15_100224.log"),
		format:        logFormatStderr,
	}

	require.NoError(t, os.WriteFile(d.path, nil, 0o644))

	return d
}

// newLogDirAs is newLogDir with its one file in format, as current_logfiles names it.
func newLogDirAs(t *testing.T, format logFormat) *logDir {
	t.Helper()

	d := newLogDir(t)

	// Only one file may exist, or currentLogPath cannot tell which one the tail reads.
	require.NoError(t, os.Remove(d.path))

	d.format = format
	d.path = filepath.Join(d.logDirectory, "postgresql-2026-08-15_100224"+formatExtension(format))

	require.NoError(t, os.WriteFile(d.path, nil, 0o644))
	d.writeCurrentLogfiles(string(format) + " log/" + filepath.Base(d.path))

	return d
}

// testLogLinePrefix is the server's default log_line_prefix, which every stderr fixture
// here is written under; it carries no query identifier.
const testLogLinePrefix = "%m [%p] "

func (d *logDir) settings() logSettings {
	return logSettings{
		dataDirectory:    d.dataDirectory,
		logDirectory:     "log",
		logFilename:      "postgresql-%Y-%m-%d_%H%M%S.log",
		loggingCollector: "on",
		logDestination:   string(d.format),
		logLinePrefix:    testLogLinePrefix,
		lcMessages:       "en_US.UTF-8",
		lcMessagesSource: "configuration file",
		logTimezone:      "UTC",
		read:             true,
	}
}

func (d *logDir) writeCurrentLogfiles(lines ...string) {
	d.t.Helper()

	content := strings.Join(lines, "\n") + "\n"
	require.NoError(d.t, os.WriteFile(filepath.Join(d.dataDirectory, "current_logfiles"), []byte(content), 0o644))
}

func (d *logDir) append(content string) {
	d.t.Helper()

	f, err := os.OpenFile(d.path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(d.t, err)

	_, err = f.WriteString(content)
	require.NoError(d.t, err)
	require.NoError(d.t, f.Close())
}

// rotatedLogfile is the hour boundary every rotation in these tests crosses.
const rotatedLogfile = "postgresql-2026-08-15_110000.log"

func (d *logDir) rotate() string {
	d.t.Helper()

	old := time.Now().Add(-time.Minute)
	require.NoError(d.t, os.Chtimes(d.path, old, old))

	d.path = filepath.Join(d.logDirectory, rotatedLogfile)
	require.NoError(d.t, os.WriteFile(d.path, nil, 0o644))

	return d.path
}

const priorTraffic = "2026-08-15 09:59:58.000 UTC [1] LOG:  database system is ready to accept connections\n" +
	"2026-08-15 10:00:01.221 UTC [25610] LOG:  checkpoint starting: time\n"

type fakeLogConn struct {
	*fakeWindowConn

	q *fakeLogQuerier
}

func (c *fakeLogConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if sql == currentDatabaseSQL {
		return c.fakeWindowConn.QueryRow(ctx, sql, args...)
	}

	return c.q.QueryRow(ctx, sql, args...)
}

func logGoldenClock(t *testing.T, samples int) *scriptedClock {
	t.Helper()

	preamble := at(32, 4, 980)
	start := at(32, 5, 0)

	times := []time.Time{preamble, preamble.Add(time.Millisecond), start}

	for i := range samples {
		tick := start.Add(time.Duration(i) * DefaultLogTailInterval)

		times = append(times,
			tick,
			tick.Add(20*time.Millisecond),
			tick.Add(21*time.Millisecond),
			tick.Add(22*time.Millisecond),
		)
	}

	closing := start.Add(time.Duration(samples) * DefaultLogTailInterval)

	return newScriptedClock(t, append(times, closing.Add(40*time.Millisecond), closing.Add(52*time.Millisecond))...)
}

func runLogGoldenWindow(t *testing.T, collector Collector, format logFormat,
	seed string, writes []string, duration time.Duration, clock *scriptedClock,
) []ArtifactResult {
	t.Helper()

	return runLogGoldenWindowIn(t, "en_US.UTF-8", collector, format, seed, writes, duration, clock)
}

// runLogGoldenWindowIn is runLogGoldenWindow against a server whose lc_messages is lcMessages.
func runLogGoldenWindowIn(t *testing.T, lcMessages string, collector Collector, format logFormat,
	seed string, writes []string, duration time.Duration, clock *scriptedClock,
) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	require.NoError(t, os.Mkdir("log", 0o755))

	name := "postgresql-2026-08-15_100224" + formatExtension(format)
	path := filepath.Join("log", name)

	require.NoError(t, os.WriteFile(path, []byte(seed), 0o644))
	require.NoError(t, os.WriteFile("current_logfiles",
		[]byte(string(format)+" log/"+name+"\n"), 0o644))

	settings := logSettings{
		dataDirectory:    ".",
		logDirectory:     "log",
		logFilename:      "postgresql-%Y-%m-%d_%H%M%S.log",
		loggingCollector: "on",
		logDestination:   string(format),
		lcMessages:       lcMessages,
		lcMessagesSource: "configuration file",
		read:             true,
	}

	writer := newFakeCollector("pg_log_writer")
	// On the tail's own connection, so the two share one timeline and take turns.
	writer.artifact.Connection = collector.Artifact().Connection
	writer.artifact.Schedule = Every(DefaultLogTailInterval)

	tick := 0
	writer.sample = func(_ context.Context, s SampleContext, w io.Writer) error {
		if tick < len(writes) {
			appendFile(t, path, writes[tick])
		}

		tick++

		return writeBlockHeader(w, "pg_log_writer", "cluster",
			[]headerField{{"sample", strconv.Itoa(s.Index)}}, s.At)
	}

	window := &Window{
		Target:         testTarget(),
		Duration:       duration,
		Collectors:     []Collector{collector, writer},
		now:            clock.now,
		CaptureID:      testCaptureID,
		statementClock: steppedStatements,
		after:          clock.after,
		connect: connectTo(&fakeLogConn{
			fakeWindowConn: newFakeWindowConn(),
			q:              deniedQuerier(settings),
		}),
	}

	return window.Run(context.Background())
}

func runRemoteGoldenWindow(t *testing.T, collector Collector, duration time.Duration,
	clock *scriptedClock,
) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	settings := logSettings{
		logDirectory:     "/var/lib/postgresql/18/docker/log",
		logFilename:      "postgresql-%Y-%m-%d_%H%M%S.log",
		loggingCollector: "on",
		logDestination:   "stderr",

		serverAddr: "203.0.113.7",
		read:       true,
	}

	q := &fakeLogQuerier{
		settings: settings,
		logfiles: map[string]string{
			"stderr": "/var/lib/postgresql/18/docker/log/postgresql-2026-08-15_000000.log",
		},
	}

	writer := newFakeCollector("pg_log_writer")
	// On the tail's own connection, so the two share one timeline and take turns.
	writer.artifact.Connection = collector.Artifact().Connection
	writer.artifact.Schedule = Every(DefaultLogTailInterval)

	window := &Window{
		Target:         testTarget(),
		Duration:       duration,
		Collectors:     []Collector{collector, writer},
		now:            clock.now,
		CaptureID:      testCaptureID,
		statementClock: steppedStatements,
		after:          clock.after,
		connect: connectTo(&fakeLogConn{
			fakeWindowConn: newFakeWindowConn(),
			q:              q,
		}),
	}

	return window.Run(context.Background())
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)

	_, err = f.WriteString(content)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestResolveLogSourceRoutes(t *testing.T) {
	t.Run("current_logfiles is read from disk before the function is asked", func(t *testing.T) {
		dir := newLogDir(t)
		dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

		q := deniedQuerier(dir.settings())

		source := resolveLogSource(context.Background(), q, dir.settings(), nil)

		assert.Equal(t, resolvedByCurrentLogfiles, source.resolvedBy)
		assert.Equal(t, dir.path, source.path)
		assert.Equal(t, logFormatStderr, source.format)
		assert.Empty(t, source.reason)
		assert.Empty(t, q.sql, "the disk answered, so the connection was never asked")
	})

	t.Run("a denied function falls through to the disk - the 14 to 16 case", func(t *testing.T) {
		dir := newLogDir(t)
		dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

		source := resolveLogSource(context.Background(), deniedQuerier(dir.settings()), dir.settings(), nil)

		require.Equal(t, LogAccessDirect, source.logAccess(),
			"pg_monitor cannot execute pg_current_logfile() before PostgreSQL 17, and before this "+
				"the mode went down with that statement on three of the five supported versions")
		assert.Equal(t, resolvedByCurrentLogfiles, source.resolvedBy)
	})

	t.Run("the function carries an unreadable data directory", func(t *testing.T) {
		dir := newLogDir(t)

		settings := dir.settings()
		settings.dataDirectory = filepath.Join(dir.dataDirectory, "not-readable")
		settings.logDirectory = dir.logDirectory

		q := &fakeLogQuerier{settings: settings, logfiles: map[string]string{"stderr": dir.path}}

		source := resolveLogSource(context.Background(), q, settings, nil)

		assert.Equal(t, resolvedByFunction, source.resolvedBy)
		assert.Equal(t, dir.path, source.path)
		assert.Empty(t, source.reason)
	})

	t.Run("the glob carries a denied function with no readable data directory", func(t *testing.T) {
		dir := newLogDir(t)

		settings := dir.settings()
		settings.dataDirectory = ""
		settings.logDirectory = dir.logDirectory

		newest := dir.rotate()

		source := resolveLogSource(context.Background(), deniedQuerier(settings), settings, nil)

		assert.Equal(t, resolvedByGlob, source.resolvedBy)
		assert.Equal(t, newest, source.path, "the newest match, and it is labelled a guess")
		assert.Empty(t, source.reason)
	})

	t.Run("the privilege floor has no route at all", func(t *testing.T) {
		settings := logSettings{loggingCollector: "on", logDestination: "stderr", read: true}

		source := resolveLogSource(context.Background(), deniedQuerier(settings), settings, nil)

		assert.Equal(t, reasonUnresolved, source.reason)
		assert.Equal(t, LogAccessNone, source.logAccess())
		assert.Empty(t, source.path)
		assert.True(t, source.settingsHidden, "the role is not told where the log is")
	})

	t.Run("settings that point at no file are not hidden ones", func(t *testing.T) {
		dir := newLogDir(t)
		require.NoError(t, os.Remove(dir.path))

		source := resolveLogSource(context.Background(), deniedQuerier(dir.settings()), dir.settings(), nil)

		assert.Equal(t, reasonUnresolved, source.reason)
		assert.False(t, source.settingsHidden)
	})

	t.Run("logging_collector off is a cause of its own", func(t *testing.T) {
		dir := newLogDir(t)
		dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

		settings := dir.settings()
		settings.loggingCollector = "off"

		q := &fakeLogQuerier{settings: settings}

		source := resolveLogSource(context.Background(), q, settings, nil)

		assert.Equal(t, reasonCollectorOff, source.reason)
		assert.Empty(t, q.sql, "there is no file for a route to find, so none is tried")
	})

	t.Run("an unreadable file resolves and says so", func(t *testing.T) {
		requireUnprivileged(t)

		dir := newLogDir(t)
		dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")
		require.NoError(t, os.Chmod(dir.path, 0o000))

		source := resolveLogSource(context.Background(), deniedQuerier(dir.settings()), dir.settings(), nil)

		assert.Equal(t, reasonUnreadable, source.reason,
			"the default outcome of a correct-looking Mode H deployment: log files are 0600")
		assert.Equal(t, dir.path, source.path, "and the path is named, so an operator knows what to chmod")
		assert.Equal(t, LogAccessNone, source.logAccess())
		assert.False(t, source.missing, "the file is there")
	})

	t.Run("a file the server names that is not on this machine", func(t *testing.T) {
		dir := newLogDir(t)
		dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")
		require.NoError(t, os.Remove(dir.path))

		source := resolveLogSource(context.Background(), deniedQuerier(dir.settings()), dir.settings(), nil)

		assert.Equal(t, reasonUnreadable, source.reason)
		assert.True(t, source.missing)
	})

	t.Run("a failed settings read is a different cause from an empty answer", func(t *testing.T) {
		source := resolveLogSource(context.Background(), deniedQuerier(logSettings{}), logSettings{}, nil)

		assert.Equal(t, reasonSettingsUnread, source.reason)
		assert.Equal(t, LogAccessUnknown, source.logAccess(),
			"detection could not run, which is a different sentence from detection finding nothing")
	})
}

func TestResolveLogSourceSkipsAFunctionTheRoleMayNotExecute(t *testing.T) {
	t.Run("the form taking a format, when log_destination names one", func(t *testing.T) {
		settings := logSettings{
			loggingCollector: "on", logDestination: "stderr,csvlog", read: true,
			currentLogfileFormatDenied: true,
		}
		q := deniedQuerier(settings)

		source := resolveLogSource(context.Background(), q, settings, nil)

		assert.Empty(t, q.sql, "a refused call is an ERROR and its STATEMENT in the server's own log")
		assert.True(t, source.functionSkipped)
		assert.Empty(t, source.err, "nothing failed: the call was not made")
		assert.Equal(t, reasonUnresolved, source.reason, "no route produced a path")
	})

	t.Run("the no-argument form, when it names none this agent reads", func(t *testing.T) {
		settings := logSettings{
			loggingCollector: "on", logDestination: "syslog", read: true,
			currentLogfileDenied: true,
		}
		q := deniedQuerier(settings)

		source := resolveLogSource(context.Background(), q, settings, nil)

		assert.Empty(t, q.sql)
		assert.True(t, source.functionSkipped)
	})

	t.Run("each form is checked for itself", func(t *testing.T) {
		settings := logSettings{
			loggingCollector: "on", logDestination: "stderr", read: true,
			currentLogfileDenied: true,
		}
		q := &fakeLogQuerier{settings: settings, logfiles: map[string]string{"stderr": "/var/log/pg/postgresql.log"}}

		source := resolveLogSource(context.Background(), q, settings, nil)

		assert.Equal(t, []string{logLocationFormatSQL}, q.sql,
			"the form taking a format is the one asked here, and it is granted")
		assert.False(t, source.functionSkipped)
		assert.Equal(t, resolvedByFunction, source.resolvedBy)
	})

	t.Run("the disk routes still run", func(t *testing.T) {
		dir := newLogDir(t)

		settings := dir.settings()
		settings.dataDirectory = ""
		settings.logDirectory = dir.logDirectory
		settings.currentLogfileFormatDenied = true

		newest := dir.rotate()

		source := resolveLogSource(context.Background(), deniedQuerier(settings), settings, nil)

		assert.Equal(t, resolvedByGlob, source.resolvedBy)
		assert.Equal(t, newest, source.path)
	})
}

func TestReadLogSettingsReadsTheFunctionPrivileges(t *testing.T) {
	assert.Contains(t, logSettingsSQL, "has_function_privilege('pg_catalog.pg_current_logfile()', 'EXECUTE')")
	assert.Contains(t, logSettingsSQL, "has_function_privilege('pg_catalog.pg_current_logfile(text)', 'EXECUTE')")

	for _, tc := range []struct {
		name                 string
		plain, format        any
		wantPlain, wantFmted bool
	}{
		{name: "granted", plain: ptr(true), format: ptr(true)},
		{name: "refused", plain: ptr(false), format: ptr(false), wantPlain: true, wantFmted: true},
		{name: "NULL is not a refusal", plain: nil, format: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := fakeRow{values: []any{
				ptr("/var/lib/postgresql/data"), ptr("log"), ptr("postgresql.log"), ptr("on"),
				ptr("stderr"), ptr("%m [%p] "), ptr("de_DE.UTF-8"), ptr("configuration file"), ptr("Europe/Berlin"),
				ptr("10.0.4.7"), tc.plain, tc.format,
			}}

			settings, err := readLogSettings(context.Background(), fixedRowQuerier{row: row})
			require.NoError(t, err)

			assert.Equal(t, tc.wantPlain, settings.currentLogfileDenied)
			assert.Equal(t, tc.wantFmted, settings.currentLogfileFormatDenied)
			assert.Equal(t, "de_DE.UTF-8", settings.lcMessages)
			assert.Equal(t, "configuration file", settings.lcMessagesSource)
			assert.Equal(t, "Europe/Berlin", settings.logTimezone)
		})
	}
}

type fixedRowQuerier struct{ row fakeRow }

func (f fixedRowQuerier) QueryRow(context.Context, string, ...any) pgx.Row { return f.row }

func TestTailReasonBlockCarriesNoErrorForASkippedCall(t *testing.T) {
	settings := logSettings{
		loggingCollector: "on", logDestination: "stderr", read: true,
		currentLogfileFormatDenied: true,
	}
	q := deniedQuerier(settings)
	h := newDeadlockHarness(t, q)

	block := h.next()

	assert.Equal(t, reasonUnresolved, block.fields["reason"])
	assert.False(t, block.has("error"), "a call not made has no error to report")
	assert.NotContains(t, q.sql, logLocationFormatSQL)
	assert.NotContains(t, q.sql, logLocationSQL)
}

func TestCurrentLogfilesParsing(t *testing.T) {
	for _, tt := range []struct {
		name       string
		content    string
		wantFormat logFormat
		wantSuffix string
		wantAll    []logFormat
		wantOK     bool
	}{
		{
			name:       "one destination",
			content:    "stderr log/postgresql-2026-08-15_100224.log\n",
			wantFormat: logFormatStderr,
			wantSuffix: "log/postgresql-2026-08-15_100224.log",
			wantAll:    []logFormat{logFormatStderr},
			wantOK:     true,
		},
		{
			name: "three destinations, most structured first",
			content: "stderr log/postgresql-2026-08-15_100224.log\n" +
				"csvlog log/postgresql-2026-08-15_100224.csv\n" +
				"jsonlog log/postgresql-2026-08-15_100224.json\n",
			wantFormat: logFormatJSON,
			wantSuffix: "log/postgresql-2026-08-15_100224.json",
			wantAll:    []logFormat{logFormatJSON, logFormatCSV, logFormatStderr},
			wantOK:     true,
		},
		{
			name:       "no trailing newline",
			content:    "csvlog log/postgresql-2026-08-15_100224.csv",
			wantFormat: logFormatCSV,
			wantSuffix: "log/postgresql-2026-08-15_100224.csv",
			wantAll:    []logFormat{logFormatCSV},
			wantOK:     true,
		},
		{
			name:       "an absolute path is taken as it stands",
			content:    "stderr /var/log/postgresql/postgresql.log\n",
			wantFormat: logFormatStderr,
			wantSuffix: "/var/log/postgresql/postgresql.log",
			wantAll:    []logFormat{logFormatStderr},
			wantOK:     true,
		},
		{
			name:       "a malformed line is skipped rather than fatal",
			content:    "nonsense\nsyslog\nstderr log/postgresql-2026-08-15_100224.log\n",
			wantFormat: logFormatStderr,
			wantSuffix: "log/postgresql-2026-08-15_100224.log",
			wantAll:    []logFormat{logFormatStderr},
			wantOK:     true,
		},
		{
			name:    "nothing this agent can read",
			content: "syslog something\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dataDirectory := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(dataDirectory, "current_logfiles"), []byte(tt.content), 0o644))

			raw, format, available, ok := resolveFromCurrentLogfiles(logSettings{dataDirectory: dataDirectory})

			require.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				return
			}

			assert.Equal(t, tt.wantFormat, format)
			assert.Equal(t, tt.wantSuffix, raw)
			assert.Equal(t, tt.wantAll, available)
		})
	}
}

func TestGlobAppliesTheExtensionSubstitution(t *testing.T) {
	dir := newLogDir(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir.logDirectory, "postgresql-2026-08-15_100224.csv"), []byte("x\n"), 0o644))

	settings := dir.settings()
	settings.logDestination = "csvlog"

	raw, format, _, ok := resolveFromGlob(settings)

	require.True(t, ok)
	assert.Equal(t, logFormatCSV, format)
	assert.True(t, strings.HasSuffix(raw, ".csv"), "resolved %s", raw)
}

func TestGlobPatternReplacesEveryStrftimeEscape(t *testing.T) {
	assert.Equal(t, "postgresql-*-*-*_*.log", globPattern("postgresql-%Y-%m-%d_%H%M%S.log"),
		"the literal separators are kept and only the escapes widen, so the pattern stays "+
			"as narrow as guessing the rotation allows")
	assert.Equal(t, "postgresql-*.log", globPattern("postgresql-%a.log"))
	assert.Equal(t, "postgresql.log", globPattern("postgresql.log"))

	assert.Equal(t, `pg\[1\].log`, globPattern("pg[1].log"),
		"a glob metacharacter in a customer's log_filename must not widen the pattern silently")
}

func TestSubstituteExtensionFollowsThePostgresRule(t *testing.T) {
	assert.Equal(t, "postgresql-%a.csv", substituteExtension("postgresql-%a.log", logFormatCSV))
	assert.Equal(t, "postgresql-%a.json", substituteExtension("postgresql-%a.log", logFormatJSON))
	assert.Equal(t, "postgresql-%a.log", substituteExtension("postgresql-%a.log", logFormatStderr))

	assert.Equal(t, "pglog.csv", substituteExtension("pglog", logFormatCSV),
		"where there is no .log to replace, the extension is appended")
}

func TestTailAnnouncesTheSourceOnceAndPrefersTheStructuredFormat(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles(
		"stderr log/postgresql-2026-08-15_100224.log",
		"csvlog log/postgresql-2026-08-15_100224.csv",
		"jsonlog log/postgresql-2026-08-15_100224.json",
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir.logDirectory, "postgresql-2026-08-15_100224.csv"), nil, 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir.logDirectory, "postgresql-2026-08-15_100224.json"), nil, 0o644))

	h := newDeadlockHarness(t, deniedQuerier(dir.settings()))

	first := h.next()
	assert.Equal(t, "jsonlog", first.fields["log_format"])
	assert.Equal(t, "jsonlog,csvlog,stderr", first.fields["log_formats"],
		"a bundle says what it could have read as well as what it did")
	assert.Equal(t, matchedBySQLState, first.fields["matched_by"])
	assert.Equal(t, LogAccessDirect, first.fields["log_access"])
	assert.NotEmpty(t, first.fields["log_path"])

	second := h.next()
	assert.False(t, second.has("log_formats"), "the source's identity is announced once")
	assert.False(t, second.has("log_path"))
	assert.False(t, second.has("log_access"))
	assert.Equal(t, "jsonlog", second.fields["log_format"], "and the format rides every block")
}

func TestTailSampleOneSeeksToEOF(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")
	dir.append(measuredDeadlock)

	h := newDeadlockHarness(t, deniedQuerier(dir.settings()))

	first := h.next()

	assert.Equal(t, "0", first.fields["matched"],
		"the window is the evidence: a deadlock logged before t0 belongs to a capture that did not happen")
	assert.Equal(t, first.fields["from_offset"], first.fields["to_offset"])
	assert.Equal(t, strconv.Itoa(len(measuredDeadlock)), first.fields["from_offset"])
	assert.Empty(t, first.body)

	assert.False(t, first.has("resolved_late"),
		"a tail that resolved on sample 1 seeks past nothing the window could have covered, "+
			"so it has no gap to declare")
}

func TestTailLateResolutionDeclaresTheIntervalItNeverRead(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())
	q.settingsErr = errors.New("ERROR: canceling statement due to statement timeout (SQLSTATE 57014)")

	h := newDeadlockHarness(t, q)

	require.Equal(t, reasonSettingsUnread, h.next().fields["reason"])

	dir.append(measuredDeadlock + unrelatedTraffic)
	q.settingsErr = nil

	second := h.next()

	assert.Equal(t, "true", second.fields["resolved_late"],
		"coverage begins at this from_offset rather than at t0, and the block says so")
	assert.Equal(t, "0", second.fields["matched"])
	assert.Equal(t, second.fields["from_offset"], second.fields["to_offset"])

	dir.append(unrelatedTraffic)

	assert.False(t, h.next().has("resolved_late"),
		"declared once: it is where the file's coverage starts, not something a read did")
}

func TestTailReopensARotationTargetItCouldNotOpenAtTheTime(t *testing.T) {
	requireUnprivileged(t)

	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	h := newDeadlockHarness(t, deniedQuerier(dir.settings()))
	require.Equal(t, resolvedByCurrentLogfiles, h.next().fields["log_resolved_by"])

	dir.rotate()
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_110000.log")
	require.NoError(t, os.Chmod(dir.path, 0o000))

	notAdopted := h.next()
	assert.False(t, notAdopted.has("rotated"), "the tail still holds the file it was reading")

	assert.Equal(t, reasonUnreadable, h.next().fields["reason"],
		"and the sample after it names the target it could not open")

	require.NoError(t, os.Chmod(dir.path, 0o644))
	dir.append(measuredDeadlock + unrelatedTraffic)

	recovered := h.next()

	assert.Equal(t, "0", recovered.fields["from_offset"],
		"a file that appeared inside the window is read whole")
	assert.Equal(t, "1", recovered.fields["matched"])
	assert.Equal(t, writtenDeadlock, recovered.body)

	assert.False(t, recovered.has("resolved_late"), "nothing was skipped, so there is nothing to declare")
}

func TestTailResumesTheFileItLostRatherThanRereadingIt(t *testing.T) {
	requireUnprivileged(t)

	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	h := newDeadlockHarness(t, deniedQuerier(dir.settings()))
	h.next()

	original := dir.path
	dir.append(measuredDeadlock + unrelatedTraffic)
	require.Equal(t, "1", h.next().fields["matched"])

	rotated := dir.rotate()
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_110000.log")
	require.NoError(t, os.Chmod(rotated, 0o000))
	h.next()

	dir.path = original
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")
	dir.append(measuredDeadlock + unrelatedTraffic)

	resumed := h.next()

	assert.Equal(t, "1", resumed.fields["matched"], "the event it had not read, and not the one it had")
	assert.Equal(t, writtenDeadlock, resumed.body)
}

func TestTailOffsetsAdvanceWithoutGapOrOverlap(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	h := newDeadlockHarness(t, deniedQuerier(dir.settings()))

	blocks := []textBlock{h.next()}

	for range 3 {
		dir.append(unrelatedTraffic)
		blocks = append(blocks, h.next())
	}

	for i, block := range blocks {
		if i == 0 {
			continue
		}

		assert.Equal(t, blocks[i-1].fields["to_offset"], block.fields["from_offset"],
			"every byte belongs to exactly one block: a gap loses evidence and an overlap invents it")
	}

	assert.Equal(t, strconv.Itoa(3*len(unrelatedTraffic)), blocks[len(blocks)-1].fields["to_offset"])
}

func TestTailFollowsRotationThroughEveryRoute(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T, dir *logDir) (*fakeLogQuerier, logSettings)
		after func(dir *logDir, q *fakeLogQuerier)
		route string
	}{
		{
			name: "current_logfiles",
			setup: func(t *testing.T, dir *logDir) (*fakeLogQuerier, logSettings) {
				dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

				return deniedQuerier(dir.settings()), dir.settings()
			},
			after: func(dir *logDir, q *fakeLogQuerier) {
				dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_110000.log")
			},
			route: resolvedByCurrentLogfiles,
		},
		{
			name: "pg_current_logfile",
			setup: func(t *testing.T, dir *logDir) (*fakeLogQuerier, logSettings) {
				settings := dir.settings()
				settings.dataDirectory = filepath.Join(dir.dataDirectory, "unreadable")
				settings.logDirectory = dir.logDirectory

				return &fakeLogQuerier{
					settings: settings,
					logfiles: map[string]string{"stderr": dir.path},
				}, settings
			},
			after: func(dir *logDir, q *fakeLogQuerier) {
				q.logfiles["stderr"] = dir.path
			},
			route: resolvedByFunction,
		},
		{
			name: "glob",
			setup: func(t *testing.T, dir *logDir) (*fakeLogQuerier, logSettings) {
				settings := dir.settings()
				settings.dataDirectory = ""
				settings.logDirectory = dir.logDirectory

				return deniedQuerier(settings), settings
			},
			after: func(dir *logDir, q *fakeLogQuerier) {},
			route: resolvedByGlob,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := newLogDir(t)
			q, _ := tt.setup(t, dir)

			h := newDeadlockHarness(t, q)

			first := h.next()
			require.Equal(t, tt.route, first.fields["log_resolved_by"])

			generation := measuredDeadlock + unrelatedTraffic
			dir.append(generation)

			superseded := dir.path
			dir.rotate()
			tt.after(dir, q)
			dir.append(generation)

			rotated := h.next()

			assert.Equal(t, "true", rotated.fields["rotated"])
			assert.Equal(t, superseded, rotated.fields["log_path_previous"])
			assert.Equal(t, dir.path, rotated.fields["log_path"])
			assert.Equal(t, "2", rotated.fields["matched"],
				"the old handle is drained to its own EOF before the new file is opened")
			assert.Equal(t, "0", rotated.fields["from_offset"], "and the new file is read from its start")
			assert.Equal(t, strconv.Itoa(len(generation)), rotated.fields["previous_to_offset"])
			assert.Equal(t, strconv.Itoa(len(generation)), rotated.fields["to_offset"])
			assert.Equal(t, writtenDeadlock+writtenDeadlock, rotated.body)
		})
	}
}

func TestTailGlobRouteDrainsEveryGenerationInOrder(t *testing.T) {
	dir := newLogDir(t)

	settings := dir.settings()
	settings.dataDirectory = ""
	settings.logDirectory = dir.logDirectory

	h := newDeadlockHarness(t, deniedQuerier(settings))

	require.Equal(t, resolvedByGlob, h.next().fields["log_resolved_by"])

	dir.append(measuredDeadlock + unrelatedTraffic)
	dir.rotate()
	dir.append(measuredDeadlock + unrelatedTraffic)

	rotated := h.next()

	assert.Equal(t, "true", rotated.fields["rotated"])
	assert.Equal(t, writtenDeadlock+writtenDeadlock, rotated.body,
		"nothing duplicated and nothing skipped, in order")
}

func TestTailClosesTheSupersededHandleOnRotation(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	collector := NewDeadlocks()
	h := &tailHarness{t: t, collector: collector, q: deniedQuerier(dir.settings())}

	h.next()
	superseded := collector.tail.file

	dir.rotate()
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_110000.log")

	h.next()

	require.NotSame(t, superseded, collector.tail.file, "a new handle")
	_, err := superseded.Stat()
	assert.Error(t, err, "and the old one is closed rather than held for the run")
}

func TestTailDetectsTruncationInPlace(t *testing.T) {
	t.Run("shorter than the saved offset", func(t *testing.T) {
		dir := newLogDir(t)
		dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

		seeded := strings.Repeat(unrelatedTraffic, 4) + measuredDeadlock
		dir.append(seeded)

		h := newDeadlockHarness(t, deniedQuerier(dir.settings()))
		require.Equal(t, strconv.Itoa(len(seeded)), h.next().fields["to_offset"])

		rewritten := unrelatedTraffic + measuredDeadlock + unrelatedTraffic
		require.Less(t, len(rewritten), len(seeded), "shorter, so only the size check can catch it")
		require.True(t, strings.HasPrefix(rewritten, unrelatedTraffic), "and the head is unchanged")

		require.NoError(t, os.WriteFile(dir.path, []byte(rewritten), 0o644))

		block := h.next()

		assert.Equal(t, "true", block.fields["file_truncated"])
		assert.Equal(t, "1", block.fields["matched"], "and the tail reads the new content from 0")

		assert.Equal(t, "0", block.fields["from_offset"],
			"the offsets restart with the file, exactly as a rotation's do")
		assert.Equal(t, strconv.Itoa(len(seeded)), block.fields["previous_to_offset"],
			"and the superseded stream says where it ended, so from_offset never points into "+
				"bytes that no longer exist and to_offset minus from_offset is never negative")
		assert.Equal(t, strconv.Itoa(len(rewritten)), block.fields["to_offset"])
	})

	t.Run("truncated and regrown past the saved offset", func(t *testing.T) {
		dir := newLogDir(t)
		dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")
		dir.append(unrelatedTraffic)

		h := newDeadlockHarness(t, deniedQuerier(dir.settings()))
		h.next()

		regrown := "2026-08-15 11:00:00.000 UTC [1] LOG:  database system is ready\n" +
			measuredDeadlock + unrelatedTraffic
		require.Greater(t, len(regrown), len(unrelatedTraffic))
		require.NoError(t, os.WriteFile(dir.path, []byte(regrown), 0o644))

		block := h.next()

		assert.Equal(t, "true", block.fields["file_truncated"])
		assert.Equal(t, "1", block.fields["matched"])
		assert.Equal(t, writtenDeadlock, block.body)

		assert.Equal(t, "0", block.fields["from_offset"], "rebased, as the size check's case is")
		assert.Equal(t, strconv.Itoa(len(unrelatedTraffic)), block.fields["previous_to_offset"])
	})
}

func TestTailFailedResolutionRetriesOnTheNextSample(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())
	q.settingsErr = errors.New("ERROR: canceling statement due to statement timeout (SQLSTATE 57014)")

	h := newDeadlockHarness(t, q)

	first := h.next()
	assert.Equal(t, reasonSettingsUnread, first.fields["reason"],
		"a settings read that timed out during exactly the spike the capture exists for "+
			"costs one block, not twelve")
	assert.Contains(t, first.fields["error"], "statement timeout")

	q.settingsErr = nil

	second := h.next()
	assert.False(t, second.has("reason"))
	assert.Equal(t, resolvedByCurrentLogfiles, second.fields["log_resolved_by"])
}

func TestTailEveryReasonWritesAHeaderOnlyBlockWithNoMatchedKey(t *testing.T) {
	dir := newLogDir(t)

	collectorOff := dir.settings()
	collectorOff.loggingCollector = "off"

	floor := logSettings{loggingCollector: "on", read: true}

	for _, tt := range []struct {
		name     string
		settings logSettings
		setup    func(t *testing.T)
		reason   string
		mode     string
	}{
		{name: "collector off", settings: collectorOff, reason: reasonCollectorOff, mode: LogAccessNone},
		{name: "unresolved", settings: floor, reason: reasonUnresolved, mode: LogAccessNone},
		{name: "mode unknown", settings: logSettings{}, reason: reasonSettingsUnread, mode: LogAccessUnknown},
		{
			name:     "unreadable",
			settings: dir.settings(),
			setup: func(t *testing.T) {
				requireUnprivileged(t)
				dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")
				require.NoError(t, os.Chmod(dir.path, 0o000))
			},
			reason: reasonUnreadable,
			mode:   LogAccessNone,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup(t)
			}

			q := deniedQuerier(tt.settings)
			if tt.reason == reasonSettingsUnread {
				q.settingsErr = errors.New("ERROR: canceling statement due to statement timeout")
			}

			block := newDeadlockHarness(t, q).next()

			assert.Equal(t, tt.reason, block.fields["reason"])
			assert.Equal(t, tt.mode, block.fields["log_access"])

			assert.False(t, block.has("matched"),
				"this is the only assertion in the package that a key is NOT there: an "+
					"invented zero would read as a measurement")

			assert.Equal(t, "0", block.fields["bytes"], "and the block is header-only")
			assert.Empty(t, block.body)
		})
	}
}

func TestTailWritesABlockForEveryScheduledSample(t *testing.T) {
	h := newDeadlockHarness(t, deniedQuerier(logSettings{loggingCollector: "on", read: true}))

	for i := 1; i <= 12; i++ {
		block := h.next()

		assert.Equal(t, strconv.Itoa(i), block.fields["sample"])
		assert.Equal(t, reasonUnresolved, block.fields["reason"])
	}
}

func TestTailScanCapSkipsToThePresentAndSaysSo(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	h := newDeadlockHarness(t, deniedQuerier(dir.settings()))
	h.next()

	dir.append("2026-08-15 10:00:35.000 UTC [1] LOG:  incomplete")
	require.Equal(t, "0", h.next().fields["matched"])

	filler := strings.Repeat("2026-08-15 10:00:36.000 UTC [1] LOG:  noise\n", (MaxScanBytes/43)+64)
	dir.append(filler)
	dir.append(measuredDeadlock)

	block := h.next()

	assert.Equal(t, "true", block.fields["scan_truncated"])
	assert.NotEmpty(t, block.fields["skipped_bytes"])
	assert.Equal(t, "true", block.fields["carry_dropped"])
	assert.Equal(t, "0", block.fields["matched"],
		"skipped_bytes= is a different claim from matched=0, and the header keeps them different")
}

func TestTailDrainIsNotASampleAndSurvivesADeadWindow(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	h := newDeadlockHarness(t, deniedQuerier(dir.settings()))
	h.next()

	dir.append(measuredDeadlock)

	blocks := h.drain()
	require.Len(t, blocks, 1)

	assert.Equal(t, "true", blocks[0].fields["drain"])
	assert.False(t, blocks[0].has("sample"),
		"samples_written stays arithmetic about the schedule: the drain is a thirteenth block, "+
			"never a thirteenth sample")
	assert.Equal(t, "1", blocks[0].fields["matched"],
		"the final interval Every's offsets leave open is what this closes")
	assert.Equal(t, writtenDeadlock, blocks[0].body)

	assert.Equal(t, "true", blocks[0].fields["partial_event"],
		"an event ending exactly at EOF is complete but unprovably so - the bytes are intact "+
			"either way, and the flag means the tail could not prove the end")
}

func TestTailDrainNoOpsWhenTheTailNeverResolved(t *testing.T) {
	h := newDeadlockHarness(t, deniedQuerier(logSettings{}))

	assert.Empty(t, h.drain(),
		"closeArtifacts runs on the connect-failure path too, and an artifact with nothing "+
			"to drain keeps its preamble-plus-closing-block shape")
}

func TestTailDrainClosesTheHandle(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	collector := NewDeadlocks()
	h := &tailHarness{t: t, collector: collector, q: deniedQuerier(dir.settings())}

	h.next()
	require.NotNil(t, collector.tail.file)

	h.drain()
	assert.Nil(t, collector.tail.file, "the drain is the collector's last call, so it is its cleanup")
}

// --- the plan predicate and entry point (pg_explain.txt's plumbing) --------

// Measured on 18.4 with auto_explain.log_min_duration=0, log_verbose=on.
// Continuation lines are TAB-indented, which is what the engine's boundary rule reads.
const measuredPlan = "2026-08-17 02:01:31.226 UTC [13031] LOG:  duration: 0.023 ms  plan:\n" +
	"\tQuery Text: SELECT count(*) FROM yc_bloat_orders\n" +
	"\tAggregate  (cost=25.00..25.01 rows=1 width=8)\n" +
	"\t  ->  Seq Scan on public.yc_bloat_orders  (cost=0.00..22.00 rows=1200 width=0)\n" +
	"\tQuery Identifier: -5783124330642699735\n"

const measuredPlanSecond = "2026-08-17 02:01:33.410 UTC [13031] LOG:  duration: 4.118 ms  plan:\n" +
	"\tQuery Text: SELECT * FROM yc_bloat_orders WHERE id = 42\n" +
	"\tIndex Scan using yc_bloat_orders_pkey on public.yc_bloat_orders  (cost=0.29..8.30 rows=1 width=44)\n" +
	"\tQuery Identifier: 8814243992348810109\n"

// The same duration: prefix from log_min_duration_statement - the entry this predicate
// exists to exclude.
const measuredStatement = "2026-08-17 02:01:31.300 UTC [13031] LOG:  duration: 0.551 ms  " +
	"statement: SET log_min_duration_statement=0; SELECT 1\n"

const measuredExecute = "2026-08-17 02:01:31.480 UTC [13031] LOG:  duration: 0.104 ms  " +
	"execute <unnamed>: SELECT * FROM yc_bloat_orders WHERE id = $1\n"

func csvEntry(message string) string {
	quoted := `"` + strings.ReplaceAll(message, `"`, `""`) + `"`

	return `2026-08-17 02:01:31.226 UTC,"postgres","orders_db",13031,"[local]",6a803945.71,1,"SELECT",` +
		`2026-08-17 02:01:31.200 UTC,3/13,0,LOG,00000,` + quoted +
		`,,,,,,,,,"psql","client backend",,0` + "\n"
}

func jsonEntryLine(t *testing.T, message string) string {
	t.Helper()

	// No state_code: the writer omits it for 00000, which is every LOG line (measured
	// on 15 through 18).
	encoded, err := json.Marshal(map[string]any{
		"timestamp":      "2026-08-17 02:01:31.226 UTC",
		"pid":            13031,
		"error_severity": "LOG",
		"message":        message,
		"backend_type":   "client backend",
	})
	require.NoError(t, err)

	return string(encoded) + "\n"
}

// stderrMessage is what the matcher sees on stderr: the text after the severity keyword.
func stderrMessage(entry string) string {
	first, _, _ := strings.Cut(entry, "\n")
	_, message, _ := strings.Cut(first, "LOG:  ")

	return message + strings.TrimSuffix(strings.TrimPrefix(entry, first), "\n")
}

// The explain matcher takes two of the three "duration:" shapes: auto_explain's plan
// by its first line's suffix, and an execute record by the verb after the duration.
// The statement: line - every simple-protocol statement the threshold logs - is the
// one it exists to exclude. Whether an execute record carries parameters is the
// parser's question, not the matcher's.
func TestEventMatchFirstLineSuffixSeparatesPlansFromStatements(t *testing.T) {
	require.True(t, strings.HasPrefix(stderrMessage(measuredPlan), "duration: "))
	require.True(t, strings.HasPrefix(stderrMessage(measuredStatement), "duration: "))
	require.True(t, strings.HasPrefix(stderrMessage(measuredExecute), "duration: "))

	t.Run("stderr", func(t *testing.T) {
		body, matched := matchBody(logFormatStderr, explainMatch,
			measuredPlan+measuredStatement+measuredExecute+unrelatedTraffic)

		assert.Equal(t, 2, matched)
		assert.Equal(t, measuredPlan+measuredExecute, body)
	})

	for _, tc := range []struct {
		name   string
		build  func(t *testing.T, message string) string
		format logFormat
	}{
		{name: "csvlog", format: logFormatCSV, build: func(_ *testing.T, m string) string { return csvEntry(m) }},
		{name: "jsonlog", format: logFormatJSON, build: jsonEntryLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := tc.build(t, stderrMessage(measuredPlan))

			body, matched := matchBody(tc.format, explainMatch,
				plan+
					tc.build(t, stderrMessage(measuredStatement))+
					tc.build(t, stderrMessage(measuredExecute))+
					tc.build(t, "checkpoint starting: time"))

			assert.Equal(t, 2, matched,
				"SQLSTATE 00000 is every LOG line in the file; paired is what makes the "+
					"message predicate run here at all")
			assert.Equal(t, plan+tc.build(t, stderrMessage(measuredExecute)), body)
		})
	}

	t.Run("a matcher with no suffix is unchanged", func(t *testing.T) {
		_, matched := matchBody(logFormatStderr, deadlockMatch, measuredDeadlock+unrelatedTraffic)

		assert.Equal(t, 1, matched, "the two shipped artifacts do not set the field")
	})
}

// A collector that reads events back opens the tail on its opening sample.
func planSampleContext() SampleContext {
	return SampleContext{
		At:       testWindowStart,
		Index:    1,
		Total:    2,
		Database: "orders_db",
		Engine:   Facts{DBID: "16401"},
		Redact:   func(err error) string { return errorText(err, "") },
	}
}

func TestTailOpenAtEndSeeksPastWhatPrecededTheWindow(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")
	dir.append(priorTraffic + measuredPlan)

	q := deniedQuerier(dir.settings())

	tail := newLogTail("pg_explain", explainMatch)
	require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

	defer tail.closeFile()

	dir.append(measuredPlanSecond + unrelatedTraffic)

	events, read := tail.readEvents(context.Background(), q, time.Time{})

	require.Len(t, events, 1)
	assert.Equal(t, measuredPlanSecond, string(events[0]),
		"a plan logged before the tail was opened belongs to a window that did not happen")
	assert.Equal(t, int64(len(priorTraffic)+len(measuredPlan)), read.from,
		"and coverage begins where arming left the file, not at 0")
}

func TestTailReadEventsReturnsThemSeparately(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())

	tail := newLogTail("pg_explain", explainMatch)
	require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

	defer tail.closeFile()

	dir.append(measuredPlan + measuredStatement + measuredPlanSecond + unrelatedTraffic)

	events, read := tail.readEvents(context.Background(), q, time.Time{})

	require.Len(t, events, 2,
		"two plans come back as two slices: concatenated, neither could be attached to a candidate")
	assert.Equal(t, measuredPlan, string(events[0]))
	assert.Equal(t, measuredPlanSecond, string(events[1]))

	assert.Equal(t, 2, read.matched)
	assert.False(t, read.partial, "both events ended at a following entry, so neither is held open")
	assert.NotContains(t, string(bytes.Join(events, nil)), "statement:")

	assert.Equal(t, string(bytes.Join(events, nil)), string(read.body()),
		"the joined form is still exactly what a transcribing artifact would have written")
}

func TestTailReadEventsReturnsAPendingEventThatEndsAtALineEnd(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())

	tail := newLogTail("pg_explain", explainMatch)
	require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

	defer tail.closeFile()

	dir.append(measuredPlan)

	events, read := tail.readEvents(context.Background(), q, time.Time{})

	require.Len(t, events, 1)
	assert.Equal(t, measuredPlan, string(events[0]))
	assert.True(t, read.partial, "end unproven, not bytes missing")
}

func TestTailOpenAtEndReportsWhyItCouldNot(t *testing.T) {
	dir := newLogDir(t)

	q := deniedQuerier(dir.settings())
	q.settings.loggingCollector = "off"

	tail := newLogTail("pg_explain", explainMatch)

	assert.False(t, tail.openAtEnd(context.Background(), q, planSampleContext()))
	assert.Equal(t, reasonCollectorOff, tail.source.reason,
		"the caller states the engine's own token rather than inventing one for a remote server")

	events, read := tail.readEvents(context.Background(), q, time.Time{})
	assert.Empty(t, events)
	assert.Equal(t, 0, read.matched)
}

func TestTailReadEventsStopsAtItsDeadline(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())

	tail := newLogTail("pg_explain", explainMatch)
	require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

	defer tail.closeFile()

	dir.append(measuredPlan + measuredPlanSecond + unrelatedTraffic)

	events, read := tail.readEvents(context.Background(), q, time.Now().Add(-time.Second))

	assert.Empty(t, events)
	assert.Equal(t, 0, read.matched)
	assert.Equal(t, read.from, read.to, "nothing was consumed, so nothing is claimed as covered")

	events, _ = tail.readEvents(context.Background(), q, time.Time{})
	assert.Len(t, events, 2)
}

func TestTailReadEventsKeepsAnUnfinishedLineForTheNextRead(t *testing.T) {
	csvFirst, csvSecond := csvEntry(stderrMessage(measuredPlan)), csvEntry(stderrMessage(measuredPlanSecond))
	jsonFirst, jsonSecond := jsonEntryLine(t, stderrMessage(measuredPlan)), jsonEntryLine(t, stderrMessage(measuredPlanSecond))

	for _, tc := range []struct {
		name          string
		format        logFormat
		first, second string
		cut           int
	}{
		{"stderr, inside the next entry's first line", logFormatStderr, measuredPlan, measuredPlanSecond, 20},
		{"stderr, inside a later line of the next entry", logFormatStderr, measuredPlan, measuredPlanSecond, 90},
		{"csvlog, inside the next record's first line", logFormatCSV, csvFirst, csvSecond, 20},
		{"csvlog, at a line break inside the next record", logFormatCSV, csvFirst, csvSecond, strings.Index(csvSecond, "\n") + 1},
		{"csvlog, inside a later line of the next record", logFormatCSV, csvFirst, csvSecond, len(csvSecond) - 20},
		{"jsonlog, inside the next record", logFormatJSON, jsonFirst, jsonSecond, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newLogDirAs(t, tc.format)
			q := deniedQuerier(dir.settings())

			tail := newLogTail("pg_explain", explainMatch)
			require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

			defer tail.closeFile()

			dir.append(tc.first + tc.second[:tc.cut])

			events, read := tail.readEvents(context.Background(), q, time.Time{})

			assert.Equal(t, int64(len(bytes.Join(events, nil))), read.to-read.from,
				"the bytes kept for the next read are not counted as read")

			dir.append(tc.second[tc.cut:])

			more, _ := tail.readEvents(context.Background(), q, time.Time{})

			var got []string
			for _, event := range append(events, more...) {
				got = append(got, string(event))
			}

			assert.Equal(t, []string{tc.first, tc.second}, got,
				"both entries whole, the second read finishing the one the first read ended inside")
		})
	}
}

func TestTailReadLastEventsReturnsTheWholeLinesOfAPendingEventAndClosesTheFile(t *testing.T) {
	csvFirst, csvSecond := csvEntry(stderrMessage(measuredPlan)), csvEntry(stderrMessage(measuredPlanSecond))
	jsonFirst, jsonSecond := jsonEntryLine(t, stderrMessage(measuredPlan)), jsonEntryLine(t, stderrMessage(measuredPlanSecond))

	for _, tc := range []struct {
		format        logFormat
		first, second string
		partial       bool
	}{
		{logFormatStderr, measuredPlan, measuredPlanSecond, true},
		{logFormatCSV, csvFirst, csvSecond, false},
		{logFormatJSON, jsonFirst, jsonSecond, false},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			dir := newLogDirAs(t, tc.format)
			q := deniedQuerier(dir.settings())

			tail := newLogTail("pg_explain", explainMatch)
			require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

			dir.append(tc.first + tc.second[:20])

			events, read := tail.readLastEvents(context.Background(), nil, time.Now().Add(LogDrainBudget))

			require.Len(t, events, 1, "the entry before the line the server was still writing")
			assert.Equal(t, tc.first, string(events[0]))
			assert.Equal(t, tc.partial, read.partial,
				"in stderr only the next entry's first line would have proved where it ended")
			assert.True(t, read.carryDropped, "the unfinished line is left out, and the block says so")
			assert.Equal(t, int64(len(tc.first)+20), read.to-read.from)
			assert.Nil(t, tail.file, "the last read closes the file")
		})
	}
}

func TestMatchCSVLogSkipsBytesThatDoNotParseToTheNextRecord(t *testing.T) {
	// The end of a record whose start was never read: the last line of its message.
	rest := "\tQuery Identifier: -5783124330642699735\",,,,,,,,,\"psql\",\"client backend\",,0\n"
	first, second := csvEntry(stderrMessage(measuredPlan)), csvEntry(stderrMessage(measuredPlanSecond))

	read := &tailRead{}
	events, pending, _, matched := matchEvents([]byte(rest+first+second), logFormatCSV, explainMatch, read)

	require.Equal(t, 2, matched)
	assert.Equal(t, first, string(events[0]))
	assert.Equal(t, second, string(events[1]))
	assert.Empty(t, pending)
	assert.True(t, read.carryDropped, "the skipped bytes are reported as dropped")

	read = &tailRead{}
	events, pending, _, _ = matchEvents([]byte(rest), logFormatCSV, explainMatch, read)

	assert.Empty(t, events)
	assert.Equal(t, rest, string(pending), "with no record after it, it may be one the server is still writing")
	assert.False(t, read.carryDropped)
}

// A line longer than one read is cut where the read ended; what is left of it is the
// same statement's text, not a line of its own.
func TestTailDropsTheRestOfALineItCut(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())

	tail := newLogTail("pg_errors", errorMatch)
	tail.redaction = &logRedaction{}

	require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

	defer tail.closeFile()

	dir.append("2026-08-15 10:00:35.000 UTC [7] ERROR:  division by zero\n" +
		"2026-08-15 10:00:35.000 UTC [7] STATEMENT:  INSERT INTO t VALUES (1/0, '" + strings.Repeat("a", logReadChunk) +
		"'), (2, 'ERROR: card declined'), (3, 'last');\n" + unrelatedTraffic)

	events, read := tail.readEvents(context.Background(), q, time.Time{})

	require.Len(t, events, 1, "the entry, cut")
	assert.True(t, read.partial)
	assert.NotContains(t, string(events[0]), "card declined")
	assert.Contains(t, string(events[0]), "INSERT INTO t VALUES (<redacted>/<redacted>, '<redacted>")
}

// The window can open, and a skipped scan can land, inside a line the server is still
// writing; the rest of that line is dropped with the start the tail never read.
func TestTailStartsReadingAtALineStart(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())

	tail := newLogTail("pg_errors", errorMatch)
	tail.redaction = &logRedaction{}

	dir.append("2026-08-15 10:00:35.000 UTC [7] LOG:  statement: INSERT INTO t VALUES ('first'")
	require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

	defer tail.closeFile()

	dir.append(", 'ERROR: card declined');\n" + measuredUniqueViolation + unrelatedTraffic)

	events, _ := tail.readEvents(context.Background(), q, time.Time{})

	require.Len(t, events, 1, "the entry after the line the window opened in")
	assert.NotContains(t, string(events[0]), "card declined")
	assert.Contains(t, string(events[0]), "duplicate key value")

	dir.append(strings.Repeat("2026-08-15 10:00:36.000 UTC [1] LOG:  noise\n", (MaxScanBytes/43)+64) +
		"2026-08-15 10:00:37.000 UTC [7] LOG:  statement: INSERT INTO t VALUES ('second'")

	events, read := tail.readEvents(context.Background(), q, time.Time{})

	require.True(t, read.scanTruncated)
	assert.Empty(t, events)

	dir.append(", 'ERROR: card declined');\n" + unrelatedTraffic)

	events, _ = tail.readEvents(context.Background(), q, time.Time{})
	assert.Empty(t, events, "the rest of the line the skipped scan landed in")
}

// The tail learns which entry it opens in from the lines before the window, so the first
// entry it reads is taken even when its prefix holds a field's keyword.
func TestTailLearnsTheEntryItOpensIn(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())

	tail := newLogTail("pg_errors", errorMatch)
	tail.redaction = &logRedaction{}

	dir.append(plainPrefixLog)
	require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

	defer tail.closeFile()

	dir.append(keywordPrefixErrors + plainPrefixLog)

	events, _ := tail.readEvents(context.Background(), q, time.Time{})

	require.Len(t, events, 2)
	assert.Contains(t, string(events[0]), `"g_px_only_one"`)
	assert.NotContains(t, string(bytes.Join(events, nil)), "alice")
}

// A read can end at a line break inside an entry the server is still writing. The entry is
// written with what its open value held replaced, and the rest of it, read later, opens
// nothing: the next entry is still captured once.
func TestTailRedactsAnEntryTheReadEndedInside(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())

	tail := newLogTail("pg_errors", errorMatch)
	tail.redaction = &logRedaction{}

	dir.append(plainPrefixLog)
	require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

	defer tail.closeFile()

	dir.append("2026-11-28 14:09:26.946 UTC [74] ERROR:  invalid input syntax for type integer: \"alice@example.com\n" +
		"\tbob@example.com\n")

	events, read := tail.readEvents(context.Background(), q, time.Time{})
	require.Len(t, events, 1)
	assert.Equal(t, "2026-11-28 14:09:26.946 UTC [74] ERROR:  invalid input syntax for type integer: \"<redacted>\n", string(events[0]))
	assert.True(t, read.partial)

	dir.append("\tcarol@example.com\" at character 8\n" +
		"2026-11-28 14:09:26.946 UTC [74] STATEMENT:  SELECT 'alice@example.com\n\tbob@example.com\n\tcarol@example.com'::int;\n" +
		"2026-11-28 14:09:27.100 UTC [75] ERROR:  division by zero\n" +
		"2026-11-28 14:09:27.100 UTC [75] STATEMENT:  SELECT 1/0 WHERE 'dave@example.com' <> '';\n" +
		plainPrefixLog)

	events, _ = tail.readEvents(context.Background(), q, time.Time{})
	require.Len(t, events, 1)
	assert.Equal(t, "2026-11-28 14:09:27.100 UTC [75] ERROR:  division by zero\n"+
		"2026-11-28 14:09:27.100 UTC [75] STATEMENT:  SELECT <redacted>/<redacted> WHERE '<redacted>' <> '<redacted>';\n", string(events[0]))
}

// A window that opens between the lines of an entry reads its remaining lines as that
// entry's, whatever their text holds.
func TestTailOpensInsideAnEntry(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())

	tail := newLogTail("pg_errors", errorMatch)
	tail.redaction = &logRedaction{}

	dir.append(plainPrefixLog + "2026-11-28 14:09:26.946 UTC [74] worker DETAIL: LOG:  duration: 3.100 ms  statement: UPDATE jobs\n")
	require.True(t, tail.openAtEnd(context.Background(), q, planSampleContext()))

	defer tail.closeFile()

	dir.append("\t  SET last_error = 'ERROR: alice';\n" +
		"2026-11-28 14:09:26.946 UTC [74] worker DETAIL: DETAIL:  Parameters: $1 = 'ERROR: alice'\n" + plainPrefixLog)

	events, _ := tail.readEvents(context.Background(), q, time.Time{})
	assert.Empty(t, events)
}
