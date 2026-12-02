package mysql

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"yc-agent/internal/capture/dbcore"
)

// Plan-capture limits (spec §5), the same on every engine.
const (
	// MaxPlansPerCapture bounds the plans a capture asks for.
	MaxPlansPerCapture = 5

	// MaxPlanBytes bounds one plan; a longer one is cut and written as TRUNCATED.
	MaxPlanBytes = 1 << 20

	// ExplainBudget is the time one plan is allowed. max_execution_time doesn't cover
	// EXPLAIN and a client deadline would close the connection, so lock_wait_timeout
	// enforces it; a slower plan is still written, as TIMEOUT.
	ExplainBudget = 2 * time.Second
)

// Explain modes; config accepts only all, and an omitted key is off.
const explainAll = "all"

// explainableVerbs open a statement EXPLAIN accepts and does not run.
var explainableVerbs = map[string]bool{
	"SELECT": true, "WITH": true, "TABLE": true, "INSERT": true, "REPLACE": true, "UPDATE": true, "DELETE": true,
}

// writeVerbs open a writing statement, whose EXPLAIN the read-only session refuses
// (error 1792, measured on the matrix).
var writeVerbs = map[string]bool{"INSERT": true, "REPLACE": true, "UPDATE": true, "DELETE": true}

// withVerbs are the statements a WITH can open.
var withVerbs = map[string]bool{"SELECT": true, "TABLE": true, "UPDATE": true, "DELETE": true}

// Why a candidate got no plan, as a skipped block's reason=.
const (
	explainReasonOwnStatement = "agent_statement"
	explainReasonNoSample     = "no_sample_text"
	explainReasonNotExplain   = "not_explainable"
	explainReasonCut          = "sample_text_cut"
	explainReasonReadOnly     = "read_only_session"

	// explainReasonPlanLimit: MaxPlansPerCapture reached; same reason as postgres.
	explainReasonPlanLimit = "plan_limit_reached"

	// explainReasonPlaceholder: ? markers EXPLAIN cannot parse (error 1064, measured).
	explainReasonPlaceholder = "placeholder"
)

// Explain is my_explain.txt: EXPLAIN FORMAT=JSON of each new digest's
// query_sample_text, at most MaxPlansPerCapture per capture, values redacted.
// Never EXPLAIN ANALYZE, which runs the statement.
type Explain struct {
	Interval time.Duration

	mode        string
	slowQueries *SlowQueries

	// database is the configured default schema, restored after a plan's USE.
	database string

	seen    map[string]bool
	plans   int
	textCap int
}

// NewExplain plans slowQueries' candidates; any mode but all captures no plans.
func NewExplain(mode string, slowQueries *SlowQueries, interval time.Duration, database string) *Explain {
	return &Explain{
		Interval:    interval,
		mode:        mode,
		slowQueries: slowQueries,
		database:    database,
		seen:        map[string]bool{},
	}
}

func (e *Explain) Artifact() Artifact {
	artifact := periodicArtifact("my_explain", ConnectionNormal, e.Interval)
	artifact.Format = dbcore.FormatText

	artifact.SampleBudget = DefaultSampleBudget + MaxPlansPerCapture*ExplainBudget

	return artifact
}

func (e *Explain) Sample(ctx context.Context, q Querier, w io.Writer, s SampleContext) error {
	artifact := e.Artifact()

	if e.mode != explainAll {
		return writeTextBlock(w, artifact, s, block{source: "explain"}, dbcore.Span{}, dbcore.StatusOK,
			[]dbcore.HeaderField{kv("reason", "explain_off")}, nil)
	}

	if s.Engine.PerformanceSchemaOff {
		return writeTextBlock(w, artifact, s, block{source: "explain"}, dbcore.Span{}, dbcore.StatusOK,
			[]dbcore.HeaderField{kv("reason", reasonPerformanceSchemaOff)}, nil)
	}

	candidates, read := e.slowQueries.Latest()

	var buf bytes.Buffer

	written := 0

	if read == s.Index {
		for _, candidate := range candidates {
			key := candidate.schema + "\x00" + candidate.digest
			if e.seen[key] {
				continue
			}

			e.seen[key] = true

			if err := e.explain(ctx, q, &buf, artifact, s, candidate); err != nil {
				return err
			}

			written++
		}
	}

	// Every sample writes a block, so samples can be counted.
	if written == 0 {
		fields := []dbcore.HeaderField{kv("reason", "no_new_digest"), kv("plans", strconv.Itoa(e.plans))}
		if read != s.Index {
			fields[0] = kv("reason", "slow_queries_unread")
		}

		if err := writeTextBlock(&buf, artifact, s, block{source: "explain"}, dbcore.Span{}, dbcore.StatusOK,
			fields, nil); err != nil {
			return err
		}
	}

	_, err := w.Write(buf.Bytes())

	return err
}

