package mysql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"yc-agent/internal/capture/dbcore"
)

const (
	// historyBeforeIncident is how long before the incident my_log_history.txt begins.
	historyBeforeIncident = 15 * time.Minute

	// maxHistoryEntries and maxHistoryBytes cap what the history keeps, the latest first.
	maxHistoryEntries = 10_000
	maxHistoryBytes   = 16 << 20

	// maxHistoryScan bounds how much of the log the history reads back through.
	maxHistoryScan = 256 << 20

	// historyChunk is how much of the log the history reads at a time.
	historyChunk = 1 << 20

	// maxHistoryEntryBytes: an entry longer than this is truncated, as the log block truncates a line.
	maxHistoryEntryBytes = m3MaxLineBytes

	// lineFirstBytes is how much of a line the history keeps to tell what the line starts.
	lineFirstBytes = 256

	// earlierLogSuffix names the file a rotation renamed the log to, the only earlier file read.
	earlierLogSuffix = ".1"
)

// Why the history did not reach window_start, as window_start_reached_reason= says.
const (
	notReachedNoEarlierFile         = "no_earlier_file"
	notReachedEarlierFileCompressed = "earlier_file_compressed"
	notReachedEarlierFileUnreadable = "earlier_file_unreadable"
	notReachedFileLimit             = "file_limit"
	notReachedScanLimit             = "scan_limit"
	notReachedReadError             = "read_error"
)

var (
	// monitorReportHeader is the line an InnoDB monitor report opens with, after a separator.
	monitorReportHeader = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} \S+ INNODB MONITOR OUTPUT\s*$`)

	// monitorReportSeparator is the line of equals signs before a monitor report's header
	// and after its end.
	monitorReportSeparator = regexp.MustCompile(`^=+\s*$`)

	// compressedFileSignatures are the first bytes of a gzip, bzip2, xz or zstd file.
	compressedFileSignatures = [][]byte{{0x1f, 0x8b}, []byte("BZh"), {0xfd, '7', 'z', 'X', 'Z', 0}, {0x28, 0xb5, 0x2f, 0xfd}}
)

const monitorReportEnd = "END OF INNODB MONITOR OUTPUT"

// mariaDBEntry matches the start of a MariaDB entry, whose local time without a zone the
// history cannot place: such an entry's lines are each replaced.
var mariaDBEntry = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} +\d{1,2}:\d{2}:\d{2} \d+ \[`)

// knownUntimedLine matches the lines with no time MySQL 8.0, 8.4 and 9.7 write outside a
// report that hold no value: after a page dump, an assertion's advice, and a container's
// refused memory policy. Any other such line is replaced whole.
var knownUntimedLine = regexp.MustCompile(`^(?:` + strings.Join([]string{
	`InnoDB: End of page dump`,
	`InnoDB: Page may be an index page where index id is \d+`,
	`InnoDB: We intentionally generate a memory trap\.`,
	`InnoDB: Submit a detailed bug report to https?://bugs\.mysql\.com\.`,
	`InnoDB: If you get repeated assertion failures or crashes, even`,
	`InnoDB: immediately after the mysqld startup, there may be`,
	`InnoDB: corruption in the InnoDB tablespace\. Please refer to`,
	`InnoDB: https?://dev\.mysql\.com/doc/refman/\d+\.\d+/en/forcing-innodb-recovery\.html`,
	`InnoDB: about forcing recovery\.`,
	`mbind: Operation not permitted`,
}, "|") + `)$`)

// savedCrashReportNote is the entry a restarted server writes after the report its crash left.
const savedCrashReportNote = "A backtrace was processed and added to the main error-log in the appropriate format."

// LogHistory writes my_log_history.txt: every entry the server logged from 15 minutes
// before the incident to where the deadlock tail begins, one block per file, oldest first.
type LogHistory struct {
	incident time.Time

	// start is the file the history read and the offset it read to, where the deadlock tail
	// begins. Sample writes it and the tail's first sample uses it, both on the normal
	// connection's timeline.
	start *logStart

	// m3Settings are the error log's settings the M3 cycles last read, used only where the
	// connection was refused.
	m3Settings errorLogSettings

	// The limits; tests lower them.
	maxEntries int
	maxBytes   int
	maxScan    int64
	chunk      int64

	// summary is what Sample kept, for the console.
	summary dbcore.HistorySummary
}

