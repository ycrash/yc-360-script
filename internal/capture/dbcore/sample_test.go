package dbcore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBlock writes body and returns header, timing a read of the connection over two
// clock reads. onRead runs first, so a test can lose the connection during the read.
type fakeBlock struct {
	info   BlockInfo
	header SampleHeader
	body   string
	err    error
	onRead func()

	cycles []Cycle[*fakeQuerier, fakeFacts]

	// ctxErrs holds, for each read, its context's error once onRead has run.
	ctxErrs []error
}

func (b *fakeBlock) Info() BlockInfo { return b.info }

func (b *fakeBlock) Read(ctx context.Context, c Cycle[*fakeQuerier, fakeFacts], body io.Writer) (SampleHeader, error) {
	b.cycles = append(b.cycles, c)

	if b.onRead != nil {
		b.onRead()
	}

	b.ctxErrs = append(b.ctxErrs, ctx.Err())

	if b.err != nil {
		return SampleHeader{}, b.err
	}

	header := b.header
	if b.info.NeedsConnection {
		header.Reads = Span{Start: c.Sample.Now(), End: c.Sample.Now()}
	}

	_, err := io.WriteString(body, b.body)

	return header, err
}

func targetBlock() *fakeBlock {
	return &fakeBlock{
		info:   BlockInfo{Source: "target"},
		header: SampleHeader{Status: StatusOK, Rows: 1},
		body:   "key,value\nhost,db1\n",
	}
}

func readBlock(source string) *fakeBlock {
	return &fakeBlock{
		info:   BlockInfo{Source: source, NeedsConnection: true},
		header: SampleHeader{Status: StatusOK, Rows: 1},
		body:   "calls\n7\n",
	}
}

func logBlock() *fakeBlock {
	return &fakeBlock{
		info:   BlockInfo{Source: "log", Format: FormatText},
		header: SampleHeader{Status: StatusOK, Rows: 1, Fields: []HeaderField{{"bytes", "6"}}},
		body:   "ERROR\n",
	}
}

// newTestSampler returns a sampler over tm whose statements are timed 1ms apart from
// each cycle's scheduled start, and whose deadline clock stays at testStart, before
// every cycle.
func newTestSampler(tm *testMonitor, blocks ...*fakeBlock) *Sampler[*fakeQuerier, fakeFacts] {
	tm.StatementClock = func(at time.Time) func() time.Time {
		reads := 0

		return func() time.Time {
			reads++

			return at.Add(time.Duration(reads) * time.Millisecond)
		}
	}

	sampler := &Sampler[*fakeQuerier, fakeFacts]{
		Monitor:  tm.Monitor,
		Source:   "test_m3",
		Interval: time.Minute,
		Now:      func() time.Time { return testStart },
	}
	for _, block := range blocks {
		sampler.Blocks = append(sampler.Blocks, block)
	}

	return sampler
}

func sample(t *testing.T, sampler *Sampler[*fakeQuerier, fakeFacts], at time.Time, skipped int) (SampleResult, string) {
	t.Helper()

	return sampleIn(t, context.Background(), sampler, at, skipped)
}

func sampleIn(t *testing.T, ctx context.Context, sampler *Sampler[*fakeQuerier, fakeFacts], at time.Time, skipped int,
) (SampleResult, string) {
	t.Helper()

	var file bytes.Buffer

	result, err := sampler.Sample(ctx, at, skipped, &file, nil)
	require.NoError(t, err)

	return result, file.String()
}

func lines(text ...string) string {
	return strings.Join(text, "\n") + "\n"
}

func TestSamplerWritesEveryBlockBetweenTheOpeningAndClosingLines(t *testing.T) {
	tm := newTestMonitor()
	counters := readBlock("counters")
	counters.header.Fields = []HeaderField{{"rows_total", "1"}}

	result, file := sample(t, newTestSampler(tm, targetBlock(), counters, logBlock()), cycleStart(1), 0)

	assert.Equal(t, lines(
		"# engine=testdb source=test_m3 v=1 format=csv scope=cluster db=orders schema=orders_schema status=started schedule=periodic interval=60s samples_expected=1 ts=2026-10-27T09:01:00.000Z",
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version=8.4.3 v=1 format=csv db=orders schema=orders_schema",
		"# sample_id=1 source=target start_ts= end_ts= duration_ms= status=OK rows=1 truncated=false scope=cluster ts=2026-10-27T09:01:00.000Z",
		"key,value",
		"host,db1",
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version=8.4.3 v=1 format=csv db=orders schema=orders_schema",
		"# sample_id=1 source=counters start_ts=2026-10-27T09:01:00.001Z end_ts=2026-10-27T09:01:00.002Z duration_ms=1 status=OK rows=1 truncated=false scope=cluster rows_total=1 ts=2026-10-27T09:01:00.000Z",
		"calls",
		"7",
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version=8.4.3 v=1 format=text db=orders schema=orders_schema",
		"# sample_id=1 source=log start_ts= end_ts= duration_ms= status=OK rows=1 truncated=false scope=cluster bytes=6 ts=2026-10-27T09:01:00.000Z",
		"ERROR",
		"# engine=testdb source=test_m3 v=1 format=csv scope=cluster db=orders schema=orders_schema status=complete samples_expected=1 samples_written=1 cycles_skipped=0 ts=2026-10-27T09:01:00.003Z",
	), file)

	assert.Equal(t, SampleResult{
		CycleResult: CycleResult{Status: StatusComplete, SamplesWritten: 1},
		CaptureID:   "run-1",
		sample:      sampleKey{captureID: "run-1", sampleID: 1},
	}, result)
}

func TestSamplerCountsSkippedCyclesOnTheClosingLine(t *testing.T) {
	tm := newTestMonitor()
	sampler := newTestSampler(tm, readBlock("counters"))

	sample(t, sampler, cycleStart(1), 0)
	result, file := sample(t, sampler, cycleStart(4), 2)

	assert.Contains(t, file, "\n# sample_id=4 source=counters ", "the two skipped cycles used up sample_ids 2 and 3")
	assert.Contains(t, file, " status=complete samples_expected=1 samples_written=1 cycles_skipped=2 ts=")
	assert.Equal(t, "run-1", result.CaptureID)
}

