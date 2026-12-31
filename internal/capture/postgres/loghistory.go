package postgres

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"yc-agent/internal/capture/dbcore"
)

const (
	// historyBeforeIncident is how long before the incident pg_log_history.txt begins.
	historyBeforeIncident = 15 * time.Minute

	// maxHistoryEntries and maxHistoryBytes cap what the history keeps, the latest first.
	maxHistoryEntries = 10_000
	maxHistoryBytes   = 16 << 20

	// maxHistoryScan bounds how much of the log the history reads back through.
	maxHistoryScan = 256 << 20

	// historyChunk is how much the backward scan reads at a time.
	historyChunk = 1 << 20

	// historySegment bounds how much of the log the history parses and redacts at a time.
	historySegment = 4 << 20

	// maxEntryRead: an entry longer than this is read only this far and cut, as a tail cuts one.
	maxEntryRead = logReadChunk

	// maxScanLine is how much of a line the backward scan keeps, enough to see if it opens an entry.
	maxScanLine = 64 << 10

	// maxHistoryFiles bounds how many files before the current one the history reads.
	maxHistoryFiles = 32

	// maxUntimedEntries is how many entries in a row without a time the scan reads.
	maxUntimedEntries = 100
)

const (
	// reasonNoEntryTimes: a stderr log whose entries carry no time cannot be placed.
	reasonNoEntryTimes = "no_entry_times"

	// reasonTimezoneUnknown: the entries' times are in a log_timezone this process cannot load.
	reasonTimezoneUnknown = "timezone_unknown"
)

// Why the history did not reach window_start, as window_start_reached_reason= says.
const (
	notReachedNoEarlierFile      = "no_earlier_file"
	notReachedFileLimit          = "file_limit"
	notReachedScanLimit          = "scan_limit"
	notReachedReadError          = "read_error"
	notReachedEntriesWithoutTime = "entries_without_time"
)

var newline = []byte("\n")

