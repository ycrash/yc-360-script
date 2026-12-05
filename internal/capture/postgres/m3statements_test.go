package postgres

import (
	"context"
	"io"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestM3StatementsSQLFollowsTheExtensionsColumns(t *testing.T) {
	sql, selected := m3StatementsSQL([]string{"stats_since", "toplevel"})

	assert.Equal(t, `SELECT queryid, userid, dbid,
       toplevel,
       calls, total_exec_time,
       stats_since,
       count(*) OVER ()                               AS statements_total
  FROM pg_stat_statements(false)
 WHERE queryid IS NOT NULL
   AND userid <> (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user)
 ORDER BY total_exec_time DESC, queryid, userid, dbid, toplevel
 LIMIT 500`, sql)
	assert.Equal(t, []string{"queryid", "userid", "dbid", "toplevel", "calls", "total_exec_time", "stats_since",
		"statements_total"}, columnNames(selected))

	sql, selected = m3StatementsSQL([]string{"toplevel"})

	assert.NotContains(t, sql, "stats_since")
	assert.Contains(t, sql, " ORDER BY total_exec_time DESC, queryid, userid, dbid, toplevel\n")
	assert.Equal(t, []string{"queryid", "userid", "dbid", "toplevel", "calls", "total_exec_time", "statements_total"},
		columnNames(selected))

	sql, selected = m3StatementsSQL(nil)

	assert.NotContains(t, sql, "toplevel", "at 1.8 the key has three parts")
	assert.Contains(t, sql, " ORDER BY total_exec_time DESC, queryid, userid, dbid\n")
	assert.Equal(t, []string{"queryid", "userid", "dbid", "calls", "total_exec_time", "statements_total"},
		columnNames(selected))
}

func TestSamplerStatementBlocksSayWhyTheyAreEmpty(t *testing.T) {
	tests := []struct {
		name   string
		facts  []any
		reason string
	}{
		{
			name:   "never created",
			facts:  []any{"", "", true, false, false, false, false, nil, false, false},
			reason: reasonExtensionAbsent,
		},
		{
			name:   "outside the search path",
			facts:  []any{"stats", "1.11", true, false, false, true, true, nil, false, true},
			reason: reasonNotInSearchPath,
		},
		{
			name:   "below 1.8",
			facts:  []any{"public", "1.7", true, true, true, false, false, nil, true, false},
			reason: reasonExtensionTooOld,
		},
		{
			name:   "not preloaded",
			facts:  []any{"public", "1.11", false, true, true, true, true, ptr("stats_since,toplevel"), true, true},
			reason: reasonLibraryNotLoaded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := newFakeM3Conn()
			conn.extension = fakeRow{values: tt.facts}

			file := sampleWith(t, conn)

			for _, source := range []string{"pg_stat_statements_info", "pg_stat_statements", "pg_stat_statements_text"} {
				header, body, ok := sampleBlockOf(t, file, source)
				require.True(t, ok, source)

				assert.Equal(t, statusOK, header["status"], source)
				assert.Equal(t, tt.reason, header["reason"], source)
				assert.Equal(t, "0", header["rows"], source)
				assert.Len(t, body, 1, "%s: the column line alone", source)
			}

			assert.NotContains(t, conn.ran, m3TextsSQL)

			header, _, _ := sampleBlockOf(t, file, "pg_stat_statements")
			assert.Equal(t, tt.reason == reasonNotInSearchPath, header["schema_usage"] == "false",
				"schema_usage= says whether a grant is missing, beside not_in_search_path alone")
			assert.NotContains(t, header, "statements_total", "a read not made has no counts")
			assert.NotContains(t, conn.ran, m3HiddenStatementsSQL)
		})
	}
}

func TestSamplerStatementBlocksAtExtension18(t *testing.T) {
	conn := newFakeM3Conn()
	conn.extension = fakeRow{values: extensionValues("1.8", nil)}

	threePartSQL, _ := m3StatementsSQL(nil)
	conn.answers[threePartSQL] = fakeAnswer{rows: [][]any{
		{ptr(int64(-5842585100180774615)), ptr("16390"), ptr("16401"), ptr(int64(410233)), ptr(7412211.4),
			ptr(int64(1))},
	}}

	file := sampleWith(t, conn)

	info, _, _ := sampleBlockOf(t, file, "pg_stat_statements_info")
	assert.Equal(t, reasonViewAbsent, info["reason"], "pg_stat_statements_info arrived in 1.9")

	header, body, ok := sampleBlockOf(t, file, "pg_stat_statements")
	require.True(t, ok)

	assert.NotContains(t, header, "reason")
	assert.Equal(t, "1.8", header["extension_version"])
	assert.Contains(t, header, "optional_columns")
	assert.Empty(t, header["optional_columns"])
	assert.Equal(t, []string{
		"queryid,userid,dbid,toplevel,calls,total_exec_time,stats_since",
		"-5842585100180774615,16390,16401,,410233,7412211.4,",
	}, body, "the columns the extension lacks are empty")
}