func TestSamplerRefusedCycleWritesTheBlocksThatNeedNoConnection(t *testing.T) {
	tm := newTestMonitor(errors.New("refused"))
	target, counters := targetBlock(), readBlock("counters")

	result, file := sample(t, newTestSampler(tm, target, counters, logBlock()), cycleStart(1), 0)

	assert.Equal(t, lines(
		"# engine=testdb source=test_m3 v=1 format=csv scope=cluster db=configured schema= status=started schedule=periodic interval=60s samples_expected=1 ts=2026-10-27T09:01:00.000Z",
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version= v=1 format=csv db=configured schema=",
		"# sample_id=1 source=target start_ts= end_ts= duration_ms= status=OK rows=1 truncated=false scope=cluster ts=2026-10-27T09:01:00.000Z",
		"key,value",
		"host,db1",
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version= v=1 format=text db=configured schema=",
		"# sample_id=1 source=log start_ts= end_ts= duration_ms= status=OK rows=1 truncated=false scope=cluster bytes=6 ts=2026-10-27T09:01:00.000Z",
		"ERROR",
		"# engine=testdb source=test_m3 v=1 format=csv scope=cluster db=configured schema= status=connect_failed samples_expected=1 samples_written=0 cycles_skipped=0 connect_error=token:refused connect_message=message:refused ts=2026-10-27T09:01:00.001Z",
	), file, "a read of the database is left out, not listed as not read")

	assert.Empty(t, counters.cycles)
	require.Len(t, target.cycles, 1)
	assert.False(t, target.cycles[0].Connected(), "a block is told the cycle has no connection")

	require.NotNil(t, result.Report, "the first refusal is reported")
	assert.Equal(t, "run-1", result.CaptureID)
}

func TestSamplerConnectionLostNamesTheReadsItDidNotMake(t *testing.T) {
	tm := newTestMonitor()

	locks := readBlock("locks")
	locks.header = SampleHeader{Status: StatusError, Fields: []HeaderField{{"error", "unexpected EOF"}}}
	locks.onRead = func() {
		tm.conns[0].lost = true
		tm.conns[0].lossErr = errors.New("FATAL: terminating connection, password s3cret (SQLSTATE 57P01)")
	}

	statements, replication, log := readBlock("statements"), readBlock("replication"), logBlock()

	result, file := sample(t, newTestSampler(tm, readBlock("counters"), locks, statements, replication, log),
		cycleStart(1), 0)

	assert.Contains(t, file, "\n# sample_id=1 source=locks start_ts=2026-10-27T09:01:00.003Z end_ts=2026-10-27T09:01:00.004Z duration_ms=1 status=ERROR rows=0 truncated=false scope=cluster error=\"unexpected EOF\" ts=")
	assert.NotContains(t, file, "source=statements", "a read not made is not written as a failed one")
	assert.NotContains(t, file, "source=replication")
	assert.Contains(t, file, "\n# sample_id=1 source=log ", "a block that needs no connection is still read")

	assert.True(t, strings.HasSuffix(file, "\n# engine=testdb source=test_m3 v=1 format=csv scope=cluster db=orders schema=orders_schema status=connection_lost samples_expected=1 samples_written=1 cycles_skipped=0 connection_error=\"FATAL: terminating connection, password <redacted> (SQLSTATE 57P01)\" blocks_not_read=statements,replication ts=2026-10-27T09:01:00.005Z\n"), file)

	assert.Empty(t, statements.cycles)
	assert.Len(t, log.cycles, 1)
	assert.Equal(t, []string{"statements", "replication"}, result.BlocksNotRead)
	assert.True(t, tm.conns[0].closed, "the run ended with its connection")
}

func TestSamplerConnectionLostAfterTheLastReadLeavesNothingNotRead(t *testing.T) {
	tm := newTestMonitor()

	counters := readBlock("counters")
	counters.onRead = func() { tm.conns[0].lost = true }

	_, file := sample(t, newTestSampler(tm, counters, logBlock()), cycleStart(1), 0)

	assert.Contains(t, file, " status=connection_lost samples_expected=1 samples_written=1 cycles_skipped=0 connection_error= blocks_not_read= ts=",
		"the keys are written empty: no error kept, no read left")
}

func TestSamplerPartialWhenNoReadOfTheDatabaseSucceeded(t *testing.T) {
	tm := newTestMonitor()

	counters, locks := readBlock("counters"), readBlock("locks")
	counters.header.Status = StatusError
	locks.header.Status = StatusTimeout

	result, file := sample(t, newTestSampler(tm, targetBlock(), counters, locks, logBlock()), cycleStart(1), 0)

	assert.Equal(t, StatusPartial, result.Status, "blocks that read no database do not count")
	assert.Contains(t, file, " status=partial samples_expected=1 samples_written=0 cycles_skipped=0 ts=")
}

func TestSamplerPartialWhenTheDatabaseRefusedEveryRead(t *testing.T) {
	tm := newTestMonitor()

	counters, locks := readBlock("counters"), readBlock("locks")
	counters.header.Status = StatusError
	locks.header.Refused = true

	result, file := sample(t, newTestSampler(tm, targetBlock(), counters, locks, logBlock()), cycleStart(1), 0)

	assert.Equal(t, StatusPartial, result.Status, "a refused read returned nothing")
	assert.Contains(t, file, " status=partial samples_expected=1 samples_written=0 cycles_skipped=0 ts=")
}

func TestSamplerPartialWhenOnlyAReadThatIsNotCountedSucceeded(t *testing.T) {
	tm := newTestMonitor()

	counters, digests := readBlock("counters"), readBlock("digests")
	counters.header.Status = StatusError
	digests.info.NotCounted = true

	result, file := sample(t, newTestSampler(tm, targetBlock(), counters, digests, logBlock()), cycleStart(1), 0)

	assert.Equal(t, StatusPartial, result.Status, "a read that is not counted leaves the sample partial")
	assert.Contains(t, file, " source=digests ")
	assert.Contains(t, file, " status=partial samples_expected=1 samples_written=0 cycles_skipped=0 ts=")
}

