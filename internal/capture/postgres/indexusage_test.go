package postgres

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	colIndexrelid = iota
	colIndexRelid
	colIndexRelName
	colIndexScan
	colIndexTupRead
	colIndexTupFetch
	colIndexSizeBytes
	colIndexIsPrimary
	colIndexIsUnique
)

func indexRow(indexrelid, relid uint32, name string, scan, read, fetch, size *int64, primary, unique bool, total int64) []any {
	return []any{indexrelid, relid, name, scan, read, fetch, size, primary, unique, total}
}

func counted(v int64) *int64 { return ptr(v) }

// The four indexes on the two tables pg_bloat_full.txt carries, kept consistent
// with it: relid 16390 is orders and 16482 is orders_line_items; each table's
// two idx_scan counts sum to the table's in that fixture, on both samples, and
// each table's two sizes sum to its index_size_bytes there. orders_status_idx is
// the finding the artifact exists for - an index nothing scans - and the only
// kind the least-used list holds; the two primary keys are in the most-used.
func ordersIndexesStart() [][]any {
	return [][]any{
		indexRow(16396, 16390, "orders_pkey", counted(4021884), counted(4102330), counted(4021884), counted(402653184), true, true, 4),
		indexRow(16397, 16390, "orders_status_idx", counted(0), counted(0), counted(0), counted(207618048), false, false, 4),
		indexRow(16487, 16482, "orders_line_items_pkey", counted(88104), counted(88104), counted(88104), counted(99999744), true, true, 4),
		indexRow(16488, 16482, "orders_line_items_order_id_idx", counted(1112336), counted(2401103), counted(2400880), counted(92512256), false, false, 4),
	}
}

func ordersIndexesEnd() [][]any {
	return [][]any{
		indexRow(16396, 16390, "orders_pkey", counted(4025901), counted(4106402), counted(4025901), counted(402653184), true, true, 4),
		indexRow(16397, 16390, "orders_status_idx", counted(0), counted(0), counted(0), counted(207618048), false, false, 4),
		indexRow(16487, 16482, "orders_line_items_pkey", counted(88110), counted(88110), counted(88110), counted(99999744), true, true, 4),
		indexRow(16488, 16482, "orders_line_items_order_id_idx", counted(1113870), counted(2404210), counted(2403987), counted(92512256), false, false, 4),
	}
}

type fakeIndexUsageConn struct {
	*fakeWindowConn

	stats []fakeResult

	statsArgs [][]any
}

func newFakeIndexUsageConn() *fakeIndexUsageConn {
	return &fakeIndexUsageConn{
		fakeWindowConn: newFakeWindowConn(),
		stats:          queue(rowsResult(ordersIndexesStart()), rowsResult(ordersIndexesEnd())),
	}
}

func (c *fakeIndexUsageConn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if sql == indexUsageStatsSQL {
		c.statsArgs = append(c.statsArgs, args)
		return answer(&c.stats)
	}

	return nil, fmt.Errorf("unexpected query: %s", sql)
}

func runIndexUsageWindow(t *testing.T, clock *scriptedClock, target Target,
	connect func(ctx context.Context, target Target) (windowConn, error),
) []ArtifactResult {
	t.Helper()

	return runCollectorWindow(t, clock, target, IndexUsage{}, connect)
}

func indexUsageRows(t *testing.T, block string) [][]string {
	t.Helper()

	var body strings.Builder
	for line := range strings.SplitSeq(block, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			body.WriteString(line)
			body.WriteString("\n")
		}
	}

	records, err := csv.NewReader(strings.NewReader(body.String())).ReadAll()
	require.NoError(t, err)
	require.NotEmpty(t, records)
	require.Equal(t, indexUsageColumns, records[0], "the column header leads every block")

	return records[1:]
}

func takeIndexSample(t *testing.T, conn *fakeIndexUsageConn, collector IndexUsage) string {
	t.Helper()

	var buf bytes.Buffer
	require.NoError(t, collector.Sample(context.Background(), conn, &buf, SampleContext{
		At: at(32, 5, 112), Index: 1, Database: "orders_db", Engine: Facts{DBID: "16401"},
	}))

	return buf.String()
}