func TestSamplerStatementBlocksWhenTheCheckFails(t *testing.T) {
	conn := newFakeM3Conn()
	conn.extension = fakeRow{err: statementTimedOut()}

	file := sampleWith(t, conn)

	for _, source := range []string{"pg_stat_statements_info", "pg_stat_statements"} {
		header, _, ok := sampleBlockOf(t, file, source)
		require.True(t, ok, source)

		assert.Equal(t, statusTimeout, header["status"], source)
		assert.Equal(t, "ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", header["error"], source)
		assert.Contains(t, header, "extension_version", source)
		assert.Empty(t, header["extension_version"], source)
	}

	header, _, _ := sampleBlockOf(t, file, "pg_stat_statements")
	assert.Empty(t, header["start_ts"], "the check ran in the info block, so this block ran no statement")

	for _, key := range []string{"library_loaded", "optional_columns", "statements_written", "statements_total",
		"statements_hidden"} {
		assert.Contains(t, header, key, "not read, so written empty")
		assert.Empty(t, header[key], key)
	}
}

func TestSamplerStatementFunctionNotExecutable(t *testing.T) {
	conn := newFakeM3Conn()

	facts := extensionValues("1.11", ptr("stats_since,toplevel"))
	facts[8] = false
	conn.extension = fakeRow{values: facts}

	file := sampleWith(t, conn)

	header, body, ok := sampleBlockOf(t, file, "pg_stat_statements")
	require.True(t, ok)

	assert.Equal(t, statusOK, header["status"])
	assert.Equal(t, reasonPermissionDenied, header["reason"])
	assert.Len(t, body, 1)
	assert.NotContains(t, conn.ran, m3HiddenStatementsSQL, "a function the role may not call is not called")
	assert.NotContains(t, conn.ran, m3TextsSQL)

	texts, _, ok := sampleBlockOf(t, file, "pg_stat_statements_text")
	require.True(t, ok)
	assert.Equal(t, reasonPermissionDenied, texts["reason"], "the text read calls the same function")

	info, rows, _ := sampleBlockOf(t, file, "pg_stat_statements_info")
	assert.NotContains(t, info, "reason", "the info view is a grant of its own")
	assert.Len(t, rows, 2)
}

func TestSamplerStatementInfoNotReadable(t *testing.T) {
	conn := newFakeM3Conn()

	facts := extensionValues("1.11", ptr("stats_since,toplevel"))
	facts[9] = false
	conn.extension = fakeRow{values: facts}

	file := sampleWith(t, conn)

	info, _, _ := sampleBlockOf(t, file, "pg_stat_statements_info")
	assert.Equal(t, reasonPermissionDenied, info["reason"])
	assert.NotContains(t, conn.ran, infoSQL)

	header, _, _ := sampleBlockOf(t, file, "pg_stat_statements")
	assert.Equal(t, "2", header["statements_written"])
}

func TestSamplerStatementInfoReadFails(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[infoSQL] = fakeAnswer{err: statementTimedOut()}

	file := sampleWith(t, conn)

	info, rows, _ := sampleBlockOf(t, file, "pg_stat_statements_info")
	assert.Equal(t, statusTimeout, info["status"])
	assert.Equal(t, "1.11", info["extension_version"])
	assert.Equal(t, "ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", info["error"])
	assert.Len(t, rows, 1)

	header, _, _ := sampleBlockOf(t, file, "pg_stat_statements")
	assert.Equal(t, statusOK, header["status"], "the statement read does not depend on the info view")
}

func TestSamplerChecksTheExtensionOnceACycle(t *testing.T) {
	conn := &countingExtensionConn{fakeM3Conn: newFakeM3Conn()}

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	sampleOnce(t, context.Background(), sampler)
	assert.Equal(t, 1, conn.checks)

	_, err := sampler.Sample(context.Background(), testCycleStart.Add(sampler.Interval), 0, io.Discard, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, conn.checks, "and again the next cycle")
}

type countingExtensionConn struct {
	*fakeM3Conn

	checks int
}

func (c *countingExtensionConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if sql == m3ExtensionSQL {
		c.checks++
	}

	return c.fakeM3Conn.QueryRow(ctx, sql, args...)
}

func TestSamplerStatementsCutAtTheirLimit(t *testing.T) {
	conn := newFakeM3Conn()

	sql, _ := m3StatementsSQL([]string{"stats_since", "toplevel"})
	conn.answers[sql] = fakeAnswer{rows: [][]any{
		{ptr(int64(1)), ptr("16390"), ptr("16401"), ptr(true), ptr(int64(3)), ptr(2.5), nil, ptr(int64(731))},
	}}

	header, _, _ := sampleBlockOf(t, sampleWith(t, conn), "pg_stat_statements")

	assert.Equal(t, "true", header["truncated"])
	assert.Equal(t, "1", header["statements_written"])
	assert.Equal(t, "731", header["statements_total"])
}

func TestSamplerHiddenStatementsUnread(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3HiddenStatementsSQL] = fakeAnswer{err: statementTimedOut()}

	header, body, ok := sampleBlockOf(t, sampleWith(t, conn), "pg_stat_statements")
	require.True(t, ok)

	assert.Equal(t, statusTimeout, header["status"])
	assert.Equal(t, "2", header["statements_written"], "the rows read before the count failed are kept")
	assert.Len(t, body, 3)
	assert.Contains(t, header, "statements_hidden")
	assert.Empty(t, header["statements_hidden"])
}