// LogHistorySummary is what the log history among collectors kept, for the console; zero
// where there is none.
func LogHistorySummary(collectors []Collector) dbcore.HistorySummary {
	for _, collector := range collectors {
		if history, ok := collector.(*LogHistory); ok {
			return history.summary
		}
	}

	return dbcore.HistorySummary{}
}

// logStart is where the deadlock tail begins: the log file the history read, still open,
// its path, and the offset the history read to.
type logStart struct {
	file       *os.File
	path       string
	offset     int64
	firstBytes []byte
}

func newLogHistory(incident time.Time) *LogHistory {
	return &LogHistory{
		incident:   incident,
		start:      &logStart{},
		maxEntries: maxHistoryEntries,
		maxBytes:   maxHistoryBytes,
		maxScan:    maxHistoryScan,
		chunk:      historyChunk,
	}
}

// WithLogHistory returns collectors with my_log_history.txt's collector for incident
// before the deadlock tail, which reads on from where the history ends.
func WithLogHistory(collectors []Collector, incident time.Time) []Collector {
	history := newLogHistory(incident)
	at := len(collectors)

	for i, collector := range collectors {
		if tail, ok := collector.(*Deadlocks); ok {
			tail.start = history.start
			at = min(at, i)
		}
	}

	return slices.Insert(slices.Clone(collectors), at, Collector(history))
}

func (*LogHistory) Artifact() Artifact {
	return Artifact{
		Name:     "my_log_history",
		FileName: "my_log_history.txt",
		Scope:    "cluster",
		Schedule: dbcore.Once(),
		Format:   dbcore.FormatText,

		// The deadlock tail's connection: the tail reads on from where the history ends,
		// so the history must read first, on its timeline.
		Connection: ConnectionNormal,
	}
}

// SetLastKnown gives the history the error log's settings the M3 cycles last read.
func (h *LogHistory) SetLastKnown(k LastKnown) { h.m3Settings = k.logSettings }

// SamplesWithoutConnection implements dbcore.ConnectionOptional, as the deadlock tail does.
func (h *LogHistory) SamplesWithoutConnection() bool {
	path, _ := resolveErrorLog(h.m3Settings.logError, h.m3Settings.datadir)

	return h.m3Settings.read && path != ""
}

// historyWindow is the span the history covers: from start to end, when it read the log's end.
type historyWindow struct {
	start, end time.Time
}

func (w historyWindow) fields() []dbcore.HeaderField {
	return []dbcore.HeaderField{
		kv("window_start", w.start.UTC().Format(dbcore.TimestampLayout)),
		kv("window_end", w.end.UTC().Format(dbcore.TimestampLayout)),
	}
}

func (h *LogHistory) Sample(ctx context.Context, q Querier, w io.Writer, s SampleContext) error {
	settings := h.m3Settings
	if q != nil {
		settings = readLogSettings(ctx, q, s)
	}

	window := historyWindow{start: h.incident.Add(-historyBeforeIncident)}

	path, file, size, unavailable := openErrorLog(settings)

	// Read after the open, which read the log's size.
	window.end = s.Now()

	if unavailable != nil {
		return h.writeReason(w, s, window, path, unavailable)
	}

	r := h.newReader(window)

	// The first bytes as the history read them, so the tail finds a truncation after it.
	first, _ := readFirstBytes(file, size)

	current := r.scanFile(file, path, size)
	*h.start = logStart{file: file, path: path, offset: current.scan.end, firstBytes: first}

	files := []*historyFile{current}

	if !current.scan.reached && current.notReachedReason == "" {
		earlier, reason := r.earlierFile(current)
		if earlier != nil {
			defer earlier.file.Close()

			files = []*historyFile{earlier, current}
		} else {
			current.notReachedReason = reason
		}
	}

	r.collect(files)

	h.summary = dbcore.HistorySummary{Before: historyBeforeIncident, NotReached: notReachedText(files[0].notReachedReason)}

	for _, f := range files {
		h.summary.Kept += len(f.written)
		h.summary.Dropped += f.dropped

		if err := h.writeBlock(w, s, window, f); err != nil {
			return err
		}
	}

	return nil
}