func TestSamplerWritesABlockThatCouldNotBeWrittenAsAnError(t *testing.T) {
	tm := newTestMonitor(errors.New("refused"))

	target := targetBlock()
	target.err = errors.New("csv: bad row, password s3cret")

	result, file := sample(t, newTestSampler(tm, target, logBlock()), cycleStart(1), 0)

	assert.Equal(t, lines(
		"# engine=testdb source=test_m3 v=1 format=csv scope=cluster db=configured schema= status=started schedule=periodic interval=60s samples_expected=1 ts=2026-10-27T09:01:00.000Z",
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version= v=1 format=csv db=configured schema=",
		"# sample_id=1 source=target start_ts= end_ts= duration_ms= status=ERROR rows=0 truncated=false scope=cluster error=\"csv: bad row, password <redacted>\" ts=2026-10-27T09:01:00.000Z",
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version= v=1 format=text db=configured schema=",
		"# sample_id=1 source=log start_ts= end_ts= duration_ms= status=OK rows=1 truncated=false scope=cluster bytes=6 ts=2026-10-27T09:01:00.000Z",
		"ERROR",
		"# engine=testdb source=test_m3 v=1 format=csv scope=cluster db=configured schema= status=connect_failed samples_expected=1 samples_written=0 cycles_skipped=0 connect_error=token:refused connect_message=message:refused ts=2026-10-27T09:01:00.001Z",
	), file, "what the cycle collected is still sent")

	assert.Equal(t, StatusConnectFailed, result.Status)
}

func TestSamplerReadThatCouldNotBeWrittenDoesNotCountAsSucceeded(t *testing.T) {
	tm := newTestMonitor()

	failing := readBlock("counters")
	failing.err = errors.New("short write")

	result, file := sample(t, newTestSampler(tm, failing), cycleStart(1), 0)

	assert.Contains(t, file, " source=counters start_ts= end_ts= duration_ms= status=ERROR rows=0 truncated=false scope=cluster error=\"short write\" ts=")
	assert.NotContains(t, file, "calls\n", "the body is dropped")
	assert.Equal(t, StatusPartial, result.Status)
}

func TestSamplerConnectionLostBeforeTheFirstReadNamesEveryRead(t *testing.T) {
	tm := newTestMonitor()

	sampler := newTestSampler(tm, targetBlock(), readBlock("counters"), readBlock("locks"), logBlock())
	sample(t, sampler, cycleStart(1), 0)

	tm.Engine.Identify = func(_ context.Context, _ *fakeQuerier, base SampleContext[fakeFacts]) SampleContext[fakeFacts] {
		tm.conns[0].lost = true

		return base
	}

	result, file := sample(t, sampler, cycleStart(2), 0)

	assert.Contains(t, file, "\n# sample_id=2 source=target ")
	assert.Contains(t, file, "\n# sample_id=2 source=log ")
	assert.NotContains(t, file, "source=counters")
	assert.True(t, strings.HasSuffix(file, " db=configured schema= status=connection_lost samples_expected=1 samples_written=0 cycles_skipped=0 connection_error= blocks_not_read=counters,locks ts=2026-10-27T09:02:00.001Z\n"), file)
	assert.Equal(t, "run-1", result.CaptureID, "the run the cycle began in")
	assert.True(t, tm.conns[0].closed)
}

func TestSamplerRefusalWithNoMessageLeavesConnectMessageOut(t *testing.T) {
	tm := newTestMonitor(errors.New("refused"))
	tm.ConnectMessage = func(error) string { return "" }

	_, file := sample(t, newTestSampler(tm), cycleStart(1), 0)

	assert.True(t, strings.HasSuffix(file, " status=connect_failed samples_expected=1 samples_written=0 cycles_skipped=0 connect_error=token:refused ts=2026-10-27T09:01:00.001Z\n"), file)
}

func TestSamplerWritesItsOwnVersionOnEveryLine(t *testing.T) {
	sampler := newTestSampler(newTestMonitor(), readBlock("counters"))
	sampler.Version = 3

	_, file := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, 3, strings.Count(file, " v=3 "), file)
	assert.NotContains(t, file, " v=1 ")
}

func TestSamplerWritesNoNegativeSkippedCount(t *testing.T) {
	_, file := sample(t, newTestSampler(newTestMonitor(), readBlock("counters")), cycleStart(1), -1)

	assert.Contains(t, file, " cycles_skipped=0 ts=")
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("read-only file system") }

func TestSamplerReturnsTheFilesWriteError(t *testing.T) {
	result, err := newTestSampler(newTestMonitor(), readBlock("counters")).
		Sample(context.Background(), cycleStart(1), 0, failingWriter{}, nil)

	require.EqualError(t, err, "read-only file system")
	assert.Equal(t, StatusComplete, result.Status)
}

// conditionalBlock is a read that belongs in a cycle's sample only where applies
// says so.
type conditionalBlock struct {
	*fakeBlock

	applies bool
}

func (b conditionalBlock) Applies(Cycle[*fakeQuerier, fakeFacts]) bool { return b.applies }

func TestSamplerLeavesOutABlockThatDoesNotApply(t *testing.T) {
	tm := newTestMonitor()

	replay := conditionalBlock{fakeBlock: readBlock("replay")}
	receiver := conditionalBlock{fakeBlock: readBlock("receiver"), applies: true}

	sampler := newTestSampler(tm, readBlock("counters"))
	sampler.Blocks = append(sampler.Blocks, replay, receiver)

	result, file := sample(t, sampler, cycleStart(1), 0)

	assert.NotContains(t, file, "source=replay")
	assert.Empty(t, replay.cycles, "a block that does not apply is not read")
	assert.Contains(t, file, "\n# sample_id=1 source=receiver ")
	assert.Equal(t, StatusComplete, result.Status)
}

func TestSamplerConnectionLostNamesOnlyTheBlocksThatApply(t *testing.T) {
	tm := newTestMonitor()

	counters := readBlock("counters")
	counters.onRead = func() { tm.conns[0].lost = true }

	sampler := newTestSampler(tm, counters)
	sampler.Blocks = append(sampler.Blocks,
		conditionalBlock{fakeBlock: readBlock("replay")},
		conditionalBlock{fakeBlock: readBlock("receiver"), applies: true},
		readBlock("slots"))

	result, file := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, []string{"receiver", "slots"}, result.BlocksNotRead)
	assert.Contains(t, file, " blocks_not_read=receiver,slots ts=")
}

// minuteDeadline is a minute-long cycle's deadline, 45 seconds after its start.
const minuteDeadline = 45 * time.Second

