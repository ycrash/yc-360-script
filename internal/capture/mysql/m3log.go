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

// logFirstBytes is how many of the log's first bytes the tail keeps: a file truncated and
// grown back past the tail's position has other first bytes, which its size alone does
// not show.
const logFirstBytes = 64

// logReadChunk is the most bytes one read of the file asks for.
const logReadChunk = 1 << 20

// errorCodeSuffix matches the error code a replica's applier writes after the statement
// it quotes, which is kept out of the statement's redaction.
var errorCodeSuffix = regexp.MustCompile(`, Error_code: MY-\d+$`)

// errorLogSettings are the variables that give the error log's path, as my_metadata_server
// last read them in the process.
type errorLogSettings struct {
	logError string
	datadir  string
	read     bool
}

// set records the variables a cycle read.
func (s *errorLogSettings) set(logError, datadir string) {
	s.logError, s.datadir, s.read = logError, datadir, true
}

// m3LogBlock is the sample's log_error_lines block: the error log's new [ERROR] entries
// and crash reports, each line written in the cycle that reads it. Its tail lasts as long
// as the process: it opens the log at its end, keeps its position from cycle to cycle and
// run to run, follows a rotation, and reads on in a cycle without a connection, in the
// file the variables last read give.
type m3LogBlock struct {
	settings *errorLogSettings
	tail     errorLogTail
}

// Info implements dbcore.SampleBlock. The block sends no statement, so it is neither a
// read of the database nor one left unread.
func (*m3LogBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: m3LogSource, Format: dbcore.FormatText}
}

