package postgres

import (
	"bytes"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// logRedaction is what a log tail replaces in each event before writing it: the values
// in the SQL the event quotes and the values the event carries, never its names, codes
// or numbers. Each replacement is one redactedValue, and the block's redacted= counts
// them. An event is otherwise written as read: in csvlog and jsonlog only the fields
// that changed are re-encoded, the way the server encodes them.
type logRedaction struct {
	// deadlockReport reads DETAIL as a deadlock report: its lock lines are kept, and so
	// is each process's statement, less its values. A report in another shape keeps
	// only the lock lines it has: csvlog and jsonlog take a translated report by its
	// code, where no English shape would find the SQL in it.
	deadlockReport bool

	// plans reads the message as an auto_explain entry: its first line, then a plan,
	// whose constants the plan rules replace.
	plans bool

	// translated replaces every field but the SQL and a logged plan whole, since the
	// rules that find values in a message know English only.
	translated bool

	// allLevels also reads the shapes entries below ERROR carry values in: logged SQL,
	// a prepared statement's parameters and text, a plan, a changed setting, and a
	// replication conflict's rows.
	allLevels bool
}

// inLanguage returns a copy of the rules for a log whose settings are s.
func (r *logRedaction) inLanguage(s logSettings) *logRedaction {
	rules := *r
	rules.translated = !s.english()

	return &rules
}

// englishLanguage reports whether lc_messages, set at source, says the server writes
// its log in English. Only a value set for the whole server says that: one set for
// roles, a database or a session says nothing of what the other sessions write.
func englishLanguage(lcMessages, source string) bool {
	return englishLocale(lcMessages) && slices.Contains(serverSources, source)
}

// serverSources are the pg_settings sources of a value set for the whole server.
var serverSources = []string{"default", "configuration file", "command line"}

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

// logField is the part of an entry a text belongs to, which decides what is replaced.
type logField int

const (
	fieldMessage logField = iota
	fieldDetail
	fieldHint
	fieldInternalQuery
	fieldContext
	fieldStatement
	fieldLocation
	fieldBacktrace
)

// backtraceKeyword opens the stack a server built with backtrace_functions writes in
// stderr: function names and addresses, kept as written.
const backtraceKeyword = "BACKTRACE"

// field redacts one field's text. Lines within it are separated by "\n", whatever the
// format writes between them. sqlstate is the entry's code where the format carries
// one, and empty where it does not.
func (r *logRedaction) field(sqlstate string, kind logField, text string) (string, int) {
	return r.redactField(sqlstate, kind, text, false)
}

// cutField is field for the last field of an event the tail cut at its line cap: the
// field's value has no end, so no shape that needs one finds it.
func (r *logRedaction) cutField(sqlstate string, kind logField, text string) (string, int) {
	return r.redactField(sqlstate, kind, text, true)
}

func (r *logRedaction) redactField(sqlstate string, kind logField, text string, cut bool) (string, int) {
	if text == "" {
		return text, 0
	}

	switch {
	case kind == fieldBacktrace:
		return text, 0

	case kind == fieldStatement || kind == fieldInternalQuery:
		return redactLiterals(text)

	case kind == fieldMessage && r.plans:
		return redactPlanEntry(text)

	case r.translated:
		return wholeField(sqlstate, kind, text)
	}

	if r.allLevels {
		if redacted, n, ok := redactLoggedField(kind, text); ok {
			return redacted, n
		}
	}

	switch kind {
	case fieldMessage:
		return redactMessage(text, cut)

	case fieldContext:
		return redactContext(text)

	case fieldDetail:
		if r.deadlockReport {
			return redactDeadlockReport(text)
		}

		return redactDetail(sqlstate, text, cut)
	}

	return text, 0
}

// wholeField replaces a field whole. A message keeps the code a verbose stderr log
// writes before it.
func wholeField(sqlstate string, kind logField, text string) (string, int) {
	if code := sqlstate + ": "; kind == fieldMessage && sqlstate != "" && strings.HasPrefix(text, code) {
		return code + redactedValue, 1
	}

	return redactedValue, 1
}

// redactOpenValue replaces a cut field from where its value opens, at a quote or a
// parenthesis, to its end; the opening stays, as an open string's quote does.
func redactOpenValue(text string) (string, int) {
	at := strings.IndexAny(text, `"(`)
	if at < 0 {
		return text, 0
	}

	return text[:at+1] + redactedValue, 1
}

// event redacts one copied event in the format it was read in.
func (r *logRedaction) event(event []byte, format logFormat) ([]byte, int) {
	switch format {
	case logFormatCSV:
		return r.csvRecord(event)

	case logFormatJSON:
		return r.jsonRecord(event)
	}

	return r.stderrEvent(event, endWhole)
}

// eventEnd is how the tail left an event's last field.
type eventEnd int

const (
	// endWhole: the next entry's first line followed it.
	endWhole eventEnd = iota

	// endCut: a cap, or the read, cut it inside a line.
	endCut

	// endUnproven: the read stopped at a line's end, and the server may still be writing it.
	endUnproven
)

// endedEvent is event for one whose end the tail did not see. Only a stderr entry's can
// differ: a csvlog or jsonlog record that is not whole is not split into fields at all.
func (r *logRedaction) endedEvent(event []byte, format logFormat, end eventEnd) ([]byte, int) {
	if format != logFormatStderr {
		return r.event(event, format)
	}

	return r.stderrEvent(event, end)
}

// leftOpen reports a message or DETAIL whose quotes or parentheses do not pair: the value
// one of them opened has not ended.
func leftOpen(f stderrField) bool {
	if f.kind != fieldMessage && f.kind != fieldDetail {
		return false
	}

	text := strings.Join(f.text, "\n")

	return strings.Count(text, `"`)%2 == 1 || strings.Count(text, "(") > strings.Count(text, ")")
}

// unsplit replaces whole an event whose fields can't be told apart.
func (*logRedaction) unsplit([]byte) ([]byte, int) {
	return []byte(redactedValue + "\n"), 1
}

// redactShapes replaces the values in the first shape s is in: every group of a shape
// is a value.
func redactShapes(shapes []*regexp.Regexp, s string) (string, int) {
	for _, shape := range shapes {
		at := shape.FindStringSubmatchIndex(s)
		if at == nil {
			continue
		}

		var out strings.Builder

		copied, redacted := 0, 0

		for group := 2; group < len(at); group += 2 {
			if at[group] < 0 {
				continue
			}

			out.WriteString(s[copied:at[group]])
			out.WriteString(redactedValue)

			copied = at[group+1]
			redacted++
		}

		out.WriteString(s[copied:])

		return out.String(), redacted
	}

	return s, 0
}

// messageValues are the error messages that quote a value from the statement or the
// data rather than a name. PostgreSQL quotes names and values alike, so only a known
// shape tells them apart: relation "orders" stays. English only, as every tail's
// matching is.
var messageValues = []*regexp.Regexp{
	regexp.MustCompile(`(?s)^invalid input syntax for (?:type )?[^:"]+: "(.*)"$`),
	regexp.MustCompile(`(?s)^invalid input value for enum [^:"]+: "(.*)"$`),
	regexp.MustCompile(`(?s)^value "(.*)" is out of range for type [^"]+$`),
	regexp.MustCompile(`(?s)^"(.*)" is out of range for type [^"]+$`),
	regexp.MustCompile(`(?s)^(?:date/time|interval) field value out of range: "(.*)"$`),
	regexp.MustCompile(`(?s)^(?:date|timestamp|time zone displacement) out of range: "(.*)"$`),
	regexp.MustCompile(`(?s)^invalid value "(.*)" for "[^"]*"$`),
	regexp.MustCompile(`(?s)^malformed (?:array|range|multirange|record) literal: "(.*)"$`),
	regexp.MustCompile(`(?s)^invalid byte sequence for encoding "[^"]+": (.+)$`),
	regexp.MustCompile(`(?s)^character with byte sequence (.+) in encoding "[^"]+" has no equivalent in encoding "[^"]+"$`),
	regexp.MustCompile(`(?s)^unterminated (?:quoted string|dollar-quoted string|bit string literal|hexadecimal string literal|/\* comment|quoted identifier) at or near "(.*)"$`),
	regexp.MustCompile(`(?s)^trailing junk after (?:numeric literal|parameter) at or near "(.*)"$`),
	regexp.MustCompile(`(?s)^syntax error at or near "((?:[EeBbXxNn]|[Uu]&)?'.*|\$.*|[0-9.].*)"$`),
	regexp.MustCompile(`(?s)^invalid value for parameter "[^"]+": "(.*)"$`),
	regexp.MustCompile(`(?s)^string is not a valid identifier: "(.*)"$`),
	regexp.MustCompile(`(?s)^invalid hexadecimal digit: "(.*)"$`),
	regexp.MustCompile(`(?s)^time zone "(.*)" not recognized$`),
	regexp.MustCompile(`(?s)^(?:syntax error|no operand|value is too big|word is too long|wrong position info) in ts(?:query|vector): "(.*)"$`),
	regexp.MustCompile(`(?s)^there is no escaped character: "(.*)"$`),
	regexp.MustCompile(`(?s)^invalid cidr value: "(.*)"$`),
	regexp.MustCompile(`(?s)^invalid octet value in "macaddr" value: "(.*)"$`),
	regexp.MustCompile(`(?s)^path element at position \d+ is not an integer: "(.*)"$`),
	regexp.MustCompile(`(?s)^argument "(.*)" of jsonpath item method \.\w+\(\) is invalid for type .+$`),
	regexp.MustCompile(`(?s)^\w+ format is not recognized: "(.*)"$`),
	regexp.MustCompile(`(?s)^duplicate JSON object key value: (.+)$`),

	// Last, any other message that ends on a quoted text after a colon, which is where
	// the server puts input it could not read. A name that ends a message this way goes
	// with it: replacing more is the safe side.
	regexp.MustCompile(`(?s)^.*?: "(.*)"$`),
}

// verbosePrefix is the code log_error_verbosity=verbose writes before a stderr message,
// and cursorSuffix where in the statement the error was, which stderr writes after it.
var (
	verbosePrefix = regexp.MustCompile(`^[0-9A-Z]{5}: `)
	cursorSuffix  = regexp.MustCompile(` at character \d+$`)
)

// pgErrorText is a server error as the driver renders it: level, message and code.
// translatedErrorText is one at a level word in any language, told from a client
// error by its code.
var (
	pgErrorText         = regexp.MustCompile(`^([A-Z]+: )(.*?)( \(SQLSTATE [0-9A-Z]{5}\))?$`)
	translatedErrorText = regexp.MustCompile(`(?s)^([^:]+: )(.*)( \(SQLSTATE [0-9A-Z]{5}\))$`)
)

// redactErrorText is redactMessage for an error the agent's own statement got, as an
// error= header carries it. Where the server's messages are not English, a server
// error's message is replaced whole.
func redactErrorText(text string, english bool) (string, int) {
	if !english {
		match := translatedErrorText.FindStringSubmatch(text)
		if match == nil {
			return text, 0
		}

		return match[1] + redactedValue + match[3], 1
	}

	match := pgErrorText.FindStringSubmatch(text)
	if match == nil {
		return text, 0
	}

	message, n := redactMessage(match[2], false)
	if n == 0 {
		return text, 0
	}

	return match[1] + message + match[3], n
}

func redactMessage(text string, cut bool) (string, int) {
	code := verbosePrefix.FindString(text)
	body := text[len(code):]
	cursor := cursorSuffix.FindString(body)

	redacted, n := redactShapes(messageValues, body[:len(body)-len(cursor)])
	if n == 0 && cut {
		return redactOpenValue(text)
	}

	if n == 0 {
		return text, 0
	}

	return code + redacted + cursor, n
}

// detailValues are the DETAIL texts that quote a key's or a row's values, the input the
// json parser stopped at, or libxml's message with the document around the error.
var detailValues = []*regexp.Regexp{
	regexp.MustCompile(`(?s)^Key \(.*?\)=\((.*)\) (?:already exists|is duplicated)\.$`),
	regexp.MustCompile(`(?s)^Key \(.*?\)=\((.*)\) is (?:not present in|still referenced from) table ".*"\.$`),
	regexp.MustCompile(`(?s)^Key \(.*?\)=\((.*)\) conflicts with (?:existing )?key \(.*?\)=\((.*)\)\.$`),
	regexp.MustCompile(`(?s)^Failing row contains \((.*)\)\.$`),
	regexp.MustCompile(`(?s)^Partition key of the failing row contains \(.*?\) = \((.*)\)\.$`),
	regexp.MustCompile(`(?s)^Token "(.*)" is invalid\.$`),
	regexp.MustCompile(`(?s)^Expected .*, but found "(.*)"\.$`),
	regexp.MustCompile(`(?s)^Escape sequence "(.*)" is invalid\.$`),
	regexp.MustCompile(`(?s)^line \d+: (.*)$`),
}

// detailTail is, as for a message, any other DETAIL that ends on a quoted text after a colon.
var detailTail = []*regexp.Regexp{regexp.MustCompile(`(?s)^.*?: "(.*)"\.?$`)}

// strictParameters opens the DETAIL plpgsql.print_strict_params writes: a function's
// variables, or its USING values, at an INTO STRICT failure.
const strictParameters = "parameters: "

func redactDetail(sqlstate, text string, cut bool) (string, int) {
	if conflictDetail.MatchString(text) {
		if redacted, n := redactRows(text, cut); n > 0 {
			return redacted, n
		}
	}

	if redacted, n := redactShapes(detailValues, text); n > 0 {
		return redacted, n
	}

	if list, found := strings.CutPrefix(text, strictParameters); found {
		if values, n := redactAssigned(variableName, list); n > 0 {
			return strictParameters + values, n
		}
	}

	// In no shape listed, every rule that fits applies: a quoted text at the end, then a
	// key's values wherever "(…)=(…)" stands, a translated one among them.
	redacted, quoted := redactShapes(detailTail, text)
	redacted, key := redactKey(redacted, cut)

	// An integrity violation's DETAIL names the key or row that broke it, in whatever
	// language the server writes, so one that shows no key is replaced whole.
	if key == 0 && (strings.HasPrefix(sqlstate, "23") || sqlstate == "44000") {
		return redactedValue, 1
	}

	if quoted+key == 0 && cut {
		return redactOpenValue(text)
	}

	return redacted, quoted + key
}

// loggedSQL is a message with SQL after its opening: a logged statement, a prepared one's
// parse, bind or execute (a name runs to its first ": "), or a pg_cron job's command.
var loggedSQL = regexp.MustCompile(`(?s)^(?:duration: \S+ ms +)?` +
	`(?:statement|cron job \d+ starting|(?:execute|parse|bind) (.*?)): (.*)$`)

// pgaudit's message: after its opening, csv fields that name the statement's class and
// object, then the statement and its parameters, and from some versions a row count.
const (
	auditOpening         = "AUDIT: "
	auditStatementIndex  = 7
	auditParametersIndex = 8
)

// auditMarkers are what pgaudit writes in place of a parameter list.
var auditMarkers = []string{"<none>", "<not logged>", "<previously logged>", "<long param suppressed>"}

// planMessage opens auto_explain's message, whose plan follows on the next line.
var planMessage = regexp.MustCompile(`^duration: \S+ ms +plan:\n`)

// settingValues are the messages a reload writes with a setting's new value, and with
// the token a configuration file could not be read at.
var settingValues = []*regexp.Regexp{
	regexp.MustCompile(`(?s)^parameter "[^"]*" changed to "(.*)"$`),
	regexp.MustCompile(`(?s)^syntax error in file "[^"]*" line \d+, near token "(.*)"$`),
}

// conflictDetail opens the DETAIL of a logical replication conflict, and conflictValues
// the first key or row it names. A row's values are written unquoted and can hold any
// text, so they run to the DETAIL's last parenthesis.
var (
	conflictDetail = regexp.MustCompile(`^(?:Could not (?:apply remote change|find the row to be (?:updated|deleted))|` +
		`(?:Updating|Deleting) the row that was modified|The row to be updated was deleted|Key already exists in unique index )`)
	conflictValues = regexp.MustCompile(`(?i)(?:key|local row|remote row|replica identity(?: full)?) \(`)
)

// Prepared statements' DETAILs: the bind values, "Parameters:" from 17, and the text a
// prepared statement was made from, after an EXECUTE sent as SQL.
const (
	parameterList         = "Parameters: "
	preparedStatementText = "prepare: "
)

// redactLoggedField applies the rules for the shapes entries below ERROR carry values
// in, and reports whether text is in one of them.
func redactLoggedField(kind logField, text string) (string, int, bool) {
	switch kind {
	case fieldMessage:
		if redacted, n, ok := redactLoggedMessage(text); ok {
			return redacted, n, true
		}

		// A verbose stderr log writes the code before the message; pgaudit's opening has
		// the same shape, so the message is read as written first.
		if code := verbosePrefix.FindString(text); code != "" {
			redacted, n, ok := redactLoggedMessage(text[len(code):])

			return code + redacted, n, ok
		}

	case fieldDetail:
		if deadlockWait.MatchString(firstLine(text)) {
			redacted, n := redactDeadlockReport(text)

			return redacted, n, true
		}

		for _, opening := range []string{parameterList, strictParameters} {
			if list, found := strings.CutPrefix(text, opening); found {
				values, n := redactAssigned(variableName, list)

				return opening + values, n, true
			}
		}

		if sql, found := strings.CutPrefix(text, preparedStatementText); found {
			redacted, n := redactLiterals(sql)

			return preparedStatementText + redacted, n, true
		}
	}

	return text, 0, false
}

// redactLoggedMessage is redactLoggedField for a message, after its code.
func redactLoggedMessage(text string) (string, int, bool) {
	if fields, found := strings.CutPrefix(text, auditOpening); found {
		redacted, n := redactAuditFields(fields)

		return auditOpening + redacted, n, true
	}

	if planMessage.MatchString(text) {
		redacted, n := redactPlanEntry(text)

		return redacted, n, true
	}

	if at := loggedSQL.FindStringSubmatchIndex(text); at != nil {
		named, head, sql := at[2] >= 0, text[:at[4]], text[at[4]:]

		// A quote in a statement's name can pair with a value's, so SQL that ends open
		// after a name is replaced whole.
		if named && endsOpen(sql) {
			return head + redactedValue, 1, true
		}

		redacted, n := redactLiterals(sql)

		return head + redacted, n, true
	}

	if redacted, n := redactShapes(settingValues, text); n > 0 {
		return redacted, n, true
	}

	return text, 0, false
}

// redactAuditFields redacts a pgaudit entry's statement by the SQL rules and its parameter
// list whole; where the fields cannot be read, only those before the statement are kept.
func redactAuditFields(fields string) (string, int) {
	spans, ok := csvFieldSpans([]byte(fields))
	if !ok || len(spans) <= auditParametersIndex {
		return auditHead(fields) + redactedValue, 1
	}

	statement, parameters := spans[auditStatementIndex], spans[auditParametersIndex]

	sql, redacted := redactLiterals(csvValue([]byte(fields), statement))
	if fields[statement[0]] == '"' {
		sql = `"` + strings.ReplaceAll(sql, `"`, `""`) + `"`
	}

	list := fields[parameters[0]:parameters[1]]
	if !slices.Contains(auditMarkers, list) {
		list = redactedValue
		redacted++
	}

	return fields[:statement[0]] + sql + "," + list + fields[parameters[1]:], redacted
}

// auditHead is an audit entry's fields before its statement, with the comma after
// them, or nothing where one of them is quoted or they are fewer.
func auditHead(fields string) string {
	end := 0

	for range auditStatementIndex {
		at := strings.IndexByte(fields[end:], ',')
		if at < 0 {
			return ""
		}

		end += at + 1
	}

	if strings.Contains(fields[:end], `"`) {
		return ""
	}

	return fields[:end]
}

// firstLine is text up to its first line break.
func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")

	return line
}