// explain writes one candidate's block: its plan, or why it has none.
func (e *Explain) explain(ctx context.Context, q Querier, w io.Writer, artifact Artifact, s SampleContext,
	c explainCandidate,
) error {
	fields := []dbcore.HeaderField{kv("schema_name", c.schema), kv("digest", c.digest), kv("mode", "ESTIMATED")}
	b := block{source: "explain"}

	reason := e.skipReason(ctx, q, s, c)
	if reason == "" && e.plans >= MaxPlansPerCapture {
		reason = explainReasonPlanLimit
	}

	if reason != "" {
		return writeTextBlock(w, artifact, s, b, dbcore.Span{}, dbcore.StatusOK,
			append(fields, kv("reason", reason)), nil)
	}

	e.plans++

	start := s.Now()

	// Resolve names in the digest's schema. FOR SCHEMA avoids a USE, which would file
	// the agent's later statements under the application's schema.
	statement := "EXPLAIN FORMAT=JSON " + c.text

	switch {
	case c.schema == "":

	case explainsForSchema(s.Engine):
		statement = "EXPLAIN FORMAT=JSON FOR SCHEMA " + quoteName(c.schema) + " " + c.text

	default:
		if err := readAll(ctx, q, "USE "+quoteName(c.schema)); err != nil {
			return writeTextBlock(w, artifact, s, b, dbcore.Span{Start: start, End: s.Now()}, readStatus(err),
				append(fields, kv("error", s.ErrorText(err))), nil)
		}

		defer e.restoreSchema(ctx, q)
	}

	res, err := read(ctx, q, s, block{query: statement, uncapped: true})
	reads := dbcore.Span{Start: start, End: s.Now()}

	switch {
	case err != nil && permissionDenied(err):
		return writeTextBlock(w, artifact, s, b, reads, dbcore.StatusOK,
			append(fields, kv("reason", reasonPermissionDenied), kv("error", s.ErrorText(err))), nil)

	case err != nil:
		// The statement is the application's, and the server's message can quote it.
		text, redacted := redactServerMessage(s.ErrorText(err))

		return writeTextBlock(w, artifact, s, b, reads, explainStatus(err),
			append(fields, kv("error", text), kv("redacted", strconv.Itoa(redacted))), nil)
	}

	var plan string
	if len(res.rows) > 0 && len(res.rows[0]) > 0 {
		plan = res.rows[0][0]
	}

	plan, redacted := redactPlan(plan)

	status := dbcore.StatusOK
	if reads.End.Sub(reads.Start) > ExplainBudget {
		status = dbcore.StatusTimeout
	}

	if len(plan) > MaxPlanBytes {
		plan = plan[:MaxPlanBytes]
		status = dbcore.StatusTruncated
	}

	return writeTextBlock(w, artifact, s, b, reads, status,
		append(fields, kv("redacted", strconv.Itoa(redacted))), []byte(plan))
}

// explainStatus: a lock wait timeout is ExplainBudget firing, so TIMEOUT, not ERROR.
func explainStatus(err error) string {
	if hasErrorNumber(err, errLockWaitTimeout) {
		return dbcore.StatusTimeout
	}

	return readStatus(err)
}

// skipReason is why a candidate gets no plan, empty when it gets one.
func (e *Explain) skipReason(ctx context.Context, q Querier, s SampleContext, c explainCandidate) string {
	switch {
	case c.text == "":
		return explainReasonNoSample

	case agentStatement(c.text):
		return explainReasonOwnStatement

	case !explainableVerbs[statementVerb(c.text)]:
		return explainReasonNotExplain

	case writeVerbs[statementVerb(c.text)]:
		return explainReasonReadOnly

	case hasPlaceholder(c.text):
		return explainReasonPlaceholder
	}

	// A sample cut at performance_schema_max_sql_text_length is not the statement.
	if e.textCap == 0 {
		if row, err := readRow(ctx, q, s, "SELECT @@performance_schema_max_sql_text_length"); err == nil {
			e.textCap, _ = strconv.Atoi(row[0])
		}
	}

	if e.textCap > 0 && len(c.text) >= e.textCap {
		return explainReasonCut
	}

	return ""
}