// Read reads what the log gained since the cycle before. The block is written in every
// cycle: with the lines, or with why the log cannot be read. It runs no statement, so its
// times are empty.
func (b *m3LogBlock) Read(_ context.Context, _ MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	reason, openError := b.tail.openLog(*b.settings)
	if reason != "" {
		return dbcore.SampleHeader{Status: dbcore.StatusOK, Fields: b.reasonFields(reason, openError)}, nil
	}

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
func (b *m3LogBlock) readFields(r *errorLogRead, size int) []dbcore.HeaderField {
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
func (b *m3LogBlock) reasonFields(reason, openError string) []dbcore.HeaderField {
	access := LogAccessNone
	if reason == logReasonSettingsUnread {
		access = LogAccessUnknown
	}

	fields := []dbcore.HeaderField{kv("reason", reason), kv("log_access", access)}

	if openError != "" {
		fields = append(fields, kv("log_open_error", openError))
	}

	if b.tail.path != "" {
		fields = append(fields, kv("log_path", b.tail.path))
	}

	return append(fields, kv("bytes", "0"))
}

// errorLogTail reads the error log from one cycle to the next.
type errorLogTail struct {
	// path is the error log's path from the settings last read; empty where they give none.
	path string

	file       *os.File
	offset     int64
	firstBytes []byte

	// partialLine is the line read so far, without its line break: at most m3MaxLineBytes,
	// lineCut marking that the rest up to the line break was dropped.
	partialLine []byte
	lineCut     bool

	// skipRestOfLine marks a position inside a line whose start was never read: its rest,
	// up to the line break, is dropped.
	skipRestOfLine bool

	// inCrashReport marks a crash report whose end has not been read yet.
	inCrashReport bool
}

// errorLogRead is what one cycle read of the log.
type errorLogRead struct {
	from, to int64

	// rotated and fileTruncated say the read went on in a new file, or in the same file
	// from its start; previousTo is where the read of the file before ended.
	rotated       bool
	fileTruncated bool
	previousTo    int64

	// scanTruncated says the tail skipped skipped bytes to the file's end.
	scanTruncated bool
	skipped       int64

	// partial says a crash report or a line the block writes was dropped before its end.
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

// openLog finds the log at the path the settings give and opens it at its end where the
// tail has no file open, in every cycle until it opens. It returns why the log cannot be
// read, and beside unreadable how the open failed; both empty where the log is open.
func (t *errorLogTail) openLog(s errorLogSettings) (reason, openError string) {
	if !s.read {
		return logReasonSettingsUnread, ""
	}

	path, reason := resolveErrorLog(s.logError, s.datadir)

	if path != t.path {
		t.close()
		t.path = path
	}

	if path == "" {
		return reason, ""
	}

	if t.file != nil {
		return "", ""
	}

	file, err := os.Open(path)
	if err != nil {
		return logReasonUnreadable, openErrorClass(err)
	}

	info, err := file.Stat()
	if err != nil {
		file.Close()

		return logReasonUnreadable, openErrorClass(err)
	}

	t.setFile(file, info.Size())

	return "", ""
}

// setFile makes file the one the tail reads, from offset. A position inside a line drops
// that line's rest.
func (t *errorLogTail) setFile(file *os.File, offset int64) {
	t.file, t.offset = file, offset
	t.firstBytes = t.readFirstBytes(offset)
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

// read reads what the log gained: the rest of the file the tail holds, and after a
// rotation the new file from its start. Where the new file cannot be opened, the block
// writes the old file's read and the tail closes it, so that the next cycle says why it
// cannot read the log rather than read a file the server no longer writes.
func (t *errorLogTail) read() *errorLogRead {
	r := &errorLogRead{from: t.offset}

	if t.replaced() {
		t.readFile(r)
		t.dropUnfinished(r)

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

// replaced reports whether the file at the log's path is not the one the tail holds. A path that cannot be read leaves the held file, which the server may still
// write: MySQL renames a log and opens a new one only at FLUSH ERROR LOGS.
func (t *errorLogTail) replaced() bool {
	current, err := os.Stat(t.path)
	if err != nil {
		return false
	}

	held, err := t.file.Stat()

	return err == nil && !os.SameFile(current, held)
}

// readFile reads what the held file gained, up to its size now: from its start where it
// was truncated, and none of it where more than MaxScanBytes arrived, which the tail
// skips.
func (t *errorLogTail) readFile(r *errorLogRead) {
	info, err := t.file.Stat()
	if err != nil {
		r.readErrors++

		return
	}

	size := info.Size()

	if first := t.readFirstBytes(size); size < t.offset || !bytes.HasPrefix(first, t.firstBytes) {
		t.dropUnfinished(r)

		r.fileTruncated, r.previousTo, r.from = true, t.offset, 0
		t.offset, t.firstBytes = 0, first
	} else if len(first) > len(t.firstBytes) {
		t.firstBytes = first
	}

	if size-t.offset > MaxScanBytes {
		t.dropUnfinished(r)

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
				r.readErrors++
			}

			return
		}
	}
}

// readFirstBytes returns the file's first bytes, at most logFirstBytes and none past size.
func (t *errorLogTail) readFirstBytes(size int64) []byte {
	first := make([]byte, min(size, logFirstBytes))

	n, _ := t.file.ReadAt(first, 0)

	return first[:n]
}

// atLineStart reports whether the tail's position follows a line break or opens the file.
func (t *errorLogTail) atLineStart() bool {
	if t.offset == 0 {
		return true
	}

	var before [1]byte

	n, _ := t.file.ReadAt(before[:], t.offset-1)

	return n == 1 && before[0] == '\n'
}

// dropUnfinished drops what the tail had not finished before a rotation, a truncation or
// a skip: the line read so far, and a crash report whose end was not read. Either is
// partial_event=true where it would have been written.
func (t *errorLogTail) dropUnfinished(r *errorLogRead) {
	if t.inCrashReport || (!t.skipRestOfLine && opensEntryToWrite(string(t.partialLine))) {
		r.partial = true
	}

	t.partialLine, t.lineCut, t.skipRestOfLine, t.inCrashReport = t.partialLine[:0], false, false, false
}

// splitLines splits what a read returned into lines. A line is matched only once its line
// break has been read; what the read ended inside waits for the next read.
func (t *errorLogTail) splitLines(r *errorLogRead, chunk []byte) {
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

// appendToLine adds part of a line to the line read so far, keeping at most m3MaxLineBytes.
func (t *errorLogTail) appendToLine(part []byte) {
	if t.skipRestOfLine || t.lineCut {
		return
	}

	room := m3MaxLineBytes - len(t.partialLine)
	if len(part) > room {
		part, t.lineCut = part[:room], true
	}

	t.partialLine = append(t.partialLine, part...)
}

// finishLine passes on the line read so far, its line break just read.
func (t *errorLogTail) finishLine(r *errorLogRead) {
	line, cut, skip := string(t.partialLine), t.lineCut, t.skipRestOfLine
	t.partialLine, t.lineCut, t.skipRestOfLine = t.partialLine[:0], false, false

	if skip {
		return
	}

	if !cut {
		line = strings.TrimSuffix(line, "\r")
	}

	t.matchLine(r, line, cut)
}

// matchLine writes line where the block takes it: an [ERROR] entry, or a line of a crash
// report, from its first line up to the next line in the error log's time form.
func (t *errorLogTail) matchLine(r *errorLogRead, line string, cut bool) {
	switch {
	case isCrashReportStart(line):
		t.inCrashReport = true
		r.matched++

	case hasLogPrefix(line):
		t.inCrashReport = false

		if _, priority := entryCode(line); priority != "ERROR" {
			return
		}

		r.matched++

	case !t.inCrashReport:
		return
	}

	r.write(line, cut)
}

// opensEntryToWrite reports whether line, whole or its start, opens an entry the block
// writes.
func opensEntryToWrite(line string) bool {
	_, priority := entryCode(line)

	return priority == "ERROR" || isCrashReportStart(line)
}

// write adds a matched line to the block, up to m3MaxLogLines. A line cut at m3MaxLineBytes
// is cut, then redacted, then marked, so that no replacement takes the mark.
func (r *errorLogRead) write(line string, cut bool) {
	if len(r.lines) == m3MaxLogLines {
		r.dropped++

		return
	}

	if cut {
		line = cutBytes(line, m3MaxLineBytes-len(lineCutMark))
		r.linesCut++
	}

	text, n := redactLogLine(line)
	r.redacted += n

	if cut {
		text += lineCutMark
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

// redactLogLine replaces the values in a line the block writes: a crash report's statement as SQL,
// and any other line by the rule for a server's message, a replica's trailing error code
// kept.
func redactLogLine(line string) (string, int) {
	if at := crashReportQuery.FindStringIndex(line); at != nil {
		statement, n := redactStatement(line[at[1]:])

		return line[:at[1]] + statement, n
	}

	suffix := ""
	if at := errorCodeSuffix.FindStringIndex(line); at != nil {
		line, suffix = line[:at[0]], line[at[0]:]
	}

	text, n := redactServerMessage(line)

	return text + suffix, n
}