// redactRows replaces a conflict's keys and rows, from the first one's values to the last
// parenthesis, or to the end where there is none after them or the text was cut.
func redactRows(text string, cut bool) (string, int) {
	at := conflictValues.FindStringIndex(text)
	if at == nil {
		return text, 0
	}

	start := at[1]

	// A key's and a replica identity's column names are kept, as the key rule keeps them.
	if first := strings.ToLower(text[at[0]:start]); first == "key (" || first == "replica identity (" {
		if values := strings.Index(text[start:], ")=("); values >= 0 {
			start += values + len(")=(")
		}
	}

	end := strings.LastIndexByte(text, ')')
	if cut || end < start {
		return text[:start] + redactedValue, 1
	}

	return text[:start] + redactedValue + text[end:], 1
}

// redactKey replaces a key's values: from the first ")=(" to the last ")", or to the end
// where the text has none after it or was cut.
func redactKey(text string, cut bool) (string, int) {
	at := strings.Index(text, ")=(")
	if at < 0 {
		return text, 0
	}

	end := strings.LastIndexByte(text, ')')

	switch {
	case cut:
		return text[:at+3] + redactedValue, 1

	case end >= at+3:
		return text[:at+3] + redactedValue + text[end:], 1
	}

	return text, 0
}

// A deadlock report's DETAIL names each process's lock wait, then, in the same order,
// each process's statement, which may run over several lines.
var (
	deadlockWait  = regexp.MustCompile(`^Process (\d+) waits for .+; blocked by process \d+\.$`)
	deadlockQuery = regexp.MustCompile(`^Process \d+: `)
)

