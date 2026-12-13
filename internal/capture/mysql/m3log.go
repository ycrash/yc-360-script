package mysql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"yc-agent/internal/capture/dbcore"
)

// m3LogSource is the log block's source=.
const m3LogSource = "log_error_lines"

// m3MaxLogLines is the most lines the log block writes in a cycle.
const m3MaxLogLines = 200

// m3MaxLineBytes is the longest line the log block writes. A longer line keeps its start
// and ends with lineCutMark, counted inside the limit.
const m3MaxLineBytes = 256 << 10

// lineCutMark ends a line cut at m3MaxLineBytes.
const lineCutMark = "..."

// logReadChunk is the most bytes one read of the file asks for.
const logReadChunk = 1 << 20

// errorCodeSuffix matches the error code a replica's applier writes after the statement
// it quotes, which is kept out of the statement's redaction.
var errorCodeSuffix = regexp.MustCompile(`, Error_code: MY-\d+$`)

// innodbRecordStart matches where InnoDB starts printing an index record or a tuple in an
// entry: its fields, the row's values among them, run to the line's end, with no quotes.
var innodbRecordStart = regexp.MustCompile(`TUPLE \(|RECORD\(|PHYSICAL RECORD|DATA TUPLE|\blen \d+; hex `)

// knownCrashReportLine matches the lines MySQL 8.0, 8.4 and 9.7 write in a crash report,
// other than its first line and its statement's. Any other line inside a report is replaced
// whole: another thread's entry written into the statement's line leaves the rest of the
// statement on a line of its own.
var knownCrashReportLine = regexp.MustCompile(`^(?:` + strings.Join([]string{
	``,
	`Signal SIG[A-Z]+ \([^()]*\) at address 0x[0-9a-f]+`,
	`Most likely, you have hit a bug, but this error can also be caused by malfunctioning hardware\.`,
	`BuildID\[sha1\]=[0-9a-f]+`,
	`Thread pointer: 0x[0-9a-f]+`,
	`Attempting backtrace\. You can use the following information to find out`,
	`where mysqld died\. If you see no messages after this, something went`,
	`terribly wrong\.\.\.`,
	`stack_bottom = [0-9a-f]+ thread_stack 0x[0-9a-f]+`,
	`\s*#\d+ 0x[0-9a-f]+ \S.*`,
	`\S+\(.*\) \[0x[0-9a-f]+\]`,
	`Trying to get some variables\.`,
	`Some pointers may be invalid and cause the dump to abort\.`,
	`Connection ID \(thread ID\): \d+`,
	`Status: [A-Z_]+`,
	`The manual page at https?://\S+ contains`,
	`information that should help you find out what is causing the crash\.`,
	`Writing a core file`,
}, "|") + `)$`)

// errorLogSettings are the variables that give the error log's path, and the sinks the
// server writes errors to, as my_metadata_server last read them in the process.
type errorLogSettings struct {
	logError         string
	datadir          string
	logErrorServices string
	read             bool
}

// set records the variables a cycle read.
func (s *errorLogSettings) set(logError, datadir, logErrorServices string) {
	s.logError, s.datadir, s.logErrorServices, s.read = logError, datadir, logErrorServices, true
}

// m3LogBlock is the sample's log_error_lines block: the error log's new [ERROR] entries
// and crash reports, each line written in the cycle that reads it. Its tail lasts as long
// as the process: it opens the log at its end, keeps its position from cycle to cycle and
// run to run, follows a rotation, and reads on in a cycle without a connection, in the
// file at the path the variables last read.
type m3LogBlock struct {
	settings *errorLogSettings
	tail     errorLogTail

	// state is what the last Read found of the log.
	state dbcore.LogState
}

// Info implements dbcore.SampleBlock. The block sends no statement, so it is neither a
// read of the database nor one left unread.
func (*m3LogBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: m3LogSource, Format: dbcore.FormatText}
}

// LogState implements dbcore.LogBlock.
func (b *m3LogBlock) LogState() dbcore.LogState { return b.state }

