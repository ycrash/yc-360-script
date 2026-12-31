package postgres

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

const textSource = "pg_stat_statements_text"

// sampleCycle runs the cycle minute minutes after testCycleStart, with skipped cycles
// before it, and returns its result and file.
func sampleCycle(t *testing.T, sampler *Sampler, minute, skipped int) (dbcore.SampleResult, string) {
	t.Helper()

	var file bytes.Buffer

	result, err := sampler.Sample(context.Background(), testCycleStart.Add(time.Duration(minute)*time.Minute),
		skipped, &file, nil)
	require.NoError(t, err)

	return result, file.String()
}

// timesRun returns how many times sql is in statements.
func timesRun(statements []string, sql string) int {
	count := 0

	for _, statement := range statements {
		if statement == sql {
			count++
		}
	}

	return count
}

// textKeys are the text read's arrays for statements of fullAnswers.
func textKeys(queryIDs ...string) []any {
	n := len(queryIDs)

	return []any{queryIDs, slices.Repeat([]string{"16390"}, n), slices.Repeat([]string{"16401"}, n),
		slices.Repeat([]string{"true"}, n)}
}

const (
	ordersQueryID = "-5842585100180774615"
	itemsQueryID  = "2129409088583881841"
)

func TestSamplerAsksForTheTextOfEveryListedStatementByItsKey(t *testing.T) {
	conn := newFakeM3Conn()

	sampleWith(t, conn)

	assert.Equal(t, textKeys(ordersQueryID, itemsQueryID), conn.args[m3TextsSQL])
	assert.Equal(t, m3TextsSQL, conn.ran[len(conn.ran)-1], "the text read runs last")
}

func TestSamplerSendsNoTextTheServerHas(t *testing.T) {
	conn := newFakeM3Conn()
	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	first, _ := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(first, true)

	_, file := sampleCycle(t, sampler, 1, 0)

	assert.Equal(t, golden(t, "pg_m3_later.txt"), file)
	assert.Equal(t, 1, timesRun(conn.ran, m3TextsSQL))
}

func TestSamplerSendsTheTextsAgainAfterAFailedUpload(t *testing.T) {
	conn := newFakeM3Conn()
	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	first, _ := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(first, false)

	_, file := sampleCycle(t, sampler, 1, 0)

	header, body, ok := sampleBlockOf(t, file, textSource)
	require.True(t, ok, "an upload not answered 200 acknowledges nothing")
	assert.Equal(t, "2", header["rows"])
	assert.Len(t, body, 3)
	assert.Equal(t, textKeys(ordersQueryID, itemsQueryID), conn.args[m3TextsSQL])
}

func TestSamplerAcknowledgesOnlyTheTextsItSent(t *testing.T) {
	conn := newFakeM3Conn()

	texts := conn.answers[m3TextsSQL].rows
	conn.answers[m3TextsSQL] = fakeAnswer{rows: texts[:1]}

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	first, _ := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(first, true)

	conn.answers[m3TextsSQL] = fakeAnswer{rows: texts[1:]}

	_, file := sampleCycle(t, sampler, 1, 0)

	assert.Equal(t, textKeys(itemsQueryID), conn.args[m3TextsSQL],
		"a text the read did not return was not sent, so it is still pending")

	_, body, ok := sampleBlockOf(t, file, textSource)
	require.True(t, ok)
	assert.Len(t, body, 2)
}

func TestSamplerSendsATextAgainWhenItsStatementReturnsToTheList(t *testing.T) {
	conn := newFakeM3Conn()
	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	statementsSQL, _ := m3StatementsSQL([]string{"stats_since", "toplevel"})
	both := conn.answers[statementsSQL]

	first, _ := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(first, true)

	conn.answers[statementsSQL] = fakeAnswer{rows: both.rows[:1]}

	second, file := sampleCycle(t, sampler, 1, 0)
	sampler.Uploaded(second, true)

	_, _, ok := sampleBlockOf(t, file, textSource)
	assert.False(t, ok, "no text is pending")

	conn.answers[statementsSQL] = both
	conn.answers[m3TextsSQL] = fakeAnswer{rows: conn.answers[m3TextsSQL].rows[1:]}

	_, file = sampleCycle(t, sampler, 2, 0)

	assert.Equal(t, textKeys(itemsQueryID), conn.args[m3TextsSQL],
		"a statement that left the list is forgotten, so its text is sent when it returns")

	_, body, ok := sampleBlockOf(t, file, textSource)
	require.True(t, ok)
	assert.Len(t, body, 2)
}

