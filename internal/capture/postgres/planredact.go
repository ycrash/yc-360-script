package postgres

import (
	"regexp"
	"strings"
)

// planExpressionLabels are the plan properties whose value is an expression or SQL
// text, where a statement's constants appear. Every other property is a node's name, a
// figure such as a cost or a row count, or a setting, and is never touched.
var planExpressionLabels = []string{
	"Filter", "Index Cond", "Recheck Cond", "Join Filter", "Hash Cond", "Merge Cond",
	"TID Cond", "One-Time Filter", "Run Condition", "Order By", "Sort Key", "Presorted Key",
	"Group Key", "Hash Key", "Cache Key", "Output", "Function Call", "Table Function Call",
	"Sampling", "Sampling Parameters", "Repeatable Seed", "Conflict Filter", "Window", "Remote SQL",
	"Query Text",
}

// groupingKeyLabel is how a grouping set's keys are redacted, as Group Key is.
const groupingKeyLabel = "Group Key"

// planParametersLabel is auto_explain's list of the execution's bind values.
const planParametersLabel = "Query Parameters"

// planValue redacts one property's value.
func planValue(label, value string) (string, int) {
	if label == planParametersLabel {
		return redactParameterValues(value)
	}

	return redactLiterals(value)
}

// Each format's property line, built from the labels: text and YAML write a label as
// it is, JSON quotes it, and XML makes it a tag with its spaces as hyphens.
var (
	textPlanProperty = regexp.MustCompile(`^(\s*)(` + planLabelPattern(" ") + `): (.*)$`)
	yamlPlanProperty = regexp.MustCompile(`^(\s*(?:- )?)(` + planLabelPattern(" ") + `): (.*)$`)
	jsonPlanProperty = regexp.MustCompile(`^(\s*)"(` + planLabelPattern(" ") + `)": (.*)$`)
	xmlPlanProperty  = regexp.MustCompile(`^(\s*)<(` + planLabelPattern("-") + `)>(.*)$`)

	// yamlListItem is one element of a YAML list property: a JSON-escaped string, or a
	// list of them for one grouping set's keys. A cut plan can leave either open.
	yamlListItem = regexp.MustCompile(`^(\s*- )(".*|\[.*)$`)

	// Grouping sets list each set's keys as a list with no label of its own, under
	// Group Keys or Hash Keys; XML gives each key its own Group-Key element instead.
	jsonGroupingKeys = regexp.MustCompile(`^\s*"(?:Group|Hash) Keys": \[\s*$`)
	yamlGroupingKeys = regexp.MustCompile(`^\s*(?:- )?(?:Group|Hash) Keys:\s*$`)

	// planRoot is a text plan's root node, which ends auto_explain's Query Text: a node's
	// name at the start of a line and then its whole cost, which no line of SQL can hold
	// outside a string or a comment.
	planRoot = regexp.MustCompile(`^[A-Z].*  \(cost=\d+\.\d+\.\.\d+\.\d+ rows=[0-9.]+ width=\d+\)`)
)

func planLabelPattern(space string) string {
	labels := make([]string, 0, len(planExpressionLabels)+1)

	for _, label := range append([]string{planParametersLabel}, planExpressionLabels...) {
		labels = append(labels, regexp.QuoteMeta(strings.ReplaceAll(label, " ", space)))
	}

	return strings.Join(labels, "|")
}

// redactPlanEntry is an auto_explain entry's message: its first line says how long the
// execution took, and the plan follows.
func redactPlanEntry(text string) (string, int) {
	first, plan, found := strings.Cut(text, "\n")
	if !found {
		return text, 0
	}

	redacted, n := redactPlan(plan)
	if n == 0 {
		return text, 0
	}

	return first + "\n" + redacted, n
}

// redactPlan replaces the constants in a plan written in any of EXPLAIN's four formats,
// read from its first line: the agent's own EXPLAIN is text, and auto_explain can log
// each of them.
func redactPlan(plan string) (string, int) {
	lines := strings.Split(plan, "\n")

	out, redacted := planFormat(lines)(lines)
	if redacted == 0 {
		return plan, 0
	}

	return strings.Join(out, "\n"), redacted
}

