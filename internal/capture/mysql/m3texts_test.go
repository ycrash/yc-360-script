package mysql

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/capture/dbcore"
)

const digestTextSource = "events_statements_summary_by_digest_text"

const (
	selectDigest = "44e35cee979ba420eb49a8471f852bbe15b403c89742704817dfbaace0d99dbb"
	updateDigest = "5344299ac677f3f400b670e8ad658b55519f1eca1283a638be4f85389ef979bf"
)

// digestListRow is one row of the digest read: its key, its text and whether the read
// cut the text.
type digestListRow struct {
	schemaName any
	digest     string
	text       string
	cut        bool
}

// digestListResult is the digest read's answer with digests' rows, their counters filled in.
func digestListResult(digests ...digestListRow) fakeResult {
	rows := make([][]any, len(digests))

	for i, d := range digests {
		cut := 0
		if d.cut {
			cut = 1
		}

		rows[i] = []any{d.schemaName, d.digest, "1400552", "30812144000000", "2026-10-30 02:12:09.550911", d.text, cut, len(digests)}
	}

	return fakeResult{
		columns: []string{
			"schema_name", "digest", "count_star", "sum_timer_wait", "first_seen", "digest_text", "digest_text_cut",
			"rows_total",
		},
		rows: rows,
	}
}

var (
	selectRow = digestListRow{
		schemaName: "inventory", digest: selectDigest,
		text: "SELECT `sku` , `qty` FROM `stock` WHERE `warehouse_id` = ? AND `sku` IN (...)",
	}
	updateRow = digestListRow{
		schemaName: "inventory", digest: updateDigest, text: "UPDATE `stock` SET `qty` = `qty` - ? WHERE `sku` = ?",
	}
)

// sampleAtMinute runs the cycle minute minutes after testCycleStart.
func sampleAtMinute(t *testing.T, sampler *Sampler, minute int) (dbcore.SampleResult, string) {
	t.Helper()

	return sampleOnce(t, sampler, testCycleStart.Add(time.Duration(minute)*time.Minute))
}

// textDigests returns the digest column of the text block in file; none where the
// file has no text block.
func textDigests(t *testing.T, file string) []string {
	t.Helper()

	if !strings.Contains(file, " source="+digestTextSource+" ") {
		return nil
	}

	return blockOf(t, file, digestTextSource).column("digest")
}

func TestSamplerSendsEachDigestTextUntilAnUploadOfItIsAnswered200(t *testing.T) {
	sampler := testSamplerWith(dialTo(newM3HeldConn()), onAnotherMachine)

	first, file := sampleAtMinute(t, sampler, 0)
	assert.Equal(t, []string{selectDigest, updateDigest}, textDigests(t, file))

	sampler.Uploaded(first, false)

	second, file := sampleAtMinute(t, sampler, 1)
	assert.Equal(t, []string{selectDigest, updateDigest}, textDigests(t, file), "an upload not answered 200 acknowledges nothing")

	sampler.Uploaded(second, true)

	_, file = sampleAtMinute(t, sampler, 2)
	assert.NotContains(t, file, " source="+digestTextSource+" ", "a cycle with no text to send has no text block")
}

func TestSamplerSendsADigestTextAgainWhenItsKeyReturnsToTheList(t *testing.T) {
	conn := newM3HeldConn()
	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	first, _ := sampleAtMinute(t, sampler, 0)
	sampler.Uploaded(first, true)

	conn.override("WHERE DIGEST IS NOT NULL", digestListResult(selectRow))

	second, file := sampleAtMinute(t, sampler, 1)
	assert.Empty(t, textDigests(t, file))

	sampler.Uploaded(second, true)

	conn.override("WHERE DIGEST IS NOT NULL", digestListResult(selectRow, updateRow))

	_, file = sampleAtMinute(t, sampler, 2)
	assert.Equal(t, []string{updateDigest}, textDigests(t, file), "a key that left the list is forgotten")
}

func TestSamplerForgetsNoDigestTextWhenTheDigestReadFails(t *testing.T) {
	conn := newM3HeldConn()
	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	first, _ := sampleAtMinute(t, sampler, 0)
	sampler.Uploaded(first, true)

	conn.override("WHERE DIGEST IS NOT NULL", fakeResult{err: mysqlError(1105, "HY000", "Unknown error")})

	second, file := sampleAtMinute(t, sampler, 1)
	assert.NotContains(t, file, " source="+digestTextSource+" ", "nothing is listed, so no text is sent")

	sampler.Uploaded(second, true)

	conn.override("WHERE DIGEST IS NOT NULL", digestListResult(selectRow, updateRow))

	_, file = sampleAtMinute(t, sampler, 2)
	assert.Empty(t, textDigests(t, file))
}

func TestSamplerSendsNoDigestTextInACycleWhoseDigestReadFailed(t *testing.T) {
	conn := newM3HeldConn()
	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	_, file := sampleAtMinute(t, sampler, 0)
	assert.Equal(t, []string{selectDigest, updateDigest}, textDigests(t, file))

	conn.override("WHERE DIGEST IS NOT NULL", fakeResult{err: mysqlError(1105, "HY000", "Unknown error")})

	_, file = sampleAtMinute(t, sampler, 1)
	assert.NotContains(t, file, " source="+digestTextSource+" ", "the texts pending are those of the cycle's own list")
}