// redactDeadlockReport keeps the lock waits and each statement with its values
// replaced. A statement runs on until the next process's opens, so a line inside it
// that looks like any other is still its text.
func redactDeadlockReport(text string) (string, int) {
	lines := strings.Split(text, "\n")

	var pids []string

	for _, line := range lines {
		match := deadlockWait.FindStringSubmatch(line)
		if match == nil {
			break
		}

		pids = append(pids, match[1])
	}

	if len(pids) == 0 {
		return redactUnreadDeadlockReport(text)
	}

	out := append([]string(nil), lines[:len(pids)]...)
	rest := lines[len(pids):]
	redacted := 0

	for k := 0; k < len(pids) && len(rest) > 0; k++ {
		opening := "Process " + pids[k] + ": "
		if !strings.HasPrefix(rest[0], opening) {
			return redactUnreadDeadlockReport(text)
		}

		end := len(rest)

		if k+1 < len(pids) {
			end = nextProcessLine(rest, opening, "Process "+pids[k+1]+": ")
		}

		statement, n := redactLiterals(strings.TrimPrefix(strings.Join(rest[:end], "\n"), opening))
		out = append(out, opening+statement)
		redacted += n
		rest = rest[end:]
	}

	if redacted == 0 {
		return text, 0
	}

	return strings.Join(out, "\n"), redacted
}