func TestSamplerDeadlineListsTheReadsThatDidNotStart(t *testing.T) {
	tm := newTestMonitor()
	now := cycleStart(1)

	locks := readBlock("locks")
	locks.onRead = func() { now = cycleStart(1).Add(minuteDeadline) }

	statements, replication, log := readBlock("statements"), readBlock("replication"), logBlock()

	sampler := newTestSampler(tm, readBlock("counters"), locks, statements, replication, log)
	sampler.Blocks = append(sampler.Blocks, conditionalBlock{fakeBlock: readBlock("replay")})
	sampler.Now = func() time.Time { return now }

	result, file := sample(t, sampler, cycleStart(1), 0)

	assert.Contains(t, file, "\n# sample_id=1 source=locks ", "a read already running is not stopped")
	assert.NotContains(t, file, "source=statements", "a read that did not start is not written")
	assert.NotContains(t, file, "source=replication")
	assert.Contains(t, file, "\n# sample_id=1 source=log ", "a block that needs no connection is still written")
	assert.True(t, strings.HasSuffix(file, " db=orders schema=orders_schema status=deadline_exceeded samples_expected=1 samples_written=1 cycles_skipped=0 blocks_not_read=statements,replication ts=2026-10-27T09:01:00.005Z\n"), file)

	assert.Equal(t, StatusDeadlineExceeded, result.Status)
	assert.Equal(t, []string{"statements", "replication"}, result.BlocksNotRead, "only the reads that apply")
	assert.Empty(t, statements.cycles)
	require.Len(t, log.cycles, 1)
	assert.True(t, log.cycles[0].DeadlineExceeded(), "a block that needs no connection is told the deadline was reached")
	assert.False(t, tm.conns[0].closed, "the deadline does not close the connection")

	next, file := sample(t, sampler, cycleStart(2), 0)

	assert.Equal(t, StatusComplete, next.Status, "the next cycle has a deadline of its own")
	assert.Equal(t, "run-1", next.CaptureID, "the run goes on")
	assert.Contains(t, file, "\n# sample_id=2 source=statements ")
}

func TestSamplerDeadlineIsThePeriodLessItsMargin(t *testing.T) {
	for _, tc := range []struct {
		period, deadline time.Duration
	}{
		{40 * time.Second, 30 * time.Second},
		{59 * time.Second, 44250 * time.Millisecond},
		{time.Minute, 45 * time.Second},
		{3 * time.Minute, 165 * time.Second},
	} {
		t.Run(tc.period.String(), func(t *testing.T) {
			readAt := func(elapsed time.Duration) string {
				sampler := newTestSampler(newTestMonitor(), readBlock("counters"))
				sampler.Interval = tc.period
				sampler.Now = func() time.Time { return cycleStart(1).Add(elapsed) }

				result, _ := sample(t, sampler, cycleStart(1), 0)

				return result.Status
			}

			assert.Equal(t, StatusComplete, readAt(tc.deadline-time.Millisecond), "a read starts before the deadline")
			assert.Equal(t, StatusDeadlineExceeded, readAt(tc.deadline), "no read starts at the deadline")
		})
	}
}

func TestSamplerDeadlineReachedAfterTheLastReadLeavesTheCycleComplete(t *testing.T) {
	tm := newTestMonitor()
	now := cycleStart(1)

	counters := readBlock("counters")
	counters.onRead = func() { now = cycleStart(1).Add(minuteDeadline) }

	sampler := newTestSampler(tm, counters, logBlock())
	sampler.Now = func() time.Time { return now }

	result, file := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusComplete, result.Status, "every read ran")
	assert.Contains(t, file, " status=complete samples_expected=1 samples_written=1 cycles_skipped=0 ts=")
}

func TestSamplerConnectionLostAtTheDeadlineSetsStatusConnectionLost(t *testing.T) {
	tm := newTestMonitor()
	now := cycleStart(1)

	locks := readBlock("locks")
	locks.onRead = func() {
		now = cycleStart(1).Add(minuteDeadline)
		tm.conns[0].lost = true
		tm.conns[0].lossErr = errors.New("unexpected EOF")
	}

	sampler := newTestSampler(tm, readBlock("counters"), locks, readBlock("statements"))
	sampler.Now = func() time.Time { return now }

	result, file := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusConnectionLost, result.Status)
	assert.Contains(t, file, " status=connection_lost samples_expected=1 samples_written=1 cycles_skipped=0 connection_error=\"unexpected EOF\" blocks_not_read=statements ts=")
	assert.True(t, tm.conns[0].closed, "the run ended with its connection")
}

func TestSamplerConnectionLostAfterTheDeadlineStillEndsTheRun(t *testing.T) {
	tm := newTestMonitor()
	now := cycleStart(1)

	counters := readBlock("counters")
	counters.onRead = func() { now = cycleStart(1).Add(minuteDeadline) }

	log := logBlock()
	log.onRead = func() { tm.conns[0].lost = true }

	sampler := newTestSampler(tm, counters, readBlock("locks"), log)
	sampler.Now = func() time.Time { return now }

	result, file := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusConnectionLost, result.Status, "a lost connection ends the run, and the sample says so")
	assert.Contains(t, file, " status=connection_lost samples_expected=1 samples_written=1 cycles_skipped=0 connection_error= blocks_not_read=locks ts=")
	assert.True(t, tm.conns[0].closed)
}

func TestSamplerChecksTheDeadlineAgainstTimeNowByDefault(t *testing.T) {
	sampler := newTestSampler(newTestMonitor(), readBlock("counters"))
	sampler.Now = nil

	late, _ := sample(t, sampler, time.Now().Add(-time.Hour), 0)
	onTime, _ := sample(t, sampler, time.Now().Truncate(time.Second), 0)

	assert.Equal(t, StatusDeadlineExceeded, late.Status, "a cycle an hour old is past its deadline")
	assert.Equal(t, StatusComplete, onTime.Status)
}

