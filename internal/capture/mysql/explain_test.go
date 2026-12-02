package mysql

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func digestRow(schema, digest, sample string) []any {
	return []any{schema, digest, "SELECT ...", sample, "2026-10-27 09:00:00", 1, 10, 100, 5, 5, nil, 0, 75858000, 91201000, 120000000, 0, 1024, 512, 0}
}

func slowQueriesServer(rows ...[]any) *fakeQuerier {
	return (&fakeQuerier{}).
		on("performance_schema.setup_consumers", fakeResult{columns: []string{"cpu", "memory"}, rows: [][]any{{3, 429}}}).
		on("events_statements_summary_by_digest", fakeResult{columns: slowQueryColumns, rows: rows})
}

func TestSlowQueriesReadsWhatThisVersionHas(t *testing.T) {
	old := testSample(1, 2)
	old.Engine.Version = Version{8, 0, 27}

	q := slowQueriesServer()

	var out bytes.Buffer

	require.NoError(t, (&SlowQueries{Interval: time.Minute}).Sample(context.Background(), q, &out, old))

	statement := q.sent[len(q.sent)-1]
	assert.Contains(t, statement, "NULL AS sum_cpu_time")
	assert.Contains(t, statement, "NULL AS max_total_memory")
	assert.Zero(t, q.count("setup_consumers"), "no consumer to ask about before 8.0.28")
	assert.Contains(t, out.String(), "unavailable=sum_cpu_time,max_total_memory,max_controlled_memory")

	q = slowQueriesServer()
	out.Reset()

	require.NoError(t, (&SlowQueries{Interval: time.Minute}).Sample(context.Background(), q, &out, testSample(1, 2)))
	assert.Contains(t, q.sent[len(q.sent)-1], "sum_cpu_time AS sum_cpu_time")
	assert.NotContains(t, out.String(), "unavailable=")
}

func TestSlowQueriesWritesNoMemoryWithTheMemoryInstrumentsOff(t *testing.T) {
	q := (&fakeQuerier{}).
		on("performance_schema.setup_consumers", fakeResult{columns: []string{"cpu", "memory"}, rows: [][]any{{3, 0}}}).
		on("events_statements_summary_by_digest", fakeResult{columns: slowQueryColumns})

	var out bytes.Buffer

	require.NoError(t, (&SlowQueries{Interval: time.Minute}).Sample(context.Background(), q, &out, testSample(1, 2)))

	statement := q.sent[len(q.sent)-1]
	assert.Contains(t, statement, "sum_cpu_time AS sum_cpu_time")
	assert.Contains(t, statement, "NULL AS max_total_memory, NULL AS max_controlled_memory",
		"the server reads zero for them, which is not a measurement")
	assert.Contains(t, out.String(), "unavailable=max_total_memory,max_controlled_memory ")
}

func TestSlowQueriesAsksARefusedConsumerCheckOnce(t *testing.T) {
	consumersDenied := serverError(errTableAccess, "SELECT command denied to user 'yc'@'%' for table 'setup_consumers'")
	digestsDenied := serverError(errTableAccess,
		"SELECT command denied to user 'yc'@'%' for table 'events_statements_summary_by_digest'")

	run := func(q *fakeQuerier) {
		t.Helper()

		sq := &SlowQueries{Interval: time.Minute}

		for i := 1; i <= 3; i++ {
			var out bytes.Buffer

			require.NoError(t, sq.Sample(context.Background(), q, &out, testSample(i, 3)))
		}
	}

	q := (&fakeQuerier{}).
		on("performance_schema.setup_consumers", fakeResult{err: consumersDenied}).
		on("events_statements_summary_by_digest", fakeResult{columns: slowQueryColumns})
	run(q)

	assert.Equal(t, 1, q.count("setup_consumers"), "each refusal counts once more in the server's error statistics")
	assert.Equal(t, 3, q.count("events_statements_summary_by_digest"), "the digests are still read")

	q = (&fakeQuerier{}).
		on("performance_schema.setup_consumers", fakeResult{columns: []string{"cpu", "memory"}, rows: [][]any{{3, 429}}}).
		on("events_statements_summary_by_digest", fakeResult{err: digestsDenied})
	run(q)

	assert.Equal(t, 1, q.count("setup_consumers"), "nothing to describe once the digests are refused")
	assert.Equal(t, 1, q.count("events_statements_summary_by_digest"))
}