// notReachedText says why the history does not reach its window's start, for reason;
// empty where it does.
func notReachedText(reason string) string {
	switch reason {
	case "":
		return ""
	case notReachedNoEarlierFile:
		return "the log has no earlier file"
	case notReachedEarlierFileCompressed:
		return "the earlier file is compressed"
	case notReachedEarlierFileUnreadable:
		return "the earlier file cannot be opened"
	case notReachedFileLimit:
		return "it reads one earlier file at most"
	case notReachedScanLimit:
		return fmt.Sprintf("it reads back at most %d MB", maxHistoryScan>>20)
	case notReachedReadError:
		return "a read of the log failed"
	}

	return reason
}

// newReader returns a reader of the log for window, under the history's limits.
func (h *LogHistory) newReader(window historyWindow) *historyReader {
	return &historyReader{
		window:        window,
		scanBytesLeft: h.maxScan,
		entriesLeft:   h.maxEntries,
		bytesLeft:     h.maxBytes,
		chunk:         h.chunk,
	}
}

// readLogSettings reads the variables that name the error log; unread where the read fails.
func readLogSettings(ctx context.Context, q Querier, s SampleContext) errorLogSettings {
	var settings errorLogSettings

	res, err := read(ctx, q, s, block{query: showGlobal("VARIABLES", "log_error", "datadir")})
	if err != nil {
		return settings
	}

	values := map[string]string{}
	for _, row := range res.rows {
		values[strings.ToLower(row[0])] = row[1]
	}

	settings.set(values["log_error"], values["datadir"], "")

	return settings
}

// openErrorLog opens the log the settings name and returns its path and size, or why it
// cannot be read.
func openErrorLog(s errorLogSettings) (path string, file *os.File, size int64, unavailable *logUnavailableError) {
	if !s.read {
		return "", nil, 0, &logUnavailableError{reason: logReasonSettingsUnread}
	}

	path, reason := resolveErrorLog(s.logError, s.datadir)
	if path == "" {
		return "", nil, 0, &logUnavailableError{reason: reason}
	}

	file, size, unavailable = openLogFile(path)

	return path, file, size, unavailable
}

// openLogFile opens the file at path and returns its size, or why it cannot be read.
func openLogFile(path string) (file *os.File, size int64, unavailable *logUnavailableError) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, &logUnavailableError{reason: logReasonUnreadable, openError: openErrorClass(err)}
	}

	info, err := file.Stat()
	if err != nil {
		file.Close()

		return nil, 0, &logUnavailableError{reason: logReasonUnreadable, openError: openErrorClass(err)}
	}

	return file, info.Size(), nil
}

// historyReader reads the log for the history, and holds what it may still read and keep.
type historyReader struct {
	window historyWindow

	// scanBytesLeft is how many bytes the backward scans may still read; entriesLeft and
	// bytesLeft how much the history may still keep.
	scanBytesLeft int64
	entriesLeft   int
	bytesLeft     int

	chunk int64
}

// historyFile is one file the history read: where the window's entries are, the entries
// found there, and what the block says of them.
type historyFile struct {
	file *os.File
	path string
	scan fileScan

	// entries are the window's entries; the latest the caps allow are kept.
	entries []historyEntry

	// notReachedReason is why no entry older than window_start was found, on the oldest block.
	notReachedReason string

	monitorReports int
	dropped        int
	readErrors     int

	// olderEntries counts the entries found before those kept in entries, more than the
	// history may keep.
	olderEntries int

	written       [][]byte
	redacted      int
	truncated     int
	linesReplaced int
}

