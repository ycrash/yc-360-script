package mysql

import (
	"regexp"
	"strings"
)

// redactedValue replaces one value; the same token the postgres capture writes.
const redactedValue = "<redacted>"

// redactStatement replaces the values and comment text in SQL, reading /*! */ bodies as
// SQL and double-quoted text as a string (ANSI_QUOTES is unknown); hints stay. A
// credential statement keeps only its first two words.
func redactStatement(s string) (string, int) {
	if head, ok := credentialStatement(s); ok {
		// Comments around the two words lose their text too.
		head, n := redactValues(head)

		return head + " " + redactedValue, n + 1
	}

	return redactValues(s)
}

// credentialStatements open with the words of a statement that carries a password.
var credentialStatements = [][]string{
	{"CREATE", "USER"},
	{"ALTER", "USER"},
	{"SET", "PASSWORD"},
	{"CHANGE", "MASTER"},
	{"CHANGE", "REPLICATION"},
	{"START", "SLAVE"},
	{"START", "REPLICA"},
	{"START", "GROUP_REPLICATION"},
	{"CREATE", "SERVER"},
	{"ALTER", "SERVER"},
}

// credentialStatement reports a credential-setting statement and the head it keeps.
func credentialStatement(s string) (string, bool) {
	words := make([]string, 0, 2)
	at := skipToWord(s, 0)

	for len(words) < 2 && at < len(s) {
		n := nameLength(s[at:])
		if n == 0 {
			break
		}

		words = append(words, strings.ToUpper(s[at:at+n]))
		at = skipToWord(s, at+n)
	}

	for _, statement := range credentialStatements {
		if len(words) == 2 && words[0] == statement[0] && words[1] == statement[1] {
			return strings.TrimRight(s[:at], " \t\r\n"), true
		}
	}

	return "", false
}

// skipToWord steps over whitespace, plain comments and the markers of an executable
// comment, whose body MySQL reads as SQL: CREATE /*!50000 USER */ is CREATE USER.
func skipToWord(s string, i int) int {
	for {
		i = skipSpaceAndComments(s, i)

		switch {
		case strings.HasPrefix(s[i:], "/*!"):
			i += 3
			for i < len(s) && isDigit(s[i]) {
				i++
			}

		case strings.HasPrefix(s[i:], "*/"):
			i += 2

		default:
			return i
		}
	}
}

// skipSpaceAndComments steps over whitespace and plain comments from i.
func skipSpaceAndComments(s string, i int) int {
	for i < len(s) {
		switch {
		case isSpace(s[i]):
			i++

		case strings.HasPrefix(s[i:], "/*") && !strings.HasPrefix(s[i:], "/*!"):
			// A /*+ before the statement's first keyword is a comment, not a hint.
			i += blockCommentLength(s[i:])

		case s[i] == '#' || lineComment(s[i:]):
			i += lineLength(s[i:])

		default:
			return i
		}
	}

	return i
}

func redactValues(s string) (string, int) { return redactText(s, false) }

// redactPlanText is redactValues for a string of a plan. MySQL writes those itself, and
// numbers the statement's query blocks in them, /* select#2 */ and select #2: no value,
// and what ties a step of the plan to its part of the statement. Both stay.
func redactPlanText(s string) (string, int) { return redactText(s, true) }

// blockComment is the comment MySQL opens a query block with in a plan.
var blockComment = regexp.MustCompile(`^/\* select#\d+ \*/$`)

// blockReferenceLength is the length of the "#2" at s[i:] when it follows "select ", as a
// plan refers to a query block, and 0 otherwise.
func blockReferenceLength(s string, i int) int {
	const word = "select "

	if i < len(word) || !strings.EqualFold(s[i-len(word):i], word) {
		return 0
	}

	n := 1
	for i+n < len(s) && isDigit(s[i+n]) {
		n++
	}

	if n == 1 {
		return 0
	}

	return n
}