// LogHistory writes pg_log_history.txt: every entry the server logged from 15 minutes
// before the incident to where the log tails begin, one block per file, oldest first.
type LogHistory struct {
	// tail finds and opens the log as the log tails do, and writes the blocks.
	tail logTail

	incident time.Time

	// start is where the history ends and the log tails begin. Written by Sample, read
	// by the tails' first open, all on the normal connection's timeline.
	start *logStart

	// The limits; tests lower them.
	maxEntries int
	maxBytes   int
	maxScan    int64
	maxFiles   int
	chunk      int64
	segment    int64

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

func newLogHistory(incident time.Time) *LogHistory {
	tail := newLogTail("pg_log_history", eventMatch{every: true})
	tail.redaction = &logRedaction{allLevels: true}

	return &LogHistory{
		tail:       tail,
		incident:   incident,
		start:      &logStart{},
		maxEntries: maxHistoryEntries,
		maxBytes:   maxHistoryBytes,
		maxScan:    maxHistoryScan,
		maxFiles:   maxHistoryFiles,
		chunk:      historyChunk,
		segment:    historySegment,
	}
}

// WithLogHistory returns collectors with pg_log_history.txt's collector for incident
// before the first log tail, and each log tail opening where the history ends.
func WithLogHistory(collectors []Collector, incident time.Time) []Collector {
	history := newLogHistory(incident)
	at := len(collectors)

	for i, collector := range collectors {
		if tail, ok := collector.(interface{ openAt(start *logStart) }); ok {
			tail.openAt(history.start)
			at = min(at, i)
		}
	}

	return slices.Insert(slices.Clone(collectors), at, Collector(history))
}

func (*LogHistory) Artifact() Artifact {
	return Artifact{
		Name:     "pg_log_history",
		FileName: "pg_log_history.txt",
		Scope:    "cluster",
		Schedule: Once(),
		Format:   formatText,

		// The log tails' connection: they open where the history ends, so it must read
		// first, on their timeline.
		Connection: ConnectionNormal,
	}
}

// SetLastKnown gives the history the log settings and the file the M3 cycles last read.
func (h *LogHistory) SetLastKnown(k LastKnown) { h.tail.setLastKnown(k) }

// SamplesWithoutConnection implements dbcore.ConnectionOptional, as the log tails do.
func (h *LogHistory) SamplesWithoutConnection() bool { return h.tail.readsWithoutConnection() }

// historyWindow is the span the history covers: from start to end, when it read the
// log's end.
type historyWindow struct {
	start, end time.Time
}

func (w historyWindow) fields() []headerField {
	return []headerField{
		{"window_start", w.start.UTC().Format(timestampLayout)},
		{"window_end", w.end.UTC().Format(timestampLayout)},
	}
}

func (h *LogHistory) Sample(ctx context.Context, q RowQuerier, w io.Writer, s SampleContext) error {
	t := &h.tail

	t.resolveOnce(ctx, q, s.ErrorText)
	defer t.closeFile()

	// Read after the open, which took the log's end.
	window := historyWindow{start: h.incident.Add(-historyBeforeIncident), end: s.Now()}

	if t.file == nil {
		return h.writeReasonBlock(w, s, window, t.source, t.source.reason)
	}

	source := t.source

	h.summary.Before = historyBeforeIncident

	if source.format == logFormatStderr && t.settings.logLinePrefix != "" && !prefixHasTime(t.settings.logLinePrefix) {
		h.summary.Unplaced = unplacedText(reasonNoEntryTimes)

		return h.writeReasonBlock(w, s, window, source, reasonNoEntryTimes)
	}

	r := h.newReader(source.format, t.settings, window, t.readRedaction())

	scan := r.scanBackward(t.file, t.offset)
	if reason := scan.unplacedReason(); reason != "" {
		h.summary.Unplaced = unplacedText(reason)

		return h.writeReasonBlock(w, s, window, source, reason)
	}

	blocks := []historyBlock{r.collect(t.file, source, scan, true)}
	h.start.path, h.start.format, h.start.offset = source.path, source.format, blocks[0].to

	var stopped *olderFileReason

	notReached := scan.notReachedReason()
	if scan.stop == stopFileStart {
		blocks, stopped, notReached = r.collectOlder(blocks, source, t.settings, h.maxFiles)
	}

	blocks[len(blocks)-1].notReached = notReached

	h.summary.NotReached = notReachedText(notReached)

	for _, block := range blocks {
		h.summary.Kept += len(block.events)
		h.summary.Dropped += block.dropped
	}

	if stopped != nil {
		if err := h.writeReasonBlock(w, s, window, stopped.source, stopped.reason); err != nil {
			return err
		}
	}

	for i := len(blocks) - 1; i >= 0; i-- {
		if err := h.writeHistoryBlock(w, s, window, blocks[i]); err != nil {
			return err
		}
	}

	return nil
}

// unplacedText says why the history could place no entry in time, for reason.
func unplacedText(reason string) string {
	switch reason {
	case reasonNoEntryTimes:
		return "log_line_prefix gives the entries no time"
	case reasonTimezoneUnknown:
		return "the agent does not know the server's log_timezone"
	}

	return reason
}

// notReachedText says why the history does not reach its window's start, for reason;
// empty where it does.
func notReachedText(reason string) string {
	switch reason {
	case "":
		return ""
	case notReachedNoEarlierFile:
		return "the log has no earlier file"
	case notReachedFileLimit:
		return fmt.Sprintf("it reads at most %d earlier files", maxHistoryFiles)
	case notReachedScanLimit:
		return "it reads back at most " + byteSize(maxHistoryScan)
	case notReachedReadError:
		return "a read of the log failed"
	case notReachedEntriesWithoutTime:
		return fmt.Sprintf("more than %d entries in a row have no time", maxUntimedEntries)
	case reasonUnresolved:
		return "the earlier files cannot be listed"
	case reasonUnreadable:
		return "an earlier file cannot be opened"
	case reasonNoEntryTimes, reasonTimezoneUnknown:
		return "an earlier file's entries cannot be placed in time: " + unplacedText(reason)
	}

	return reason
}

// historyReader reads the log for one sample, and holds what it may still read and keep.
type historyReader struct {
	format    logFormat
	times     timestampParser
	window    historyWindow
	redaction eventRedaction

	// budget is how many bytes the backward scans may still read; entries and bytes how
	// much the history may still keep.
	budget  int64
	entries int
	bytes   int

	chunk, segment int64
}

func (h *LogHistory) newReader(format logFormat, settings logSettings, window historyWindow,
	redaction eventRedaction,
) *historyReader {
	times := newTimestampParser(settings.logTimezone)
	if format == logFormatStderr {
		times = times.forPrefix(settings.logLinePrefix)
	}

	return &historyReader{
		format:    format,
		times:     times,
		window:    window,
		redaction: redaction,
		budget:    h.maxScan,
		entries:   h.maxEntries,
		bytes:     h.maxBytes,
		chunk:     h.chunk,
		segment:   h.segment,
	}
}

// olderFileReason is why the history stopped at a file before the current one.
type olderFileReason struct {
	source logSource
	reason string
}

// collectOlder reads the files before the current one, newest first, until one holds an
// entry older than the window. It returns why window_start was not reached, if it was not.
func (r *historyReader) collectOlder(blocks []historyBlock, current logSource, settings logSettings, maxFiles int,
) ([]historyBlock, *olderFileReason, string) {
	older, listed := olderLogFiles(settings, current)
	if !listed {
		unlisted := logSource{format: current.format, resolvedBy: resolvedByGlob, reason: reasonUnresolved}

		return blocks, &olderFileReason{source: unlisted, reason: reasonUnresolved}, reasonUnresolved
	}

	for i, path := range older {
		if i == maxFiles {
			return blocks, nil, notReachedFileLimit
		}

		source := current
		source.path, source.resolvedBy, source.route = path, resolvedByGlob, ""

		scan, block, err := r.readOlder(source)
		if err != nil {
			source.reason, source.err = reasonUnreadable, err.Error()

			return blocks, &olderFileReason{source: source, reason: reasonUnreadable}, reasonUnreadable
		}

		if reason := scan.unplacedReason(); reason != "" {
			return blocks, &olderFileReason{source: source, reason: reason}, reason
		}

		blocks = append(blocks, block)

		if scan.stop != stopFileStart {
			return blocks, nil, scan.notReachedReason()
		}
	}

	return blocks, nil, notReachedNoEarlierFile
}

// readOlder reads the window's entries from a file before the current one, to its end.
func (r *historyReader) readOlder(source logSource) (fileScan, historyBlock, error) {
	file, err := os.Open(source.path)
	if err != nil {
		return fileScan{}, historyBlock{}, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return fileScan{}, historyBlock{}, err
	}

	scan := r.scanBackward(file, info.Size())
	if scan.unplacedReason() != "" {
		return scan, historyBlock{}, nil
	}

	return scan, r.collect(file, source, scan, false), nil
}

// historyBlock is what the history read of one file.
type historyBlock struct {
	source logSource

	// from is where the reading began; to is where the tails begin in the current file,
	// the file's end in an older one.
	from, to int64

	events          [][]byte
	dropped         int
	redacted        int
	eventsTruncated int
	unreadable      int

	scanTruncated bool
	skipped       int64
	readErr       string

	// notReached is why no entry older than window_start was found, on the oldest block.
	notReached string
}

// collect reads the entries scan found, newest first, a segment at a time, keeping what
// the caps allow. Once one is dropped, no older one is kept.
func (r *historyReader) collect(file io.ReaderAt, source logSource, scan fileScan, current bool) historyBlock {
	block := historyBlock{
		source:        source,
		to:            scan.end,
		scanTruncated: scan.stop == stopScanLimit,
		skipped:       scan.skipped,
		readErr:       scan.readErr,
	}

	// With nothing to read, a line the server is still writing is the tails'.
	if current && len(scan.entries) == 0 && scan.lastLineEnd >= 0 {
		block.to = scan.lastLineEnd
	}

	block.from = block.to
	segmentEnd := scan.end

	for i := 0; i < len(scan.entries); {
		if r.entries == 0 || r.bytes <= 0 {
			block.dropped += len(scan.entries) - i
			r.entries, r.bytes = 0, 0

			break
		}

		j, mode := r.segmentStart(scan, i, segmentEnd)

		// The newest entry is read alone: the server may still be writing it.
		if current && i == 0 && mode == readWhole {
			j, mode = i, readToFileEnd
		}

		from := scan.entries[j].offset
		to := segmentEnd

		if mode == readTruncated {
			to = from + maxEntryRead
		}

		read := readEntries(file, from, to, r.format, r.redaction, mode)

		// A line of a quoted field that begins with a time is not a record's start.
		if read.firstUnparsed && mode != readTruncated && j+1 < len(scan.entries) {
			scan.entries = slices.Delete(scan.entries, j, j+1)

			continue
		}

		if i == 0 {
			block.to = segmentEnd - int64(read.left)
		}

		block.from = from
		block.unreadable += read.unreadable

		if block.readErr == "" {
			block.readErr = read.readErr
		}

		if !r.keep(read, &block) {
			block.dropped += len(scan.entries) - (j + 1)
			r.entries, r.bytes = 0, 0

			break
		}

		segmentEnd, i = from, j+1
	}

	slices.Reverse(block.events)

	return block
}

// keep adds read's entries to block, newest first, while the caps allow, and reports
// whether every one fit; those that did not are counted as dropped.
func (r *historyReader) keep(read segmentRead, block *historyBlock) bool {
	for k := len(read.events) - 1; k >= 0; k-- {
		if r.entries == 0 || len(read.events[k]) > r.bytes {
			block.dropped += k + 1

			return false
		}

		block.events = append(block.events, read.events[k])
		block.redacted += read.written[k].redacted
		r.entries--
		r.bytes -= len(read.events[k])

		if read.written[k].cut {
			block.eventsTruncated++
		}
	}

	return true
}

// readEnd is what the end of a stretch the history reads is.
type readEnd int

const (
	// readWhole: an entry's start, or the end of a file the server has left.
	readWhole readEnd = iota

	// readToFileEnd: the current file's end, where the server may still be writing.
	readToFileEnd

	// readTruncated: inside an entry too long to read whole.
	readTruncated
)

// segmentStart returns the oldest entry of the segment that begins with entry i and
// ends at end, and how the segment ends. An entry too long to read whole is read alone.
func (r *historyReader) segmentStart(scan fileScan, i int, end int64) (int, readEnd) {
	size := end - scan.entries[i].offset
	if size > maxEntryRead {
		return i, readTruncated
	}

	j := i

	for j+1 < len(scan.entries) && j+1-i < r.entries {
		next := scan.entries[j].offset - scan.entries[j+1].offset
		if next > maxEntryRead || size+next > r.segment {
			break
		}

		size += next
		j++
	}

	return j, readWhole
}

// segmentRead is what readEntries made of one stretch of a file.
type segmentRead struct {
	events  [][]byte
	written []writtenEntry

	// left is how many bytes at the end are the tails': an entry the server may still be writing.
	left int

	// firstUnparsed: the first csvlog record did not parse. unreadable counts the
	// stretches that do not parse as records.
	firstUnparsed bool
	unreadable    int

	// readErr is why the read failed, which leaves fewer entries than the stretch holds.
	readErr string
}

// readEntries reads the entries of file between from, an entry's start, and to, each
// split, redacted and cut as a log tail does, with no limit on its lines.
func readEntries(file io.ReaderAt, from, to int64, format logFormat, redaction eventRedaction,
	end readEnd,
) segmentRead {
	var result segmentRead

	data := make([]byte, to-from)

	n, err := file.ReadAt(data, from)
	if err != nil && !errors.Is(err, io.EOF) {
		result.readErr = err.Error()
	}

	data = data[:n]

	recorder := &entryRecorder{redaction: redaction}
	read := &tailRead{redaction: recorder, maxEventLines: math.MaxInt}

	var (
		pending        []byte
		pendingIsEvent bool
	)

	switch format {
	case logFormatCSV:
		result.events, pending, result.firstUnparsed, result.unreadable = csvRecords(data, read)

	case logFormatJSON:
		result.events, pending, _, _ = matchJSONLog(data, eventMatch{every: true}, read)
		result.unreadable = bytes.Count(data[:len(data)-len(pending)], newline) - len(result.events)

	default:
		result.events, pending, pendingIsEvent, _ = matchStderr(data, eventMatch{every: true}, read)
	}

	if len(pending) > 0 {
		switch {
		// Unless the matcher has cut the entry already, at MaxEventBytes.
		case end == readTruncated:
			if len(result.events) == 0 {
				result.events = appendEvent(result.events, pending, format, read, endCut)
			}

		// The server writes an entry whole, so one whose last line ended is.
		case end == readToFileEnd && (format != logFormatStderr || !bytes.HasSuffix(pending, newline)):
			result.left = len(pending)

		case format == logFormatStderr && pendingIsEvent:
			ended := endWhole
			if end == readToFileEnd {
				ended = endUnproven
			}

			result.events = appendEvent(result.events, pending, format, read, ended)

		case format != logFormatStderr:
			result.unreadable++
		}
	}

	result.written = recorder.entries

	return result
}

// csvRecords splits data into csvlog records, skipping and counting a stretch that does not
// parse up to the next line that opens one, or else returning it as pending.
func csvRecords(data []byte, read *tailRead) (events [][]byte, pending []byte, firstUnparsed bool, unreadable int) {
	complete := completeLines(data)

	for from := 0; ; {
		var unparsed int

		events, unparsed = appendCSVRecords(events, complete, from, read)
		if unparsed < 0 {
			return events, data[len(complete):], firstUnparsed, unreadable
		}

		firstUnparsed = firstUnparsed || unparsed == 0

		next := nextRecordStart(data, unparsed)
		if next < 0 {
			return events, data[unparsed:], firstUnparsed, unreadable
		}

		unreadable++

		if next >= len(complete) {
			return events, data[next:], firstUnparsed, unreadable
		}

		from = next
	}
}

// appendCSVRecords appends the records of complete from offset from, up to the first that
// does not parse as one, whose offset it returns; -1 where every one does.
func appendCSVRecords(events [][]byte, complete []byte, from int, read *tailRead) ([][]byte, int) {
	reader := csv.NewReader(bytes.NewReader(complete[from:]))
	reader.FieldsPerRecord = -1
	reader.ReuseRecord = true

	for {
		start := from + int(reader.InputOffset())

		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return events, -1
		}

		if err != nil || len(record) <= csvMessageIndex || !opensWithTime(record[0]) {
			return events, start
		}

		events = appendEvent(events, complete[start:from+int(reader.InputOffset())], logFormatCSV, read, endWhole)
	}
}