func TestSamplerCancelListsTheReadsThatDidNotStart(t *testing.T) {
	tm := newTestMonitor()
	ctx, cancel := context.WithCancel(context.Background())

	locks := readBlock("locks")
	locks.onRead = cancel

	statements, log := readBlock("statements"), logBlock()

	sampler := newTestSampler(tm, readBlock("counters"), locks, statements, readBlock("replication"), log)

	result, file := sampleIn(t, ctx, sampler, cycleStart(1), 0)

	assert.Contains(t, file, "\n# sample_id=1 source=locks ", "a read already running is not stopped")
	assert.Equal(t, []error{nil}, locks.ctxErrs, "nor is its statement")
	assert.NotContains(t, file, "source=statements", "a read that did not start is not written")
	assert.NotContains(t, file, "source=replication")
	assert.Contains(t, file, "\n# sample_id=1 source=log ", "a block that needs no connection is still written")
	assert.True(t, strings.HasSuffix(file, " db=orders schema=orders_schema status=cancelled samples_expected=1 samples_written=1 cycles_skipped=0 blocks_not_read=statements,replication ts=2026-10-27T09:01:00.005Z\n"), file)

	assert.Equal(t, StatusCancelled, result.Status)
	assert.Equal(t, []string{"statements", "replication"}, result.BlocksNotRead)
	assert.Empty(t, statements.cycles)
	require.Len(t, log.cycles, 1)
	assert.True(t, log.cycles[0].Cancelled(), "a block that needs no connection is told the cycle was cancelled")
	assert.Equal(t, []error{nil}, log.ctxErrs, "and its statements are not stopped either")
	assert.False(t, tm.conns[0].closed, "cancelling does not close the connection")

	next, file := sample(t, sampler, cycleStart(2), 0)

	assert.Equal(t, StatusComplete, next.Status)
	assert.Equal(t, "run-1", next.CaptureID, "the run goes on")
	assert.Contains(t, file, "\n# sample_id=2 source=statements ")
}

func TestSamplerCancelledDuringItsDialListsEveryRead(t *testing.T) {
	tm := newTestMonitor()
	ctx, cancel := context.WithCancel(context.Background())

	var dialErr error

	dial := tm.Engine.Dial
	tm.Engine.Dial = func(dialCtx context.Context) (*fakeQuerier, Closer, error) {
		cancel()
		dialErr = dialCtx.Err()

		return dial(dialCtx)
	}

	counters := readBlock("counters")

	result, file := sampleIn(t, ctx, newTestSampler(tm, targetBlock(), counters, readBlock("locks")), cycleStart(1), 0)

	require.NoError(t, dialErr, "the dial runs to its own end")
	assert.Equal(t, 1, tm.identified, "and the connection's facts are read")
	assert.Equal(t, StatusCancelled, result.Status)
	assert.Equal(t, []string{"counters", "locks"}, result.BlocksNotRead)
	assert.Contains(t, file, " status=cancelled samples_expected=1 samples_written=0 cycles_skipped=0 blocks_not_read=counters,locks ts=")
	assert.Empty(t, counters.cycles)
	assert.Equal(t, "run-1", result.CaptureID, "a run with a held connection")
}

func TestSamplerDeadlineNamesACycleCancelledDuringTheReadThatRanPastIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	now := cycleStart(1)

	locks := readBlock("locks")
	locks.onRead = func() {
		cancel()

		now = cycleStart(1).Add(minuteDeadline)
	}

	sampler := newTestSampler(newTestMonitor(), locks, readBlock("statements"))
	sampler.Now = func() time.Time { return now }

	result, file := sampleIn(t, ctx, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusDeadlineExceeded, result.Status, "the deadline alone would have kept the next read from starting")
	assert.Contains(t, file, " status=deadline_exceeded samples_expected=1 samples_written=1 cycles_skipped=0 blocks_not_read=statements ts=")
}

func TestSamplerCancelAfterTheDeadlineStoppedTheReadsLeavesItDeadlineExceeded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	now := cycleStart(1)

	counters := readBlock("counters")
	counters.onRead = func() { now = cycleStart(1).Add(minuteDeadline) }

	log := logBlock()
	log.onRead = cancel

	sampler := newTestSampler(newTestMonitor(), counters, readBlock("locks"), log)
	sampler.Now = func() time.Time { return now }

	result, _ := sampleIn(t, ctx, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusDeadlineExceeded, result.Status, "the deadline stopped the reads first")
	assert.Equal(t, []string{"locks"}, result.BlocksNotRead)
}

func TestSamplerCancelAfterTheLastReadStillNamesTheCycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	log := logBlock()
	log.onRead = cancel

	result, file := sampleIn(t, ctx, newTestSampler(newTestMonitor(), readBlock("counters"), log), cycleStart(1), 0)

	assert.Equal(t, StatusCancelled, result.Status, "cancelled during the cycle, though every read had run")
	assert.Empty(t, result.BlocksNotRead)
	assert.Contains(t, file, " status=cancelled samples_expected=1 samples_written=1 cycles_skipped=0 blocks_not_read= ts=")
}

func TestSamplerCancelWhileTheBackgroundWorkRunsNamesTheCycle(t *testing.T) {
	var events []string

	ctx, cancel := context.WithCancel(context.Background())

	check := newBackgroundBlock(&events)
	check.onFinish = cancel

	sampler := newTestSampler(newTestMonitor(), readBlock("counters"))
	sampler.Blocks = append(sampler.Blocks, check)

	result, file := sampleIn(t, ctx, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusCancelled, result.Status, "the background work ended early, after the last read")
	assert.Contains(t, file, " status=cancelled samples_expected=1 samples_written=1 cycles_skipped=0 blocks_not_read= ts=")
}

func TestSamplerCancelledCycleThatCouldNotConnectStaysConnectFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, file := sampleIn(t, ctx, newTestSampler(newTestMonitor(errors.New("refused")), readBlock("counters"), logBlock()),
		cycleStart(1), 0)

	assert.Equal(t, StatusConnectFailed, result.Status, "the refusal kept the reads from starting")
	assert.NotContains(t, file, "blocks_not_read=")
}

func TestSamplerConnectionLostInACancelledCycleSetsStatusConnectionLost(t *testing.T) {
	tm := newTestMonitor()
	ctx, cancel := context.WithCancel(context.Background())

	locks := readBlock("locks")
	locks.onRead = func() {
		cancel()

		tm.conns[0].lost = true
	}

	result, file := sampleIn(t, ctx, newTestSampler(tm, locks, readBlock("statements")), cycleStart(1), 0)

	assert.Equal(t, StatusConnectionLost, result.Status, "a lost connection ends the run, and the sample says so")
	assert.Contains(t, file, " status=connection_lost samples_expected=1 samples_written=1 cycles_skipped=0 connection_error= blocks_not_read=statements ts=")
	assert.True(t, tm.conns[0].closed)
}