// Read reads what was added to the log since the cycle before. The block is written in every
// cycle: with the lines, or with why the log cannot be read. It runs no statement, so its
// times are empty.
func (b *m3LogBlock) Read(_ context.Context, _ MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	if err := b.tail.open(*b.settings); err != nil {
		var unavailable *logUnavailableError
		if !errors.As(err, &unavailable) {
			return dbcore.SampleHeader{}, err
		}

		b.state = unreadLogState(unavailable.reason, b.tail.path, unavailable.openError)

		return dbcore.SampleHeader{Status: dbcore.StatusOK, Fields: b.reasonFields(unavailable)}, nil
	}

	b.state = dbcore.LogState{Read: true, Path: b.tail.path}

	r := b.tail.read()

	var text bytes.Buffer

	for _, line := range r.lines {
		text.WriteString(line)
		text.WriteByte('\n')
	}

	header := dbcore.SampleHeader{
		Status:    dbcore.StatusOK,
		Rows:      len(r.lines),
		Truncated: r.dropped > 0,
		Fields:    b.readFields(r, text.Len()),
	}

	_, err := body.Write(text.Bytes())

	return header, err
}

// readFields returns the keys of a block that read the log.
func (b *m3LogBlock) readFields(r *logReadResult, size int) []dbcore.HeaderField {
	fields := []dbcore.HeaderField{
		kv("log_path", b.tail.path),
		kv("log_access", LogAccessDirect),
		kv("from_offset", strconv.FormatInt(r.from, 10)),
		kv("to_offset", strconv.FormatInt(r.to, 10)),
	}

	if r.rotated || r.fileTruncated {
		if r.rotated {
			fields = append(fields, kv("rotated", "true"))
		}

		if r.fileTruncated {
			fields = append(fields, kv("file_truncated", "true"))
		}

		fields = append(fields, kv("previous_to_offset", strconv.FormatInt(r.previousTo, 10)))
	}

	if r.scanTruncated {
		fields = append(fields, kv("scan_truncated", "true"), kv("skipped_bytes", strconv.FormatInt(r.skipped, 10)))
	}

	if r.linesCut > 0 {
		fields = append(fields, kv("events_truncated", strconv.Itoa(r.linesCut)))
	}

	if r.partial {
		fields = append(fields, kv("partial_event", "true"))
	}

	if r.readErrors > 0 {
		fields = append(fields, kv("read_errors", strconv.Itoa(r.readErrors)))
	}

	return append(fields,
		kv("matched", strconv.Itoa(r.matched)),
		kv("lines_dropped", strconv.Itoa(r.dropped)),
		kv("redacted", strconv.Itoa(r.redacted)),
		kv("bytes", strconv.Itoa(size)),
	)
}

// reasonFields returns the keys of a block that found no log to read. It has no matched=,
// so that nothing reads it as a log without errors.
func (b *m3LogBlock) reasonFields(e *logUnavailableError) []dbcore.HeaderField {
	return append(unavailableLogFields(e, b.tail.path), kv("bytes", "0"))
}

// unavailableLogFields returns the keys that say why the log at path, if the settings give
// one, cannot be read.
func unavailableLogFields(e *logUnavailableError, path string) []dbcore.HeaderField {
	access := LogAccessNone
	if e.reason == logReasonSettingsUnread {
		access = LogAccessUnknown
	}

	fields := []dbcore.HeaderField{kv("reason", e.reason), kv("log_access", access)}

	if e.openError != "" {
		fields = append(fields, kv("log_open_error", e.openError))
	}

	if path != "" {
		fields = append(fields, kv("log_path", path))
	}

	return fields
}

