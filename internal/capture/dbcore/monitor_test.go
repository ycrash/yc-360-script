package dbcore

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeConn is a connection the test can mark lost, as the driver does when it closes
// one.
type fakeConn struct {
	closed  bool
	lost    bool
	lossErr error
}

func (c *fakeConn) Close(context.Context) error {
	c.closed = true

	return nil
}

func (c *fakeConn) Lost() bool { return c.lost }

func (c *fakeConn) LossError() error { return c.lossErr }

func (c *fakeConn) ConnectDuration() time.Duration { return 12 * time.Millisecond }

// testMonitor's dials return dialErrs in turn; a nil entry, or none left, opens a new
// connection.
type testMonitor struct {
	*Monitor[*fakeQuerier, fakeFacts]

	conns      []*fakeConn
	dialErrs   []error
	identified int
	deadlines  []bool
}

func newTestMonitor(dialErrs ...error) *testMonitor {
	tm := &testMonitor{dialErrs: dialErrs}

	engine := testEngine(func(ctx context.Context) (*fakeQuerier, Closer, error) {
		_, bounded := ctx.Deadline()
		tm.deadlines = append(tm.deadlines, bounded)

		if len(tm.dialErrs) > 0 {
			err := tm.dialErrs[0]
			tm.dialErrs = tm.dialErrs[1:]

			if err != nil {
				return nil, nil, err
			}
		}

		conn := &fakeConn{}
		tm.conns = append(tm.conns, conn)

		return &fakeQuerier{}, conn, nil
	})

	identify := engine.Identify
	engine.Identify = func(ctx context.Context, q *fakeQuerier, base SampleContext[fakeFacts]) SampleContext[fakeFacts] {
		tm.identified++

		return identify(ctx, q, base)
	}

	engine.ConnectErrorText = func(err error) string { return "token:" + err.Error() }

	runs := 0

	tm.Monitor = &Monitor[*fakeQuerier, fakeFacts]{
		Engine:         engine,
		TargetID:       "orders-primary",
		Database:       "configured",
		ConnectMessage: func(err error) string { return "message:" + err.Error() },
		DescribeConnectFailure: func(err error) ConnectFailure {
			return ConnectFailure{Cause: "cause of " + err.Error(), Fix: "Fix it"}
		},
		NewCaptureID: func() string {
			runs++

			return "run-" + strconv.Itoa(runs)
		},
	}

	return tm
}

func cycleStart(n int) time.Time { return testStart.Add(time.Duration(n) * time.Minute) }

func TestMonitorHoldsOneConnectionForTheRun(t *testing.T) {
	m := newTestMonitor()

	for i := 1; i <= 3; i++ {
		cycle := m.Begin(context.Background(), cycleStart(i), 0, nil)
		require.True(t, cycle.Connected())

		assert.Equal(t, "run-1", cycle.Sample.CaptureID, "one capture_id for the run")
		assert.Equal(t, i, cycle.Sample.Index, "sample_id counts the run's cycles from 1")
		assert.Equal(t, cycleStart(i), cycle.Sample.At, "ts= is the cycle's scheduled start")
		assert.Equal(t, "orders-primary", cycle.Sample.TargetID)
		assert.Equal(t, 12*time.Millisecond, cycle.Sample.ConnectDuration)

		assert.Equal(t, CycleResult{Status: StatusComplete, SamplesWritten: 1}, m.End(cycle, true))
	}

	assert.Len(t, m.conns, 1, "dialled once")
	assert.False(t, m.conns[0].closed)
	assert.Equal(t, 3, m.identified, "the connection's facts are read every cycle, not remembered")
	assert.Equal(t, []bool{true}, m.deadlines, "the dial is bounded by the engine's connect timeout")
}

func TestMonitorCycleHasNoDeadlineUntilASamplerSetsOne(t *testing.T) {
	cycle := newTestMonitor().Begin(context.Background(), cycleStart(1).Add(-time.Hour), 0, nil)

	assert.False(t, cycle.DeadlineExceeded())
}