func TestSamplerCloseEndsTheRun(t *testing.T) {
	tm := newTestMonitor()
	sampler := newTestSampler(tm, readBlock("counters"))

	sample(t, sampler, cycleStart(1), 0)
	sampler.Close()

	require.Len(t, tm.conns, 1)
	assert.True(t, tm.conns[0].closed, "the held connection is closed")

	next, _ := sample(t, sampler, cycleStart(2), 0)

	assert.Equal(t, "run-2", next.CaptureID, "the next cycle opens a new run")
}

// conditionalReadBlock is a block that reads the connection only where
// readsConnection is set, and otherwise writes what it already has.
type conditionalReadBlock struct {
	*fakeBlock

	readsConnection bool
}

func (b conditionalReadBlock) NeedsConnection(Cycle[*fakeQuerier, fakeFacts]) bool {
	return b.readsConnection
}

func TestSamplerWritesABlockWithNothingToReadAfterTheReadsStop(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stop   func(tm *testMonitor, now *time.Time)
		status string
	}{
		{"deadline", func(_ *testMonitor, now *time.Time) { *now = cycleStart(1).Add(minuteDeadline) }, StatusComplete},
		{"lost connection", func(tm *testMonitor, _ *time.Time) { tm.conns[0].lost = true }, StatusConnectionLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm := newTestMonitor()
			now := cycleStart(1)

			counters := readBlock("counters")
			counters.onRead = func() { tc.stop(tm, &now) }

			texts := conditionalReadBlock{fakeBlock: readBlock("texts")}

			sampler := newTestSampler(tm, counters)
			sampler.Blocks = append(sampler.Blocks, texts)
			sampler.Now = func() time.Time { return now }

			result, file := sample(t, sampler, cycleStart(1), 0)

			assert.Equal(t, tc.status, result.Status)
			assert.Contains(t, file, "\n# sample_id=1 source=texts ")
			assert.Empty(t, result.BlocksNotRead)
		})
	}
}

func TestSamplerListsAConditionalReadBlockThatWouldHaveRead(t *testing.T) {
	tm := newTestMonitor()
	now := cycleStart(1)

	counters := readBlock("counters")
	counters.onRead = func() { now = cycleStart(1).Add(minuteDeadline) }

	texts := conditionalReadBlock{fakeBlock: readBlock("texts"), readsConnection: true}

	sampler := newTestSampler(tm, counters)
	sampler.Blocks = append(sampler.Blocks, texts)
	sampler.Now = func() time.Time { return now }

	result, _ := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusDeadlineExceeded, result.Status)
	assert.Equal(t, []string{"texts"}, result.BlocksNotRead)
	assert.Empty(t, texts.cycles)
}

func TestSamplerDoesNotCountABlockWithNothingToReadAsASuccessfulRead(t *testing.T) {
	counters := readBlock("counters")
	counters.header.Status = StatusError

	sampler := newTestSampler(newTestMonitor(), counters)
	sampler.Blocks = append(sampler.Blocks, conditionalReadBlock{fakeBlock: readBlock("texts")})

	result, _ := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusPartial, result.Status, "its OK status says nothing of the database")
}

func TestSamplerRefusedCycleAtItsDeadlineStaysConnectFailed(t *testing.T) {
	tm := newTestMonitor(errors.New("refused"))

	sampler := newTestSampler(tm, readBlock("counters"), logBlock())
	sampler.Now = func() time.Time { return cycleStart(1).Add(minuteDeadline) }

	result, file := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusConnectFailed, result.Status)
	assert.Empty(t, result.BlocksNotRead, "a refused cycle leaves its reads out")
	assert.NotContains(t, file, "blocks_not_read=")
}

// listeningBlock marks key as sent in its run once an upload of its sample is answered
// 200, and records every answer it was given.
type listeningBlock struct {
	*fakeBlock

	key     string
	answers []uploadAnswer
}

type uploadAnswer struct {
	run *RunState
	ok  bool
}

func (b *listeningBlock) Uploaded(run *RunState, ok bool) {
	b.answers = append(b.answers, uploadAnswer{run, ok})

	if ok && run != nil {
		run.TextsAcknowledged[b.key] = true
	}
}

func newListeningBlock() *listeningBlock {
	return &listeningBlock{fakeBlock: readBlock("texts"), key: "-1:5:42"}
}

func TestSamplerTellsTheBlocksItReadHowTheUploadWasAnswered(t *testing.T) {
	tm := newTestMonitor()
	texts := newListeningBlock()

	sampler := newTestSampler(tm, readBlock("counters"))
	sampler.Blocks = append(sampler.Blocks, texts)

	failed, _ := sample(t, sampler, cycleStart(1), 0)
	sampler.Uploaded(failed, false)

	run := tm.RunState("run-1")
	require.NotNil(t, run)
	assert.Empty(t, run.TextsAcknowledged, "an upload that was not answered 200 sends nothing")

	accepted, _ := sample(t, sampler, cycleStart(2), 0)
	sampler.Uploaded(accepted, true)

	assert.Equal(t, []uploadAnswer{{run, false}, {run, true}}, texts.answers)
	assert.Equal(t, map[string]bool{"-1:5:42": true}, run.TextsAcknowledged, "the answer reaches the run state")
}

func TestSamplerTellsNoBlockThatWasNotRead(t *testing.T) {
	tm := newTestMonitor(errors.New("refused"))
	texts := newListeningBlock()

	sampler := newTestSampler(tm)
	sampler.Blocks = append(sampler.Blocks, texts)

	result, _ := sample(t, sampler, cycleStart(1), 0)
	sampler.Uploaded(result, true)

	assert.Empty(t, texts.answers, "a cycle that could not connect read no texts")
}

func TestSamplerTellsNoBlockWhoseBodyWasDropped(t *testing.T) {
	tm := newTestMonitor()
	texts := newListeningBlock()
	texts.err = errors.New("short write")

	sampler := newTestSampler(tm)
	sampler.Blocks = append(sampler.Blocks, texts)

	result, _ := sample(t, sampler, cycleStart(1), 0)
	sampler.Uploaded(result, true)

	assert.Empty(t, texts.answers)
	assert.Empty(t, tm.RunState("run-1").TextsAcknowledged)
}

type serverLogBlock struct {
	*fakeBlock

	state LogState
}

func (b *serverLogBlock) LogState() LogState { return b.state }

