package mysql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"yc-agent/internal/capture/dbcore"
)

// MaxScanBytes bounds one sample's read of the error log; the rest waits.
const MaxScanBytes = 16 << 20

// LogTailInterval is the error-log read cadence, independent of mysql.frequency
// (same as postgres), so a deadlock storm doesn't outrun MaxScanBytes per read.
const LogTailInterval = 10 * time.Second

// deadlockFallback names where the latest deadlock is when the log holds none.
const deadlockFallback = "my_buffer_pool.txt:LATEST DETECTED DEADLOCK"

// Deadlock report codes at log_error_verbosity=3: opening line, section heading.
const (
	codeDeadlockDetected = "MY-012468"
	codeDeadlockSection  = "MY-012469"
)

// Why the deadlock tail reads nothing, as a block's reason=.
const (
	deadlockReasonLogUnread  = "log_settings_unread"
	deadlockReasonUnreadable = "log_unreadable"
)

// Deadlocks is my_deadlocks.txt: the window's innodb_print_all_deadlocks reports
// from the error log, redacted, tailed from the log's end at the first sample.
//
// At verbosity 3 a report opens with [MY-012468]; at 2 only the raw dump remains
// ("TRANSACTION <id>, ACTIVE"), and back-to-back reports read as one. A crash report's
// first line and its statement end a report, so the statement is never copied. If the
// log is unreadable, the fallback is my_buffer_pool.txt's LATEST DETECTED DEADLOCK.
// Where its connection was refused, it reads the log the M3 cycles' settings name.
type Deadlocks struct {
	Interval time.Duration

	resolved   bool
	path       string
	reason     string
	printAll   string
	verbosity  string
	file       *os.File
	offset     int64
	firstBytes []byte
	pending    []byte
	event      []string
	inEvent    bool
	announced  bool
	rotated    bool
	readErrors int

	// openError is how opening the file at path failed, as log_open_error= says it.
	openError string

	// logRead reports whether a sample read the log, and unreadSamples counts those that
	// could not.
	logRead       bool
	unreadSamples int

	// m3Settings are the error log's settings the M3 cycles last read, used only where
	// the connection was refused.
	m3Settings errorLogSettings

	// start, where the log history ran first, is the file it read and the offset it read to:
	// the tail reads on from there.
	start *logStart
}

// SetLastKnown gives the tail the error log's settings the M3 cycles last read.
func (d *Deadlocks) SetLastKnown(k LastKnown) { d.m3Settings = k.logSettings }

// SamplesWithoutConnection implements dbcore.ConnectionOptional: a tail whose cycles'
// settings name a file reads it where its connection could not be opened.
func (d *Deadlocks) SamplesWithoutConnection() bool {
	path, _ := resolveErrorLog(d.m3Settings.logError, d.m3Settings.datadir)

	return d.m3Settings.read && path != ""
}

func (d *Deadlocks) Artifact() Artifact {
	return Artifact{
		Name:       "my_deadlocks",
		FileName:   "my_deadlocks.txt",
		Scope:      "cluster",
		Schedule:   dbcore.Every(d.Interval),
		Format:     dbcore.FormatText,
		Connection: ConnectionNormal,
	}
}

func (d *Deadlocks) Sample(ctx context.Context, q Querier, w io.Writer, s SampleContext) error {
	d.useHistoryFile()

	switch {
	case q == nil:
		// No connection: the path the cycles' settings give is tried at each sample
		// until the file opens, so a log that becomes readable is read.
		if d.file == nil {
			d.open(resolveErrorLog(d.m3Settings.logError, d.m3Settings.datadir))
		}

	case !d.resolved:
		d.resolve(ctx, q, s)
	}

	if d.file == nil {
		d.unreadSamples++

		return d.writeReason(w, s, false)
	}

	d.logRead = true

	events, from, to := d.readNew(false)

	return d.writeEvents(w, s, events, from, to, false)
}

// ErrorLogState is what the deadlock tail among collectors found of the error log across
// the window, for the console: read where any sample read it. ok is false where there is
// no deadlock tail, or it never sampled.
func ErrorLogState(collectors []Collector) (state dbcore.LogState, ok bool) {
	for _, collector := range collectors {
		if d, found := collector.(*Deadlocks); found {
			return d.logState()
		}
	}

	return dbcore.LogState{}, false
}

// logState is what the tail found of the log across the window: read where any sample
// read it. ok is false for a tail that never sampled.
func (d *Deadlocks) logState() (state dbcore.LogState, ok bool) {
	if d.logRead {
		return dbcore.LogState{Read: true, Path: d.path}, true
	}

	if d.unreadSamples == 0 {
		return dbcore.LogState{}, false
	}

	reason := d.reason

	switch reason {
	case deadlockReasonLogUnread:
		reason = logReasonSettingsUnread
	case deadlockReasonUnreadable:
		reason = logReasonUnreadable
	}

	return unreadLogState(reason, d.path, d.openError), true
}