// planFormat picks the format's redaction from the plan's first line.
func planFormat(lines []string) func([]string) ([]string, int) {
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		switch {
		case strings.HasPrefix(trimmed, "{"), strings.HasPrefix(trimmed, "["):
			return redactJSONPlan

		case strings.HasPrefix(trimmed, "<"):
			return redactXMLPlan

		case strings.HasPrefix(trimmed, `Query Text: "`), strings.HasPrefix(trimmed, "- Plan:"),
			strings.HasPrefix(trimmed, "Plan:"):
			return redactYAMLPlan
		}

		break
	}

	return redactTextPlan
}

// redactTextPlan: a property is one line, except auto_explain's Query Text, whose SQL
// keeps its own line breaks and runs to the parameters or the plan's root node. A Query
// Text with no node after it is taken to run to the end.
func redactTextPlan(lines []string) ([]string, int) {
	out := make([]string, 0, len(lines))
	redacted := 0

	for i := 0; i < len(lines); i++ {
		match := textPlanProperty.FindStringSubmatch(lines[i])
		if match == nil {
			out = append(out, lines[i])

			continue
		}

		head, label, value := match[1]+match[2]+": ", match[2], match[3]
		end := i + 1

		if label == "Query Text" {
			end = queryTextEnd(lines, i, value)
			value = strings.Join(append([]string{value}, lines[i+1:end]...), "\n")
		}

		// A constant can hold a line break, and the lines after it are still the value.
		for end < len(lines) && endsOpen(value) {
			value += "\n" + lines[end]
			end++
		}

		i = end - 1

		text, n := planValue(label, value)
		redacted += n

		out = append(out, strings.Split(head+text, "\n")...)
	}

	return out, redacted
}

// queryTextEnd is the line after auto_explain's Query Text, which opens at lines[at] with
// first. The SQL can hold a line that looks like a node's, a predicate on a column named
// cost or a plan kept in a string, so the plan starts at the first line shaped like a root
// node that the SQL does not run through; a string of the plan's own, after it, can hold
// such a line too. Where the SQL's strings never read as closed, it is the last such
// line. The parameters are the first such line before the root that the SQL does not
// run through.
func queryTextEnd(lines []string, at int, first string) int {
	root, last := -1, len(lines)
	sql := first

	for i := at + 1; i < len(lines); i++ {
		if planRoot.MatchString(lines[i]) {
			last = i

			if !endsOpen(sql) {
				root = i

				break
			}
		}

		sql += "\n" + lines[i]
	}

	if root < 0 {
		root = last
	}

	sql = first

	for i := at + 1; i < root; i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), planParametersLabel+": ") && !endsOpen(sql) {
			return i
		}

		sql += "\n" + lines[i]
	}

	return root
}

// redactJSONPlan: every string on a listed property's line is one value, a list's
// elements included; the value is escaped again as EXPLAIN escapes it.
func redactJSONPlan(lines []string) ([]string, int) {
	out := make([]string, len(lines))
	redacted := 0
	grouping := false

	for i, line := range lines {
		out[i] = line

		// A grouping set's keys: one list a line, up to the line that closes them.
		if grouping {
			trimmed := strings.TrimSpace(line)

			if strings.HasPrefix(trimmed, "[") {
				value, n := redactJSONStrings(line, func(s string) (string, int) { return planValue(groupingKeyLabel, s) })
				out[i] = value
				redacted += n

				continue
			}

			grouping = false
		}

		if jsonGroupingKeys.MatchString(line) {
			grouping = true

			continue
		}

		match := jsonPlanProperty.FindStringSubmatchIndex(line)
		if match == nil {
			continue
		}

		label := line[match[4]:match[5]]

		value, n := redactJSONStrings(line[match[6]:], func(s string) (string, int) { return planValue(label, s) })
		out[i] = line[:match[6]] + value
		redacted += n
	}

	return out, redacted
}