func TestSamplerSendsEveryDigestTextAgainInANewRun(t *testing.T) {
	first, second := newM3HeldConn(), newM3HeldConn()
	dials := []dialFunc{dialTo(first), dialTo(second)}

	sampler := testSamplerWith(func(ctx context.Context) (Querier, dbcore.Closer, error) {
		dial := dials[0]
		dials = dials[1:]

		return dial(ctx)
	}, onAnotherMachine)

	runs := 0
	sampler.Monitor.NewCaptureID = func() string {
		runs++

		return fmt.Sprintf("run-%d", runs)
	}

	result, _ := sampleAtMinute(t, sampler, 0)
	sampler.Uploaded(result, true)

	first.lost = true

	result, file := sampleAtMinute(t, sampler, 1)

	assert.Equal(t, "run-2", result.CaptureID)
	assert.Equal(t, []string{selectDigest, updateDigest}, textDigests(t, file))
}

func TestSamplerWritesNoDigestTextOfAnEarlierRun(t *testing.T) {
	first, second := newM3HeldConn(), newM3HeldConn()
	dials := []dialFunc{dialTo(first), dialTo(second)}

	sampler := testSamplerWith(func(ctx context.Context) (Querier, dbcore.Closer, error) {
		dial := dials[0]
		dials = dials[1:]

		return dial(ctx)
	}, onAnotherMachine)

	_, file := sampleAtMinute(t, sampler, 0)
	assert.Equal(t, []string{selectDigest, updateDigest}, textDigests(t, file))

	first.lost = true
	later := testCycleStart.Add(time.Minute)
	sampler.Now = clockPastDeadlineAfter(second, "WHERE DIGEST IS NULL", later)

	result, file := sampleOnce(t, sampler, later)

	assert.Contains(t, file, "# sample_id=1 source=", "the new run's first sample, as the old run's was")
	assert.Contains(t, result.BlocksNotRead, m3DigestsSource)
	assert.NotContains(t, file, " source="+digestTextSource+" ", "the old run's list is not this cycle's")
}

func TestSamplerAcknowledgesNothingWhenTheUploadIsAnsweredAfterItsRunEnded(t *testing.T) {
	first, second := newM3HeldConn(), newM3HeldConn()
	dials := []dialFunc{
		func(context.Context) (Querier, dbcore.Closer, error) {
			return connectionClosingQuerier{fakeHeldConn: first, at: "REPLICA STATUS"}, first, nil
		},
		dialTo(second),
	}

	sampler := testSamplerWith(func(ctx context.Context) (Querier, dbcore.Closer, error) {
		dial := dials[0]
		dials = dials[1:]

		return dial(ctx)
	}, onAnotherMachine)

	result, file := sampleAtMinute(t, sampler, 0)
	assert.Equal(t, StatusConnectionLost, result.Status)
	assert.Equal(t, []string{selectDigest, updateDigest}, textDigests(t, file))

	sampler.Uploaded(result, true)

	_, file = sampleAtMinute(t, sampler, 1)
	assert.Equal(t, []string{selectDigest, updateDigest}, textDigests(t, file))
}

func TestSamplerAcknowledgesNoDigestTextOfAnOlderSample(t *testing.T) {
	sampler := testSamplerWith(dialTo(newM3HeldConn()), onAnotherMachine)

	first, _ := sampleAtMinute(t, sampler, 0)
	sampleAtMinute(t, sampler, 1)

	sampler.Uploaded(first, true)

	_, file := sampleAtMinute(t, sampler, 2)
	assert.Equal(t, []string{selectDigest, updateDigest}, textDigests(t, file))
}

func TestSamplerWritesDigestTextsAsTheRedactionRuleLeavesThem(t *testing.T) {
	for _, tt := range []struct {
		name     string
		text     string
		want     string
		redacted string
	}{
		{
			name:     "a credential statement MySQL normalized",
			text:     "CREATE SYSTEM_USER ? @? IDENTIFIED BY ? REQUIRE SSL WITH MAX_USER_CONNECTIONS ?",
			want:     "CREATE SYSTEM_USER ? @? IDENTIFIED BY ? REQUIRE SSL WITH MAX_USER_CONNECTIONS ?",
			redacted: "0",
		},
		{
			name:     "SET PASSWORD, which keeps its first two words",
			text:     "SET PASSWORD FOR ? @? = ?",
			want:     "SET PASSWORD <redacted>",
			redacted: "1",
		},
		{
			name: "an optimizer hint",
			text: "SELECT /*+ MAX_EXECUTION_TIME (?) SET_VAR ( `sort_buffer_size` = ? ) */ `id` FROM `yc_app` . `orders` " +
				"WHERE `id` = ?",
			want: "SELECT /*+ MAX_EXECUTION_TIME (?) SET_VAR ( `sort_buffer_size` = ? ) */ `id` FROM `yc_app` . `orders` " +
				"WHERE `id` = ?",
			redacted: "0",
		},
		{
			name:     "a list of values",
			text:     "SELECT (_charset) ? AS `label` , ?, ... , DATE ? , TIMESTAMP ?, ...",
			want:     "SELECT (_charset) ? AS `label` , ?, ... , DATE ? , TIMESTAMP ?, ...",
			redacted: "0",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := newM3HeldConn()
			conn.override("WHERE DIGEST IS NOT NULL", digestListResult(digestListRow{schemaName: nil, digest: selectDigest, text: tt.text}))

			_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

			block := blockOf(t, file, digestTextSource)
			assert.Equal(t, []map[string]string{{"schema_name": "", "digest": selectDigest, "digest_text": tt.want}}, block.rows())
			assert.Contains(t, block.line, " redacted="+tt.redacted+" ts=")
		})
	}
}