func TestIndexUsageArtifact(t *testing.T) {
	artifact := IndexUsage{}.Artifact()

	assert.Equal(t, "pg_index_usage", artifact.Name)
	assert.Equal(t, "pg_index_usage.txt", artifact.FileName)
	assert.Equal(t, "database", artifact.Scope,
		"pg_stat_user_indexes shows the connected database's indexes only, like pg_bloat.txt's view")
	assert.Equal(t, Periodic(0), artifact.Schedule,
		"no cadence given is the bookend alone, never a single sample")
	assert.Equal(t, Periodic(15*time.Second), IndexUsage{Interval: 15 * time.Second}.Artifact().Schedule,
		"born periodic: the run's cadence, with the close as the last sample")
	assert.Zero(t, artifact.SampleBudget, "one statement is within DefaultSampleBudget")
}

func TestIndexUsageColumnOrder(t *testing.T) {
	assert.Equal(t, []string{
		"indexrelid",
		"relid",
		"indexrelname",
		"idx_scan",
		"idx_tup_read",
		"idx_tup_fetch",
		"index_size_bytes",
		"indisprimary",
		"indisunique",
	}, indexUsageColumns, "the column list, in this order")

	assert.Equal(t, "indexrelid", indexUsageColumns[colIndexrelid], "the join key leads")
}

func TestIndexUsageRanksTwoListsInOneStatement(t *testing.T) {
	assert.Contains(t, indexUsageStatsSQL, "WITH indexes AS MATERIALIZED (",
		"both lists rank the same read, so an index in both is one identical row")
	assert.Contains(t, indexUsageStatsSQL, "pg_relation_size(s.indexrelid) AS index_size_bytes",
		"the least-used list ranks on size, so the size is read in the ranking statement")
	assert.Contains(t, indexUsageStatsSQL,
		"JOIN pg_catalog.pg_index i ON i.indexrelid = s.indexrelid",
		"the constraint flags come from pg_index, one row per index")
	assert.Contains(t, indexUsageStatsSQL,
		"(SELECT * FROM indexes WHERE NOT indisprimary AND NOT indisunique\n"+
			" ORDER BY idx_scan, index_size_bytes DESC NULLS LAST, indexrelid LIMIT $1)\nUNION\n",
		"the least-used indexes, largest first among ties, constraint indexes left out")
	assert.Contains(t, indexUsageStatsSQL, "(SELECT * FROM indexes ORDER BY idx_scan DESC, indexrelid LIMIT $1)",
		"the most-used indexes, of every kind")
	assert.NotContains(t, indexUsageStatsSQL, "UNION ALL", "an index in both lists is written once")
	assert.True(t, strings.HasSuffix(indexUsageStatsSQL, "\nORDER BY indexrelid"),
		"rows are written in indexrelid order")
}

func TestIndexUsageGoldenFull(t *testing.T) {
	results := runIndexUsageWindow(t, goldenClock(t), testTarget(),
		connectTo(newFakeIndexUsageConn()))

	require.Equal(t, StatusComplete, results[0].Status)
	assert.Equal(t, bloatGolden(t, "pg_index_usage_full.txt"), artifactText(t, results[0]))
}

func TestIndexUsageGoldenTruncated(t *testing.T) {
	conn := newFakeIndexUsageConn()
	conn.stats = queue(
		rowsResult(ordersIndexesStart()[:2]),
		rowsResult(ordersIndexesEnd()[:2]),
	)

	results := runCollectorWindow(t, goldenClock(t), testTarget(), IndexUsage{Top: 1}, connectTo(conn))

	require.Equal(t, StatusComplete, results[0].Status)
	assert.Equal(t, bloatGolden(t, "pg_index_usage_truncated.txt"), artifactText(t, results[0]))
}

func TestIndexUsageGoldenConnectFailure(t *testing.T) {
	clock := newScriptedClock(t, at(32, 4, 980), at(32, 9, 994))

	results := runIndexUsageWindow(t, clock, testTarget(),
		func(context.Context, Target) (windowConn, error) { return nil, ErrTooManyConnections })

	require.Equal(t, StatusConnectFailed, results[0].Status)
	assert.Equal(t, bloatGolden(t, "pg_index_usage_connect_failure.txt"), artifactText(t, results[0]))
}

func TestIndexUsageGoldenSampleError(t *testing.T) {
	clock := newScriptedClock(t,
		at(32, 4, 980),
		at(32, 5, 0),
		at(32, 5, 0),
		at(32, 15, 201),
		at(32, 15, 201),
		at(34, 5, 140),
		at(34, 5, 201),
	)

	conn := newFakeIndexUsageConn()
	conn.stats = queue(
		errResult(statementTimedOut()),
		rowsResult(ordersIndexesEnd()),
	)

	results := runIndexUsageWindow(t, clock, testTarget(), connectTo(conn))

	require.Equal(t, StatusPartial, results[0].Status)
	assert.Equal(t, 1, results[0].SamplesWritten)
	assert.Equal(t, bloatGolden(t, "pg_index_usage_sample_error.txt"), artifactText(t, results[0]))
}