// WriteClosing drains the log, including any open report, and closes it.
func (d *Deadlocks) WriteClosing(w io.Writer, s SampleContext) error {
	d.useHistoryFile()

	if d.file == nil {
		return nil
	}

	defer d.file.Close()

	events, from, to := d.readNew(true)

	return d.writeEvents(w, s, events, from, to, true)
}

// resolve finds the log the server writes and opens it at its end.
func (d *Deadlocks) resolve(ctx context.Context, q Querier, s SampleContext) {
	res, err := read(ctx, q, s, block{
		query: showGlobal("VARIABLES", "log_error", "datadir", "innodb_print_all_deadlocks", "log_error_verbosity"),
	})
	if err != nil {
		d.reason = deadlockReasonLogUnread

		return
	}

	// A log that won't open isn't retried.
	d.resolved = true

	values := map[string]string{}
	for _, row := range res.rows {
		values[strings.ToLower(row[0])] = row[1]
	}

	d.printAll = values["innodb_print_all_deadlocks"]
	d.verbosity = values["log_error_verbosity"]

	if d.file == nil {
		d.open(resolveErrorLog(values["log_error"], values["datadir"]))
	}
}

// useHistoryFile switches the tail to the file the log history read, from the offset it read
// to. The tail then follows a rotation from there.
func (d *Deadlocks) useHistoryFile() {
	if d.start == nil || d.start.file == nil {
		return
	}

	if d.file != nil {
		d.file.Close()
	}

	d.file, d.path, d.offset = d.start.file, d.start.path, d.start.offset
	d.firstBytes = d.start.firstBytes[:min(len(d.start.firstBytes), int(d.offset))]
	d.start.file = nil
}

// open opens the log at path at its end, or records why it cannot: reason where the
// settings give no path.
func (d *Deadlocks) open(path, reason string) {
	d.path = path

	if path == "" {
		d.reason = reason

		return
	}

	file, err := os.Open(path)
	if err != nil {
		d.reason, d.openError = deadlockReasonUnreadable, openErrorClass(err)

		return
	}

	info, err := file.Stat()
	if err != nil {
		file.Close()
		d.reason, d.openError = deadlockReasonUnreadable, openErrorClass(err)

		return
	}

	d.file, d.offset = file, info.Size()
	d.firstBytes, _ = readFirstBytes(file, d.offset)
}

// readNew returns the reports completed since the last read and the offsets read.
// drain completes the report still open.
func (d *Deadlocks) readNew(drain bool) (events []string, from, to int64) {
	from = d.offset
	d.rotated = false

	// A log truncated in place is read again from its start.
	if d.checkTruncation() {
		if event, done := d.finish(); done {
			events = append(events, event)
		}

		d.offset, d.pending, d.rotated = 0, nil, true
	}

	// Finish the held file, then follow a rotation from the new file's start.
	d.readChunk()
	events = d.consumeLines(events)

	if d.followRotation() {
		if event, done := d.finish(); done {
			events = append(events, event)
		}

		d.rotated = true
		d.readChunk()
		events = d.consumeLines(events)
	}

	// InnoDB writes a report in one go, so ending on a line boundary completes it;
	// at verbosity 2 nothing else would.
	if !drain && len(d.pending) == 0 {
		if event, done := d.finish(); done {
			events = append(events, event)
		}
	}

	if drain {
		if len(d.pending) > 0 {
			if event, done := d.consume(string(d.pending)); done {
				events = append(events, event)
			}

			d.pending = nil
		}

		if d.inEvent {
			events = append(events, strings.Join(d.event, "\n"))
			d.event, d.inEvent = nil, false
		}
	}

	return events, from, d.offset
}

// consumeLines consumes complete pending lines and appends finished reports.
func (d *Deadlocks) consumeLines(events []string) []string {
	for {
		end := bytes.IndexByte(d.pending, '\n')
		if end < 0 {
			return events
		}

		line := string(bytes.TrimRight(d.pending[:end], "\r"))
		d.pending = d.pending[end+1:]

		if event, done := d.consume(line); done {
			events = append(events, event)
		}
	}
}

// readChunk reads the held file from the offset, up to MaxScanBytes.
func (d *Deadlocks) readChunk() {
	if _, err := d.file.Seek(d.offset, io.SeekStart); err != nil {
		d.readErrors++

		return
	}

	chunk, err := io.ReadAll(io.LimitReader(d.file, MaxScanBytes))
	if err != nil && !errors.Is(err, io.EOF) {
		d.readErrors++
	}

	d.offset += int64(len(chunk))
	d.pending = append(d.pending, chunk...)
}