func TestSlowQueriesWritesTheSampleRedactedAndKeepsItForExplain(t *testing.T) {
	q := slowQueriesServer(digestRow("yc_app", "d1", "SELECT * FROM orders WHERE customer_id = 7"))

	sq := &SlowQueries{Interval: time.Minute}

	var out bytes.Buffer

	require.NoError(t, sq.Sample(context.Background(), q, &out, testSample(1, 2)))

	assert.Contains(t, out.String(), "SELECT * FROM orders WHERE customer_id = <redacted>")
	assert.NotContains(t, out.String(), "= 7")

	candidates, read := sq.Latest()
	require.Len(t, candidates, 1)
	assert.Equal(t, 1, read)
	assert.Equal(t, explainCandidate{schema: "yc_app", digest: "d1", text: "SELECT * FROM orders WHERE customer_id = 7"},
		candidates[0], "EXPLAIN needs the runnable text, values and all")
}

const testPlan = `{
  "query_block": {
    "select_id": 1,
    "cost_info": {"query_cost": "51.25"},
    "table": {
      "table_name": "orders",
      "access_type": "ref",
      "key": "orders_customer_idx",
      "rows_examined_per_scan": 10,
      "attached_condition": "((` + "`yc_app`.`orders`.`status`" + ` = 'pending') and (` + "`yc_app`.`orders`.`id`" + ` > 100))"
    }
  }
}`

func TestExplainCapturesOnePlanPerDigestAtFirstSight(t *testing.T) {
	sq := &SlowQueries{Interval: time.Minute}
	sq.latest = []explainCandidate{
		{schema: "yc_app", digest: "d1", text: "SELECT * FROM orders WHERE status = 'pending' AND id > 100"},
		{schema: "yc_app", digest: "d2", text: "/* yCrash-DB-Agent */ SELECT 1"},
		{schema: "yc_app", digest: "d3", text: "UPDATE orders SET status = 'x'"},
		{schema: "", digest: "d4", text: ""},
		{schema: "yc_app", digest: "d5", text: "SHOW TABLES"},
	}
	sq.read = 1

	q := (&fakeQuerier{}).
		on("@@performance_schema_max_sql_text_length", fakeResult{columns: []string{"v"}, rows: [][]any{{1024}}}).
		on("EXPLAIN FORMAT=JSON", fakeResult{columns: []string{"EXPLAIN"}, rows: [][]any{{testPlan}}})

	explain := NewExplain("all", sq, time.Minute, "orders_db")

	var out bytes.Buffer

	require.NoError(t, explain.Sample(context.Background(), q, &out, testSample(1, 2)))

	text := out.String()
	assert.Contains(t, text, "digest=d1 mode=ESTIMATED redacted=2")
	assert.Contains(t, text, `"attached_condition": "((`+"`yc_app`.`orders`.`status`"+` = '<redacted>') and (`+
		"`yc_app`.`orders`.`id`"+` > <redacted>))"`)
	assert.Contains(t, text, `"query_cost": "51.25"`, "costs and estimates are kept")
	assert.Contains(t, text, "digest=d2 mode=ESTIMATED reason=agent_statement")
	assert.Contains(t, text, "digest=d3 mode=ESTIMATED reason=read_only_session")
	assert.Contains(t, text, "digest=d4 mode=ESTIMATED reason=no_sample_text")
	assert.Contains(t, text, "digest=d5 mode=ESTIMATED reason=not_explainable")
	assert.Equal(t, 1, q.count("EXPLAIN FORMAT=JSON FOR SCHEMA `yc_app` SELECT * FROM orders"))
	assert.Zero(t, q.count("USE "), "the session's schema is never changed on 8.4")

	out.Reset()
	sq.read = 2

	require.NoError(t, explain.Sample(context.Background(), q, &out, testSample(2, 2)))
	assert.Equal(t, 1, q.count("EXPLAIN FORMAT=JSON"), "a digest is explained once per capture")
	assert.Contains(t, out.String(), "reason=no_new_digest plans=1")
}