// nextRecordStart is where the first line after the one at start that opens a csvlog
// record begins, -1 where none does.
func nextRecordStart(data []byte, start int) int {
	for at := start; ; {
		end := bytes.IndexByte(data[at:], '\n')
		if end < 0 || at+end+1 >= len(data) {
			return -1
		}

		at += end + 1

		line := data[at:]
		if end := bytes.IndexByte(line, '\n'); end >= 0 {
			line = line[:end]
		}

		if _, opens := entryStartText(line, logFormatCSV); opens {
			return at
		}
	}
}

// opensWithTime reports whether text begins with a time as the server writes one.
func opensWithTime(text string) bool {
	at := entryDateTime.FindStringIndex(text)

	return at != nil && at[0] == 0
}

// writtenEntry is what redaction and the size cap did to one entry.
type writtenEntry struct {
	redacted int

	// cut: the entry was cut, by the read or at MaxEventBytes.
	cut bool
}

// entryRecorder is a redaction that records, for each entry in turn, how many values
// it replaced and whether the entry is cut, which it marks where appendEvent does not.
type entryRecorder struct {
	redaction eventRedaction
	entries   []writtenEntry
}

func (r *entryRecorder) endedEvent(event []byte, format logFormat, end eventEnd) ([]byte, int) {
	var redacted int

	if r.redaction != nil {
		event, redacted = r.redaction.endedEvent(event, format, end)
	}

	// appendEvent marks only an entry over MaxEventBytes.
	if end == endCut && len(event) <= MaxEventBytes {
		marked := make([]byte, 0, len(event)+len(eventTruncationMark))
		marked = append(marked, bytes.TrimSuffix(event, newline)...)
		marked = append(marked, eventTruncationMark...)
		event = marked
	}

	r.entries = append(r.entries, writtenEntry{redacted: redacted, cut: end == endCut || len(event) > MaxEventBytes})

	return event, redacted
}