// checkTruncation reports whether the held file is shorter than the position read to, or
// its first bytes changed, and keeps more of its first bytes as it grows.
func (d *Deadlocks) checkTruncation() bool {
	info, err := d.file.Stat()
	if err != nil {
		return false
	}

	first, err := readFirstBytes(d.file, info.Size())
	if err != nil {
		return false
	}

	if info.Size() < d.offset || !bytes.HasPrefix(first, d.firstBytes) {
		d.firstBytes = first

		return true
	}

	if len(first) > len(d.firstBytes) {
		d.firstBytes = first
	}

	return false
}

// followRotation detects a log replaced by a new file and opens that file at its start,
// dropping the old file's unfinished line.
func (d *Deadlocks) followRotation() bool {
	current, err := os.Stat(d.path)
	if err != nil {
		return false
	}

	held, err := d.file.Stat()
	if err != nil || os.SameFile(current, held) {
		return false
	}

	file, err := os.Open(d.path)
	if err != nil {
		return false
	}

	d.file.Close()
	d.file, d.offset, d.firstBytes, d.pending = file, 0, nil, nil

	return true
}

// consume adds a line to the open report, returning a report the line ends. A crash
// report's statement line, and up to 8.0.30 its first line, have no timestamp, so both end it.
func (d *Deadlocks) consume(line string) (string, bool) {
	prefixed := hasLogPrefix(line)
	code, _ := entryCode(line)

	switch {
	case isCrashReportStart(line) || isCrashReportQuery(line):
		return d.finish()

	case prefixed && code == codeDeadlockDetected:
		event, done := d.finish()
		d.event, d.inEvent = []string{line}, true

		return event, done

	case d.inEvent && (!prefixed || code == codeDeadlockSection):
		d.event = append(d.event, line)

		return "", false

	case !prefixed && strings.HasPrefix(line, "TRANSACTION ") && strings.Contains(line, ", ACTIVE"):
		// Verbosity 2: the dump with no note before it.
		d.event, d.inEvent = []string{line}, true

		return "", false

	case d.inEvent:
		return d.finish()
	}

	return "", false
}

// finish ends the report being read, if one is.
func (d *Deadlocks) finish() (string, bool) {
	if !d.inEvent {
		return "", false
	}

	event := strings.Join(d.event, "\n")
	d.event, d.inEvent = nil, false

	return event, true
}

// writeEvents writes one block of the reports read, values replaced.
func (d *Deadlocks) writeEvents(w io.Writer, s SampleContext, events []string, from, to int64, drain bool) error {
	var body bytes.Buffer

	redacted := 0

	for _, event := range events {
		text, n := redactMonitorText(event)
		redacted += n

		body.WriteString(strings.TrimRight(text, "\n") + "\n")
	}

	fields := d.blockFields(s, drain)

	// Still read with the setting off: it can be turned on mid-window.
	if !strings.EqualFold(d.printAll, "ON") {
		fields = append(fields, kv("fallback", deadlockFallback))
	}

	if !d.announced || d.rotated {
		fields = append(fields, kv("log_path", d.path), kv("log_access", LogAccessDirect))
		d.announced = true
	}

	if d.rotated {
		fields = append(fields, kv("rotated", "true"))
	}

	fields = append(fields,
		kv("from_offset", strconv.FormatInt(from, 10)),
		kv("to_offset", strconv.FormatInt(to, 10)),
		kv("matched", strconv.Itoa(len(events))),
		kv("redacted", strconv.Itoa(redacted)),
	)

	if d.readErrors > 0 {
		fields = append(fields, kv("read_errors", strconv.Itoa(d.readErrors)))
	}

	fields = append(fields, kv("bytes", strconv.Itoa(body.Len())))

	var block bytes.Buffer

	if err := dbcore.WriteBlockHeader(&block, engineName, "my_deadlocks", dbcore.DefaultArtifactVersion, "cluster",
		dbcore.FormatText, fields, s.At); err != nil {
		return err
	}

	block.Write(body.Bytes())

	_, err := w.Write(block.Bytes())

	return err
}

// writeReason writes a block for an unread log, naming the fallback.
func (d *Deadlocks) writeReason(w io.Writer, s SampleContext, drain bool) error {
	fields := append(d.blockFields(s, drain),
		kv("log_path", d.path),
		kv("log_access", LogAccessNone),
		kv("reason", d.reason),
		kv("fallback", deadlockFallback),
		kv("bytes", "0"),
	)

	return dbcore.WriteBlockHeader(w, engineName, "my_deadlocks", dbcore.DefaultArtifactVersion, "cluster",
		dbcore.FormatText, fields, s.At)
}

// blockFields opens every block's header. Below verbosity 3, matched= counts
// stretches of text, not deadlocks.
func (d *Deadlocks) blockFields(s SampleContext, drain bool) []dbcore.HeaderField {
	fields := location(s)

	if drain {
		fields = append(fields, kv("drain", "true"))
	} else {
		fields = append(fields, kv("sample", strconv.Itoa(s.Index)))
	}

	return append(fields, kv("innodb_print_all_deadlocks", d.printAll), kv("log_error_verbosity", d.verbosity))
}