// redactJSONStrings rewrites each JSON string in s through redact and copies the rest.
// A string the text leaves open, where a cut fell inside it, is rewritten as far as it
// goes and gets no closing quote.
func redactJSONStrings(s string, redact func(string) (string, int)) (string, int) {
	var out strings.Builder

	redacted := 0

	for {
		at := strings.IndexByte(s, '"')
		if at < 0 {
			out.WriteString(s)

			return out.String(), redacted
		}

		end, ok := jsonStringEnd([]byte(s), at)
		if !ok {
			text, n := redact(unescapeJSON([]byte(s[at+1:])))
			if n == 0 {
				out.WriteString(s)

				return out.String(), redacted
			}

			out.WriteString(s[:at])
			out.WriteString(strings.TrimSuffix(escapeJSON(text), `"`))

			return out.String(), redacted + n
		}

		text, n := redact(unescapeJSON([]byte(s[at+1 : end-1])))

		out.WriteString(s[:at])

		if n > 0 {
			out.WriteString(escapeJSON(text))
		} else {
			out.WriteString(s[at:end])
		}

		redacted += n
		s = s[end:]
	}
}

// redactYAMLPlan: a listed property's value is a JSON-escaped string on its line, or,
// for a list, one on each of the lines after it.
func redactYAMLPlan(lines []string) ([]string, int) {
	out := make([]string, len(lines))
	redacted := 0
	list := ""

	for i, line := range lines {
		out[i] = line

		if list != "" {
			if item := yamlListItem.FindStringSubmatch(line); item != nil {
				value, n := redactJSONStrings(item[2], func(s string) (string, int) { return planValue(list, s) })
				out[i] = item[1] + value
				redacted += n

				continue
			}

			list = ""
		}

		if yamlGroupingKeys.MatchString(line) {
			list = groupingKeyLabel

			continue
		}

		match := yamlPlanProperty.FindStringSubmatch(line)
		if match == nil {
			continue
		}

		label, value := match[2], match[3]

		if strings.TrimSpace(value) == "" {
			list = label

			continue
		}

		redactedValue, n := redactJSONStrings(value, func(s string) (string, int) { return planValue(label, s) })
		out[i] = match[1] + label + ": " + redactedValue
		redacted += n
	}

	return out, redacted
}

// redactXMLPlan: a listed property's value is its element's text, which can run over
// lines (Query-Text), or, for a list, the text of each <Item> inside it.
func redactXMLPlan(lines []string) ([]string, int) {
	out := make([]string, 0, len(lines))
	redacted := 0

	for i := 0; i < len(lines); i++ {
		match := xmlPlanProperty.FindStringSubmatch(lines[i])
		if match == nil {
			out = append(out, lines[i])

			continue
		}

		indent, tag, rest := match[1], match[2], match[3]
		label := strings.ReplaceAll(tag, "-", " ")
		closing := "</" + tag + ">"

		// A list: an <Item> per element, then the closing tag on its own line.
		if strings.TrimSpace(rest) == "" && i+1 < len(lines) &&
			strings.HasPrefix(strings.TrimSpace(lines[i+1]), "<Item>") {
			out = append(out, lines[i])

			for i+1 < len(lines) && !strings.Contains(lines[i+1], closing) {
				i++

				// An item whose constant holds a line break runs on to its </Item>.
				item := lines[i]
				for strings.Contains(item, "<Item>") && !strings.Contains(item, "</Item>") && i+1 < len(lines) {
					i++
					item += "\n" + lines[i]
				}

				item, n := redactXMLItem(item, label)
				out = append(out, strings.Split(item, "\n")...)
				redacted += n
			}

			continue
		}

		// The element's text, up to its closing tag, however many lines on.
		end := i
		if !strings.Contains(rest, closing) {
			for end+1 < len(lines) {
				end++

				if strings.Contains(lines[end], closing) {
					break
				}
			}
		}

		element := strings.Join(append([]string{rest}, lines[i+1:end+1]...), "\n")

		value, after, found := strings.Cut(element, closing)
		if !found {
			after = ""
		}

		text, n := planValue(label, unescapeXML(value))
		if n == 0 {
			out = append(out, lines[i:end+1]...)
		} else {
			out = append(out, strings.Split(indent+"<"+tag+">"+escapeXML(text)+closing+after, "\n")...)
		}

		redacted += n
		i = end
	}

	return out, redacted
}

// redactXMLItem is one <Item> of a list property.
func redactXMLItem(line, label string) (string, int) {
	open := strings.Index(line, "<Item>")
	shut := strings.LastIndex(line, "</Item>")

	if open < 0 {
		return line, 0
	}

	// An item the plan leaves open runs to the end.
	if shut < open {
		shut = len(line)
	}

	text, n := planValue(label, unescapeXML(line[open+len("<Item>"):shut]))
	if n == 0 {
		return line, 0
	}

	return line[:open+len("<Item>")] + escapeXML(text) + line[shut:], n
}