// unreadLogState says why the error log at path, where the settings give one, could not
// be read for reason, with openError how opening it failed, and what would let it be read.
func unreadLogState(reason, path, openError string) dbcore.LogState {
	state := dbcore.LogState{Path: path}

	switch reason {
	case logReasonSettingsUnread:
		state.Why = "the server's log settings could not be read"

	case logReasonStderr:
		state.Why = "MySQL writes its error log to stderr, not to a file (log_error = stderr)"
		state.Fix = "Set log_error to a file path and restart MySQL."

	case logReasonNoDatadir:
		state.Why = "log_error is a relative path, and the server did not give the data directory it is in"

	case logReasonUnreadable:
		switch openError {
		case logOpenNotFound:
			state.Why = path + " does not exist on this machine"
			state.Fix = "Run the agent on the database's machine to read the log."

		case logOpenPermissionDenied:
			state.Why = "the agent's account may not read " + path
			state.Fix = "Run the agent in the file's group: adm with Ubuntu's and Oracle's Debian packages, " +
				"mysql with Oracle's RPMs."

		default:
			state.Why = "the agent cannot open " + path
		}

	default:
		state.Why = "the error log could not be found"
	}

	return state
}

// errorLogTail reads the error log from one cycle to the next.
type errorLogTail struct {
	// path is the error log's path from the settings last read; empty where they give none.
	path string

	file       *os.File
	offset     int64
	firstBytes []byte

	// partialLine is the line read so far, without its line break: at most m3MaxLineBytes
	// and a carriage return, lineCut marking that the rest up to the line break was dropped.
	partialLine []byte
	lineCut     bool

	// skipRestOfLine marks a position inside a line whose start was never read: its rest,
	// up to the line break, is dropped.
	skipRestOfLine bool

	// inCrashReport marks a crash report whose end has not been read yet.
	inCrashReport bool
}

// logUnavailableError says why the log block read no log: its reason= and, beside
// unreadable, how opening the file failed.
type logUnavailableError struct {
	reason    string
	openError string
}

func (e *logUnavailableError) Error() string {
	if e.openError != "" {
		return "error log " + e.reason + ": " + e.openError
	}

	return "error log not read: " + e.reason
}

// logReadResult holds what one cycle's read of the log found and the lines it writes.
type logReadResult struct {
	from, to int64

	// rotated and fileTruncated say the read went on in a new file, or in the same file
	// from its start; previousTo is where the read of the file before ended.
	rotated       bool
	fileTruncated bool
	previousTo    int64

	// scanTruncated says the tail skipped to the file's end, skipped the bytes it passed over.
	scanTruncated bool
	skipped       int64

	// partial says a crash report or a line the block would write was dropped before its end.
	partial bool

	readErrors int

	// matched counts the entries matched, a crash report once; dropped the lines past
	// m3MaxLogLines; linesCut the lines written cut at m3MaxLineBytes.
	matched  int
	dropped  int
	linesCut int
	redacted int

	// lines are the lines written, values replaced.
	lines []string
}

// open finds the log at the path the settings give and opens it at its end where the tail
// has no file open, in every cycle until it opens. Its error, a *logUnavailableError, says
// why the log cannot be read.
func (t *errorLogTail) open(s errorLogSettings) error {
	if !s.read {
		return &logUnavailableError{reason: logReasonSettingsUnread}
	}

	path, reason := resolveErrorLog(s.logError, s.datadir)

	if path != t.path {
		t.close()
		t.path = path
	}

	if path == "" {
		return &logUnavailableError{reason: reason}
	}

	if t.file != nil {
		return nil
	}

	file, size, unavailable := openLogFile(path)
	if unavailable != nil {
		return unavailable
	}

	t.setFile(file, size)

	return nil
}

// setFile makes file the one the tail reads, from offset. A position inside a line drops
// that line's rest. A failed read of the first bytes keeps fewer, and the next read of the
// file counts the failure.
func (t *errorLogTail) setFile(file *os.File, offset int64) {
	t.file, t.offset = file, offset
	t.firstBytes, _ = readFirstBytes(t.file, offset)
	t.partialLine, t.lineCut, t.inCrashReport = t.partialLine[:0], false, false
	t.skipRestOfLine = !t.atLineStart()
}

// close closes the file the tail reads, if any.
func (t *errorLogTail) close() {
	if t.file != nil {
		t.file.Close()
		t.file = nil
	}
}