func TestExplainWritesARunOutLockWaitAsTimeout(t *testing.T) {
	sq := &SlowQueries{Interval: time.Minute}
	sq.latest = []explainCandidate{{schema: "yc_app", digest: "d1", text: "SELECT COUNT(*) FROM orders"}}
	sq.read = 1

	q := (&fakeQuerier{}).
		on("@@performance_schema_max_sql_text_length", fakeResult{columns: []string{"v"}, rows: [][]any{{1024}}}).
		on("EXPLAIN FORMAT=JSON", fakeResult{err: serverError(errLockWaitTimeout,
			"Lock wait timeout exceeded; try restarting transaction")})

	var out bytes.Buffer

	require.NoError(t, NewExplain("all", sq, time.Minute, "").Sample(context.Background(), q, &out, testSample(1, 1)))
	assert.Contains(t, out.String(), "status=TIMEOUT")
	assert.Contains(t, out.String(), `error="Error 1205: Lock wait timeout exceeded`)
	assert.Equal(t, "ERROR", explainStatus(serverError(1146, "Table doesn't exist")), "any other failure is still an error")
}

func TestSlowQueriesReadsTheSampleTimeAsText(t *testing.T) {
	q := slowQueriesServer()

	require.NoError(t, (&SlowQueries{Interval: time.Minute}).Sample(context.Background(), q, io.Discard, testSample(1, 1)))
	assert.Equal(t, 1, q.count("CAST(query_sample_seen AS CHAR) AS query_sample_seen"),
		"a zero datetime returned as a datetime raises warning 1292 into the error statistics")
	assert.Equal(t, 1, q.count("quantile_95, quantile_99, max_timer_wait, sum_errors"), "spec 5.28's columns")
}

func TestSlowQueriesRanksByTotalTimeThenByKey(t *testing.T) {
	q := slowQueriesServer()

	require.NoError(t, (&SlowQueries{Interval: time.Minute}).Sample(context.Background(), q, io.Discard, testSample(1, 1)))

	_, orderBy, found := strings.Cut(q.sent[len(q.sent)-1], "ORDER BY")
	require.True(t, found)

	assert.Equal(t, " sum_timer_wait DESC, schema_name, digest\nLIMIT 100", orderBy,
		"the table's key breaks ties between equal times")
}

func TestExplainWithoutForSchemaLeavesThePlansSchema(t *testing.T) {
	for _, c := range []struct {
		name     string
		facts    Facts
		database string
		restore  string
	}{
		{"8.0, no database", Facts{Version: Version{8, 0, 46}, Variant: VariantMySQL}, "", "USE `information_schema`"},
		{"8.0, a database", Facts{Version: Version{8, 0, 46}, Variant: VariantMySQL}, "orders_db", "USE `orders_db`"},
		{"MariaDB", Facts{Version: Version{10, 11, 6}, Variant: VariantMariaDB}, "", "USE `information_schema`"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sq := &SlowQueries{Interval: time.Minute}
			sq.latest = []explainCandidate{{schema: "yc_app", digest: "d1", text: "SELECT * FROM orders WHERE id = 1"}}
			sq.read = 1

			q := (&fakeQuerier{}).
				on("@@performance_schema_max_sql_text_length", fakeResult{columns: []string{"v"}, rows: [][]any{{1024}}}).
				on("USE ", fakeResult{}).
				on("EXPLAIN FORMAT=JSON", fakeResult{columns: []string{"EXPLAIN"}, rows: [][]any{{testPlan}}})

			sample := testSample(1, 2)
			sample.Engine = c.facts

			var out bytes.Buffer

			require.NoError(t, NewExplain("all", sq, time.Minute, c.database).Sample(context.Background(), q, &out, sample))

			assert.Equal(t, []string{
				"@@performance_schema_max_sql_text_length", "USE `yc_app`", "EXPLAIN FORMAT=JSON SELECT", c.restore,
			}, sentKeys(q.sent, "@@performance_schema_max_sql_text_length", "USE `yc_app`", "EXPLAIN FORMAT=JSON SELECT",
				c.restore), "the plan's schema, then one that is not the application's")
		})
	}
}