func redactText(s string, plan bool) (string, int) {
	var out strings.Builder

	out.Grow(len(s))

	redacted := 0

	// executable counts the /*! comments open: their */ ends one, not a comment.
	executable := 0

	// hintAllowed: the last token is a keyword MySQL reads a hint after, with only
	// whitespace since.
	hintAllowed := false

	for i := 0; i < len(s); {
		afterName := i > 0 && isNameByte(s[i-1])
		c := s[i]

		if isSpace(c) {
			out.WriteByte(c)
			i++

			continue
		}

		allowed := hintAllowed
		hintAllowed = false

		switch {
		case executable > 0 && strings.HasPrefix(s[i:], "*/"):
			out.WriteString("*/")
			executable--
			i += 2

		case strings.HasPrefix(s[i:], "/*!"):
			// The version that gates the body is part of the comment, not a value.
			n := 3
			for i+n < len(s) && isDigit(s[i+n]) {
				n++
			}

			out.WriteString(s[i : i+n])
			executable++
			i += n

		case allowed && strings.HasPrefix(s[i:], "/*+") && blockCommentClosed(s[i:]):
			// A hint holds names and settings, not values. Anywhere else MySQL reads
			// /*+ as a comment.
			n := blockCommentLength(s[i:])
			out.WriteString(s[i : i+n])
			i += n

		case plan && strings.HasPrefix(s[i:], "/*") && blockComment.MatchString(s[i:i+blockCommentLength(s[i:])]):
			n := blockCommentLength(s[i:])
			out.WriteString(s[i : i+n])
			i += n

		case strings.HasPrefix(s[i:], "/*"):
			n := blockCommentLength(s[i:])

			closing := ""
			if blockCommentClosed(s[i:]) {
				closing = "*/"
			}

			text, k := redactedComment(s[i:i+n], "/*", closing)
			out.WriteString(text)
			redacted += k
			i += n

		case plan && c == '#' && blockReferenceLength(s, i) > 0:
			n := blockReferenceLength(s, i)
			out.WriteString(s[i : i+n])
			i += n

		case c == '#' || lineComment(s[i:]):
			// The marker keeps the space that makes "-- " a comment.
			opening := s[i : i+min(len(s)-i, 3)]
			if c == '#' {
				opening = "#"
			}

			// A CR before the newline belongs to the line ending.
			comment := strings.TrimSuffix(s[i:i+lineLength(s[i:])], "\r")
			if len(comment) < len(opening) {
				opening = comment
			}

			text, k := redactedComment(comment, opening, "")
			out.WriteString(text)
			redacted += k
			i += len(comment)

		case c == '`':
			n, closed := quotedSpan(s[i:], '`', false)

			if closed {
				out.WriteString(s[i : i+n])
			} else {
				// A name the text leaves open may hold what follows it, so it goes to the end.
				out.WriteString("`" + redactedValue)
				redacted++
			}

			i += n

		case c == '\'' || c == '"':
			out.WriteString(redactedLiteral(s[i:], c))
			redacted++
			i += literalLength(s[i:], c)

		case !afterName && literalPrefix(s[i:]) > 0:
			prefix := literalPrefix(s[i:])
			quote := s[i+prefix]

			out.WriteString(s[i:i+prefix] + redactedLiteral(s[i+prefix:], quote))
			redacted++
			i += prefix + literalLength(s[i+prefix:], quote)

		case !afterName && (isDigit(c) || (c == '.' && i+1 < len(s) && isDigit(s[i+1]))):
			// MySQL allows names starting with a digit, like 1st_quarter. Digits with an
			// exponent are a number whatever follows them (1e3abc is 1e3, then abc),
			// except right after an unquoted qualifier's dot, where the server reads a name.
			n := numberLength(s[i:])
			qualified := i > 1 && s[i-1] == '.' && isNameByte(s[i-2])

			if word := nameLength(s[i:]); word > n && (qualified || exponentLength(s[i:]) == 0) {
				out.WriteString(s[i : i+word])
				i += word

				continue
			}

			out.WriteString(redactedValue)
			redacted++
			i += n

		case c == '@':
			// @var and @@sysvar are names.
			n := 1
			for i+n < len(s) && (s[i+n] == '@' || isNameByte(s[i+n])) {
				n++
			}

			out.WriteString(s[i : i+n])
			i += n

		case isNameByte(c):
			n := nameLength(s[i:])
			if n == 0 {
				n = 1
			}

			out.WriteString(s[i : i+n])
			hintAllowed = hintKeywords[strings.ToUpper(s[i:i+n])]
			i += n

		default:
			out.WriteByte(c)
			i++
		}
	}

	return out.String(), redacted
}

