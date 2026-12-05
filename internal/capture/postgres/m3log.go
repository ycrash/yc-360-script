package postgres

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"strconv"
	"strings"

	"yc-agent/internal/capture/dbcore"
)

// m3LogSource is the log block's source=.
const m3LogSource = "log_error_lines"

// m3MaxLogLines is the most lines the log block writes in a cycle.
const m3MaxLogLines = 200

// errorLevelMatch takes every entry logged at ERROR, FATAL or PANIC.
var errorLevelMatch = eventMatch{severity: []string{"ERROR", "FATAL", "PANIC"}}

// logLanguage is the language the server writes its log messages in, as the last
// lc_messages read in the process says. Until one is read, the log counts as not
// English.
type logLanguage struct {
	lcMessages string
	read       bool
}

// set records the lc_messages a cycle read.
func (l *logLanguage) set(lcMessages string) {
	l.lcMessages, l.read = lcMessages, true
}

// english reports whether the server writes its messages in English.
func (l *logLanguage) english() bool {
	return l.read && englishLocale(l.lcMessages)
}

// englishLocale reports whether lc_messages names a locale whose messages are
// PostgreSQL's own English: C, POSIX or an English locale, such as en_US.UTF-8 or
// Windows' English_United States.1252. An empty one leaves the language to the
// server's environment.
func englishLocale(lcMessages string) bool {
	name := strings.ToLower(lcMessages)

	for _, base := range []string{"c", "posix", "en"} {
		if rest, found := strings.CutPrefix(name, base); found && (rest == "" || strings.ContainsRune("._-@", rune(rest[0]))) {
			return true
		}
	}

	return strings.HasPrefix(name, "english")
}

// m3LogBlock is the sample's log_error_lines block: the server log's new lines at
// ERROR, FATAL and PANIC, each written in the cycle that reads it. Its tail lasts as
// long as the process: it opens the log at its end, keeps its position from cycle to
// cycle and run to run, follows a rotation, and reads on in a cycle without a
// connection, finding the log from the data directory last named.
type m3LogBlock struct {
	tail      logTail
	redaction *errorLineRedaction
	language  *logLanguage
}

func newM3LogBlock(monitoringUser string, language *logLanguage) *m3LogBlock {
	redaction := &errorLineRedaction{}

	tail := newLogTail(m3LogSource, errorLevelMatch)
	tail.redaction = redaction
	tail.firstLines = true
	tail.monitoringUser = monitoringUser
	tail.maxLines = m3MaxLogLines
	tail.rereadSettings = true

	return &m3LogBlock{tail: tail, redaction: redaction, language: language}
}

// Info implements dbcore.SampleBlock.
func (*m3LogBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: m3LogSource, Format: dbcore.FormatText}
}

// direct reports whether the tail has the log open, as the cycle before left it.
func (b *m3LogBlock) direct() bool { return b.tail.file != nil }

// Read reads the settings that name the log over a connection that may still start
// a statement, then reads what the log gained since the cycle before. The block
// is written in every cycle: with the lines, or with why the log could not be read.
// A statement that failed sets its status, beside whatever was read. The block is
// timed only where it ran a statement, from it to the end of the file's read.
func (b *m3LogBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	var q Querier
	if c.Connected() && !c.Lost() && !c.DeadlineExceeded() && !c.Cancelled() {
		q = c.Querier
	}

	b.redaction.english = b.language.english()

	var routeErr error

	errorText := func(err error) string {
		routeErr = cmp.Or(routeErr, err)

		return c.Sample.ErrorText(err)
	}

	var reads dbcore.Span

	if q != nil {
		reads.Start = c.Sample.Now()
	}

	read, open, settingsErr := b.tail.readSample(ctx, q, errorText)

	if q != nil {
		reads.End = c.Sample.Now()
	}

	var (
		fields []dbcore.HeaderField
		text   []byte
	)

	header := dbcore.SampleHeader{Reads: reads}

	if open {
		text = read.body()
		fields = b.readFields(read, len(text))
		header.Rows = read.written
		header.Truncated = read.dropped > 0
	} else {
		fields = b.reasonFields()
	}

	err := cmp.Or(settingsErr, routeErr)
	header.Status = readStatus(err)

	if err != nil {
		fields = append(fields, dbcore.HeaderField{Key: "error", Value: c.Sample.ErrorText(err)})
	}

	header.Fields = fields

	_, writeErr := body.Write(text)

	return header, writeErr
}

// readFields are the keys of a block that read the log.
func (b *m3LogBlock) readFields(read *tailRead, size int) []dbcore.HeaderField {
	source := b.tail.source

	fields := []dbcore.HeaderField{
		{Key: "log_format", Value: string(source.format)},
		{Key: "log_path", Value: source.path},
	}

	if read.rotated {
		fields = append(fields, dbcore.HeaderField{Key: "log_path_previous", Value: read.previousPath})
	}

	fields = append(fields,
		dbcore.HeaderField{Key: "log_resolved_by", Value: source.resolvedBy},
		dbcore.HeaderField{Key: "log_access", Value: source.logAccess()},
		dbcore.HeaderField{Key: "from_offset", Value: strconv.FormatInt(read.from, 10)},
		dbcore.HeaderField{Key: "to_offset", Value: strconv.FormatInt(read.to, 10)},
	)

	for _, f := range readStateFields(read) {
		fields = append(fields, dbcore.HeaderField{Key: f.key, Value: f.value})
	}

	fields = append(fields, dbcore.HeaderField{Key: "matched", Value: strconv.Itoa(read.matched)})

	// Only a csvlog or jsonlog record names its user.
	if source.format != logFormatStderr {
		fields = append(fields, dbcore.HeaderField{
			Key: "monitoring_user_lines", Value: strconv.Itoa(read.monitoringUserLines),
		})
	}

	return append(fields,
		dbcore.HeaderField{Key: "lines_dropped", Value: strconv.Itoa(read.dropped)},
		dbcore.HeaderField{Key: "redacted", Value: strconv.Itoa(read.redacted)},
		dbcore.HeaderField{Key: "bytes", Value: strconv.Itoa(size)},
	)
}