func TestMonitorReadsTheConnectionsFactsIntoEveryCycle(t *testing.T) {
	m := newTestMonitor()

	cycle := m.Begin(context.Background(), cycleStart(1), 0, nil)

	assert.Equal(t, "orders", cycle.Sample.Database, "the connection's database, not the configured one")
	assert.Equal(t, "8.4.3", cycle.Sample.EngineVersion)
	assert.Equal(t, "orders_schema", cycle.Sample.Engine.schema)
}

func TestMonitorSkippedCyclesUseUpSampleIDsInsideARun(t *testing.T) {
	m := newTestMonitor()

	m.End(m.Begin(context.Background(), cycleStart(1), 0, nil), true)

	cycle := m.Begin(context.Background(), cycleStart(4), 2, nil)
	assert.Equal(t, "run-1", cycle.Sample.CaptureID)
	assert.Equal(t, 4, cycle.Sample.Index, "the two skipped cycles had sample_ids 2 and 3")
}

func TestMonitorLostConnectionEndsTheRun(t *testing.T) {
	m := newTestMonitor()

	m.End(m.Begin(context.Background(), cycleStart(1), 0, nil), true)

	cycle := m.Begin(context.Background(), cycleStart(2), 0, nil)
	m.conns[0].lost = true
	m.conns[0].lossErr = errors.New("FATAL: terminating connection, password s3cret (SQLSTATE 57P01)")

	assert.Equal(t, CycleResult{
		Status:          StatusConnectionLost,
		SamplesWritten:  1,
		ConnectionError: "FATAL: terminating connection, password <redacted> (SQLSTATE 57P01)",
	}, m.End(cycle, true), "a read before the loss still counts the sample as written")

	assert.True(t, m.conns[0].closed, "the lost connection is closed, not left for the next cycle")
	assert.Nil(t, m.RunState("run-1"), "the run is over")

	next := m.Begin(context.Background(), cycleStart(5), 2, nil)
	require.True(t, next.Connected())
	assert.Equal(t, "run-2", next.Sample.CaptureID, "a new connection is a new run")
	assert.Equal(t, 1, next.Sample.Index, "cycles skipped between two runs use up no sample_id")
	assert.Len(t, m.conns, 2)
}

func TestMonitorLostConnectionWithNoReadIsLostNotPartial(t *testing.T) {
	m := newTestMonitor()

	cycle := m.Begin(context.Background(), cycleStart(1), 0, nil)
	m.conns[0].lost = true

	assert.Equal(t, CycleResult{Status: StatusConnectionLost}, m.End(cycle, false),
		"no error kept is written empty, not guessed")
}

func TestMonitorConnectionFoundLostAtTheStartOfACycleIsReplaced(t *testing.T) {
	m := newTestMonitor()

	m.End(m.Begin(context.Background(), cycleStart(1), 0, nil), true)
	m.conns[0].lost = true

	cycle := m.Begin(context.Background(), cycleStart(2), 0, nil)

	assert.True(t, m.conns[0].closed)
	assert.Equal(t, "run-2", cycle.Sample.CaptureID)
	assert.Equal(t, 1, cycle.Sample.Index)
}

func TestMonitorRefusedCycleIsARunOfOneSample(t *testing.T) {
	refused := errors.New("refused for s3cret")
	m := newTestMonitor(refused, refused)

	for i := 1; i <= 2; i++ {
		cycle := m.Begin(context.Background(), cycleStart(i), 0, nil)

		assert.False(t, cycle.Connected())
		assert.Equal(t, refused, cycle.ConnectErr)
		assert.Equal(t, "run-"+strconv.Itoa(i), cycle.Sample.CaptureID, "each refused cycle is a run of its own")
		assert.Equal(t, 1, cycle.Sample.Index)
		assert.Equal(t, "configured", cycle.Sample.Database, "no connection to name another")
		assert.Empty(t, cycle.Sample.EngineVersion)
		assert.Nil(t, cycle.Querier)

		assert.Equal(t, CycleResult{
			Status:         StatusConnectFailed,
			ConnectError:   "token:refused for s3cret",
			ConnectMessage: "message:refused for s3cret",
		}, m.End(cycle, false))
	}

	assert.Zero(t, m.identified, "nothing to identify")
	assert.Nil(t, m.RunState("run-1"))
}