func sentKeys(sent []string, keys ...string) []string {
	var found []string

	for _, statement := range sent {
		for _, key := range keys {
			if strings.Contains(statement, key) {
				found = append(found, key)

				break
			}
		}
	}

	return found
}

func TestExplainStopsAtFivePlans(t *testing.T) {
	sq := &SlowQueries{Interval: time.Minute, read: 1}
	for i := range 8 {
		sq.latest = append(sq.latest, explainCandidate{digest: strings.Repeat("d", i+1), text: "SELECT 1"})
	}

	q := (&fakeQuerier{}).
		on("@@performance_schema_max_sql_text_length", fakeResult{columns: []string{"v"}, rows: [][]any{{1024}}}).
		on("EXPLAIN FORMAT=JSON", fakeResult{columns: []string{"EXPLAIN"}, rows: [][]any{{"{}"}}})

	var out bytes.Buffer

	explain := NewExplain("all", sq, time.Minute, "")

	require.NoError(t, explain.Sample(context.Background(), q, &out, testSample(1, 2)))
	assert.Equal(t, MaxPlansPerCapture, q.count("EXPLAIN FORMAT=JSON"))
	assert.Equal(t, 3, strings.Count(out.String(), "reason=plan_limit_reached"), "a digest past the fifth says why it has no plan")

	out.Reset()

	sq.latest = append(sq.latest, explainCandidate{digest: "new", text: "SELECT 2"})
	sq.read = 2

	require.NoError(t, explain.Sample(context.Background(), q, &out, testSample(2, 2)))
	assert.Contains(t, out.String(), "digest=new mode=ESTIMATED reason=plan_limit_reached",
		"a digest first seen after the limit is not no_new_digest")
	assert.NotContains(t, out.String(), "no_new_digest")
	assert.Equal(t, 1, strings.Count(out.String(), "reason=plan_limit_reached"), "once per digest")
}

func TestExplainReadsTheStatementPastItsComments(t *testing.T) {
	for _, c := range []struct {
		text, verb string
	}{
		{"SELECT 1", "SELECT"},
		{"  /* load Order */ select * from orders", "SELECT"},
		{"-- trace\n# more\n((SELECT 1))", "SELECT"},
		{"/* c */ UPDATE orders SET a = 1", "UPDATE"},
		{"WITH c AS (SELECT id FROM orders) SELECT * FROM c", "SELECT"},
		{"with recursive c (n) as (select 1 union all select n + 1 from c) delete from t where id in (select n from c)", "DELETE"},
		{"WITH `update` AS (SELECT 'delete' AS x /* update */) UPDATE t, `update` SET t.a = 1", "UPDATE"},
		{"/* c */ WITH c AS (SELECT 1) TABLE c", "TABLE"},
		{"WITH c AS (SELECT 1", "WITH"},
		{"/*!40101 SET NAMES utf8 */", ""},
		{"SHOW TABLES", "SHOW"},
	} {
		assert.Equal(t, c.verb, statementVerb(c.text), c.text)
	}
}

func TestExplainPlansAStatementOpenedByAComment(t *testing.T) {
	sq := &SlowQueries{Interval: time.Minute, read: 1, latest: []explainCandidate{
		{schema: "yc_app", digest: "d1", text: "/* load Order */ select * from orders where id = 1"},
		{schema: "yc_app", digest: "d2", text: "/* save Order */ update orders set status = 'x'"},
		{schema: "yc_app", digest: "d3", text: "WITH c AS (SELECT id FROM orders) DELETE FROM orders WHERE id IN (SELECT id FROM c)"},
	}}

	q := (&fakeQuerier{}).
		on("@@performance_schema_max_sql_text_length", fakeResult{columns: []string{"v"}, rows: [][]any{{1024}}}).
		on("EXPLAIN FORMAT=JSON", fakeResult{columns: []string{"EXPLAIN"}, rows: [][]any{{"{}"}}})

	var out bytes.Buffer

	require.NoError(t, NewExplain("all", sq, time.Minute, "").Sample(context.Background(), q, &out, testSample(1, 2)))

	assert.Contains(t, out.String(), "digest=d1 mode=ESTIMATED redacted=0")
	assert.Equal(t, 1, q.count("EXPLAIN FORMAT=JSON FOR SCHEMA `yc_app` /* load Order */ select"))
	assert.Contains(t, out.String(), "digest=d2 mode=ESTIMATED reason=read_only_session")
	assert.Contains(t, out.String(), "digest=d3 mode=ESTIMATED reason=read_only_session",
		"a WITH that deletes is refused before it costs a plan")
	assert.Equal(t, 1, q.count("EXPLAIN"))
}