// entryStart is where an entry begins in a file, and when it was logged.
type entryStart struct {
	offset int64
	at     time.Time
}

// scanStop is why a file's backward scan ended.
type scanStop int

const (
	stopFileStart scanStop = iota
	stopWindowStart
	stopScanLimit
	stopReadError
	stopEntriesWithoutTime
	stopZoneUnknown
)

// fileScan is what the backward scan of one file found.
type fileScan struct {
	// end is the file's size when the scan began; lastLineEnd is where its last whole line
	// ends, -1 where the scan did not find it.
	end, lastLineEnd int64

	// entries are the starts of the window's entries, newest first.
	entries []entryStart

	stop scanStop

	// timed: an entry carried a time.
	timed bool

	// skipped is how many bytes before where the scan stopped it did not read.
	skipped int64
	readErr string
}

// unplacedReason is why the file's entries cannot be placed in the window, if they cannot.
func (s fileScan) unplacedReason() string {
	switch {
	case s.stop == stopZoneUnknown:
		return reasonTimezoneUnknown

	case len(s.entries) > 0 && !s.timed:
		return reasonNoEntryTimes
	}

	return ""
}

// notReachedReason is why the scan found no entry older than window_start, empty where it did.
func (s fileScan) notReachedReason() string {
	switch s.stop {
	case stopWindowStart:
		return ""

	case stopScanLimit:
		return notReachedScanLimit

	case stopReadError:
		return notReachedReadError

	case stopEntriesWithoutTime:
		return notReachedEntriesWithoutTime
	}

	return notReachedNoEarlierFile
}