// scanFile scans the file back from size for the window's start, and reads its entries.
func (r *historyReader) scanFile(file *os.File, path string, size int64) *historyFile {
	f := &historyFile{file: file, path: path, scan: r.scanBackward(file, size)}

	switch {
	case f.scan.readErr:
		f.notReachedReason, f.readErrors = notReachedReadError, 1

	case f.scan.scanLimited:
		f.notReachedReason = notReachedScanLimit
	}

	r.readEntries(f)

	return f
}

// earlierFile opens the file a rotation renamed the current log to and reads its window, or
// returns why it cannot. A rotation since the current log was opened can have renamed that
// same file, whose entries are then not read twice.
func (r *historyReader) earlierFile(current *historyFile) (earlier *historyFile, notReachedReason string) {
	path := current.path + earlierLogSuffix

	file, size, unavailable := openLogFile(path)
	if unavailable != nil {
		if unavailable.openError == logOpenNotFound {
			return nil, notReachedNoEarlierFile
		}

		return nil, notReachedEarlierFileUnreadable
	}

	if sameFile(file, current.file) {
		file.Close()

		return nil, notReachedNoEarlierFile
	}

	first, err := readFirstBytes(file, size)
	if err != nil {
		file.Close()

		return nil, notReachedEarlierFileUnreadable
	}

	if isCompressed(first) {
		file.Close()

		return nil, notReachedEarlierFileCompressed
	}

	earlier = r.scanFile(file, path, size)
	if !earlier.scan.reached && earlier.notReachedReason == "" {
		earlier.notReachedReason = notReachedFileLimit
	}

	return earlier, ""
}

// sameFile reports whether a and b are open on the same file.
func sameFile(a, b *os.File) bool {
	ai, err := a.Stat()
	if err != nil {
		return false
	}

	bi, err := b.Stat()

	return err == nil && os.SameFile(ai, bi)
}

// isCompressed reports whether a file's first bytes are a compressed file's.
func isCompressed(first []byte) bool {
	for _, signature := range compressedFileSignatures {
		if bytes.HasPrefix(first, signature) {
			return true
		}
	}

	return false
}

// fileScan is what the backward scan found in one file.
type fileScan struct {
	// start is where the window's entries begin; end follows the last line break, so that a
	// line the server is still writing is the deadlock tail's.
	start, end int64

	// reached says an entry older than window_start was found. Otherwise the scan ended at
	// the file's start, or at the scan limit (skipped is how many bytes before it went
	// unread), or at a failed read.
	reached     bool
	scanLimited bool
	readErr     bool
	skipped     int64
}

// scanBackward reads file back from size, a line at a time, until a timed entry older than
// window_start. The window begins at the first entry after that one's lines; with none, at
// the file's start or at the earliest entry the scan read.
func (r *historyReader) scanBackward(file io.ReaderAt, size int64) fileScan {
	scan := fileScan{end: -1}
	entryStart := int64(-1)
	pos := size

	// first is the first bytes of the text from pos to the next line break read.
	var first []byte

	// line checks the line at offset whose first bytes are lineStart, and reports whether
	// it ends the scan.
	line := func(offset int64, lineStart []byte) bool {
		if t, ok := entryTime(lineStart); ok && t.Before(r.window.start) {
			scan.reached = true

			return true
		}

		if opensEntry(lineStart) {
			entryStart = offset
		}

		return false
	}

	buf := make([]byte, r.chunk)

	for pos > 0 && !scan.reached {
		if r.scanBytesLeft <= 0 {
			scan.scanLimited, scan.skipped = true, pos

			break
		}

		n := min(r.chunk, pos, r.scanBytesLeft)
		chunk := buf[:n]

		if _, err := file.ReadAt(chunk, pos-n); err != nil && !errors.Is(err, io.EOF) {
			scan.readErr, scan.skipped = true, pos

			break
		}

		r.scanBytesLeft -= n
		pos -= n

		end := len(chunk)

		for {
			i := bytes.LastIndexByte(chunk[:end], '\n')
			if i < 0 {
				first = firstBytesOf(chunk[:end], first)

				break
			}

			if scan.end < 0 {
				scan.end = pos + int64(i) + 1
			} else if line(pos+int64(i)+1, firstBytesOf(chunk[i+1:end], first)) {
				break
			}

			first, end = nil, i
		}
	}

	if scan.end < 0 {
		scan.end = 0
	}

	// The file's first line, read whole.
	if pos == 0 && !scan.reached && !scan.scanLimited && !scan.readErr {
		line(0, first)
	}

	switch {
	case !scan.reached && !scan.scanLimited && !scan.readErr:
		scan.start = 0

	case entryStart >= 0:
		scan.start = entryStart

	default:
		scan.start = scan.end
	}

	return scan
}