func TestSamplerForgetsNoTextWhenTheStatementReadFails(t *testing.T) {
	conn := newFakeM3Conn()
	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	statementsSQL, _ := m3StatementsSQL([]string{"stats_since", "toplevel"})
	both := conn.answers[statementsSQL]

	first, _ := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(first, true)

	conn.answers[statementsSQL] = fakeAnswer{err: statementTimedOut()}

	_, file := sampleCycle(t, sampler, 1, 0)

	_, _, ok := sampleBlockOf(t, file, textSource)
	assert.False(t, ok, "without a list no text is known to be pending")

	conn.answers[statementsSQL] = both

	_, file = sampleCycle(t, sampler, 2, 0)

	_, _, ok = sampleBlockOf(t, file, textSource)
	assert.False(t, ok, "the failed read forgot no text")
	assert.Equal(t, 1, timesRun(conn.ran, m3TextsSQL))
}

func TestSamplerDelaysTheTextReadFifteenCyclesAfterAFailure(t *testing.T) {
	conn := newFakeM3Conn()
	texts := conn.answers[m3TextsSQL]
	conn.answers[m3TextsSQL] = fakeAnswer{err: statementTimedOut()}

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	failed, file := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(failed, true)

	header, body, ok := sampleBlockOf(t, file, textSource)
	require.True(t, ok)
	assert.Equal(t, statusTimeout, header["status"])
	assert.Equal(t, "ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", header["error"])
	assert.Equal(t, "0", header["rows"])
	assert.NotContains(t, header, "redacted", "no text was read")
	assert.Len(t, body, 1)
	assert.Equal(t, StatusComplete, failed.Status, "a failed read leaves the cycle complete")

	conn.answers[m3TextsSQL] = texts

	for minute := 1; minute <= dbcore.TextRetryCycles; minute++ {
		result, file := sampleCycle(t, sampler, minute, 0)
		sampler.Uploaded(result, true)

		header, body, ok := sampleBlockOf(t, file, textSource)
		require.True(t, ok, "cycle %d", minute)
		assert.Equal(t, statusOK, header["status"])
		assert.Equal(t, reasonBackingOff, header["reason"])
		assert.Equal(t, "2", header["texts_pending"])
		assert.Empty(t, header["start_ts"], "no statement ran")
		assert.Len(t, body, 1)
	}

	assert.Equal(t, 1, timesRun(conn.ran, m3TextsSQL), "nothing is read during the delay")

	_, file = sampleCycle(t, sampler, dbcore.TextRetryCycles+1, 0)

	header, _, _ = sampleBlockOf(t, file, textSource)
	assert.Equal(t, "2", header["rows"], "the read is retried after fifteen cycles")
}

func TestSamplerAcknowledgesNoTextASampleDidNotCarry(t *testing.T) {
	conn := newFakeM3Conn()
	texts := conn.answers[m3TextsSQL]

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	first, _ := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(first, false)

	conn.answers[m3TextsSQL] = fakeAnswer{err: statementTimedOut()}

	failed, _ := sampleCycle(t, sampler, 1, 0)
	sampler.Uploaded(failed, true)

	conn.answers[m3TextsSQL] = texts

	_, file := sampleCycle(t, sampler, 2, 0)

	header, _, ok := sampleBlockOf(t, file, textSource)
	require.True(t, ok)
	assert.Equal(t, "2", header["texts_pending"], "the failed read's sample carried no text, so its 200 acknowledged none")
}