func TestMonitorCycleSaysWhetherAConnectionOpenedSinceTheMonitorStarted(t *testing.T) {
	refused := errors.New("refused")
	m := newTestMonitor(refused, nil, refused)

	var connectedSinceStart []bool

	for i := 1; i <= 3; i++ {
		cycle := m.Begin(context.Background(), cycleStart(i), 0, nil)
		connectedSinceStart = append(connectedSinceStart, cycle.ConnectedSinceStart())

		m.End(cycle, cycle.Connected())

		if cycle.Connected() {
			m.conns[0].lost = true
		}
	}

	assert.Equal(t, []bool{false, true, true}, connectedSinceStart, "refused, connected, refused again")
}

func TestMonitorPartialWhenTheConnectionStayedAndNoReadSucceeded(t *testing.T) {
	m := newTestMonitor()

	assert.Equal(t, CycleResult{Status: StatusPartial}, m.End(m.Begin(context.Background(), cycleStart(1), 0, nil), false))
}

func TestMonitorReportsARefusalOnlyWhenItIsNewOrChanges(t *testing.T) {
	wrongPassword := errors.New("wrong password s3cret")
	down := errors.New("nothing listening")

	m := newTestMonitor(wrongPassword, wrongPassword, down, down, nil, down)

	var reports []*ConnectReport

	for i := 1; i <= 6; i++ {
		cycle := m.Begin(context.Background(), cycleStart(i), 0, nil)
		reports = append(reports, cycle.Report)

		if cycle.Connected() {
			m.conns[0].lost = true
		}

		m.End(cycle, cycle.Connected())
	}

	require.NotNil(t, reports[0], "the first refusal")
	assert.Equal(t, ConnectReport{
		ConnectFailure: ConnectFailure{Cause: "cause of wrong password s3cret", Fix: "Fix it"},
		Detail:         "wrong password <redacted>",
	}, *reports[0])

	assert.Nil(t, reports[1], "the same refusal again")
	require.NotNil(t, reports[2], "a different one")
	assert.Equal(t, "cause of nothing listening", reports[2].Cause)
	assert.Nil(t, reports[3])
	assert.Nil(t, reports[4], "a connected cycle has nothing to report")
	assert.NotNil(t, reports[5], "the same refusal after a connection opened is new again")
}

func TestMonitorReportsTheConsolesDetailOfARefusal(t *testing.T) {
	m := newTestMonitor(errors.New("tag: the server's words"))
	m.Engine.ConnectDetail = func(err error) string { return strings.TrimPrefix(err.Error(), "tag: ") }

	cycle := m.Begin(context.Background(), cycleStart(1), 0, nil)

	require.NotNil(t, cycle.Report)
	assert.Equal(t, "the server's words", cycle.Report.Detail)
	assert.Equal(t, "token:tag: the server's words", m.End(cycle, false).ConnectError, "the sample keeps its own text")
}

func TestConnectReportMessageStartsWithTheFullCapturesSummary(t *testing.T) {
	report := ConnectReport{
		ConnectFailure: ConnectFailure{Cause: "nothing is accepting connections at db:5432", Fix: "Check port in the db: block"},
		Detail:         "dial tcp: connection refused",
	}

	assert.Equal(t, "PostgreSQL connection failed: nothing is accepting connections at db:5432. "+
		"Check port in the db: block. Each cycle tries again; this is shown again only if the error changes. "+
		"Details: dial tcp: connection refused", report.Message("PostgreSQL"))
}