// escapeXML and unescapeXML are EXPLAIN's XML escaping and its reverse.
var (
	xmlEscaper   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#x0d;")
	xmlUnescaper = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&#x0d;", "\r", "&quot;", `"`, "&apos;", "'", "&amp;", "&")
)

func escapeXML(s string) string { return xmlEscaper.Replace(s) }

func unescapeXML(s string) string { return xmlUnescaper.Replace(s) }

// redactLiterals replaces each string, number and comment text in SQL or a plan
// expression with <redacted>, keeping quotes, prefixes, dollar tags and comment markers.
// Names, $n parameters, keywords, casts and SubPlan/InitPlan numbers stay.
func redactLiterals(s string) (string, int) {
	var out strings.Builder

	redacted := 0

	for i := 0; i < len(s); {
		afterName := i > 0 && isNameByte(s[i-1])

		switch c := s[i]; {
		case c == '\'':
			n, closed := plainStringSpan(s[i:])

			out.WriteString(redactedString(closed))
			redacted++
			i += n

		case !afterName && stringPrefix(s[i:]) > 0:
			prefix := stringPrefix(s[i:])

			var (
				n      int
				closed bool
			)

			switch c {
			case 'E', 'e':
				n, closed = escapedSpan(s[i+prefix:])

			case 'N', 'n':
				n, closed = plainStringSpan(s[i+prefix:])

			default:
				n, closed = quotedSpan(s[i+prefix:])
			}

			out.WriteString(s[i:i+prefix] + redactedString(closed))
			redacted++
			i += prefix + n

		case c == '"':
			n, closed := quotedIdentifierSpan(s[i:])

			if closed {
				out.WriteString(s[i : i+n])
			} else {
				// A name the text leaves open may hold what follows it, so it goes to the end.
				out.WriteString(`"` + redactedValue)
				redacted++
			}

			i += n

		case c == '$' && i+1 < len(s) && isDigit(s[i+1]):
			n := 1
			for i+n < len(s) && isDigit(s[i+n]) {
				n++
			}

			out.WriteString(s[i : i+n])
			i += n

		case c == '$' && !afterName && dollarTag(s[i:]) != "":
			tag := dollarTag(s[i:])

			body := s[i+len(tag):]
			end := strings.Index(body, tag)

			redacted++

			if end < 0 {
				out.WriteString(tag + redactedValue)
				i = len(s)
			} else {
				out.WriteString(tag + redactedValue + tag)
				i += len(tag) + end + len(tag)
			}

		case strings.HasPrefix(s[i:], "--"):
			n := strings.IndexByte(s[i:], '\n')
			if n < 0 {
				n = len(s) - i
			}

			// A CR before the newline belongs to the line ending.
			comment := strings.TrimSuffix(s[i:i+n], "\r")

			text, k := redactedComment(comment, "--", "")
			out.WriteString(text)
			redacted += k
			i += len(comment)

		case strings.HasPrefix(s[i:], "/*"):
			n, closed := blockComment(s[i:])

			closing := ""
			if closed {
				closing = "*/"
			}

			text, k := redactedComment(s[i:i+n], "/*", closing)
			out.WriteString(text)
			redacted += k
			i += n

		case strings.HasPrefix(s[i:], "::"):
			n, open := castTypeSpan(s[i+2:])
			if open >= 0 {
				// A quoted type name the text leaves open goes to the end, as any open name does.
				out.WriteString(s[i:i+2+open] + `"` + redactedValue)
				redacted++
				i = len(s)

				continue
			}

			out.WriteString(s[i : i+2+n])
			i += 2 + n

		case isDigit(c) || (c == '.' && i+1 < len(s) && isDigit(s[i+1])):
			out.WriteString(redactedValue)
			redacted++
			i += numberLength(s[i:])

		case isNameStart(c):
			n := 1
			for i+n < len(s) && isNameByte(s[i+n]) {
				n++
			}

			word := s[i : i+n]
			i += n

			// SubPlan 1 and InitPlan 1 are the plan's own names for its parts.
			if word == "SubPlan" || word == "InitPlan" {
				for i+1 < len(s) && s[i] == ' ' && isDigit(s[i+1]) {
					n = 1
					for i+n < len(s) && isDigit(s[i+n]) {
						n++
					}

					word += s[i : i+n]
					i += n
				}
			}

			out.WriteString(word)

		default:
			out.WriteByte(c)
			i++
		}
	}

	if redacted == 0 {
		return s, 0
	}

	return out.String(), redacted
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isNameStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isNameByte(c byte) bool { return isNameStart(c) || isDigit(c) || c == '$' }

// stringPrefix is the length of E, B, X, N or U& when s opens a string literal with
// one, and 0 otherwise.
func stringPrefix(s string) int {
	if len(s) >= 2 && s[1] == '\'' && strings.IndexByte("EeBbXxNn", s[0]) >= 0 {
		return 1
	}

	if len(s) >= 3 && (s[0] == 'U' || s[0] == 'u') && s[1] == '&' && s[2] == '\'' {
		return 2
	}

	return 0
}

// plainStringSpan is the length of the '…' or N'…' literal s opens with, or all of s when
// standard_conforming_strings, which the text doesn't record, could end it elsewhere; and
// whether both readings close it there.
func plainStringSpan(s string) (int, bool) {
	n, closed := quotedSpan(s)

	m, escapedClosed := escapedSpan(s)
	if m != n {
		return len(s), false
	}

	return n, closed && escapedClosed
}

// redactedString is a replaced string literal. One that runs to the end of the text,
// left open or read two ways, gets no closing quote: the text never closed it.
func redactedString(closed bool) string {
	if closed {
		return "'" + redactedValue + "'"
	}

	return "'" + redactedValue
}

// escapedSpan is the length of the E'…' literal s opens with, where a backslash escapes
// the character after it, and whether it closes.
func escapedSpan(s string) (int, bool) {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++

		case '\'':
			if i+1 < len(s) && s[i+1] == '\'' {
				i++

				continue
			}

			return i + 1, true
		}
	}

	return len(s), false
}