// redactedComment replaces a comment's text and keeps its markers (closing is empty when
// unclosed). An empty comment and the agent's own stay.
func redactedComment(comment, opening, closing string) (string, int) {
	text := comment[len(opening) : len(comment)-len(closing)]
	if comment == agentComment || strings.TrimSpace(text) == "" {
		return comment, 0
	}

	return opening + redactedValue + closing, 1
}

// redactedLiteral replaces the literal opening s, keeping its quotes. One that runs to the
// end of the text, left open or read two ways, gets no closing quote: the text never
// closed it.
func redactedLiteral(s string, quote byte) string {
	if _, closed := literalSpan(s, quote); closed {
		return string(quote) + redactedValue + string(quote)
	}

	return string(quote) + redactedValue
}

// literalLength is the length of the literal opening s. If it ends differently with
// and without NO_BACKSLASH_ESCAPES ('C:\dir\', 'O\'Brien'), it runs to the end.
func literalLength(s string, quote byte) int {
	n, _ := literalSpan(s, quote)

	return n
}

// literalSpan is literalLength and whether both readings close the literal there.
func literalSpan(s string, quote byte) (int, bool) {
	n, closed := quotedSpan(s, quote, true)

	m, plainClosed := quotedSpan(s, quote, false)
	if m != n {
		return len(s), false
	}

	return n, closed && plainClosed
}

// literalPrefix is the length of a literal prefix: X, B, N, or an introducer like _utf8mb4.
func literalPrefix(s string) int {
	if len(s) >= 2 && strings.IndexByte("XxBbNn", s[0]) >= 0 && (s[1] == '\'' || s[1] == '"') {
		return 1
	}

	if len(s) >= 2 && s[0] == '_' {
		n := nameLength(s)
		if n > 1 && n < len(s) && (s[n] == '\'' || s[n] == '"') {
			return n
		}
	}

	return 0
}

// quotedLength is the length of the quoted text opening s, quotes included;
// unterminated, it runs to the end.
func quotedLength(s string, quote byte, backslash bool) int {
	n, _ := quotedSpan(s, quote, backslash)

	return n
}

// quotedSpan is quotedLength and whether the text closes.
func quotedSpan(s string, quote byte, backslash bool) (int, bool) {
	for i := 1; i < len(s); i++ {
		switch {
		case backslash && s[i] == '\\':
			i++

		case s[i] == quote && i+1 < len(s) && s[i+1] == quote:
			i++

		case s[i] == quote:
			return i + 1, true
		}
	}

	return len(s), false
}

// numberLength is the length of the number opening s, including 0x and 0b forms.
func numberLength(s string) int {
	if len(s) > 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') && isHexDigit(s[2]) {
		n := 2
		for n < len(s) && isHexDigit(s[n]) {
			n++
		}

		return n
	}

	if len(s) > 2 && s[0] == '0' && (s[1] == 'b' || s[1] == 'B') && (s[2] == '0' || s[2] == '1') {
		n := 2
		for n < len(s) && (s[n] == '0' || s[n] == '1') {
			n++
		}

		return n
	}

	n := 0
	for n < len(s) && isDigit(s[n]) {
		n++
	}

	if n < len(s) && s[n] == '.' {
		n++
		for n < len(s) && isDigit(s[n]) {
			n++
		}
	}

	if n+1 < len(s) && (s[n] == 'e' || s[n] == 'E') {
		m := n + 1
		if s[m] == '+' || s[m] == '-' {
			m++
		}

		if m < len(s) && isDigit(s[m]) {
			for m < len(s) && isDigit(s[m]) {
				m++
			}

			n = m
		}
	}

	return n
}

// exponentLength is the length of the digits and exponent opening s (1e3), zero if s opens
// with anything else. The server reads those as a number even when a word follows directly.
func exponentLength(s string) int {
	n := 0
	for n < len(s) && isDigit(s[n]) {
		n++
	}

	if n == 0 || n+1 >= len(s) || (s[n] != 'e' && s[n] != 'E') || !isDigit(s[n+1]) {
		return 0
	}

	for n++; n < len(s) && isDigit(s[n]); n++ {
	}

	return n
}