func TestIndexUsageGoldenEmptyDatabase(t *testing.T) {
	conn := newFakeIndexUsageConn()
	conn.stats = repeat(rowsResult(nil))
	conn.database = "postgres"

	target := testTarget()
	target.Database = "postgres"

	results := runIndexUsageWindow(t, goldenClock(t), target, connectTo(conn))

	require.Equal(t, StatusComplete, results[0].Status,
		"the capture worked and there was nothing to capture")
	assert.Equal(t, bloatGolden(t, "pg_index_usage_empty_db.txt"), artifactText(t, results[0]))
}

func TestIndexUsageNeverScannedIsZeroNotEmpty(t *testing.T) {
	conn := newFakeIndexUsageConn()
	conn.stats = repeat(rowsResult([][]any{
		indexRow(16397, 16390, "orders_status_idx", counted(0), counted(0), counted(0), counted(8192), false, false, 2),
		indexRow(16398, 16390, "no_statistics_row", nil, nil, nil, counted(0), false, false, 2),
	}))

	rows := indexUsageRows(t, takeIndexSample(t, conn, IndexUsage{}))
	require.Len(t, rows, 2)

	assert.Equal(t, "0", rows[0][colIndexScan],
		"an index nothing scans is the finding, and must survive as 0")
	assert.Equal(t, "0", rows[0][colIndexTupRead])
	assert.Equal(t, "0", rows[0][colIndexTupFetch])

	assert.Equal(t, "", rows[1][colIndexScan],
		"a NULL the view is not expected to produce still renders empty, never as a 0 reading")
	assert.Equal(t, "", rows[1][colIndexTupRead])
	assert.Equal(t, "", rows[1][colIndexTupFetch])

	assert.Equal(t, "8192", rows[0][colIndexSizeBytes])
	assert.Equal(t, "0", rows[1][colIndexSizeBytes],
		"no storage is 0; empty stays reserved for an index that vanished")
}

func TestIndexUsageConstraintFlagsAreWritten(t *testing.T) {
	conn := newFakeIndexUsageConn()
	conn.stats = repeat(rowsResult([][]any{
		indexRow(16396, 16390, "orders_pkey", counted(1), counted(1), counted(1), counted(8192), true, true, 3),
		indexRow(16397, 16390, "orders_ref_key", counted(0), counted(0), counted(0), counted(8192), false, true, 3),
		indexRow(16398, 16390, "orders_status_idx", counted(0), counted(0), counted(0), counted(8192), false, false, 3),
	}))

	rows := indexUsageRows(t, takeIndexSample(t, conn, IndexUsage{}))
	require.Len(t, rows, 3)

	assert.Equal(t, []string{"true", "true"}, rows[0][colIndexIsPrimary:colIndexIsUnique+1],
		"a primary key index is unique too")
	assert.Equal(t, []string{"false", "true"}, rows[1][colIndexIsPrimary:colIndexIsUnique+1],
		"a unique constraint's index")
	assert.Equal(t, []string{"false", "false"}, rows[2][colIndexIsPrimary:colIndexIsUnique+1],
		"an index that could be dropped")
}

func TestIndexUsageDroppedIndexHasAnEmptySize(t *testing.T) {
	conn := newFakeIndexUsageConn()
	conn.stats = repeat(rowsResult([][]any{
		indexRow(16396, 16390, "orders_pkey", counted(1), counted(1), counted(1), counted(8192), true, true, 2),
		indexRow(16397, 16390, "dropped_mid_sample", counted(1), counted(1), counted(1), nil, false, false, 2),
	}))

	rows := indexUsageRows(t, takeIndexSample(t, conn, IndexUsage{}))
	require.Len(t, rows, 2)

	assert.Equal(t, "8192", rows[0][colIndexSizeBytes])
	assert.Equal(t, "", rows[1][colIndexSizeBytes],
		"a vanished index has no size, which is not the same as zero")
}