func TestExplainSkipsASampleTheServerCut(t *testing.T) {
	sq := &SlowQueries{Interval: time.Minute, read: 1,
		latest: []explainCandidate{{digest: "d1", text: "SELECT '" + strings.Repeat("x", 1020) + "'"}}}

	q := (&fakeQuerier{}).
		on("@@performance_schema_max_sql_text_length", fakeResult{columns: []string{"v"}, rows: [][]any{{1024}}})

	var out bytes.Buffer

	require.NoError(t, NewExplain("all", sq, time.Minute, "").Sample(context.Background(), q, &out, testSample(1, 2)))
	assert.Contains(t, out.String(), "reason=sample_text_cut")
	assert.Zero(t, q.count("EXPLAIN"))
}

func TestExplainOffSendsNothing(t *testing.T) {
	q := &fakeQuerier{}

	var out bytes.Buffer

	require.NoError(t, NewExplain("", &SlowQueries{}, time.Minute, "").Sample(context.Background(), q, &out, testSample(1, 2)))
	assert.Empty(t, q.sent)
	assert.Contains(t, out.String(), "reason=explain_off")
}

// 9.x's default JSON plan format, as my9 returned it; it carries the statement's values.
const planV2 = `{
  "query": "/* select#1 */ select ` + "`yc_app`.`orders`.`id` AS `id`" + ` from ` + "`yc_app`.`orders`" + ` where ((` + "`yc_app`.`orders`.`customer_id`" + ` = 7) and (` + "`yc_app`.`orders`.`status`" + ` = 'pending'))",
  "query_plan": {
    "inputs": [
      {
        "operation": "Index lookup on orders using orders_customer_idx (customer_id = 7)",
        "index_name": "orders_customer_idx",
        "table_name": "orders",
        "access_type": "index",
        "key_columns": [
          "customer_id"
        ],
        "estimated_rows": 10.0,
        "lookup_condition": "customer_id = 7",
        "lookup_references": [
          "const"
        ]
      }
    ],
    "condition": "(orders.` + "`status`" + ` = 'pending')",
    "operation": "Filter: (orders.` + "`status`" + ` = 'pending')",
    "access_type": "filter"
  },
  "query_type": "select",
  "json_schema_version": "2.0"
}`

// As my9 (9.7.4) rewrote SELECT SLEEP(2), 'alice@example.com': an expression without an
// alias is named after its own text.
func TestRedactPlanReplacesTheAliasesOfTheRewrittenQuery(t *testing.T) {
	plan := `{
  "query": "/* select#1 */ select sleep(2) AS ` + "`SLEEP(2)`,'alice@example.com' AS `alice@example.com`" + `",
  "query_plan": {
    "operation": "Rows fetched before execution",
    "access_type": "rows_fetched_before_execution"
  },
  "query_type": "select",
  "json_schema_version": "2.0"
}`

	got, n := redactPlan(plan)

	assert.NotContains(t, got, "alice")
	assert.NotContains(t, got, "SLEEP(2)")
	assert.Contains(t, got, `"query": "/* select#1 */ select sleep(<redacted>) AS `+"`<redacted>`,'<redacted>' AS `<redacted>`"+`",`)
	assert.Contains(t, got, `"operation": "Rows fetched before execution"`, "only the rewritten query has aliases")
	assert.Equal(t, 4, n)
}