// firstBytesOf returns the first lineFirstBytes of part followed by rest.
func firstBytesOf(part, rest []byte) []byte {
	if len(part) >= lineFirstBytes {
		return slices.Clone(part[:lineFirstBytes])
	}

	first := append(slices.Clone(part), rest...)

	return first[:min(len(first), lineFirstBytes)]
}

// entryTime returns the time of an entry the line opens: an entry with the log's prefix, or
// a crash report's first line in its dated form.
func entryTime(line []byte) (time.Time, bool) {
	m := logPrefix.Find(line)
	if m == nil {
		return time.Time{}, false
	}

	t, err := time.Parse(time.RFC3339Nano, string(bytes.TrimSuffix(m, []byte(" "))))

	return t, err == nil
}

// opensEntry reports whether a line starts an entry of its own: a timed entry, or a crash
// report, whose first line has no date up to 8.0.30. Any other line belongs to the entry
// before it.
func opensEntry(line []byte) bool {
	return logPrefix.Match(line) || crashReportStart.Match(line)
}

// entryKind is how an entry's lines are written.
type entryKind int

const (
	// entryMessage is a timed entry: its line redacted, any line after it replaced.
	entryMessage entryKind = iota

	// entryDeadlock is a deadlock report, written as my_deadlocks.txt writes one.
	entryDeadlock

	// entryCrash is a crash report, its lines written as the log block writes them.
	entryCrash

	// entryUnreadable is an entry the history cannot read, each of its lines replaced: one
	// whose start it did not read, or a MariaDB entry.
	entryUnreadable
)

// historyEntry is one entry of the window: its kind and where it is in the file.
type historyEntry struct {
	kind     entryKind
	from, to int64
}

// readEntries reads the file's window forward and splits it into entries.
func (r *historyReader) readEntries(f *historyFile) {
	splitter := entrySplitter{file: f, keep: r.entriesLeft}

	f.readErrors += forEachLine(f.file, f.scan.start, f.scan.end, r.chunk, splitter.line)
	splitter.finish(f.scan.end)
}

// entrySplitter splits a file's lines into entries. A monitor report is left out and counted.
type entrySplitter struct {
	file *historyFile
	open *historyEntry

	// keep is how many of the latest entries the file holds at most twice over; older ones
	// are only counted.
	keep int

	// separator is a line of equals signs, held until the next line says whether it opens a
	// monitor report.
	separator *logLine

	// inMonitor marks a monitor report whose end has not been read; afterMonitor the line
	// after its end, a separator that is the report's own.
	inMonitor    bool
	afterMonitor bool
}

func (s *entrySplitter) line(l logLine) {
	text := string(l.firstBytes)

	switch {
	case s.inMonitor && opensEntry(l.firstBytes):
		// A report the server stopped writing, as a crash does, or another thread's entry:
		// what follows is read as entries, a line with no time replaced.
		s.inMonitor = false

	case s.inMonitor:
		if strings.HasPrefix(text, monitorReportEnd) {
			s.inMonitor, s.afterMonitor = false, true
		}

		return

	case s.afterMonitor:
		s.afterMonitor = false

		if monitorReportSeparator.MatchString(text) {
			return
		}
	}

	if s.separator != nil {
		separator := *s.separator
		s.separator = nil

		if monitorReportHeader.MatchString(text) {
			s.end(separator.from)
			s.inMonitor = true
			s.file.monitorReports++

			return
		}

		s.add(separator)
	}

	if monitorReportSeparator.MatchString(text) {
		s.separator = &l

		return
	}

	s.add(l)
}