// scanBackward reads file backward from end, line by line, for the starts of the entries
// logged within the window, newest first. An entry without a time takes the next one's.
func (r *historyReader) scanBackward(file io.ReaderAt, end int64) fileScan {
	scan := fileScan{end: end, lastLineEnd: -1}
	newer := r.window.end
	untimed := 0

	// visit takes one line at offset, and reports whether the scan is over.
	visit := func(line []byte, offset int64) bool {
		text, opens := entryStartText(line, r.format)
		if !opens {
			return false
		}

		at, outcome := r.times.parse(text)

		switch outcome {
		case timeZoneUnknown:
			scan.stop = stopZoneUnknown

			return true

		case timeAbsent:
			untimed++
			if untimed > maxUntimedEntries {
				// Where other entries carry times, these cannot be placed among them.
				if scan.timed {
					scan.entries = scan.entries[:len(scan.entries)-maxUntimedEntries]
				}

				scan.stop = stopEntriesWithoutTime

				return true
			}

			at = newer

		case timeRead:
			scan.timed, untimed = true, 0

			if at.Before(r.window.start) {
				scan.stop = stopWindowStart

				return true
			}
		}

		scan.entries = append(scan.entries, entryStart{offset: offset, at: at})
		newer = at

		return false
	}

	pos, unread := end, end

	// partialLine is the head of the line pos is inside, which begins before pos.
	var partialLine []byte

	for pos > 0 {
		if r.budget <= 0 {
			scan.stop, scan.skipped = stopScanLimit, unread

			return scan
		}

		lo := max(0, pos-min(r.chunk, r.budget))

		data := make([]byte, pos-lo, pos-lo+int64(len(partialLine)))
		if _, err := file.ReadAt(data, lo); err != nil && !errors.Is(err, io.EOF) {
			scan.stop, scan.skipped, scan.readErr = stopReadError, unread, err.Error()

			return scan
		}

		r.budget -= pos - lo
		data = append(data, partialLine...)

		if scan.lastLineEnd < 0 {
			if at := bytes.LastIndexByte(data, '\n'); at >= 0 {
				scan.lastLineEnd = lo + int64(at) + 1
			} else if lo == 0 {
				scan.lastLineEnd = 0
			}
		}

		first := 0
		if lo > 0 {
			at := bytes.IndexByte(data, '\n')
			if at < 0 {
				partialLine, pos = data[:min(len(data), maxScanLine)], lo

				continue
			}

			first = at + 1
		}

		for lineEnd := len(data); lineEnd > first; {
			lineStart := first + bytes.LastIndexByte(data[first:lineEnd-1], '\n') + 1

			if visit(bytes.TrimSuffix(data[lineStart:lineEnd], newline), lo+int64(lineStart)) {
				return scan
			}

			lineEnd = lineStart
		}

		partialLine, pos, unread = data[:min(first, maxScanLine)], lo, lo+int64(first)
	}

	return scan
}