// nextProcessLine is the line that opens the next process's statement: the first one
// after which the statement in rest[0] is not inside a string or comment. A statement the
// server cut short never closes, so then it is the first line that opens like one.
func nextProcessLine(rest []string, opening, next string) int {
	first := -1

	for end := 1; end < len(rest); end++ {
		if !strings.HasPrefix(rest[end], next) {
			continue
		}

		if first < 0 {
			first = end
		}

		if !endsOpen(strings.TrimPrefix(strings.Join(rest[:end], "\n"), opening)) {
			return end
		}
	}

	if first < 0 {
		return len(rest)
	}

	return first
}

// redactUnreadDeadlockReport is a report not in the order the server writes one: its
// lock waits are kept, each statement is replaced whole, and so is any other line.
func redactUnreadDeadlockReport(text string) (string, int) {
	var (
		out       []string
		redacted  int
		runningOn bool
	)

	for line := range strings.SplitSeq(text, "\n") {
		if deadlockWait.MatchString(line) {
			out = append(out, line)
			runningOn = false

			continue
		}

		if at := deadlockQuery.FindStringIndex(line); at != nil {
			out = append(out, line[:at[1]]+redactedValue)
			redacted++
			runningOn = true

			continue
		}

		// The line before was replaced, and its statement runs on into this one.
		if runningOn {
			continue
		}

		out = append(out, redactedValue)
		redacted++
		runningOn = true
	}

	if redacted == 0 {
		return text, 0
	}

	return strings.Join(out, "\n"), redacted
}