func TestRedactPlanReplacesValuesWhereverTheFormatPutsThem(t *testing.T) {
	got, n := redactPlan(planV2)

	assert.NotContains(t, got, "'pending'")
	assert.NotContains(t, got, "= 7")
	assert.Contains(t, got, `"operation": "Index lookup on orders using orders_customer_idx (customer_id = <redacted>)"`)
	assert.Contains(t, got, `"lookup_condition": "customer_id = <redacted>"`)
	assert.Contains(t, got, `"operation": "Filter: (orders.`+"`status`"+` = '<redacted>')"`)
	assert.Contains(t, got, "= '<redacted>'))\",\n  \"query_plan\"", "the rewritten query keeps its shape")
	assert.Contains(t, got, `"query": "/* select#1 */ select `, "with MySQL's own number for the query block")
	assert.Contains(t, got, "select `yc_app`.`orders`.`id` AS `<redacted>` from", "and its aliases, the expressions kept")
	assert.Contains(t, got, `"index_name": "orders_customer_idx",`)
	assert.Contains(t, got, "\"key_columns\": [\n          \"customer_id\"\n        ],", "names, and the layout, are kept")
	assert.Contains(t, got, `"json_schema_version": "2.0"`)
	assert.Contains(t, got, `"estimated_rows": 10.0,`)
	assert.Equal(t, 7, n)

	unchanged := `{"query_block": {"select_id": 1, "message": "No tables used"}}`
	got, n = redactPlan(unchanged)
	assert.Equal(t, unchanged, got)
	assert.Zero(t, n)
}

func TestExplainSkipsAPreparedStatementsSample(t *testing.T) {
	assert.True(t, hasPlaceholder("SELECT id FROM t WHERE status = 'x' AND customer_id = ?"))
	assert.False(t, hasPlaceholder("SELECT 'what?', `odd?name` FROM t /* why? */ WHERE a = 1 # really?"))
	assert.False(t, hasPlaceholder("SELECT _utf8mb4'?' FROM t"))
}

// As my84 (8.4.13) and my9 (9.7.4) planned a join to a derived table whose columns have no
// alias. MySQL names such a column after its expression's text and refers to it by that
// name, so every column of a table the plan builds for the statement is replaced.
func TestRedactPlanReplacesTheColumnsOfATableTheStatementBuilt(t *testing.T) {
	for _, name := range []string{"plan_derived_my84.json", "plan_derived_my9.json"} {
		got, _ := redactPlan(readPlan(t, name))

		for _, value := range []string{"alice", "4111", "bob@example.com", "max(id)", "concat(status"} {
			assert.NotContains(t, got, value, name)
		}

		assert.True(t, json.Valid([]byte(got)), name)
		assert.Contains(t, got, `"table_name": "d"`, "the table's own name stays: %s", name)
		assert.Contains(t, got, "\"used_columns\": [\n", name)
		assert.Contains(t, got, "\"id\",\n", "a base table's columns stay: %s", name)
		assert.Contains(t, got, "\"note\"", name)
	}

	got, n := redactPlan(readPlan(t, "plan_derived_my84.json"))

	assert.Contains(t, got, "\"used_columns\": [\n              \"<redacted>\",\n              \"<redacted>\",\n              \"<redacted>\"\n            ],")
	assert.Contains(t, got, "\"attached_condition\": \"((`d`.`<redacted>` <> '<redacted>') and (`d`.`<redacted>` is not null))\"")
	assert.Contains(t, got, "\"ref\": [\n              \"d.<redacted>\"\n            ],")
	assert.Contains(t, got, "\"attached_condition\": \"(`gq`.`t`.`note` <> '<redacted>')\"", "a base table's column, qualified by its schema, stays")
	assert.Equal(t, strings.Count(got, redactedValue), n)

	got, n = redactPlan(readPlan(t, "plan_derived_my9.json"))

	assert.Contains(t, got, "select `t`.`id` AS `<redacted>`,`d`.`<redacted>` AS `<redacted>`,`d`.`<redacted>` AS `<redacted>`,")
	assert.Contains(t, got, "\"condition\": \"((d.`<redacted>` <> '<redacted>') and (d.`<redacted>` is not null))\"")
	assert.Contains(t, got, "\"operation\": \"Sort: d.`<redacted>`\"")
	assert.Contains(t, got, "\"operation\": \"Single-row index lookup on t using PRIMARY (id = d.`<redacted>`)\"")
	assert.Contains(t, got, "\"lookup_references\": [\n              \"d.<redacted>\"\n            ],")
	assert.Contains(t, got, "\"condition\": \"(t.note <> '<redacted>')\"", "a base table's column stays")
	assert.Equal(t, strings.Count(got, redactedValue), n)
}