// entryStartText reports whether line opens an entry, and returns the text its time is
// in: a stderr entry's prefix, a csvlog record's first field, a jsonlog record's timestamp.
func entryStartText(line []byte, format logFormat) (string, bool) {
	switch format {
	case logFormatJSON:
		// The server writes each record on one line, its time the first key.
		rest, ok := bytes.CutPrefix(line, []byte(`{"timestamp":"`))
		if !ok {
			return "", false
		}

		at, _, _ := bytes.Cut(rest, []byte(`"`))

		return string(at), true

	case logFormatCSV:
		// A record opens with its time; a line of a quoted field rarely does.
		head := line[:min(len(line), 64)]

		at := entryDateTime.FindIndex(head)
		if at == nil || at[0] != 0 {
			return "", false
		}

		return string(head[:at[1]]), true
	}

	entry, opens := openStderrEntry(string(line), stderrPosition{})
	if !opens {
		return "", false
	}

	return entry.prefix, true
}

// olderLogFiles lists the log files before current that log_directory holds under
// log_filename's pattern, in current's format, newest first. False where none can be listed.
func olderLogFiles(s logSettings, current logSource) ([]string, bool) {
	if s.logFilename == "" || s.logDirectory == "" {
		return nil, false
	}

	dir := s.logDirectory
	if !isAbsolutePath(dir) {
		if s.dataDirectory == "" {
			return nil, false
		}

		dir = filepath.Join(s.dataDirectory, dir)
	}

	if _, err := os.ReadDir(dir); err != nil {
		return nil, false
	}

	matches, err := filepath.Glob(filepath.Join(dir, globPattern(substituteExtension(s.logFilename, current.format))))
	if err != nil {
		return nil, false
	}

	currentInfo, err := os.Stat(current.path)
	if err != nil {
		return nil, true
	}

	type candidate struct {
		path string
		at   time.Time
	}

	var candidates []candidate

	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil || os.SameFile(info, currentInfo) {
			continue
		}

		// Files written in the same second are told apart by name, as their names sort by time.
		at, currentAt := info.ModTime(), currentInfo.ModTime()
		if at.After(currentAt) || at.Equal(currentAt) && filepath.Base(match) > filepath.Base(current.path) {
			continue
		}

		candidates = append(candidates, candidate{path: match, at: at})
	}

	slices.SortFunc(candidates, func(a, b candidate) int {
		if order := b.at.Compare(a.at); order != 0 {
			return order
		}

		return cmp.Compare(b.path, a.path)
	})

	paths := make([]string, len(candidates))
	for i, c := range candidates {
		paths[i] = c.path
	}

	return paths, true
}