// statementVerb is a statement's upper-cased first word past comments and
// parentheses; for WITH, the verb after the CTEs. Empty for /*! ... */.
func statementVerb(s string) string {
	i := skipSpaceAndComments(s, 0)
	for i < len(s) && s[i] == '(' {
		i = skipSpaceAndComments(s, i+1)
	}

	n := nameLength(s[i:])

	verb := strings.ToUpper(s[i : i+n])
	if verb != "WITH" {
		return verb
	}

	return withVerb(s, i+n)
}

// withVerb is the first top-level verb after a WITH, or WITH if there is none.
func withVerb(s string, i int) string {
	depth := 0

	for i < len(s) {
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

		case literalPrefix(s[i:]) > 0:
			prefix := literalPrefix(s[i:])
			i += prefix + quotedLength(s[i+prefix:], s[i+prefix], true)

		case c == '(':
			depth++
			i++

		case c == ')':
			depth--
			i++

		case isNameByte(c):
			n := nameLength(s[i:])
			if word := strings.ToUpper(s[i : i+n]); depth == 0 && withVerbs[word] {
				return word
			}

			i += n

		default:
			i++
		}
	}

	return "WITH"
}

// explainsForSchema: EXPLAIN ... FOR SCHEMA works on 8.4+ (measured); not 8.0 or MariaDB.
func explainsForSchema(f Facts) bool {
	return f.Variant != VariantMariaDB && f.Version.AtLeast(8, 4, 0)
}

// restoreSchema undoes a plan's USE: back to the configured schema, else
// information_schema (MySQL can't return to no schema).
func (e *Explain) restoreSchema(ctx context.Context, q Querier) {
	schema := e.database
	if schema == "" {
		schema = "information_schema"
	}

	_ = readAll(ctx, q, "USE "+quoteName(schema))
}