func readPlan(t *testing.T, name string) string {
	t.Helper()

	plan, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)

	return string(plan)
}

// As my84 (8.4.13) and my9 (9.7.4) planned a statement that gives one alias, d, to a derived
// table in one query block and to a base table in another. The derived table's columns go;
// the base table's are the schema's and stay.
func TestRedactPlanKeepsABaseTablesColumnsUnderAnAliasADerivedTableShares(t *testing.T) {
	got, n := redactPlan(readPlan(t, "plan_alias_reuse_my84.json"))

	assert.NotContains(t, got, "alice")
	assert.NotContains(t, got, "bob@")
	assert.Contains(t, got, "\"used_columns\": [\n          \"<redacted>\",\n          \"<redacted>\",\n          \"<redacted>\"\n        ],", "the derived table's")
	assert.Contains(t, got, "\"used_key_parts\": [\n                  \"id\"\n                ],", "the base table's")
	assert.Contains(t, got, "\"used_columns\": [\n                  \"id\",\n                  \"note\",\n                  \"status\"\n                ],")
	assert.Contains(t, got, "<in_optimizer>(`d`.`<redacted>`,<exists>(<primary_index_lookup>(<cache>(`d`.`<redacted>`) in g_t on PRIMARY where "+
		"((`gq`.`d`.`status` = '<redacted>') and (`gq`.`d`.`note` <> '<redacted>')))))")
	assert.Equal(t, strings.Count(got, redactedValue), n)

	got, n = redactPlan(readPlan(t, "plan_alias_reuse_my9.json"))

	assert.NotContains(t, got, "alice")
	assert.NotContains(t, got, "bob@")
	assert.Contains(t, got, "\"used_columns\": [\n              \"<redacted>\",\n              \"<redacted>\",\n              \"<redacted>\"\n            ],", "the derived table's")
	assert.Contains(t, got, "\"used_columns\": [\n                      \"id\",\n                      \"note\",\n                      \"status\"\n                    ],", "the base table's")
	assert.Contains(t, got, "\"condition\": \"((d.`status` = '<redacted>') and (d.note <> '<redacted>'))\"",
		"a column the base table is known to have stays under the shared alias")
	assert.Contains(t, got, "\"filter_columns\": [\n                  \"d.`status`\",\n                  \"d.note\"\n                ]")
	assert.Contains(t, got, "\"lookup_condition\": \"id = <cache>(d.<redacted>)\"", "one it is not known to have goes")
	assert.Contains(t, got, "\"operation\": \"Sort: d.`<redacted>`\"")
	assert.Equal(t, strings.Count(got, redactedValue), n)
}

// As both servers planned a recursive CTE: the part that reads the CTE back names it with
// no plan of its own under it, and its columns are still the statement's.
func TestRedactPlanReplacesTheColumnsOfARecursiveCTEWhereItReadsItself(t *testing.T) {
	for _, name := range []string{"plan_recursive_my84.json", "plan_recursive_my9.json"} {
		got, n := redactPlan(readPlan(t, name))

		assert.NotContains(t, got, "alice", name)
		assert.Equal(t, 2, strings.Count(got, `"table_name": "r"`), name)
		assert.Equal(t, strings.Count(got, redactedValue), n, name)
	}
}