// writeReasonBlock writes why a file, or the whole history, could not be read. log_access
// is source's: direct where the file opened but its entries could not be placed.
func (h *LogHistory) writeReasonBlock(w io.Writer, s SampleContext, window historyWindow, source logSource,
	reason string,
) error {
	fields := []headerField{
		{"db", s.Database},
		{"dbid", s.Engine.DBID},
		{"sample", strconv.Itoa(s.Index)},
		{"reason", reason},
		{"log_access", source.logAccess()},
	}

	if source.format != "" {
		fields = append(fields, headerField{"log_format", string(source.format)})
	}

	if source.resolvedBy != "" {
		fields = append(fields, headerField{"log_resolved_by", source.resolvedBy})
	}

	if source.path != "" {
		fields = append(fields, headerField{"log_path", source.path})
	}

	if source.reason == reasonUnreadable {
		fields = append(fields, headerField{"log_readable", "false"})
	}

	if source.err != "" {
		fields = append(fields, headerField{"error", source.err})
	}

	fields = append(fields, window.fields()...)
	fields = append(fields, headerField{"bytes", "0"})

	return h.tail.writeBlock(w, fields, nil, s.At)
}

// writeHistoryBlock writes one file's entries under the log tail's keys and the window's.
func (h *LogHistory) writeHistoryBlock(w io.Writer, s SampleContext, window historyWindow, block historyBlock) error {
	fields := []headerField{
		{"db", s.Database},
		{"dbid", s.Engine.DBID},
		{"sample", strconv.Itoa(s.Index)},
		{"log_format", string(block.source.format)},
		{"log_path", block.source.path},
		{"log_resolved_by", block.source.resolvedBy},
		{"log_access", block.source.logAccess()},
	}

	fields = append(fields, window.fields()...)
	fields = append(fields,
		headerField{"from_offset", strconv.FormatInt(block.from, 10)},
		headerField{"to_offset", strconv.FormatInt(block.to, 10)},
	)

	if block.notReached != "" {
		fields = append(fields,
			headerField{"window_start_reached", "false"},
			headerField{"window_start_reached_reason", block.notReached},
		)
	}

	if block.scanTruncated {
		fields = append(fields,
			headerField{"scan_truncated", "true"},
			headerField{"skipped_bytes", strconv.FormatInt(block.skipped, 10)},
		)
	}

	if block.readErr != "" {
		fields = append(fields, headerField{"error", block.readErr})
	}

	if block.dropped > 0 {
		fields = append(fields,
			headerField{"truncated", "true"},
			headerField{"lines_dropped", strconv.Itoa(block.dropped)},
		)
	}

	if block.eventsTruncated > 0 {
		fields = append(fields, headerField{"events_truncated", strconv.Itoa(block.eventsTruncated)})
	}

	if block.unreadable > 0 {
		fields = append(fields, headerField{"events_unreadable", strconv.Itoa(block.unreadable)})
	}

	body := bytes.Join(block.events, nil)

	fields = append(fields,
		headerField{"matched", strconv.Itoa(len(block.events))},
		headerField{"redacted", strconv.Itoa(block.redacted)},
		headerField{"bytes", strconv.Itoa(len(body))},
	)

	return h.tail.writeBlock(w, fields, body, s.At)
}