// add adds a line to the open entry, or opens the entry the line starts.
func (s *entrySplitter) add(l logLine) {
	text := string(l.firstBytes)
	code, _ := entryCode(text)
	timed := hasLogPrefix(text)

	switch {
	case isCrashReportStart(text):
		s.begin(entryCrash, l.from)

	case timed && s.openIs(entryDeadlock) && code == codeDeadlockSection:

	case timed && code == codeDeadlockDetected:
		s.begin(entryDeadlock, l.from)

	case timed:
		s.begin(entryMessage, l.from)

	case s.openIs(entryDeadlock) && isCrashReportQuery(text), mariaDBEntry.MatchString(text):
		s.begin(entryUnreadable, l.from)

	case startsDeadlockDump(text) && !s.openIs(entryDeadlock) && !s.openIs(entryCrash):
		s.begin(entryDeadlock, l.from)

	case s.open == nil && text != "":
		s.begin(entryUnreadable, l.from)
	}
}

func (s *entrySplitter) openIs(kind entryKind) bool { return s.open != nil && s.open.kind == kind }

// begin ends the open entry at at and opens one of kind there.
func (s *entrySplitter) begin(kind entryKind, at int64) {
	s.end(at)
	s.open = &historyEntry{kind: kind, from: at}
}

// end ends the open entry at at.
func (s *entrySplitter) end(at int64) {
	if s.open != nil {
		s.open.to = at
		s.file.entries = append(s.file.entries, *s.open)
		s.open = nil

		if s.keep > 0 && len(s.file.entries) >= 2*s.keep {
			older := len(s.file.entries) - s.keep
			s.file.olderEntries += older
			s.file.entries = slices.Delete(s.file.entries, 0, older)
		}
	}
}

// finish adds a separator still held and ends the open entry at the window's end.
func (s *entrySplitter) finish(at int64) {
	if s.separator != nil {
		s.add(*s.separator)
		s.separator = nil
	}

	s.end(at)
}

// startsDeadlockDump reports whether line opens the dump of a deadlock logged below
// verbosity 3, which has no note before it.
func startsDeadlockDump(line string) bool {
	return strings.HasPrefix(line, "TRANSACTION ") && strings.Contains(line, ", ACTIVE")
}

// logLine is a line the forward read found: where it starts and its first bytes.
type logLine struct {
	from       int64
	firstBytes []byte
}

// forEachLine calls fn with each line of file between the offsets from and to, both just
// after a line break, and returns how many reads failed: a failed read ends the lines.
func forEachLine(file io.ReaderAt, from, to, chunkSize int64, fn func(logLine)) int {
	buf := make([]byte, chunkSize)
	lineFrom := from

	var first []byte

	for pos := from; pos < to; {
		chunk := buf[:min(chunkSize, to-pos)]

		n, err := file.ReadAt(chunk, pos)
		chunk = chunk[:n]

		for len(chunk) > 0 {
			i := bytes.IndexByte(chunk, '\n')
			if i < 0 {
				if len(first) < lineFirstBytes {
					first = append(first, chunk[:min(len(chunk), lineFirstBytes-len(first))]...)
				}

				pos += int64(len(chunk))

				break
			}

			if len(first) < lineFirstBytes {
				first = append(first, chunk[:min(i, lineFirstBytes-len(first))]...)
			}

			fn(logLine{from: lineFrom, firstBytes: bytes.TrimSuffix(first, []byte("\r"))})

			pos += int64(i) + 1
			lineFrom, first, chunk = pos, nil, chunk[i+1:]
		}

		if err != nil && !errors.Is(err, io.EOF) {
			return 1
		}

		if n == 0 {
			return 0
		}
	}

	return 0
}