func TestSamplerCountsSkippedCyclesInTheDelayAfterAFailedTextRead(t *testing.T) {
	conn := newFakeM3Conn()
	texts := conn.answers[m3TextsSQL]
	conn.answers[m3TextsSQL] = fakeAnswer{err: statementTimedOut()}

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	sampleCycle(t, sampler, 0, 0)

	conn.answers[m3TextsSQL] = texts

	_, file := sampleCycle(t, sampler, dbcore.TextRetryCycles, dbcore.TextRetryCycles-1)

	header, _, _ := sampleBlockOf(t, file, textSource)
	assert.Equal(t, fmt.Sprint(dbcore.TextRetryCycles+1), header["sample_id"])
	assert.Equal(t, reasonBackingOff, header["reason"], "the skipped cycles used up their sample_ids")

	_, file = sampleCycle(t, sampler, dbcore.TextRetryCycles+1, 0)

	header, _, _ = sampleBlockOf(t, file, textSource)
	assert.Equal(t, "2", header["rows"])
}

func TestSamplerLeavesOutATextTheServerCouldNotLoad(t *testing.T) {
	conn := newFakeM3Conn()

	texts := conn.answers[m3TextsSQL].rows
	conn.answers[m3TextsSQL] = fakeAnswer{rows: [][]any{
		{ptr(int64(-5842585100180774615)), ptr("16390"), ptr("16401"), ptr(true), (*string)(nil)},
		texts[1],
	}}

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	first, file := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(first, true)

	header, body, ok := sampleBlockOf(t, file, textSource)
	require.True(t, ok)
	assert.Equal(t, "1", header["rows"])
	assert.Equal(t, []string{
		"queryid,userid,dbid,toplevel,query",
		itemsQueryID + `,16390,16401,true,"SELECT sku, qty FROM items WHERE warehouse = '<redacted>' AND qty > $1"`,
	}, body, "a NULL text carries nothing")

	sampleCycle(t, sampler, 1, 0)

	assert.Equal(t, textKeys(ordersQueryID), conn.args[m3TextsSQL], "so it is still pending")
}

func TestSamplerLeavesTheTextBlockOutWhenNothingIsPendingDuringTheDelay(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3TextsSQL] = fakeAnswer{err: statementTimedOut()}

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	sampleCycle(t, sampler, 0, 0)

	statementsSQL, _ := m3StatementsSQL([]string{"stats_since", "toplevel"})
	conn.answers[statementsSQL] = fakeAnswer{}

	_, file := sampleCycle(t, sampler, 1, 0)

	_, _, ok := sampleBlockOf(t, file, textSource)
	assert.False(t, ok, "the pending statements left the list")
}

func TestSamplerTextBlockSaysTheStatementBlocksReasonDuringTheDelay(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3TextsSQL] = fakeAnswer{err: statementTimedOut()}

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	sampleCycle(t, sampler, 0, 0)

	facts := extensionValues("1.11", ptr("stats_since,toplevel"))
	facts[8] = false
	conn.extension = fakeRow{values: facts}

	_, file := sampleCycle(t, sampler, 1, 0)

	header, _, ok := sampleBlockOf(t, file, textSource)
	require.True(t, ok)
	assert.Equal(t, reasonPermissionDenied, header["reason"])
	assert.NotContains(t, header, "texts_pending")
}

func TestSamplerRedactsAValueTheCutSplits(t *testing.T) {
	conn := newFakeM3Conn()

	prefix := "SELECT sku FROM items WHERE note = '"
	query := prefix + strings.Repeat("s", m3MaxQueryText) + "' AND qty > $1"
	conn.answers[m3TextsSQL] = fakeAnswer{rows: [][]any{
		{ptr(int64(-5842585100180774615)), ptr("16390"), ptr("16401"), ptr(true), ptr(query)},
	}}

	header, body, ok := sampleBlockOf(t, sampleWith(t, conn), textSource)
	require.True(t, ok)

	assert.Equal(t, "1", header["queries_truncated"])
	assert.Equal(t, "1", header["redacted"])
	assert.Equal(t, ordersQueryID+",16390,16401,true,"+prefix+"<redacted>...", body[1],
		"the part of the value before the cut is replaced too")
}