func TestSamplerEndsATextTheReadCutWithThreeDots(t *testing.T) {
	ors := "SELECT `id` FROM `yc_app` . `orders` WHERE " + strings.Repeat("`id` = ? OR ", 80)
	hint := "SELECT /*+ MAX_EXECUTION_TIME (?) SET_VAR ( `sort_buffer_size` = ? ) */ `id` FROM `orders`"

	for _, tt := range []struct {
		name string
		cut  string
	}{
		{name: "at a space", cut: ors[:strings.LastIndex(ors[:1000], " ")+1]},
		{name: "inside a name", cut: ors[:strings.LastIndex(ors[:1000], "`id")+2]},
		{name: "inside a hint", cut: hint[:strings.Index(hint, "SET_VAR")+3]},
		{name: "inside a name inside a hint", cut: hint[:strings.Index(hint, "sort_buffer")+4]},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := newM3HeldConn()
			conn.override("WHERE DIGEST IS NOT NULL", digestListResult(
				digestListRow{schemaName: "yc_app", digest: selectDigest, text: tt.cut, cut: true},
			))

			_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

			block := blockOf(t, file, digestTextSource)
			assert.Equal(t, []string{tt.cut + "..."}, block.column("digest_text"), "a name or hint cut short holds no value")
			assert.Contains(t, block.line, " redacted=0 text_cut=1 ts=")
		})
	}
}

func TestSamplerAddsNoMarkToATextTheServerCut(t *testing.T) {
	unmarked := "SELECT " + strings.Repeat("`a_long_column_name` , ", 42)

	conn := newM3HeldConn()
	conn.override("WHERE DIGEST IS NOT NULL", digestListResult(digestListRow{schemaName: "yc_app", digest: updateDigest, text: unmarked}))

	_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

	block := blockOf(t, file, digestTextSource)
	assert.Equal(t, []string{unmarked}, block.column("digest_text"))
	assert.Contains(t, block.line, " redacted=0 ts=")
}

func TestSamplerWritesTheDigestTextsAfterTheDeadlinePassed(t *testing.T) {
	conn := newM3HeldConn()

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)
	sampler.Now = clockPastDeadlineAfter(conn, "WHERE DIGEST IS NOT NULL", testCycleStart)

	result, file := sampleOnce(t, sampler, testCycleStart)

	assert.Equal(t, StatusDeadlineExceeded, result.Status)
	assert.Equal(t, []string{"replica_status"}, result.BlocksNotRead, "the texts came with the digest read")
	assert.Equal(t, []string{selectDigest, updateDigest}, textDigests(t, file))
}

func TestSamplerLeavesTheTextBlockOutWhenTheDeadlineKeptTheDigestReadFromStarting(t *testing.T) {
	conn := newM3HeldConn()

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)
	sampler.Now = clockPastDeadlineAfter(conn, "WHERE DIGEST IS NULL", testCycleStart)

	result, file := sampleOnce(t, sampler, testCycleStart)

	assert.Equal(t, []string{"events_statements_summary_by_digest", "replica_status"}, result.BlocksNotRead)
	assert.NotContains(t, file, " source="+digestTextSource+" ")
}

func TestSamplerTextBlockSaysWhyTheDigestBlockReadNothing(t *testing.T) {
	for _, tt := range []struct {
		reason string
		setUp  func(*fakeHeldConn)
	}{
		{reason: reasonPerformanceSchemaOff, setUp: func(conn *fakeHeldConn) { conn.performanceSchema = "0" }},
		{reason: reasonPermissionDenied, setUp: func(conn *fakeHeldConn) {
			conn.override("WHERE DIGEST IS NOT NULL", tableRefused("events_statements_summary_by_digest"))
		}},
	} {
		t.Run(tt.reason, func(t *testing.T) {
			conn := newM3HeldConn()
			tt.setUp(conn)

			sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

			for minute := range 2 {
				_, file := sampleAtMinute(t, sampler, minute)

				assert.Contains(t, blockOf(t, file, m3DigestsSource).line, " reason="+tt.reason+" ")
				assert.Contains(t, blockOf(t, file, digestTextSource).line,
					" start_ts= end_ts= duration_ms= status=OK rows=0 truncated=false scope=cluster reason="+tt.reason+" ts=",
					"cycle %d", minute+1)
			}
		})
	}
}