func TestSamplerPassesOnWhatTheLogBlockFoundOfTheLog(t *testing.T) {
	log := &serverLogBlock{fakeBlock: logBlock(), state: LogState{Path: "/log/a.log", Why: "the agent cannot open /log/a.log"}}

	sampler := newTestSampler(newTestMonitor(), readBlock("counters"))
	sampler.Blocks = append(sampler.Blocks, log)

	result, _ := sample(t, sampler, cycleStart(1), 0)
	require.NotNil(t, result.Log)
	assert.Equal(t, log.state, *result.Log)

	log.state = LogState{Read: true, Path: "/log/a.log"}

	result, _ = sample(t, sampler, cycleStart(2), 0)
	require.NotNil(t, result.Log)
	assert.Equal(t, log.state, *result.Log, "each cycle's own")
}

func TestSamplerPassesOnNoLogStateWhereNoLogBlockWasRead(t *testing.T) {
	result, _ := sample(t, newTestSampler(newTestMonitor(), readBlock("counters"), logBlock()), cycleStart(1), 0)
	assert.Nil(t, result.Log, "no block reads the log")

	log := &serverLogBlock{fakeBlock: logBlock(), state: LogState{Read: true}}
	log.err = errors.New("short write")

	sampler := newTestSampler(newTestMonitor())
	sampler.Blocks = append(sampler.Blocks, log)

	result, _ = sample(t, sampler, cycleStart(1), 0)
	assert.Nil(t, result.Log, "a block whose body was dropped")
}

func TestSamplerUploadAnsweredAfterItsRunEndedReachesNoRunState(t *testing.T) {
	tm := newTestMonitor()
	texts := newListeningBlock()
	texts.onRead = func() { tm.conns[0].lost = true }

	sampler := newTestSampler(tm)
	sampler.Blocks = append(sampler.Blocks, texts)

	lost, _ := sample(t, sampler, cycleStart(1), 0)
	sampler.Uploaded(lost, true)

	next, _ := sample(t, sampler, cycleStart(2), 0)

	assert.Equal(t, []uploadAnswer{{nil, true}}, texts.answers, "the lost connection ended the run")
	assert.Equal(t, "run-2", next.CaptureID)
	assert.Empty(t, tm.RunState("run-2").TextsAcknowledged, "the next run sends every text again")
}

func TestSamplerDropsTheAnswerForASampleOlderThanItsLatest(t *testing.T) {
	tm := newTestMonitor()
	texts := newListeningBlock()

	sampler := newTestSampler(tm)
	sampler.Blocks = append(sampler.Blocks, texts)

	first, _ := sample(t, sampler, cycleStart(1), 0)
	second, _ := sample(t, sampler, cycleStart(2), 0)

	sampler.Uploaded(first, true)
	assert.Empty(t, texts.answers, "the block holds the second sample's state, not the first's")
	assert.Empty(t, tm.RunState("run-1").TextsAcknowledged)

	sampler.Uploaded(second, true)
	assert.Equal(t, []uploadAnswer{{tm.RunState("run-1"), true}}, texts.answers)
}

// backgroundBlock is a block with work that runs concurrently with the reads. It records in events when it
// is started, read and finished, and Finish adds a row and a key to what Read wrote.
type backgroundBlock struct {
	*fakeBlock

	events *[]string

	at, deadline time.Time
	dialed       <-chan struct{}
	finishErr    error

	// onFinish, unless nil, runs as Finish starts.
	onFinish func()
}

func newBackgroundBlock(events *[]string) *backgroundBlock {
	return &backgroundBlock{
		fakeBlock: &fakeBlock{
			info:   BlockInfo{Source: "check"},
			header: SampleHeader{Status: StatusOK, Fields: []HeaderField{{"sessions", "2"}}},
			body:   "attempt,result\n",
		},
		events: events,
	}
}

func (b *backgroundBlock) Start(_ context.Context, _ *Monitor[*fakeQuerier, fakeFacts], at, deadline time.Time, dialed <-chan struct{}) {
	*b.events = append(*b.events, "start")
	b.at, b.deadline, b.dialed = at, deadline, dialed
}

// dialState says whether dialed has been closed.
func dialState(dialed <-chan struct{}) string {
	select {
	case <-dialed:
		return "dialed"
	default:
		return "dialing"
	}
}

func (b *backgroundBlock) Read(ctx context.Context, c Cycle[*fakeQuerier, fakeFacts], body io.Writer) (SampleHeader, error) {
	*b.events = append(*b.events, "read check")

	return b.fakeBlock.Read(ctx, c, body)
}

func (b *backgroundBlock) Finish(header SampleHeader, body io.Writer) (SampleHeader, error) {
	*b.events = append(*b.events, "finish")

	if b.onFinish != nil {
		b.onFinish()
	}

	header.Reads = Span{Start: testStart, End: testStart.Add(5 * time.Millisecond)}

	if b.finishErr != nil {
		return header, b.finishErr
	}

	header.Rows = 1
	header.Fields = append([]HeaderField{{"attempts_made", "1"}}, header.Fields...)
	_, err := io.WriteString(body, "1,ok\n")

	return header, err
}

// recordedRead returns a read of the connection that records in events when it runs.
func recordedRead(source string, events *[]string) *fakeBlock {
	block := readBlock(source)
	block.onRead = func() { *events = append(*events, "read "+source) }

	return block
}

// recordEvents makes tm record in events each dial and each read of a cycle's clock.
func recordEvents(tm *testMonitor, events *[]string) {
	dial := tm.Engine.Dial
	tm.Engine.Dial = func(ctx context.Context) (*fakeQuerier, Closer, error) {
		*events = append(*events, "dial")

		return dial(ctx)
	}

	clock := tm.StatementClock
	tm.StatementClock = func(at time.Time) func() time.Time {
		read := clock(at)

		return func() time.Time {
			*events = append(*events, "clock")

			return read()
		}
	}
}

func TestSamplerRunsABackgroundBlocksWorkFromTheCycleStartUntilTheFileIsWritten(t *testing.T) {
	var events []string

	tm := newTestMonitor()
	check := newBackgroundBlock(&events)

	sampler := newTestSampler(tm)
	sampler.Blocks = []SampleBlock[*fakeQuerier, fakeFacts]{
		recordedRead("counters", &events), check, recordedRead("locks", &events),
	}
	recordEvents(tm, &events)

	sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, []string{
		"start", "dial",
		"read counters", "clock", "clock",
		"read check",
		"read locks", "clock", "clock",
		"finish", "clock",
	}, events, "started before the connection is opened, finished after the last read, before the closing line")
	assert.Equal(t, cycleStart(1), check.at)
	assert.Equal(t, cycleStart(1).Add(minuteDeadline), check.deadline)
}