// MySQL numbers a statement's query blocks in the plan it writes, as my84 (8.4.13) and my9
// (9.7.4) did here: no value, and a "#" in a plan is not a comment's.
func TestRedactPlanKeepsMySQLsNumberingOfTheQueryBlocks(t *testing.T) {
	got, _ := redactPlan(readPlan(t, "plan_alias_reuse_my9.json"))

	assert.Contains(t, got, `"query": "/* select#1 */ select /*+ NO_SEMIJOIN(@`+"`select#3`"+`) */ `)
	assert.Contains(t, got, "(/* select#2 */ select '<redacted>' AS `<redacted>`,")
	assert.Contains(t, got, `"heading": "Select #3 (subquery in condition; dependent)"`)
	assert.Contains(t, got, `"condition": "<in_optimizer>(d.<redacted>,<exists>(select #3))"`)
	assert.Contains(t, got, `"operation": "Filter: <in_optimizer>(d.<redacted>,<exists>(select #3))"`)

	condition := "(`gq`.`t`.`note` > (/* select#2 */ select max(`gq`.`x`.`note`) from `gq`.`g_t` `x` " +
		"where ((`gq`.`x`.`status` = 'paid') and (`gq`.`x`.`id` < `gq`.`t`.`id`))))"

	got, n := redactPlanText(condition)

	assert.Equal(t, strings.Replace(condition, "'paid'", "'<redacted>'", 1), got, "as 8.4 writes a subquery into a condition")
	assert.Equal(t, 1, n)

	for _, tc := range []struct{ in, want string }{
		{"/* select#2 by alice */ select 1", "/*<redacted>*/ select <redacted>"},
		{"/*select#2*/ select 1", "/*<redacted>*/ select <redacted>"},
		{"select 1 # alice", "select <redacted> #<redacted>"},
		{"select #alice", "select #<redacted>"},
		{"x = y #3", "x = y #<redacted>"},
	} {
		got, _ := redactPlanText(tc.in)
		assert.Equal(t, tc.want, got, "any other comment loses its text")
	}

	got, _ = redactStatement("/* select#2 */ select 1 FROM t WHERE (select #3)")
	assert.Equal(t, "/*<redacted>*/ select <redacted> FROM t WHERE (select #<redacted>", got, "and in a statement these are the client's comments")
}

// A column the statement names can be a plain word, as 'alice' AS `alice` is, and MySQL 9
// then writes the reference without quotes.
func TestRedactPlanReplacesAnUnquotedColumnOfATableTheStatementBuilt(t *testing.T) {
	plan := `{
  "query_plan": {
    "inputs": [
      {
        "inputs": [
          {
            "operation": "Materialize",
            "access_type": "materialize"
          }
        ],
        "operation": "Table scan on d",
        "table_name": "d",
        "access_type": "table",
        "used_columns": [
          "alice",
          "id"
        ]
      }
    ],
    "condition": "(d.alice <> 'zz')",
    "operation": "Filter: (d.alice <> 'zz')",
    "access_type": "filter"
  },
  "json_schema_version": "2.0"
}`

	got, n := redactPlan(plan)

	assert.NotContains(t, got, "alice")
	assert.Contains(t, got, `"operation": "Filter: (d.<redacted> <> '<redacted>')"`)
	assert.Contains(t, got, `"operation": "Table scan on d"`)
	assert.Equal(t, 6, n)
}

// The statement EXPLAIN runs is the application's, and the server's message can quote it:
// as my84 (8.4.13) refused a sample written under another sql_mode.
func TestExplainRedactsTheErrorItsStatementGot(t *testing.T) {
	sq := &SlowQueries{Interval: time.Minute, read: 1}
	sq.latest = []explainCandidate{{
		schema: "app", digest: "d1", text: `SELECT note FROM t WHERE note = 'x\' AND 'alice@example.com' <> 'y' LIMIT 1`,
	}}

	q := (&fakeQuerier{}).
		on("@@performance_schema_max_sql_text_length", fakeResult{columns: []string{"v"}, rows: [][]any{{1024}}}).
		on("EXPLAIN FORMAT=JSON", fakeResult{err: serverError(1064, "You have an error in your SQL syntax; check the manual that "+
			"corresponds to your MySQL server version for the right syntax to use near 'alice@example.com' <> 'y' LIMIT 1' at line 1")})

	var out bytes.Buffer

	require.NoError(t, NewExplain("all", sq, time.Minute, "").Sample(context.Background(), q, &out, testSample(1, 2)))

	assert.NotContains(t, out.String(), "alice")
	assert.Contains(t, out.String(), "status=ERROR")
	assert.Contains(t, out.String(), `for the right syntax to use near '<redacted>"`)
	assert.Contains(t, out.String(), " redacted=1 ")
}