// endsOpen reports whether s ends inside a string, a quoted name, a dollar quote or a
// block comment, so that the line after it is still part of the value. A plain string
// is read with standard_conforming_strings on: the server writes E'…' when it is off.
func endsOpen(s string) bool {
	for i := 0; i < len(s); {
		afterName := i > 0 && isNameByte(s[i-1])

		var (
			n      int
			closed = true
		)

		switch c := s[i]; {
		case c == '\'':
			n, closed = quotedSpan(s[i:])

		case !afterName && stringPrefix(s[i:]) > 0:
			prefix := stringPrefix(s[i:])

			if c == 'E' || c == 'e' {
				n, closed = escapedSpan(s[i+prefix:])
			} else {
				n, closed = quotedSpan(s[i+prefix:])
			}

			n += prefix

		case c == '"':
			n, closed = quotedIdentifierSpan(s[i:])

		case c == '$' && !afterName && dollarTag(s[i:]) != "":
			tag := dollarTag(s[i:])

			end := strings.Index(s[i+len(tag):], tag)
			n, closed = 2*len(tag)+end, end >= 0

		case strings.HasPrefix(s[i:], "--"):
			// A line comment ends with its line.
			n = strings.IndexByte(s[i:], '\n')
			if n < 0 {
				return false
			}

		case strings.HasPrefix(s[i:], "/*"):
			n, closed = blockComment(s[i:])

		case isNameStart(c):
			n = 1
			for i+n < len(s) && isNameByte(s[i+n]) {
				n++
			}

		default:
			n = 1
		}

		if !closed {
			return true
		}

		i += n
	}

	return false
}

// quotedIdentifierSpan is the length of the quoted identifier s opens with, a doubled
// quote being part of the name, and whether the name closes.
func quotedIdentifierSpan(s string) (int, bool) {
	for i := 1; i < len(s); i++ {
		if s[i] != '"' {
			continue
		}

		if i+1 < len(s) && s[i+1] == '"' {
			i++

			continue
		}

		return i + 1, true
	}

	return len(s), false
}

// dollarTag is the $tag$ or $$ s opens with, or empty.
func dollarTag(s string) string {
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '$':
			return s[:i+1]

		case isNameStart(c) || (i > 1 && isDigit(c)):
			continue
		}

		return ""
	}

	return ""
}