// quoteName quotes an identifier for MySQL.
func quoteName(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// readAll runs a statement for its effect and drains it.
func readAll(ctx context.Context, q Querier, query string) error {
	ctx, cancel := statementContext(ctx)
	defer cancel()

	rows, err := q.Query(ctx, query)
	if err != nil {
		return err
	}

	defer rows.Close()

	for rows.Next() {
	}

	return rows.Err()
}

// planNameKeys hold names, structure or optimizer numbers and are kept; every other
// plan string is redacted, including keys a later version adds.
var planNameKeys = map[string]bool{
	// Tables, indexes and columns.
	"table_name": true, "schema_name": true, "index_name": true, "key": true, "possible_keys": true,
	"used_key_parts": true, "used_columns": true, "key_columns": true, "filter_columns": true,
	"partitions": true, "ref": true, "lookup_references": true,

	// Shape.
	"access_type": true, "index_access_type": true, "join_algorithm": true, "select_type": true,
	"query_type": true, "json_schema_version": true, "key_length": true,

	// Costs and estimates the first JSON format writes as strings.
	"query_cost": true, "read_cost": true, "eval_cost": true, "prefix_cost": true, "sort_cost": true,
	"data_read_per_join": true, "filtered": true,
}

// rewrittenAlias is a select-list alias in the statement MySQL 9's plan rewrites. MySQL
// names an expression without an alias after its own text, so a value in it comes back
// as a name: 'alice' AS `alice`.
var rewrittenAlias = regexp.MustCompile("(?i)\\bAS `(?:[^`]|``)*`")

// redactAliases replaces every alias in a rewritten statement; the expressions stay.
func redactAliases(s string) (string, int) {
	n := 0

	s = rewrittenAlias.ReplaceAllStringFunc(s, func(alias string) string {
		n++

		return alias[:len("AS ")] + "`" + redactedValue + "`"
	})

	return s, n
}

// planColumnKeys list a table's columns by name, and planReferenceKeys the columns a
// lookup reads from other tables, as table.column with no quoting.
var (
	planColumnKeys    = map[string]bool{"used_columns": true, "used_key_parts": true, "key_columns": true}
	planReferenceKeys = map[string]bool{"ref": true, "lookup_references": true}
)

// planTables is what a first pass over a plan learns about the tables in it.
type planTables struct {
	// own names the tables the plan builds for its statement: a derived table, a CTE or a
	// temporary one. The statement names their columns, one without an alias after its
	// expression's text, so those names can hold values. ownNodes are the plan's objects
	// that describe such a table, counted in the order objects open.
	own      map[string]bool
	ownNodes map[int]bool

	// base holds the columns each base table is known to have, under the name the plan
	// qualifies them with. A query block can give a base table the alias another block
	// gives a derived one, and these columns are the schema's.
	base map[string]map[string]bool
}

// planTable is one object of a plan that reads a table, as the object describes itself.
type planTable struct {
	ordinal      int
	table, alias string
	columns      []string

	// nested: a plan sits under it. schema: it names the table's schema, which only the
	// second JSON format does. operation: it is a node of that format. recursive: its
	// query block, in the first format, is a CTE's recursive part.
	nested, schema, operation, recursive bool
}

func readPlanTables(plan string) planTables {
	type frame struct {
		object bool
		key    string
		table  planTable

		queryBlock, recursive bool
	}

	var (
		stack   []frame
		found   []planTable
		ordinal int
	)

	for i := 0; i < len(plan); {
		switch c := plan[i]; c {
		case '{', '[':
			f := frame{object: c == '{'}

			if top := len(stack) - 1; top >= 0 {
				f.key = stack[top].key
				f.queryBlock = f.object && stack[top].object && f.key == "query_block"
			}

			if f.object {
				ordinal++
				f.key, f.table.ordinal = "", ordinal
			}

			stack = append(stack, f)
			i++

		case '}', ']':
			if top := len(stack) - 1; top >= 0 {
				f := stack[top]
				stack = stack[:top]

				if f.table.table != "" {
					for at := len(stack) - 1; at >= 0; at-- {
						if stack[at].queryBlock {
							f.table.recursive = stack[at].recursive

							break
						}
					}

					found = append(found, f.table)
				}
			}

			i++

		case '"':
			end := jsonStringEnd(plan, i)
			token := plan[i:end]
			i = end

			top := len(stack) - 1
			if top < 0 {
				continue
			}

			var text string
			_ = json.Unmarshal([]byte(token), &text)

			f := &stack[top]

			switch {
			case f.object && followedByColon(plan, i):
				f.key = text

				switch text {
				case "materialized_from_subquery", "inputs":
					f.table.nested = true

				case "schema_name":
					f.table.schema = true

				case "operation":
					f.table.operation = true

				case "recursive":
					f.recursive = true
				}

			case f.object && f.key == "table_name":
				f.table.table = text

			case f.object && f.key == "alias":
				f.table.alias = text

			case !f.object && planColumnKeys[f.key] && top > 0 && stack[top-1].object:
				stack[top-1].table.columns = append(stack[top-1].table.columns, text)
			}

		default:
			i++
		}
	}

	tables := planTables{own: map[string]bool{}, ownNodes: map[int]bool{}, base: map[string]map[string]bool{}}

	// A derived table or a CTE carries the plan that fills it, and a temporary table's
	// name is bracketed.
	built := func(t planTable) bool {
		return t.nested && !t.schema || strings.HasPrefix(t.table, "<")
	}

	for _, t := range found {
		if built(t) {
			tables.own[t.table] = true
		}
	}

	for _, t := range found {
		// Where a CTE reads itself it has no plan under it, only its name.
		if built(t) || tables.own[t.table] && !t.schema && (t.recursive || t.operation) {
			tables.ownNodes[t.ordinal] = true

			continue
		}

		name := t.alias
		if name == "" {
			name = t.table
		}

		if tables.base[name] == nil {
			tables.base[name] = map[string]bool{}
		}

		for _, column := range t.columns {
			tables.base[name][column] = true
		}
	}

	return tables
}

// ownColumn matches a column qualified by one of the plan's own tables, as each plan
// format writes one: `d`.`max(id)`, d.`max(id)` or d.total. Nil when there are none.
func (t planTables) ownColumn() *regexp.Regexp {
	if len(t.own) == 0 {
		return nil
	}

	quoted := make([]string, 0, len(t.own))
	for name := range t.own {
		quoted = append(quoted, regexp.QuoteMeta(name))
	}

	slices.Sort(quoted)

	const nameChar = `[0-9A-Za-z_$\x{80}-\x{10FFFF}]`

	return regexp.MustCompile("(^|[^0-9A-Za-z_$`.\\x{80}-\\x{10FFFF}])(`?)(" + strings.Join(quoted, "|") + ")(`?\\.)" +
		"(`(?:[^`]|``)*`|" + nameChar + "+)")
}

// redactColumns replaces each column that reference matches and keeps the table it is
// qualified with. A column a base table of that name is known to have stays.
func (t planTables) redactColumns(reference *regexp.Regexp, s string) (string, int) {
	if reference == nil {
		return s, 0
	}

	n := 0

	s = reference.ReplaceAllStringFunc(s, func(found string) string {
		parts := reference.FindStringSubmatch(found)
		table, column := parts[3], parts[5]

		quoted := strings.HasPrefix(column, "`")
		if quoted {
			column = strings.ReplaceAll(column[1:len(column)-1], "``", "`")
		}

		if t.base[table][column] {
			return found
		}

		n++

		if quoted {
			return parts[1] + parts[2] + table + parts[4] + "`" + redactedValue + "`"
		}

		return parts[1] + parts[2] + table + parts[4] + redactedValue
	})

	return s, n
}

// redactReference replaces the column of a table.column reference to one of the plan's
// own tables, as a lookup lists one, with no quoting.
func (t planTables) redactReference(reference string) (string, int) {
	for name := range t.own {
		column, found := strings.CutPrefix(reference, name+".")
		if found && !t.base[name][column] {
			return name + "." + redactedValue, 1
		}
	}

	return reference, 0
}

// quoteJSON encodes s as a JSON string, as the plan writes one.
func quoteJSON(s string) string {
	var quoted bytes.Buffer

	encoder := json.NewEncoder(&quoted)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(s)

	return strings.TrimSuffix(quoted.String(), "\n")
}

// redactPlan redacts a JSON plan's strings outside planNameKeys, keeping its layout
// and numbers and MySQL's own numbering of the query blocks, and the columns of the
// tables the plan builds for the statement wherever they are named.
func redactPlan(plan string) (string, int) {
	var out strings.Builder

	out.Grow(len(plan))

	// Each open object or array, with the key its strings fall under and whether it
	// describes a table the plan builds.
	type frame struct {
		object bool
		key    string
		own    bool
	}

	var stack []frame

	tables := readPlanTables(plan)
	reference := tables.ownColumn()

	redacted := 0
	ordinal := 0

	for i := 0; i < len(plan); {
		switch c := plan[i]; c {
		case '{', '[':
			f := frame{object: c == '{'}

			if len(stack) > 0 {
				f.key, f.own = stack[len(stack)-1].key, stack[len(stack)-1].own
			}

			if f.object {
				ordinal++
				f.own = tables.ownNodes[ordinal]
			}

			stack = append(stack, f)
			out.WriteByte(c)
			i++

		case '}', ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}

			out.WriteByte(c)
			i++

		case '"':
			end := jsonStringEnd(plan, i)
			token := plan[i:end]
			i = end

			top := len(stack) - 1
			if top >= 0 && stack[top].object && followedByColon(plan, i) {
				var key string
				_ = json.Unmarshal([]byte(token), &key)
				stack[top].key = key

				out.WriteString(token)

				continue
			}

			var text string

			decoded := json.Unmarshal([]byte(token), &text) == nil

			if top >= 0 && planNameKeys[stack[top].key] {
				n := 0

				switch key := stack[top].key; {
				case !decoded:

				case stack[top].own && planColumnKeys[key]:
					text, n = redactedValue, 1

				case planReferenceKeys[key]:
					text, n = tables.redactReference(text)

				default:
					text, n = tables.redactColumns(reference, text)
				}

				redacted += n

				if n == 0 {
					out.WriteString(token)
				} else {
					out.WriteString(quoteJSON(text))
				}

				continue
			}

			if !decoded {
				out.WriteString(`"` + redactedValue + `"`)
				redacted++

				continue
			}

			replaced, n := redactPlanText(text)

			if stack[top].key == "query" {
				var aliases int

				replaced, aliases = redactAliases(replaced)
				n += aliases
			}

			replaced, own := tables.redactColumns(reference, replaced)
			n += own

			redacted += n

			if n == 0 {
				out.WriteString(token)

				continue
			}

			out.WriteString(quoteJSON(replaced))

		default:
			out.WriteByte(c)
			i++
		}
	}

	return out.String(), redacted
}

// jsonStringEnd is the index just past the JSON string opening at i, or the end.
func jsonStringEnd(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}

	return len(s)
}

// followedByColon reports a string that is an object's key.
func followedByColon(s string, i int) bool {
	for ; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case ':':
			return true
		}

		return false
	}

	return false
}