// CONTEXT holds one frame per line, innermost first. Frames that quote SQL text keep
// it less its values; frames that carry row data or parameter values have that part
// replaced; the rest name functions, relations and positions and are kept.
var (
	// contextValues are the frames whose text after the match is replaced, and what
	// closes that text: COPY's for a column's value or a whole line of input, and the
	// json parser's for the input around the error.
	contextValues = []struct {
		open  *regexp.Regexp
		close string
	}{
		{regexp.MustCompile(`^COPY .*?, line \d+(?:, column .*?)?: "`), `"`},
		{regexp.MustCompile(`^JSON data, line \d+: `), ""},
	}

	// contextSQL are the frames that carry SQL, and what closes it: SPI's quote the SQL a
	// function ran or an expression it evaluated (SQL expression up to 17, PL/pgSQL
	// expression from 18), and postgres_fdw's runs unquoted to the frame's end with the
	// SQL it sent the remote server.
	contextSQL = []struct {
		open  *regexp.Regexp
		close string
	}{
		{regexp.MustCompile(`^(?:SQL statement|SQL expression|PL/pgSQL expression|PL/pgSQL assignment) "`), `"`},
		{regexp.MustCompile(`^remote SQL command: `), ""},
	}

	// contextParameters is the extended protocol's frame for a portal's bind values.
	contextParameters = regexp.MustCompile(`^(?:unnamed portal|portal ".*?") (?:with parameters: |parameter )`)

	// contextFrame opens a frame, which ends a replaced one's text running on.
	contextFrame = regexp.MustCompile(`^(?:PL/pgSQL function |SQL function "|SQL statement "|SQL expression "|` +
		`PL/pgSQL expression "|PL/pgSQL assignment "|remote SQL command: |COPY |JSON data, line |unnamed portal |portal "|while |` +
		`automatic (?:vacuum|analyze) |parallel worker|writing block |processing remote data )`)
)

func redactContext(text string) (string, int) {
	lines := strings.Split(text, "\n")

	var (
		out       []string
		redacted  int
		runningOn bool

		// runningClose is what closes a replaced value, and last the line before.
		runningClose, last string
	)

	for i := 0; i < len(lines); i++ {
		line := lines[i]

		// A replaced frame's text can hold newlines; it runs until a line opens a frame
		// after the line that closed it.
		if runningOn && (!contextFrame.MatchString(line) || !strings.HasSuffix(last, runningClose)) {
			last = line

			continue
		}

		runningOn = false

		if frame, open, end, closing := sqlFrame(lines, i); open > 0 {
			// SQL not closed where its frame ends can't be told from what follows it.
			sql, closed := strings.CutSuffix(frame[open:], closing)

			n := 1
			if closed {
				sql, n = redactLiterals(sql)
			} else {
				sql = redactedValue
			}

			out = append(out, frame[:open]+sql+closing)
			redacted += n
			i = end - 1

			continue
		}

		last, runningClose = line, ""

		for _, frame := range contextValues {
			if at := frame.open.FindStringIndex(line); at != nil {
				line = line[:at[1]] + redactedValue + frame.close
				redacted++
				runningOn, runningClose = true, frame.close

				break
			}
		}

		if at := contextParameters.FindStringIndex(line); at != nil && !runningOn {
			// A bind value can hold line breaks, and a line in it can open like a frame.
			for i+1 < len(lines) && endsOpen(line[at[1]:]) {
				i++
				line += "\n" + lines[i]
			}

			values, n := redactParameterValues(line[at[1]:])
			line = line[:at[1]] + values
			redacted += n
			runningOn = n > 0
		}

		out = append(out, line)
	}

	if redacted == 0 {
		return text, 0
	}

	return strings.Join(out, "\n"), redacted
}