// collect keeps the latest entries of files, oldest file first, that the caps allow, each
// written as its kind says. Once one does not fit, no older one is kept.
func (r *historyReader) collect(files []*historyFile) {
	full := false

	for i := len(files) - 1; i >= 0; i-- {
		f := files[i]
		f.dropped += f.olderEntries

		for k := len(f.entries) - 1; k >= 0; k-- {
			if full || r.entriesLeft == 0 {
				f.dropped += k + 1
				full = true

				break
			}

			text, redaction := r.redactedEntry(f, f.entries[k])
			if len(text) > r.bytesLeft {
				f.dropped += k + 1
				full = true

				break
			}

			f.written = append(f.written, text)
			f.redacted += redaction.redacted
			f.linesReplaced += redaction.linesReplaced
			r.entriesLeft--
			r.bytesLeft -= len(text)

			if redaction.truncated {
				f.truncated++
			}

			if redaction.readErr {
				f.readErrors++
			}
		}

		slices.Reverse(f.written)

		// The entries before those kept in the file did not fit; none older is kept.
		if f.olderEntries > 0 {
			full = true
		}
	}
}

// entryRedaction is what redacting one entry did.
type entryRedaction struct {
	redacted      int
	linesReplaced int
	truncated     bool
	readErr       bool
}