// nameLength is the length of the unquoted name opening s, zero if none does.
func nameLength(s string) int {
	n := 0
	for n < len(s) && isNameByte(s[n]) {
		n++
	}

	return n
}

// lineComment: -- starts a comment only before whitespace or a control character.
func lineComment(s string) bool {
	return strings.HasPrefix(s, "--") && (len(s) == 2 || s[2] <= ' ')
}

// lineLength runs to the end of the line, its newline excluded.
func lineLength(s string) int {
	if n := strings.IndexByte(s, '\n'); n >= 0 {
		return n
	}

	return len(s)
}

// hintKeywords are the keywords an optimizer hint follows.
var hintKeywords = map[string]bool{"SELECT": true, "INSERT": true, "REPLACE": true, "UPDATE": true, "DELETE": true}

// blockCommentClosed reports a block comment opening s that closes.
func blockCommentClosed(s string) bool {
	n := blockCommentLength(s)

	return n >= 4 && strings.HasSuffix(s[:n], "*/")
}

// blockCommentLength runs to the comment's close, or the end.
func blockCommentLength(s string) int {
	if n := strings.Index(s[2:], "*/"); n >= 0 {
		return n + 4
	}

	return len(s)
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHexDigit(c byte) bool { return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') }

// isNameByte: letters, digits, _, $ and multi-byte character bytes.
func isNameByte(c byte) bool {
	return c == '_' || c == '$' || isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

// recordField is a record field in an InnoDB lock report; its hex and text are row values.
// A report cut by the cap on one value can end anywhere in the last one.
//
//	0: len 8; hex 8000000000000001; asc         ;;
var recordField = regexp.MustCompile(`^(\s*\d+: len \d+; hex )([0-9a-fA-F]*)(.*)$`)

// redactRecordField replaces a record field's bytes in both forms, as far as the line has
// them, and reports whether it replaced anything.
func redactRecordField(m []string) (string, bool) {
	const text = "; asc "

	switch head, bytes, rest := m[1], m[2], m[3]; {
	case strings.HasPrefix(rest, text) && strings.HasSuffix(rest, ";"):
		return head + redactedValue + text + redactedValue + ";;", true

	case strings.HasPrefix(rest, text):
		return head + redactedValue + text + redactedValue, true

	case bytes != "":
		return head + redactedValue, true

	default:
		return m[0], false
	}
}

// monitorLines are the lines InnoDB writes after a transaction's statement, matched whole:
// a line of the statement's own that only starts the same way doesn't end it.
var monitorLines = []*regexp.Regexp{
	regexp.MustCompile(`^RECORD LOCKS space id \d+ page no \d+ n bits \d+ index .+ of table .+ trx id \d+ lock`),
	regexp.MustCompile(`^TABLE LOCK table .+ trx id \d+ lock mode `),
	regexp.MustCompile(`^Record lock, heap no \d+ PHYSICAL RECORD: n_fields \d+;`),
	regexp.MustCompile(`^------- TRX HAS BEEN WAITING \d+ \w+ FOR THIS LOCK TO BE GRANTED:\s*$`),
	regexp.MustCompile(`^---TRANSACTION (\d+|\(0x[0-9a-f]+\)), `),
	regexp.MustCompile(`^TRANSACTION \d+, (ACTIVE|not started)`),
	regexp.MustCompile(`^\*\*\* (\(\d+\) )?[A-Z][A-Z ()]+:\s*$`),
	regexp.MustCompile(`^\*\*\* WE ROLL BACK TRANSACTION \(\d+\)\s*$`),
	regexp.MustCompile(`^Trx read view will not see trx with id >= \d+, sees < \d+\s*$`),
	regexp.MustCompile(`^LOCK WAIT \d+ lock struct\(s\), heap size \d+, \d+ row lock\(s\)`),
	regexp.MustCompile(`^mysql tables in use \d+, locked \d+\s*$`),
	regexp.MustCompile(`^Trx #rec lock waits \d+ #table lock waits \d+\s*$`),
	regexp.MustCompile(`^TOO DEEP OR LONG SEARCH IN THE LOCK TABLE WAITS-FOR GRAPH`),
}

// InnoDB prints at most monitorStatementBytes of a statement. Older 8.0 servers print 600
// in the transaction list, and elsewhere what fits monitorBufferBytes with the thread line.
const (
	monitorStatementBytes = 3000
	monitorListBytes      = 600
	monitorBufferBytes    = 1023

	// monitorCutSlack allows for the character a cut fell inside.
	monitorCutSlack = 8
)

// monitorCut reports whether InnoDB may have cut the statement it printed under thread:
// its length is one a cut leaves. A statement of any other length is whole.
func monitorCut(thread, statement string) bool {
	near := func(n, limit int) bool { return n >= limit-monitorCutSlack && n <= limit+monitorCutSlack }

	n := len(statement)

	return n >= monitorStatementBytes-monitorCutSlack || near(n, monitorListBytes) || near(len(thread)+1+n, monitorBufferBytes)
}

// insideValue reports whether s ends inside a string, a quoted name or a comment in both
// ways a string reads, with and without NO_BACKSLASH_ESCAPES.
func insideValue(s string) bool {
	return endsInside(s, true) && endsInside(s, false)
}

func endsInside(s string, backslash bool) bool {
	for i := 0; i < len(s); {
		c := s[i]

		switch {
		case c == '\'' || c == '"':
			n, closed := quotedSpan(s[i:], c, backslash)
			if !closed {
				return true
			}

			i += n

		case c == '`':
			n, closed := quotedSpan(s[i:], '`', false)
			if !closed {
				return true
			}

			i += n

		case strings.HasPrefix(s[i:], "/*!"):
			// An executable comment's body is SQL.
			i += 3

		case strings.HasPrefix(s[i:], "/*"):
			if !blockCommentClosed(s[i:]) {
				return true
			}

			i += blockCommentLength(s[i:])

		case c == '#' || lineComment(s[i:]):
			i += lineLength(s[i:])

		default:
			i++
		}
	}

	return false
}

// A section heading is a title between two rules; a rule alone can be a statement's line.
var (
	monitorRule  = regexp.MustCompile(`^[-=]{3,}\s*$`)
	monitorTitle = regexp.MustCompile(`^[A-Z][A-Z /]+$`)
)

// redactMonitorText redacts InnoDB monitor output: each statement after a thread line,
// its lines together, and each record field's bytes.
func redactMonitorText(text string) (string, int) {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	redacted := 0
	inStatement := false

	var (
		statement []string
		thread    string
	)

	// inValue: the statement so far is whole and ends inside a string, a quoted name or
	// a comment, so the next line is that value's, whatever it looks like.
	inValue := func() bool {
		if !inStatement || len(statement) == 0 {
			return false
		}

		text := strings.Join(statement, "\n")

		return !monitorCut(thread, text) && insideValue(text)
	}

	endStatement := func() {
		if len(statement) == 0 {
			return
		}

		text, n := redactStatement(strings.Join(statement, "\n"))
		out = append(out, text)
		redacted += n
		statement = statement[:0]
	}

	for i, line := range lines {
		if m := recordField.FindStringSubmatch(line); m != nil {
			if inValue() {
				statement = append(statement, line)

				continue
			}

			endStatement()

			field, replaced := redactRecordField(m)
			out = append(out, field)

			if replaced {
				redacted++
			}

			inStatement = false

			continue
		}

		trimmed := strings.TrimLeft(line, " \t")

		if isMonitorThreadLine(trimmed) {
			if inValue() {
				statement = append(statement, line)

				continue
			}

			endStatement()
			out = append(out, line)
			inStatement, thread = true, line

			continue
		}

		if !inStatement {
			out = append(out, line)

			continue
		}

		if statementEnds(lines, i) && !inValue() {
			endStatement()
			out = append(out, line)
			inStatement = false

			continue
		}

		statement = append(statement, line)
	}

	endStatement()

	return strings.Join(out, "\n"), redacted
}

// redactServerMessage redacts a replica's Last_*_Error. Values are embedded
// unescaped, so quotes don't pair:
//
//	Error 'Duplicate entry '42' for key 'orders.PRIMARY'' on query. Default database: 'app'. Query: 'INSERT ... VALUES (42, 'x')'
//
// Everything from the first quote to the last is replaced (to the end if the count
// is odd). Messages quoting only GTIDs are kept; a trailing Query: is redacted as SQL.
func redactServerMessage(s string) (string, int) {
	i := strings.Index(s, messageQuery)
	if i < 0 {
		return redactMessageText(s)
	}

	head, headRedacted := redactMessageText(s[:i+1])

	statement := s[i+len(messageQuery):]
	closing := ""

	if strings.HasSuffix(statement, "'") {
		statement, closing = statement[:len(statement)-1], "'"
	}

	statement, statementRedacted := redactStatement(statement)

	return head + messageQuery[1:] + statement + closing, headRedacted + statementRedacted
}

// messageQuery opens the statement in a statement-based failure.
const messageQuery = "'. Query: '"

// transactionName matches a GTID (tagged or not) or ANONYMOUS.
var transactionName = regexp.MustCompile(`^(?:ANONYMOUS|[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}(?::[A-Za-z_][A-Za-z0-9_]{0,31})?:[0-9]+)$`)

func redactMessageText(s string) (string, int) {
	quotes := messageQuotes(s)
	if len(quotes) == 0 {
		return s, 0
	}

	first, last := quotes[0], quotes[len(quotes)-1]

	if len(quotes)%2 == 1 {
		return s[:first+1] + redactedValue, 1
	}

	names := true

	for i := 0; i < len(quotes); i += 2 {
		names = names && transactionName.MatchString(s[quotes[i]+1:quotes[i+1]])
	}

	if names {
		return s, 0
	}

	return s[:first+1] + redactedValue + s[last:], 1
}

// messageQuotes are the offsets of quotes in s, skipping apostrophes between letters.
func messageQuotes(s string) []int {
	var quotes []int

	for i := range len(s) {
		if s[i] != '\'' {
			continue
		}

		if i > 0 && i+1 < len(s) && isLetter(s[i-1]) && isLetter(s[i+1]) {
			continue
		}

		quotes = append(quotes, i)
	}

	return quotes
}

func isLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// monitorThreadLine opens a transaction's statement (MySQL or MariaDB).
var monitorThreadLine = regexp.MustCompile(`^(MySQL|MariaDB) thread id \d+, OS thread handle \w+, query id \d+`)

// isMonitorThreadLine reports the line that opens a transaction's statement.
func isMonitorThreadLine(line string) bool { return monitorThreadLine.MatchString(line) }

// statementEnds reports a line InnoDB wrote rather than the statement before it: one of
// its own lines, a section heading, or an error-log entry.
func statementEnds(lines []string, i int) bool {
	line := strings.TrimLeft(lines[i], " \t")

	for _, shape := range monitorLines {
		if shape.MatchString(line) {
			return true
		}
	}

	if monitorRule.MatchString(line) && i+2 < len(lines) &&
		monitorTitle.MatchString(lines[i+1]) && monitorRule.MatchString(lines[i+2]) {
		return true
	}

	return hasLogPrefix(lines[i]) && logEntry.MatchString(lines[i])
}

// hasPlaceholder reports a ? outside literals, quoted names and comments.
func hasPlaceholder(s string) bool {
	for i := 0; i < len(s); {
		afterName := i > 0 && isNameByte(s[i-1])

		switch c := s[i]; {
		case strings.HasPrefix(s[i:], "/*!"):
			i += 3

		case strings.HasPrefix(s[i:], "/*"):
			i += blockCommentLength(s[i:])

		case c == '#' || lineComment(s[i:]):
			i += lineLength(s[i:])

		case c == '`':
			i += quotedLength(s[i:], '`', false)

		case c == '\'' || c == '"':
			i += quotedLength(s[i:], c, true)

		case !afterName && literalPrefix(s[i:]) > 0:
			prefix := literalPrefix(s[i:])
			i += prefix + quotedLength(s[i+prefix:], s[i+prefix], true)

		case c == '?':
			return true

		default:
			i++
		}
	}

	return false
}