// sqlFrame is the frame lines[i] opens when it carries SQL: its text, where the SQL in
// it starts, the line after it, and what closes the SQL. The SQL can hold newlines, so
// it runs on until a line opens the next frame. open is 0 for any other frame.
func sqlFrame(lines []string, i int) (frame string, open, end int, closing string) {
	for _, sql := range contextSQL {
		at := sql.open.FindStringIndex(lines[i])
		if at == nil {
			continue
		}

		// The SQL runs on to the next frame, past a line of its own that only opens like one.
		end = i + 1
		for end < len(lines) && (!contextFrame.MatchString(lines[end]) ||
			!frameCloses(strings.Join(lines[i:end], "\n")[at[1]:], sql.close)) {
			end++
		}

		return strings.Join(lines[i:end], "\n"), at[1], end, sql.close
	}

	return lines[i], 0, i + 1, ""
}

// frameCloses reports SQL that ends where its frame does: on the frame's closing quote,
// where it has one, and outside any string or comment.
func frameCloses(sql, closing string) bool {
	body, closed := strings.CutSuffix(sql, closing)

	return closed && !endsOpen(body)
}

// parameterName is one "$<n> = " of a parameter list, and variableName one "<name> = "
// of a list that names variables too.
var (
	parameterName = regexp.MustCompile(`\$\d+ = `)
	variableName  = regexp.MustCompile(`[^ ,=']+ = `)
)

// redactParameterValues replaces each quoted value in "$1 = '…', $2 = NULL": the
// server doubles a quote inside a value, so a value holding ", $2 = " is still one
// value. NULL is not a value and stays. A quote left open runs to the end.
func redactParameterValues(s string) (string, int) {
	return redactAssigned(parameterName, s)
}

// redactAssigned is redactParameterValues for a list whose names match name.
func redactAssigned(name *regexp.Regexp, s string) (string, int) {
	var out strings.Builder

	redacted := 0

	for {
		at := name.FindStringIndex(s)
		if at == nil {
			out.WriteString(s)

			return out.String(), redacted
		}

		out.WriteString(s[:at[1]])
		s = s[at[1]:]

		if !strings.HasPrefix(s, "'") {
			continue
		}

		n, closed := quotedSpan(s)

		out.WriteString(redactedString(closed))
		redacted++

		s = s[n:]
	}
}

// quotedSpan is the length of the SQL string literal s opens with, both quotes included
// and a doubled quote read as one inside it, and whether it closes; an unterminated one
// runs to the end.
func quotedSpan(s string) (int, bool) {
	for i := 1; i < len(s); i++ {
		if s[i] != '\'' {
			continue
		}

		if i+1 < len(s) && s[i+1] == '\'' {
			i++

			continue
		}

		return i + 1, true
	}

	return len(s), false
}

// stderrFieldKinds maps each secondary keyword to its field.
var stderrFieldKinds = map[string]logField{
	"DETAIL":    fieldDetail,
	"HINT":      fieldHint,
	"QUERY":     fieldInternalQuery,
	"CONTEXT":   fieldContext,
	"STATEMENT": fieldStatement,
	"LOCATION":  fieldLocation,
}

// stderrField is one field of a stderr entry as read: head is its first line up to the
// text, raw its lines with their terminators, text their text without the TAB the
// server puts before each line after the first. otherEntryLine is the first line
// without that TAB, which belongs to another entry, or 0.
type stderrField struct {
	kind           logField
	head           string
	raw            []string
	text           []string
	otherEntryLine int
}