// read reads what was added to the log: the rest of the file the tail has open, and after
// a rotation the new file from its start. Where the new file cannot be opened, the block
// writes what was read from the old file and the tail closes it, so that the next cycle says
// why it cannot read the log rather than read a file the server no longer writes.
func (t *errorLogTail) read() *logReadResult {
	r := &logReadResult{from: t.offset}

	if t.replaced() {
		t.readFile(r)
		t.dropUnfinished(r, true)

		previousTo := t.offset
		t.close()

		next, err := os.Open(t.path)
		if err != nil {
			r.to = previousTo

			return r
		}

		r.rotated, r.previousTo, r.from = true, previousTo, 0
		t.setFile(next, 0)
	}

	t.readFile(r)
	r.to = t.offset

	return r
}

// replaced reports whether the file at the log's path is not the one the tail has open. A
// path that cannot be read keeps the open file, which the server may still write: MySQL
// renames a log and opens a new one only at FLUSH ERROR LOGS.
func (t *errorLogTail) replaced() bool {
	atPath, err := os.Stat(t.path)
	if err != nil {
		return false
	}

	opened, err := t.file.Stat()

	return err == nil && !os.SameFile(atPath, opened)
}

// readFile reads what was added to the open file, up to its size now: from its start where it
// was truncated, and none of it where more than MaxScanBytes arrived, which the tail
// skips.
func (t *errorLogTail) readFile(r *logReadResult) {
	info, err := t.file.Stat()
	if err != nil {
		t.closeAfterReadError(r)

		return
	}

	size := info.Size()

	first, err := readFirstBytes(t.file, size)
	if err != nil {
		t.closeAfterReadError(r)

		return
	}

	if size < t.offset || !bytes.HasPrefix(first, t.firstBytes) {
		t.dropUnfinished(r, false)

		r.fileTruncated, r.previousTo, r.from = true, t.offset, 0
		t.offset, t.firstBytes = 0, first
	} else if len(first) > len(t.firstBytes) {
		t.firstBytes = first
	}

	if size-t.offset > MaxScanBytes {
		t.dropUnfinished(r, false)

		r.scanTruncated = true
		r.skipped += size - t.offset
		t.offset = size
		t.skipRestOfLine = !t.atLineStart()

		return
	}

	chunk := make([]byte, min(size-t.offset, logReadChunk))

	for t.offset < size {
		n, err := t.file.ReadAt(chunk[:min(size-t.offset, logReadChunk)], t.offset)
		t.offset += int64(n)
		t.splitLines(r, chunk[:n])

		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.closeAfterReadError(r)
			}

			return
		}
	}
}

// closeAfterReadError counts a failed read of the open file and closes the file, so that
// the next cycle opens the file at the log's path again, at its end.
func (t *errorLogTail) closeAfterReadError(r *logReadResult) {
	r.readErrors++
	t.dropUnfinished(r, false)
	t.close()
}

// atLineStart reports whether the tail's position follows a line break or is the file's start.
func (t *errorLogTail) atLineStart() bool {
	if t.offset == 0 {
		return true
	}

	var before [1]byte

	n, _ := t.file.ReadAt(before[:], t.offset-1)

	return n == 1 && before[0] == '\n'
}

// dropUnfinished drops what the tail had not finished before a rotation, a truncation, a
// skip or a failed read: the line read so far, and a crash report whose end was not read.
// Either is partial_event=true where the block would have written it, a crash report only
// where the file's rest was not read: a rotation reads the old file to its end.
func (t *errorLogTail) dropUnfinished(r *logReadResult, readToEnd bool) {
	line := string(t.partialLine)
	reportLine := t.inCrashReport && line != "" && !hasLogPrefix(line)
	unfinishedLine := !t.skipRestOfLine && (startsEntryToWrite(line) || reportLine)

	if len(r.lines) < m3MaxLogLines && (unfinishedLine || (t.inCrashReport && !readToEnd)) {
		r.partial = true
	}

	t.partialLine, t.lineCut, t.skipRestOfLine, t.inCrashReport = t.partialLine[:0], false, false, false
}

// splitLines splits what a read returned into lines. A line is matched only once its line
// break has been read; what the read ended inside waits for the next read.
func (t *errorLogTail) splitLines(r *logReadResult, chunk []byte) {
	for len(chunk) > 0 {
		end := bytes.IndexByte(chunk, '\n')
		if end < 0 {
			t.appendToLine(chunk)

			return
		}

		t.appendToLine(chunk[:end])
		chunk = chunk[end+1:]

		t.finishLine(r)
	}
}