func TestIndexUsageFailedStatementReasonIsRedacted(t *testing.T) {
	conn := newFakeIndexUsageConn()
	conn.stats = repeat(errResult(fmt.Errorf("dial failed for %s", testPassword)))

	results := runIndexUsageWindow(t, goldenClock(t), testTarget(), connectTo(conn))

	artifact := artifactText(t, results[0])
	assert.NotContains(t, artifact, testPassword)
	assert.Contains(t, artifact, "<redacted>")
}

func TestIndexUsageFailingStatsWritesNothing(t *testing.T) {
	conn := newFakeIndexUsageConn()
	conn.stats = repeat(errResult(
		errors.New("ERROR: permission denied for view pg_stat_user_indexes")))

	var buf bytes.Buffer
	err := IndexUsage{}.Sample(context.Background(), conn, &buf, SampleContext{
		At: at(32, 5, 112), Index: 1, Database: "orders_db", Engine: Facts{DBID: "16401"},
	})

	require.Error(t, err)
	assert.Empty(t, buf.String(), "a failed sample leaves the artifact untouched")
}

func TestIndexUsageWritesTheBlockInOneWrite(t *testing.T) {
	conn := newFakeIndexUsageConn()
	writer := &countingWriter{}

	require.NoError(t, IndexUsage{}.Sample(context.Background(), conn, writer, SampleContext{
		At: at(32, 5, 112), Index: 1, Database: "orders_db", Engine: Facts{DBID: "16401"},
	}))

	assert.Equal(t, 1, writer.writes,
		"a write failing between header and body would leave the window's stub behind a half-written block")
	assert.NotEmpty(t, writer.buf.String())
}

func TestIndexUsageTruncatedWhenTheListsLeaveIndexesOut(t *testing.T) {
	tests := []struct {
		name   string
		top    int
		rows   [][]any
		header string
	}{
		{
			name:   "more indexes than the lists hold",
			top:    1,
			rows:   ordersIndexesStart()[:2],
			header: "rows=2 truncated=true scope=database indexes_written=2 indexes_total=4",
		},
		{
			name:   "the lists share an index and leave one out",
			top:    2,
			rows:   [][]any{ordersIndexesStart()[0], ordersIndexesStart()[1], ordersIndexesStart()[3]},
			header: "rows=3 truncated=true scope=database indexes_written=3 indexes_total=4",
		},
		{
			name:   "every index in a list",
			top:    3,
			rows:   ordersIndexesStart(),
			header: "rows=4 truncated=false scope=database indexes_written=4 indexes_total=4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := newFakeIndexUsageConn()
			conn.stats = repeat(rowsResult(tt.rows))

			assert.Contains(t, takeIndexSample(t, conn, IndexUsage{Top: tt.top}), tt.header,
				"truncated says whether indexes_total counts an index the lists left out")

			require.Len(t, conn.statsArgs, 1)
			assert.Equal(t, []any{tt.top}, conn.statsArgs[0], "Top is each list's LIMIT")
		})
	}
}

func TestIndexUsageDefaultTopIsSentWhenUnset(t *testing.T) {
	conn := newFakeIndexUsageConn()

	takeIndexSample(t, conn, IndexUsage{})

	require.Len(t, conn.statsArgs, 1)
	assert.Equal(t, []any{50}, conn.statsArgs[0], "50 indexes in each list")
}

func TestIndexUsageEmptyDatabaseWritesTheColumnHeaderAlone(t *testing.T) {
	conn := newFakeIndexUsageConn()
	conn.stats = repeat(rowsResult(nil))

	block := takeIndexSample(t, conn, IndexUsage{})

	assert.Contains(t, block, "rows=0 truncated=false scope=database indexes_written=0 indexes_total=0")
	assert.Empty(t, indexUsageRows(t, block), "the column header is written with no rows under it")
}

func TestIndexUsageIdentifiersWithSeparatorsRoundTrip(t *testing.T) {
	conn := newFakeIndexUsageConn()
	conn.stats = repeat(rowsResult([][]any{
		indexRow(16396, 16390, "line\nbreak,\"quoted\"", counted(1), counted(2), counted(3), counted(4), false, false, 1),
	}))

	block := takeIndexSample(t, conn, IndexUsage{})

	lines := strings.Split(strings.TrimSuffix(block, "\n"), "\n")
	require.Len(t, lines, 4, "the two header lines, the column header, and exactly one data line")

	rows := indexUsageRows(t, block)
	require.Len(t, rows, 1)

	assert.Equal(t, "line break,\"quoted\"", rows[0][colIndexRelName],
		"the line break is flattened to a space; the comma and quotes survive CSV quoting")
}