// stderrEvent splits the entry into its fields the way the matcher bounds it: a TAB
// line continues the field before it, and a line opening a secondary keyword starts
// the next. A field that changed is written again, its lines joined by a newline and a
// TAB as the server writes them; one that did not is copied.
func (r *logRedaction) stderrEvent(event []byte, end eventEnd) ([]byte, int) {
	lines := strings.SplitAfter(string(event), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	if len(lines) == 0 {
		return event, 0
	}

	first, _ := cutTerminator(lines[0])

	at, _, message := stderrSeverity(first)
	if at < 0 {
		return r.unsplit(event)
	}

	prefix := first[:at]
	sqlstate := strings.TrimSuffix(verbosePrefix.FindString(message), ": ")

	var (
		out      bytes.Buffer
		redacted int
	)

	field := stderrField{kind: fieldMessage, head: first[:len(first)-len(message)]}
	field.raw, field.text = []string{lines[0]}, []string{message}

	for _, line := range lines[1:] {
		body, _ := cutTerminator(line)

		if kind, head, text, ok := ownFieldLine(body, prefix); ok {
			redacted += r.writeStderrField(&out, sqlstate, field, false)

			field = stderrField{kind: kind, head: head}
			field.raw, field.text = []string{line}, []string{text}

			continue
		}

		if field.otherEntryLine == 0 && !strings.HasPrefix(body, "\t") {
			field.otherEntryLine = len(field.text)
		}

		field.raw = append(field.raw, line)
		field.text = append(field.text, strings.TrimPrefix(body, "\t"))
	}

	// A cut falls in the last field. One whose end is unproven is read as cut only where
	// it leaves a value open, so an entry that is whole is redacted as any other.
	cut := end == endCut || (end == endUnproven && leftOpen(field))

	redacted += r.writeStderrField(&out, sqlstate, field, cut)

	if redacted == 0 {
		return event, 0
	}

	return out.Bytes(), redacted
}

func (r *logRedaction) writeStderrField(out *bytes.Buffer, sqlstate string, f stderrField, cut bool) int {
	text, redacted := r.redactStderrField(sqlstate, f, cut)
	if redacted == 0 {
		for _, line := range f.raw {
			out.WriteString(line)
		}

		return 0
	}

	_, eol := cutTerminator(f.raw[0])
	if eol == "" {
		eol = "\n"
	}

	_, last := cutTerminator(f.raw[len(f.raw)-1])

	out.WriteString(f.head)
	out.WriteString(strings.ReplaceAll(text, "\n", eol+"\t"))
	out.WriteString(last)

	return redacted
}

// redactStderrField redacts one field of a stderr entry. Its lines from the first without
// the server's TAB are another entry's and become one value, where the field is not whole.
func (r *logRedaction) redactStderrField(sqlstate string, f stderrField, cut bool) (string, int) {
	sqlOrPlan := f.kind == fieldStatement || f.kind == fieldInternalQuery || (f.kind == fieldMessage && r.plans)
	otherLines := f.otherEntryLine > 0 && (sqlOrPlan || !r.translated)

	if !otherLines {
		return r.redactField(sqlstate, f.kind, strings.Join(f.text, "\n"), cut)
	}

	own, redacted := r.redactField(sqlstate, f.kind, strings.Join(f.text[:f.otherEntryLine], "\n"), false)

	return own + "\n" + redactedValue, redacted + 1
}

// ownFieldLine is stderrFieldLine for an entry's own lines, and its backtrace: a line
// without the entry's prefix opens no field, as it is another entry's.
func ownFieldLine(body, prefix string) (logField, string, string, bool) {
	at := prefixLength(body, prefix)
	if at < 0 {
		return 0, "", "", false
	}

	if rest, found := keywordAt(body[at:], []string{backtraceKeyword}); found {
		return fieldBacktrace, body[:len(body)-len(rest)], rest, true
	}

	return stderrFieldLine(body, prefix)
}

// stderrFieldLine reports whether a line opens a secondary field, as openStderrEntry
// reads one: at the entry's own prefix, whose digits %l changes from line to line, or,
// on a line without it, at the earliest keyword.
func stderrFieldLine(body, prefix string) (kind logField, head, text string, ok bool) {
	if strings.HasPrefix(body, "\t") {
		return 0, "", "", false
	}

	at := prefixLength(body, prefix)

	if at < 0 {
		at = keywordIndex(body, secondaryKeywords)
		if at < 0 {
			return 0, "", "", false
		}
	}

	for _, keyword := range secondaryKeywords {
		if rest, found := keywordAt(body[at:], []string{keyword}); found {
			return stderrFieldKinds[keyword], body[:len(body)-len(rest)], rest, true
		}
	}

	return 0, "", "", false
}

// cutTerminator splits a line from its "\n" or "\r\n".
func cutTerminator(line string) (body, eol string) {
	if body, found := strings.CutSuffix(line, "\r\n"); found {
		return body, "\r\n"
	}

	if body, found := strings.CutSuffix(line, "\n"); found {
		return body, "\n"
	}

	return line, ""
}

// csvFieldKinds are the columns that hold text an entry can carry values in.
var csvFieldKinds = map[int]logField{
	csvMessageIndex:       fieldMessage,
	csvDetailIndex:        fieldDetail,
	csvHintIndex:          fieldHint,
	csvInternalQueryIndex: fieldInternalQuery,
	csvContextIndex:       fieldContext,
	csvStatementIndex:     fieldStatement,
}

// csvRecord replaces text inside the record's fields. A field that changed is quoted
// again as csvlog quotes one; the other bytes are copied.
func (r *logRedaction) csvRecord(record []byte) ([]byte, int) {
	spans, ok := csvFieldSpans(record)
	if !ok || len(spans) <= csvMessageIndex {
		return r.unsplit(record)
	}

	var (
		out      bytes.Buffer
		redacted int
		copied   int
	)

	sqlstate := csvValue(record, spans[csvStateIndex])

	for i, span := range spans {
		kind, carries := csvFieldKinds[i]
		if !carries {
			continue
		}

		// Unquoted is empty: csvlog quotes every text it writes.
		if record[span[0]] != '"' {
			continue
		}

		text, n := r.field(sqlstate, kind, csvValue(record, span))
		if n == 0 {
			continue
		}

		out.Write(record[copied:span[0]])
		out.WriteString(`"` + strings.ReplaceAll(text, `"`, `""`) + `"`)

		copied = span[1]
		redacted += n
	}

	if redacted == 0 {
		return record, 0
	}

	out.Write(record[copied:])

	return out.Bytes(), redacted
}

// csvValue is a field's text, its quotes removed and a doubled quote read as one.
func csvValue(record []byte, span [2]int) string {
	raw := string(record[span[0]:span[1]])
	if !strings.HasPrefix(raw, `"`) {
		return raw
	}

	return strings.ReplaceAll(raw[1:len(raw)-1], `""`, `"`)
}

// csvFieldSpans splits one csvlog record into the byte spans of its fields, quotes
// included; the line terminator belongs to none. False when the record is not
// csvlog's shape: a quote left open, or bytes after a closing quote.
func csvFieldSpans(record []byte) ([][2]int, bool) {
	var spans [][2]int

	pos := 0

	for {
		start := pos

		if pos < len(record) && record[pos] == '"' {
			pos++

			for {
				at := bytes.IndexByte(record[pos:], '"')
				if at < 0 {
					return nil, false
				}

				pos += at + 1

				if pos < len(record) && record[pos] == '"' {
					pos++

					continue
				}

				break
			}
		} else {
			for pos < len(record) && record[pos] != ',' && record[pos] != '\n' && record[pos] != '\r' {
				pos++
			}
		}

		spans = append(spans, [2]int{start, pos})

		if pos < len(record) && record[pos] == ',' {
			pos++

			continue
		}

		rest := string(record[pos:])
		if rest != "" && rest != "\n" && rest != "\r\n" {
			return nil, false
		}

		return spans, true
	}
}

// jsonFieldKinds are the keys that hold text an entry can carry values in.
var jsonFieldKinds = map[string]logField{
	"message":        fieldMessage,
	"detail":         fieldDetail,
	"hint":           fieldHint,
	"internal_query": fieldInternalQuery,
	"context":        fieldContext,
	"statement":      fieldStatement,
}

// jsonRecord replaces text inside the line's values. A value that changed is escaped
// again as jsonlog escapes one; the other bytes are copied.
func (r *logRedaction) jsonRecord(line []byte) ([]byte, int) {
	values, ok := jsonValueSpans(line)
	if !ok {
		return r.unsplit(line)
	}

	var (
		out      bytes.Buffer
		redacted int
		copied   int
	)

	// Absent is 00000, as the matcher reads it.
	sqlstate := "00000"

	for _, v := range values {
		if v.key == "state_code" && line[v.start] == '"' {
			sqlstate = unescapeJSON(line[v.start+1 : v.end-1])
		}
	}

	for _, v := range values {
		kind, carries := jsonFieldKinds[v.key]
		if !carries || line[v.start] != '"' {
			continue
		}

		text, n := r.field(sqlstate, kind, unescapeJSON(line[v.start+1:v.end-1]))
		if n == 0 {
			continue
		}

		out.Write(line[copied:v.start])
		out.WriteString(escapeJSON(text))

		copied = v.end
		redacted += n
	}

	if redacted == 0 {
		return line, 0
	}

	out.Write(line[copied:])

	return out.Bytes(), redacted
}

// jsonValue is where one key's value sits in a line.
type jsonValue struct {
	key        string
	start, end int
}

// jsonValueSpans finds each top-level key's value in one JSON object. False when the
// line is not one object.
func jsonValueSpans(line []byte) ([]jsonValue, bool) {
	var values []jsonValue

	pos := skipJSONSpace(line, 0)
	if pos >= len(line) || line[pos] != '{' {
		return nil, false
	}

	pos = skipJSONSpace(line, pos+1)

	if pos < len(line) && line[pos] == '}' {
		return values, true
	}

	for {
		if pos >= len(line) || line[pos] != '"' {
			return nil, false
		}

		keyEnd, ok := jsonStringEnd(line, pos)
		if !ok {
			return nil, false
		}

		key := unescapeJSON(line[pos+1 : keyEnd-1])

		pos = skipJSONSpace(line, keyEnd)
		if pos >= len(line) || line[pos] != ':' {
			return nil, false
		}

		start := skipJSONSpace(line, pos+1)

		end, ok := jsonValueEnd(line, start)
		if !ok {
			return nil, false
		}

		values = append(values, jsonValue{key: key, start: start, end: end})

		pos = skipJSONSpace(line, end)
		if pos >= len(line) {
			return nil, false
		}

		switch line[pos] {
		case ',':
			pos = skipJSONSpace(line, pos+1)

		case '}':
			return values, true

		default:
			return nil, false
		}
	}
}

func skipJSONSpace(line []byte, pos int) int {
	for pos < len(line) && strings.IndexByte(" \t\r\n", line[pos]) >= 0 {
		pos++
	}

	return pos
}

// jsonStringEnd is the offset just past the string that opens at pos.
func jsonStringEnd(line []byte, pos int) (int, bool) {
	for i := pos + 1; i < len(line); i++ {
		switch line[i] {
		case '\\':
			i++

		case '"':
			return i + 1, true
		}
	}

	return 0, false
}

// jsonValueEnd is the offset just past the value that opens at pos: a string, an object
// or array (its strings skipped whole), or a number or literal.
func jsonValueEnd(line []byte, pos int) (int, bool) {
	if pos >= len(line) {
		return 0, false
	}

	switch line[pos] {
	case '"':
		return jsonStringEnd(line, pos)

	case '{', '[':
		depth := 0

		for i := pos; i < len(line); i++ {
			switch line[i] {
			case '"':
				end, ok := jsonStringEnd(line, i)
				if !ok {
					return 0, false
				}

				i = end - 1

			case '{', '[':
				depth++

			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}

		return 0, false
	}

	end := pos
	for end < len(line) && strings.IndexByte(",}] \t\r\n", line[end]) < 0 {
		end++
	}

	return end, end > pos
}

// unescapeJSON reads a JSON string's content. Bytes that are not an escape are kept as
// they are, so a log in a non-UTF-8 encoding keeps its bytes.
func unescapeJSON(s []byte) string {
	var out strings.Builder

	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			out.WriteByte(s[i])

			continue
		}

		i++

		switch s[i] {
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'u':
			r, n := unescapeJSONRune(s[i+1:])
			out.WriteRune(r)
			i += n
		default:
			out.WriteByte(s[i])
		}
	}

	return out.String()
}