func TestSamplerWritesABackgroundBlockInBlockOrder(t *testing.T) {
	var events []string

	tm := newTestMonitor()

	sampler := newTestSampler(tm, readBlock("counters"))
	sampler.Blocks = append(sampler.Blocks, newBackgroundBlock(&events), logBlock())

	result, file := sample(t, sampler, cycleStart(1), 0)

	assert.Contains(t, file, lines(
		"calls",
		"7",
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version=8.4.3 v=1 format=csv db=orders schema=orders_schema",
		"# sample_id=1 source=check start_ts=2026-10-27T09:00:00.000Z end_ts=2026-10-27T09:00:00.005Z duration_ms=5 status=OK rows=1 truncated=false scope=cluster attempts_made=1 sessions=2 ts=2026-10-27T09:01:00.000Z",
		"attempt,result",
		"1,ok",
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version=8.4.3 v=1 format=text db=orders schema=orders_schema",
	), "what Read wrote, then what Finish added, between the blocks around it")
	assert.Equal(t, StatusComplete, result.Status)
}

func TestSamplerWritesABackgroundBlockThatCouldNotFinishAsAnError(t *testing.T) {
	var events []string

	check := newBackgroundBlock(&events)
	check.finishErr = errors.New("csv: bad row, password s3cret")

	sampler := newTestSampler(newTestMonitor())
	sampler.Blocks = []SampleBlock[*fakeQuerier, fakeFacts]{check}

	_, file := sample(t, sampler, cycleStart(1), 0)

	assert.Contains(t, file, lines(
		"# sample_id=1 source=check start_ts=2026-10-27T09:00:00.000Z end_ts=2026-10-27T09:00:00.005Z duration_ms=5 status=ERROR rows=0 truncated=false scope=cluster error=\"csv: bad row, password <redacted>\" ts=2026-10-27T09:01:00.000Z",
	)+"# engine=testdb ", "no body, as for a Read that could not write")
}

func TestSamplerWaitsForABackgroundBlockWhoseReadFailedAndWritesItsError(t *testing.T) {
	var events []string

	check := newBackgroundBlock(&events)
	check.err = errors.New("csv: bad row")

	sampler := newTestSampler(newTestMonitor())
	sampler.Blocks = []SampleBlock[*fakeQuerier, fakeFacts]{check}

	_, file := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, []string{"start", "read check", "finish"}, events)
	assert.Contains(t, file, " source=check start_ts= end_ts= duration_ms= status=ERROR rows=0 truncated=false scope=cluster error=\"csv: bad row\" ")
	assert.NotContains(t, file, "1,ok", "what Finish wrote is dropped")
}

func TestSamplerWaitsForABackgroundBlockLeftOutOfTheFile(t *testing.T) {
	var events []string

	check := newBackgroundBlock(&events)
	check.info.NeedsConnection = true

	sampler := newTestSampler(newTestMonitor(errors.New("refused")))
	sampler.Blocks = []SampleBlock[*fakeQuerier, fakeFacts]{check}

	_, file := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, []string{"start", "finish"}, events, "not read, as the cycle could not connect, but its work ended with the cycle")
	assert.NotContains(t, file, "source=check")
}

func TestSamplerCycleWhoseHealthCheckFailedIsStillComplete(t *testing.T) {
	server := newAttemptServer()
	server.clock.step = 0
	server.connect = 2 * time.Millisecond
	server.dialErrs = []error{errors.New("too many"), errors.New("too many"), errors.New("too many")}

	sampler := newTestSampler(newTestMonitor(), readBlock("counters"))
	sampler.Blocks = append(sampler.Blocks, healthCheckOn(server))

	result, file := sample(t, sampler, cycleStart(1), 0)

	assert.Equal(t, StatusComplete, result.Status, "the held connection's reads ran")
	assert.Contains(t, file, " source=health_check start_ts=2026-10-27T09:01:00.000Z end_ts=2026-10-27T09:01:28.006Z "+
		"duration_ms=28006 status=OK rows=3 truncated=false scope=cluster attempts_made=3 attempts_not_made=0 "+
		"monitoring_user_sessions=2 monitoring_user_limit=6 ts=2026-10-27T09:01:00.000Z\n"+
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error\n"+
		"1,2026-10-27T09:01:00.000Z,2.0,,token:too many,message:too many,\n")
}

func TestSamplerNotifiesABackgroundBlockOnceTheCycleHasDialed(t *testing.T) {
	var events []string

	tm := newTestMonitor(errors.New("refused"))
	check := newBackgroundBlock(&events)
	check.onRead = func() { events = append(events, "in read: "+dialState(check.dialed)) }

	sampler := newTestSampler(tm)
	sampler.Blocks = []SampleBlock[*fakeQuerier, fakeFacts]{check}

	dial := tm.Engine.Dial
	tm.Engine.Dial = func(ctx context.Context) (*fakeQuerier, Closer, error) {
		events = append(events, "dial: "+dialState(check.dialed))

		return dial(ctx)
	}

	identify := tm.Engine.Identify
	tm.Engine.Identify = func(ctx context.Context, q *fakeQuerier, base SampleContext[fakeFacts]) SampleContext[fakeFacts] {
		events = append(events, "identify: "+dialState(check.dialed))

		return identify(ctx, q, base)
	}

	for i := 1; i <= 3; i++ {
		sample(t, sampler, cycleStart(i), 0)
	}

	tm.conns[0].lost = true

	sample(t, sampler, cycleStart(4), 0)

	assert.Equal(t, []string{
		"start", "dial: dialing", "read check", "in read: dialed", "finish",
		"start", "dial: dialing", "identify: dialed", "read check", "in read: dialed", "finish",
		"start", "identify: dialed", "read check", "in read: dialed", "finish",
		"start", "dial: dialing", "identify: dialed", "read check", "in read: dialed", "finish",
	}, events, "a refused dial, a dial that opens the connection, a cycle that holds it, and one that "+
		"opens it again after it was lost: notified after the dial, before the connection's facts are read")
}