// listMark is what pg_stat_statements writes, from 18, for the constants of a list it kept
// only the first of: IN ($1 /*, ... */). It is the extension's own text and holds no value.
const listMark = "/*, ... */"

// redactedComment replaces a comment's text and keeps its markers (closing is empty when
// unclosed). An empty comment, the agent's own and pg_stat_statements' list mark stay.
func redactedComment(comment, opening, closing string) (string, int) {
	text := comment[len(opening) : len(comment)-len(closing)]
	if comment == agentComment || comment == listMark || strings.TrimSpace(text) == "" {
		return comment, 0
	}

	return opening + redactedValue + closing, 1
}

// blockComment is the length of the comment s opens with (comments nest), and whether it closes.
func blockComment(s string) (int, bool) {
	depth := 0

	for i := 0; i+1 < len(s); i++ {
		switch s[i : i+2] {
		case "/*":
			depth++
			i++

		case "*/":
			depth--
			i++

			if depth == 0 {
				return i + 1, true
			}
		}
	}

	return len(s), false
}

// numberLength is the length of the numeric literal s opens with: digits with
// underscores, a fraction, an exponent, or a 0x, 0o or 0b integer.
func numberLength(s string) int {
	if len(s) > 2 && s[0] == '0' && strings.IndexByte("xXoObB", s[1]) >= 0 {
		i := 2
		for i < len(s) && (isDigit(s[i]) || strings.IndexByte("abcdefABCDEF_", s[i]) >= 0) {
			i++
		}

		return i
	}

	i := 0
	for i < len(s) && (isDigit(s[i]) || s[i] == '_') {
		i++
	}

	if i < len(s) && s[i] == '.' && (i+1 >= len(s) || s[i+1] != '.') {
		i++

		for i < len(s) && (isDigit(s[i]) || s[i] == '_') {
			i++
		}
	}

	if i+1 < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if s[j] == '+' || s[j] == '-' {
			j++
		}

		if j < len(s) && isDigit(s[j]) {
			for j < len(s) && (isDigit(s[j]) || s[j] == '_') {
				j++
			}

			i = j
		}
	}

	return i
}

// castTypeWords are the words a type's name continues with after a space, as
// format_type writes them: character varying, double precision, timestamp with time
// zone.
var castTypeWords = []string{"varying", "precision", "with", "without", "time", "zone", "local"}

// castTypeSpan is the length of the type after a cast's "::": its name, qualified or
// quoted, its modifiers, such as varchar(20)'s or numeric(10,2)'s, and array brackets.
// open is where a quoted name that never closes starts, or -1.
func castTypeSpan(s string) (length, open int) {
	i := 0

	for {
		switch {
		case i < len(s) && s[i] == '"':
			n, closed := quotedIdentifierSpan(s[i:])
			if !closed {
				return len(s), i
			}

			i += n

		case i < len(s) && isNameStart(s[i]):
			for i < len(s) && isNameByte(s[i]) {
				i++
			}

		default:
			return i, -1
		}

		for {
			switch {
			case i < len(s) && s[i] == '.':
				i++

				if i < len(s) && s[i] == '"' {
					n, closed := quotedIdentifierSpan(s[i:])
					if !closed {
						return len(s), i
					}

					i += n
				} else {
					for i < len(s) && isNameByte(s[i]) {
						i++
					}
				}

				continue

			case i < len(s) && s[i] == '(':
				if n := typeModifierLength(s[i:]); n > 0 {
					i += n

					continue
				}

			case strings.HasPrefix(s[i:], "[]"):
				i += 2

				continue
			}

			break
		}

		next := ""

		for _, word := range castTypeWords {
			if strings.HasPrefix(s[i:], " "+word) &&
				(i+1+len(word) == len(s) || !isNameByte(s[i+1+len(word)])) {
				next = word

				break
			}
		}

		if next == "" {
			return i, -1
		}

		i++
	}
}

// typeModifierLength is the length of a "(20)" or "(10,2)" s opens with, or 0.
func typeModifierLength(s string) int {
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == ')':
			if i == 1 {
				return 0
			}

			return i + 1

		case isDigit(c), c == ',', c == ' ':
			continue
		}

		return 0
	}

	return 0
}