// unescapeJSONRune reads the four hex digits after \u, and a second \u escape where the
// first is half of a surrogate pair. It returns how many bytes it read.
func unescapeJSONRune(s []byte) (rune, int) {
	if len(s) < 4 {
		return utf8.RuneError, 0
	}

	v, err := strconv.ParseUint(string(s[:4]), 16, 32)
	if err != nil {
		return utf8.RuneError, 0
	}

	r := rune(v)

	if r >= 0xd800 && r < 0xdc00 && len(s) >= 10 && s[4] == '\\' && s[5] == 'u' {
		if low, err := strconv.ParseUint(string(s[6:10]), 16, 32); err == nil && low >= 0xdc00 && low < 0xe000 {
			return (r-0xd800)<<10 + (rune(low) - 0xdc00) + 0x10000, 10
		}
	}

	return r, 4
}

// escapeJSON quotes s as jsonlog does: the two-character escapes, \u00xx for the other
// control characters, every other byte as it is.
func escapeJSON(s string) string {
	var out strings.Builder

	out.WriteByte('"')

	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		default:
			if c < ' ' {
				out.WriteString(`\u00`)
				out.WriteString(strconv.FormatUint(uint64(c)>>4, 16))
				out.WriteString(strconv.FormatUint(uint64(c)&0xf, 16))

				continue
			}

			out.WriteByte(c)
		}
	}

	out.WriteByte('"')

	return out.String()
}