// appendToLine adds part of a line to the line read so far, keeping at most m3MaxLineBytes
// and one more byte for the carriage return a line may end with.
func (t *errorLogTail) appendToLine(part []byte) {
	if t.skipRestOfLine || t.lineCut {
		return
	}

	room := m3MaxLineBytes + 1 - len(t.partialLine)
	if len(part) > room {
		part, t.lineCut = part[:room], true
	}

	t.partialLine = append(t.partialLine, part...)
}

// finishLine matches the line read so far, now that its line break has been read.
func (t *errorLogTail) finishLine(r *logReadResult) {
	line, restDropped, skip := string(t.partialLine), t.lineCut, t.skipRestOfLine
	t.partialLine, t.lineCut, t.skipRestOfLine = t.partialLine[:0], false, false

	if skip {
		return
	}

	if !restDropped {
		line = strings.TrimSuffix(line, "\r")
	}

	t.matchLine(r, line, len(line) > m3MaxLineBytes)
}

// matchLine writes line if it belongs in the block: an [ERROR] entry, or a line of a crash
// report, from its first line up to the next line in the error log's time format.
func (t *errorLogTail) matchLine(r *logReadResult, line string, cut bool) {
	switch {
	case isCrashReportStart(line):
		t.inCrashReport = true
		r.matched++
		r.write(line, cut, redactCrashReportLine)

	case hasLogPrefix(line):
		t.inCrashReport = false

		if _, priority := entryCode(line); priority == "ERROR" {
			r.matched++
			r.write(line, cut, redactEntry)
		}

	case t.inCrashReport:
		r.write(line, cut, redactCrashReportLine)
	}
}

// startsEntryToWrite reports whether line, whole or its start, starts an entry the block
// writes.
func startsEntryToWrite(line string) bool {
	_, priority := entryCode(line)

	return priority == "ERROR" || isCrashReportStart(line)
}

// write adds a matched line to the block, up to m3MaxLogLines, its values replaced by
// redact. A line over m3MaxLineBytes is cut, then redacted, then marked, so that the mark
// is never replaced; a line the replacements made longer is cut again.
func (r *logReadResult) write(line string, cut bool, redact func(string) (string, int)) {
	if len(r.lines) == m3MaxLogLines {
		r.dropped++

		return
	}

	if cut {
		line = cutBytes(line, m3MaxLineBytes-len(lineCutMark))
	}

	text, n := redact(line)
	r.redacted += n

	if cut || len(text) > m3MaxLineBytes {
		text = cutBytes(text, m3MaxLineBytes-len(lineCutMark)) + lineCutMark
		r.linesCut++
	}

	r.lines = append(r.lines, text)
}

// cutBytes returns at most s's first n bytes, ending at a character's end.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}

	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}

	return s[:n]
}

// redactEntry replaces the values in an [ERROR] entry: an InnoDB record or tuple whole, and
// the rest by the rule for a server's message, a replica's trailing error code kept.
func redactEntry(line string) (string, int) {
	record, n := "", 0
	if at := innodbRecordStart.FindStringIndex(line); at != nil {
		line, record, n = line[:at[0]], redactedValue, 1
	}

	suffix := ""
	if at := errorCodeSuffix.FindStringIndex(line); at != nil {
		line, suffix = line[:at[0]], line[at[0]:]
	}

	text, m := redactServerMessage(line)

	return text + suffix + record, n + m
}

// redactCrashReportLine replaces the values in a line of a crash report: the statement as
// SQL, and any line the report is not known to write, whole.
func redactCrashReportLine(line string) (string, int) {
	if at := crashReportQuery.FindStringIndex(line); at != nil {
		statement, n := redactStatement(line[at[1]:])

		return line[:at[1]] + statement, n
	}

	if (isCrashReportStart(line) && strings.HasSuffix(line, " ;")) || knownCrashReportLine.MatchString(line) {
		return line, 0
	}

	return redactedValue, 1
}