func TestMonitorRunStateLastsAsLongAsTheRun(t *testing.T) {
	m := newTestMonitor()

	first := m.Begin(context.Background(), cycleStart(1), 0, nil)

	state := m.RunState(first.Sample.CaptureID)
	require.NotNil(t, state)
	assert.Empty(t, state.TextsAcknowledged)
	assert.Zero(t, state.TextRetrySampleID)
	assert.Empty(t, state.Refused)

	state.TextsAcknowledged["10/16384/-123"] = true
	state.TextRetrySampleID = 17
	state.MarkRefused("replica_status")
	m.End(first, true)

	second := m.Begin(context.Background(), cycleStart(2), 0, nil)
	assert.Equal(t, &RunState{
		TextsAcknowledged: map[string]bool{"10/16384/-123": true},
		TextRetrySampleID: 17,
		Refused:           map[string]bool{"replica_status": true},
	}, m.RunState(second.Sample.CaptureID), "kept from cycle to cycle")

	m.conns[0].lost = true
	m.End(second, true)

	assert.Nil(t, m.RunState(first.Sample.CaptureID), "an upload answered after the run ended changes nothing")

	third := m.Begin(context.Background(), cycleStart(3), 0, nil)
	assert.Equal(t, &RunState{TextsAcknowledged: map[string]bool{}}, m.RunState(third.Sample.CaptureID),
		"a new run sends every text again and tries every refused statement again")
}

func TestMonitorCycleCarriesItsRunState(t *testing.T) {
	m := newTestMonitor()

	cycle := m.Begin(context.Background(), cycleStart(1), 0, nil)
	assert.Same(t, m.RunState(cycle.Sample.CaptureID), cycle.Run)

	refused := newTestMonitor(errors.New("refused")).Begin(context.Background(), cycleStart(1), 0, nil)
	assert.Nil(t, refused.Run, "a cycle that could not connect has no run")
}

func TestRunStateForgetsTheTextsOfKeysNoLongerListed(t *testing.T) {
	var state RunState

	state.AcknowledgeTexts([]string{"a", "b"})
	state.ForgetTextsNotIn([]string{"b", "c"})
	assert.Equal(t, map[string]bool{"b": true}, state.TextsAcknowledged)

	state.ForgetTextsNotIn(nil)
	assert.Empty(t, state.TextsAcknowledged, "an empty list holds no key")
}

func TestRunStateMarksRefusedStatements(t *testing.T) {
	var state RunState
	assert.False(t, state.Refused["replica_status"], "nothing is refused before the server says so")

	state.MarkRefused("replica_status")
	state.MarkRefused("replica_status")

	assert.Equal(t, map[string]bool{"replica_status": true}, state.Refused)
}

func TestRunStateDelaysTheTextReadAfterAFailure(t *testing.T) {
	var state RunState
	assert.False(t, state.TextReadDelayed(1), "no read has failed")

	state.TextReadFailed(3)

	for sampleID := 4; sampleID <= 3+TextRetryCycles; sampleID++ {
		assert.True(t, state.TextReadDelayed(sampleID), "sample %d", sampleID)
	}

	assert.False(t, state.TextReadDelayed(4+TextRetryCycles), "the read is retried after the delay")
}

func TestMonitorCloseEndsTheRun(t *testing.T) {
	m := newTestMonitor()

	first := m.Begin(context.Background(), cycleStart(1), 0, nil)
	m.End(first, true)

	m.Close()
	assert.True(t, m.conns[0].closed)
	assert.Nil(t, m.RunState(first.Sample.CaptureID))

	m.Close()

	next := m.Begin(context.Background(), cycleStart(2), 0, nil)
	assert.Equal(t, "run-2", next.Sample.CaptureID)
	assert.Equal(t, 1, next.Sample.Index)
}

func TestMonitorTimesStatementsFromItsClock(t *testing.T) {
	m := newTestMonitor()
	m.StatementClock = func(at time.Time) func() time.Time {
		return func() time.Time { return at.Add(3 * time.Millisecond) }
	}

	cycle := m.Begin(context.Background(), cycleStart(1), 0, nil)
	assert.Equal(t, cycleStart(1).Add(3*time.Millisecond), cycle.Sample.Now())
	assert.Equal(t, "<redacted>", cycle.Sample.ErrorText(errors.New("s3cret")), "errors in blocks lose the password")
}