// redactedEntry reads an entry, at most maxHistoryEntryBytes of it, and returns its lines with
// their values replaced, each followed by a line break.
func (r *historyReader) redactedEntry(f *historyFile, e historyEntry) ([]byte, entryRedaction) {
	var redaction entryRedaction

	size := e.to - e.from
	truncated := size > maxHistoryEntryBytes

	data := make([]byte, min(size, maxHistoryEntryBytes))

	n, err := f.file.ReadAt(data, e.from)
	if err != nil && !errors.Is(err, io.EOF) {
		redaction.readErr = true
	}

	lines := strings.Split(strings.TrimSuffix(string(data[:n]), "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}

	// A deadlock report's line the truncation ended inside is left out: its rules read whole lines.
	if truncated && e.kind == entryDeadlock && len(lines) > 1 {
		lines = lines[:len(lines)-1]
	}

	var text string

	switch e.kind {
	case entryDeadlock:
		text, redaction.redacted = redactMonitorText(strings.Join(lines, "\n"))

	default:
		out := make([]string, len(lines))

		for i, line := range lines {
			text, n, replacedWhole := redactedLine(e.kind, i, line)
			out[i] = text
			redaction.redacted += n

			if replacedWhole {
				redaction.linesReplaced++
			}
		}

		text = strings.Join(out, "\n")
	}

	if truncated || len(text) > maxHistoryEntryBytes {
		text = cutBytes(text, maxHistoryEntryBytes-len(lineCutMark)) + lineCutMark
		redaction.truncated = true
	}

	return []byte(text + "\n"), redaction
}

// redactedLine returns the i-th line of an entry of kind with its values replaced, how
// many replacements it made, and whether it was a line with no time outside a report,
// replaced whole. An empty line, or one known to hold no value, is kept.
func redactedLine(kind entryKind, i int, line string) (text string, redactions int, replacedWhole bool) {
	switch {
	case kind == entryCrash:
		text, n := redactCrashReportLine(line)

		return text, n, false

	case kind == entryMessage && i == 0:
		text, n := redactHistoryMessage(line)

		return text, n, false

	case line == "" || knownUntimedLine.MatchString(line):
		return line, 0, false
	}

	return redactedValue, 1, true
}

const (
	// codeTemporaryPassword is the note mysqld --initialize writes with the root password.
	codeTemporaryPassword = "MY-010454"

	// codeSavedCrashReport is the entry a restarted server writes for each line of the
	// report its crash left, the crashed statement's line among them.
	codeSavedCrashReport = "MY-013951"

	// codeUnsafeStatement is the warning for a statement unsafe to log in statement format,
	// which ends with the statement.
	codeUnsafeStatement = "MY-010908"
)

// beforeTemporaryPassword precedes the password mysqld --initialize generates and logs as is.
const beforeTemporaryPassword = "@localhost: "

// beforeUnsafeStatement precedes the statement in an unsafe statement's warning.
const beforeUnsafeStatement = " Statement: "

// entryMessageStart matches an entry's prefix up to its message: time, thread, priority,
// code and component.
var entryMessageStart = regexp.MustCompile(`^\S+ \d+ \[\w+\] \[MY-\d+\] \[[^\]]*\] `)

// redactHistoryMessage replaces the values in an entry's line of any level: the
// temporary root password after the account it is for, a saved crash report's line by the
// crash report's rules, an unsafe statement as SQL, and the rest as the log block does.
func redactHistoryMessage(line string) (string, int) {
	switch code, _ := entryCode(line); code {
	case codeTemporaryPassword:
		if i := strings.Index(line, beforeTemporaryPassword); i >= 0 {
			return line[:i+len(beforeTemporaryPassword)] + redactedValue, 1
		}

	case codeUnsafeStatement:
		if i := strings.Index(line, beforeUnsafeStatement); i >= 0 {
			warning, m := redactEntry(line[:i])
			statement, n := redactStatement(line[i+len(beforeUnsafeStatement):])

			return warning + beforeUnsafeStatement + statement, m + n
		}

	case codeSavedCrashReport:
		if at := entryMessageStart.FindStringIndex(line); at != nil && line[at[1]:] != savedCrashReportNote {
			text, n := redactCrashReportLine(line[at[1]:])

			return line[:at[1]] + text, n
		}
	}

	return redactEntry(line)
}

// writeBlock writes one file's entries under the log keys and the window's.
func (h *LogHistory) writeBlock(w io.Writer, s SampleContext, window historyWindow, f *historyFile) error {
	fields := append(location(s),
		kv("sample", strconv.Itoa(s.Index)),
		kv("log_path", f.path),
		kv("log_access", LogAccessDirect),
	)

	fields = append(fields, window.fields()...)
	fields = append(fields,
		kv("from_offset", strconv.FormatInt(f.scan.start, 10)),
		kv("to_offset", strconv.FormatInt(f.scan.end, 10)),
	)

	if f.notReachedReason != "" {
		fields = append(fields, kv("window_start_reached", "false"), kv("window_start_reached_reason", f.notReachedReason))
	}

	if f.scan.scanLimited {
		fields = append(fields, kv("scan_truncated", "true"), kv("skipped_bytes", strconv.FormatInt(f.scan.skipped, 10)))
	}

	if f.readErrors > 0 {
		fields = append(fields, kv("read_errors", strconv.Itoa(f.readErrors)))
	}

	if f.dropped > 0 {
		fields = append(fields, kv("truncated", "true"), kv("lines_dropped", strconv.Itoa(f.dropped)))
	}

	if f.truncated > 0 {
		fields = append(fields, kv("events_truncated", strconv.Itoa(f.truncated)))
	}

	if f.monitorReports > 0 {
		fields = append(fields, kv("monitor_reports_omitted", strconv.Itoa(f.monitorReports)))
	}

	if f.linesReplaced > 0 {
		fields = append(fields, kv("untimed_lines_replaced", strconv.Itoa(f.linesReplaced)))
	}

	body := bytes.Join(f.written, nil)

	fields = append(fields,
		kv("matched", strconv.Itoa(len(f.written))),
		kv("redacted", strconv.Itoa(f.redacted)),
		kv("bytes", strconv.Itoa(len(body))),
	)

	var block bytes.Buffer

	if err := dbcore.WriteBlockHeader(&block, engineName, "my_log_history", dbcore.DefaultArtifactVersion,
		"cluster", dbcore.FormatText, fields, s.At); err != nil {
		return err
	}

	block.Write(body)

	_, err := w.Write(block.Bytes())

	return err
}

// writeReason writes the block of a history that could not read the log.
func (h *LogHistory) writeReason(w io.Writer, s SampleContext, window historyWindow, path string,
	unavailable *logUnavailableError,
) error {
	fields := append(location(s), kv("sample", strconv.Itoa(s.Index)))
	fields = append(fields, unavailableLogFields(unavailable, path)...)
	fields = append(fields, window.fields()...)
	fields = append(fields, kv("bytes", "0"))

	return dbcore.WriteBlockHeader(w, engineName, "my_log_history", dbcore.DefaultArtifactVersion, "cluster",
		dbcore.FormatText, fields, s.At)
}