func TestSamplerCutsATextAtAThousandRunes(t *testing.T) {
	conn := newFakeM3Conn()

	query := "SELECT " + strings.Repeat("é, ", 400) + "sku FROM items WHERE warehouse = 'north-7'"
	conn.answers[m3TextsSQL] = fakeAnswer{rows: [][]any{
		{ptr(int64(-5842585100180774615)), ptr("16390"), ptr("16401"), ptr(true), ptr(query)},
	}}

	header, body, ok := sampleBlockOf(t, sampleWith(t, conn), textSource)
	require.True(t, ok)

	assert.Equal(t, "1", header["queries_truncated"])
	assert.Equal(t, "0", header["redacted"], "the value lies past the cut")

	cell := strings.TrimPrefix(body[1], "-5842585100180774615,16390,16401,true,")
	assert.Equal(t, strings.Trim(cell, `"`), string([]rune(query)[:m3MaxQueryText])+"...")
	assert.Equal(t, m3MaxQueryText+3, utf8.RuneCountInString(strings.Trim(cell, `"`)), "the cut counts runes")
}

func TestSamplerNamesTheTextReadWhenTheConnectionIsLostAfterTheStatementRead(t *testing.T) {
	conn := newFakeM3Conn()
	conn.closeConnectionOn = m3HiddenStatementsSQL

	result, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	assert.Equal(t, StatusConnectionLost, result.Status)
	assert.Equal(t, []string{textSource}, result.BlocksNotRead, "the statements were listed, so their texts were pending")
	assert.NotContains(t, file, " source="+textSource+" ")
}

func TestSamplerSendsEveryTextAgainInANewRun(t *testing.T) {
	first, second := newFakeM3Conn(), newFakeM3Conn()
	conns := []*fakeM3Conn{first, second}

	dial := func(context.Context, Target) (windowConn, error) {
		conn := conns[0]
		conns = conns[1:]

		return conn, nil
	}

	sampler := testSamplerWith(testSamplerOptions(), dial, baseInspector())

	runs := 0
	sampler.Monitor.NewCaptureID = func() string {
		runs++

		return fmt.Sprintf("run-%d", runs)
	}

	result, _ := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(result, true)

	first.lost = true

	result, file := sampleCycle(t, sampler, 1, 0)
	assert.Equal(t, "run-2", result.CaptureID)

	header, _, ok := sampleBlockOf(t, file, textSource)
	require.True(t, ok)
	assert.Equal(t, "2", header["rows"])
}

func TestSamplerTextReadAtExtension18(t *testing.T) {
	conn := newFakeM3Conn()
	conn.extension = fakeRow{values: extensionValues("1.8", nil)}

	threePartSQL, _ := m3StatementsSQL(nil)
	conn.answers[threePartSQL] = fakeAnswer{rows: [][]any{
		{ptr(int64(-5842585100180774615)), ptr("16390"), ptr("16401"), ptr(int64(410233)), ptr(7412211.4),
			ptr(int64(1))},
	}}
	conn.answers[m3ThreePartTextsSQL] = fakeAnswer{rows: [][]any{
		{ptr(int64(-5842585100180774615)), ptr("16390"), ptr("16401"), ptr("SELECT $1")},
	}}

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	result, file := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(result, true)

	assert.Equal(t, []any{[]string{ordersQueryID}, []string{"16390"}, []string{"16401"}}, conn.args[m3ThreePartTextsSQL],
		"at 1.8 the key has three parts")
	assert.NotContains(t, conn.ran, m3TextsSQL)

	_, body, ok := sampleBlockOf(t, file, textSource)
	require.True(t, ok)
	assert.Equal(t, []string{"queryid,userid,dbid,toplevel,query", ordersQueryID + ",16390,16401,,SELECT $1"}, body,
		"toplevel is empty")

	_, file = sampleCycle(t, sampler, 1, 0)

	_, _, ok = sampleBlockOf(t, file, textSource)
	assert.False(t, ok, "the three-part key was acknowledged")
}

func TestSamplerTextBlockLeftOutWhenNoStatementIsListed(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers = loginOnlyAnswers()

	file := sampleWith(t, conn)

	_, _, ok := sampleBlockOf(t, file, textSource)
	assert.False(t, ok)
	assert.False(t, slices.Contains(conn.ran, m3TextsSQL))
}