// reasonFields are the keys of a block that found no log to read. It has no matched=,
// so that nothing reads it as a log without errors.
func (b *m3LogBlock) reasonFields() []dbcore.HeaderField {
	source := b.tail.source

	fields := []dbcore.HeaderField{
		{Key: "reason", Value: source.reason},
		{Key: "log_access", Value: source.logAccess()},
	}

	if source.resolvedBy != "" {
		fields = append(fields, dbcore.HeaderField{Key: "log_resolved_by", Value: source.resolvedBy})
	}

	if source.path != "" {
		fields = append(fields, dbcore.HeaderField{Key: "log_path", Value: source.path})
	}

	return append(fields, dbcore.HeaderField{Key: "bytes", Value: "0"})
}

// csvKeptColumns are the csvlog columns the log block keeps of a record, in the order
// it writes them, and jsonKeptKeys the jsonlog keys that hold the same fields.
var (
	csvKeptColumns = []int{
		csvTimeIndex, csvSeverityIndex, csvStateIndex, csvMessageIndex,
		csvUserIndex, csvDatabaseIndex, csvApplicationIndex, csvBackendTypeIndex,
	}

	jsonKeptKeys = []string{
		"timestamp", "error_severity", "state_code", "message",
		"user", "dbname", "application_name", "backend_type",
	}
)

// errorLineRedaction is what the log block writes of a matched entry: a stderr entry's
// first line, or a csvlog or jsonlog record's kept fields as one line, with the values
// its message quotes replaced. Where the log is not in English, where no rule can find
// those values, the whole message is replaced.
type errorLineRedaction struct {
	english bool
}

func (r *errorLineRedaction) endedEvent(event []byte, format logFormat, end eventEnd) ([]byte, int) {
	switch format {
	case logFormatCSV:
		return r.csvLine(event)

	case logFormatJSON:
		return r.jsonLine(event)
	}

	return r.stderrLine(event, end)
}

// message replaces the values in a whole message, or the message where it is not in
// English.
func (r *errorLineRedaction) message(text string) (string, int) {
	if r.english {
		return redactMessage(text, false)
	}

	if text == "" {
		return text, 0
	}

	return redactedValue, 1
}

// stderrLine redacts an entry's first line. Where the message is not in English it is
// replaced after the level and the code a verbose log writes before it.
func (r *errorLineRedaction) stderrLine(line []byte, end eventEnd) ([]byte, int) {
	if r.english {
		return (&logRedaction{}).stderrEvent(line, end)
	}

	body, eol := cutTerminator(string(line))

	at, _, message := stderrSeverity(body)
	if at < 0 {
		return []byte(redactedValue + "\n"), 1
	}

	if message == "" {
		return line, 0
	}

	head := body[:len(body)-len(message)] + verbosePrefix.FindString(message)

	return []byte(head + redactedValue + eol), 1
}

// csvLine writes a record's kept fields as one CSV record, each as the server quoted
// it but a message that changed, quoted again as csvlog quotes one.
func (r *errorLineRedaction) csvLine(record []byte) ([]byte, int) {
	spans, ok := csvFieldSpans(record)
	if !ok || len(spans) <= csvMessageIndex {
		return []byte(redactedValue + "\n"), 1
	}

	var (
		out      bytes.Buffer
		redacted int
	)

	for i, column := range csvKeptColumns {
		if i > 0 {
			out.WriteByte(',')
		}

		if column >= len(spans) {
			continue
		}

		span := spans[column]

		if column == csvMessageIndex && record[span[0]] == '"' {
			if text, n := r.message(csvValue(record, span)); n > 0 {
				out.WriteString(`"` + strings.ReplaceAll(text, `"`, `""`) + `"`)
				redacted += n

				continue
			}
		}

		out.Write(record[span[0]:span[1]])
	}

	out.WriteByte('\n')

	return out.Bytes(), redacted
}

// jsonLine writes a record's kept keys as one JSON object, in the order csvLine writes
// them; a key the record lacks is left out. Values are copied as the server wrote
// them, but a message that changed, escaped again as jsonlog escapes one.
func (r *errorLineRedaction) jsonLine(line []byte) ([]byte, int) {
	values, ok := jsonValueSpans(line)
	if !ok {
		return []byte(redactedValue + "\n"), 1
	}

	byKey := make(map[string]jsonValue, len(values))
	for _, v := range values {
		byKey[v.key] = v
	}

	var (
		out      bytes.Buffer
		redacted int
	)

	out.WriteByte('{')

	for _, key := range jsonKeptKeys {
		v, found := byKey[key]
		if !found {
			continue
		}

		if out.Len() > 1 {
			out.WriteByte(',')
		}

		out.WriteString(`"` + key + `":`)

		if key == "message" && line[v.start] == '"' {
			if text, n := r.message(unescapeJSON(line[v.start+1 : v.end-1])); n > 0 {
				out.WriteString(escapeJSON(text))
				redacted += n

				continue
			}
		}

		out.Write(line[v.start:v.end])
	}

	out.WriteString("}\n")

	return out.Bytes(), redacted
}
