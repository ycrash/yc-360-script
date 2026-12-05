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

// attemptClock is a health check's clock in tests: it starts at a cycle's scheduled
// start, every read moves it on by step, and a wait by the time waited.
type attemptClock struct {
	current time.Time
	step    time.Duration
	waits   []time.Duration

	// late is how much later than asked each wait ends.
	late time.Duration
}

func (c *attemptClock) from(at time.Time) func() time.Time {
	c.current = at

	return c.now
}

func (c *attemptClock) now() time.Time {
	c.current = c.current.Add(c.step)

	return c.current
}

func (c *attemptClock) after(d time.Duration) <-chan time.Time {
	c.waits = append(c.waits, d)
	c.current = c.current.Add(d + c.late)

	waited := make(chan time.Time, 1)
	waited <- c.current

	return waited
}

// attemptServer answers a health check's attempts in tests. Each dial takes connect
// on the clock and fails with the next of dialErrs; nil, or none left, opens a
// connection whose statement fails with the next of pingErrs, nil or none left
// answering, and whose close takes close on the clock.
type attemptServer struct {
	clock   *attemptClock
	connect time.Duration
	close   time.Duration

	dialErrs []error
	pingErrs []error

	conns []*attemptConn

	// dialDeadlines reports, for each dial, whether it had a time limit.
	dialDeadlines []bool
}

// attemptConn is a connection an attempt opened. hasDeadline reports whether its close
// had a time limit.
type attemptConn struct {
	server      *attemptServer
	closed      bool
	hasDeadline bool
}

func (c *attemptConn) Close(ctx context.Context) error {
	_, c.hasDeadline = ctx.Deadline()
	c.closed = true
	c.server.clock.current = c.server.clock.current.Add(c.server.close)

	return nil
}

func (s *attemptServer) dial(ctx context.Context) (*fakeQuerier, Closer, error) {
	_, hasDeadline := ctx.Deadline()
	s.dialDeadlines = append(s.dialDeadlines, hasDeadline)
	s.clock.current = s.clock.current.Add(s.connect)

	if len(s.dialErrs) > 0 {
		err := s.dialErrs[0]
		s.dialErrs = s.dialErrs[1:]

		if err != nil {
			return nil, nil, err
		}
	}

	conn := &attemptConn{server: s}
	s.conns = append(s.conns, conn)

	return &fakeQuerier{}, conn, nil
}

func (s *attemptServer) ping(context.Context, *fakeQuerier) error {
	if len(s.pingErrs) == 0 {
		return nil
	}

	err := s.pingErrs[0]
	s.pingErrs = s.pingErrs[1:]

	return err
}

// after waits as the clock does, except before the first attempt, where the only wait
// is for the cycle's own dial: it never runs out, as these tests' cycles dial at once.
func (s *attemptServer) after(d time.Duration) <-chan time.Time {
	if len(s.dialDeadlines) == 0 {
		return nil
	}

	return s.clock.after(d)
}

func newAttemptServer() *attemptServer {
	return &attemptServer{clock: &attemptClock{step: time.Millisecond}}
}

// healthCheckOn returns a health check block whose attempts go to server, and whose
// monitoring user has 2 sessions of a limit of 6.
func healthCheckOn(server *attemptServer) *HealthCheckBlock[*fakeQuerier, fakeFacts] {
	return &HealthCheckBlock[*fakeQuerier, fakeFacts]{
		Ping: server.ping,
		ReadMonitoringUser: func(context.Context, Cycle[*fakeQuerier, fakeFacts]) MonitoringUser {
			return MonitoringUser{Sessions: "2", Limit: "6"}
		},
		Dial:  server.dial,
		Clock: server.clock.from,
		After: server.after,
	}
}

// alreadyDialed is the dialed channel of a cycle that already holds its connection.
func alreadyDialed() <-chan struct{} {
	dialed := make(chan struct{})
	close(dialed)

	return dialed
}

// monitoringUserRead is when the monitoring user's read ran in checkHealth's cycles.
var monitoringUserRead = Span{Start: testStart.Add(20 * time.Millisecond), End: testStart.Add(21 * time.Millisecond)}

// checkHealth runs one cycle's attempts, scheduled for at with its deadline at
// deadline, and returns the block's sample line and body.
func checkHealth(t *testing.T, ctx context.Context, block *HealthCheckBlock[*fakeQuerier, fakeFacts],
	at, deadline time.Time,
) (SampleHeader, string) {
	t.Helper()

	block.Start(ctx, newTestMonitor().Monitor, at, deadline, alreadyDialed())

	var body bytes.Buffer

	header, err := block.Finish(SampleHeader{
		Reads:  monitoringUserRead,
		Status: StatusOK,
		Fields: []HeaderField{{"monitoring_user_sessions", "2"}},
	}, &body)
	require.NoError(t, err)

	return header, body.String()
}

func TestHealthCheckStopsAtTheFirstAttemptThatSucceeds(t *testing.T) {
	server := newAttemptServer()

	header, body := checkHealth(t, context.Background(), healthCheckOn(server), testStart, testStart.Add(minuteDeadline))

	assert.Equal(t, SampleHeader{
		Reads:  Span{Start: testStart.Add(time.Millisecond), End: testStart.Add(4 * time.Millisecond)},
		Status: StatusOK,
		Rows:   1,
		Fields: []HeaderField{
			{"attempts_made", "1"},
			{"attempts_not_made", "0"},
			{"monitoring_user_sessions", "2"},
		},
	}, header, "the attempts' counts come first, and the block is timed by its attempts")
	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		"1,2026-10-27T09:00:00.001Z,1.0,1.0,,,",
	), body)

	require.Len(t, server.conns, 1)
	assert.True(t, server.conns[0].closed, "each attempt closes its connection")
	assert.Empty(t, server.clock.waits)
}

func TestHealthCheckRetriesFourteenSecondsAfterAFailedAttemptEnded(t *testing.T) {
	server := newAttemptServer()
	server.connect = 5 * time.Second
	server.dialErrs = []error{errors.New("dial tcp: i/o timeout"), errors.New("dial tcp: i/o timeout")}

	header, body := checkHealth(t, context.Background(), healthCheckOn(server), testStart, testStart.Add(minuteDeadline))

	assert.Equal(t, []HeaderField{
		{"attempts_made", "3"},
		{"attempts_not_made", "0"},
		{"monitoring_user_sessions", "2"},
	}, header.Fields)
	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		"1,2026-10-27T09:00:00.001Z,5001.0,,token:dial tcp: i/o timeout,message:dial tcp: i/o timeout,",
		"2,2026-10-27T09:00:19.003Z,5001.0,,token:dial tcp: i/o timeout,message:dial tcp: i/o timeout,",
		"3,2026-10-27T09:00:38.005Z,5001.0,1.0,,,",
	), body, "the third starts at 38 seconds, before the 5 seconds ahead of the deadline")

	assert.Equal(t, 3, header.Rows)
	assert.Equal(t, testStart.Add(time.Millisecond), header.Reads.Start)
	assert.Equal(t, testStart.Add(43*time.Second+8*time.Millisecond), header.Reads.End)
}

func TestHealthCheckStartsNoAttemptInTheFiveSecondsBeforeTheDeadline(t *testing.T) {
	server := newAttemptServer()
	server.connect = 5 * time.Second
	server.dialErrs = []error{errors.New("refused"), errors.New("refused"), errors.New("refused")}

	header, body := checkHealth(t, context.Background(), healthCheckOn(server), testStart,
		testStart.Add(30*time.Second))

	assert.Equal(t, []HeaderField{
		{"attempts_made", "2"},
		{"attempts_not_made", "1"},
		{"monitoring_user_sessions", "2"},
	}, header.Fields, "at the 40-second floor the third would start at 38 seconds, past 25")
	assert.Len(t, strings.Split(strings.TrimSpace(body), "\n"), 3, "a header and two attempts")
	assert.Equal(t, []time.Duration{14*time.Second - time.Millisecond}, server.clock.waits,
		"no wait for an attempt that cannot start")
}

func TestHealthCheckStartsNoAttemptExactlyAtTheLastStart(t *testing.T) {
	first := newAttemptServer()
	first.clock.step = 0

	header, _ := checkHealth(t, context.Background(), healthCheckOn(first), testStart,
		testStart.Add(5*time.Second))

	assert.Equal(t, "0", header.Fields[0].Value, "the cycle starts 5 seconds before its deadline")
	assert.Equal(t, "3", header.Fields[1].Value)

	retry := newAttemptServer()
	retry.clock.step = 0
	retry.dialErrs = []error{errors.New("refused")}

	header, _ = checkHealth(t, context.Background(), healthCheckOn(retry), testStart,
		testStart.Add(19*time.Second))

	assert.Equal(t, "1", header.Fields[0].Value, "the next start, 14 seconds on, is 5 seconds before the deadline")
	assert.Equal(t, "2", header.Fields[1].Value)
	assert.Empty(t, retry.clock.waits, "no wait for an attempt that cannot start")
}

func TestHealthCheckStartsNoAttemptAfterAWaitThatEndedPastTheLastStart(t *testing.T) {
	server := newAttemptServer()
	server.dialErrs = []error{errors.New("refused")}
	server.clock.late = 30 * time.Second

	header, _ := checkHealth(t, context.Background(), healthCheckOn(server), testStart, testStart.Add(minuteDeadline))

	assert.Equal(t, []HeaderField{
		{"attempts_made", "1"},
		{"attempts_not_made", "2"},
		{"monitoring_user_sessions", "2"},
	}, header.Fields, "the wait ended at 44 seconds, past the last start at 40")
}

func TestHealthCheckWritesAFailedStatementAndClosesItsConnection(t *testing.T) {
	server := newAttemptServer()
	server.close = time.Second
	server.pingErrs = []error{errors.New("ERROR: canceling statement due to statement timeout, password s3cret (SQLSTATE 57014)")}

	_, body := checkHealth(t, context.Background(), healthCheckOn(server), testStart, testStart.Add(minuteDeadline))

	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		`1,2026-10-27T09:00:00.001Z,1.0,1.0,,,"ERROR: canceling statement due to statement timeout, password <redacted> (SQLSTATE 57014)"`,
		"2,2026-10-27T09:00:15.005Z,1.0,1.0,,,",
	), body, "the statement's error with the password removed, and a retry 14 seconds after the connection closed")

	require.Len(t, server.conns, 2)
	assert.True(t, server.conns[0].closed)
	assert.True(t, server.conns[0].hasDeadline, "a close that hangs ends by the connect timeout")
}

func TestHealthCheckBoundsEachConnectByTheConnectTimeout(t *testing.T) {
	server := newAttemptServer()
	server.dialErrs = []error{errors.New("refused")}

	checkHealth(t, context.Background(), healthCheckOn(server), testStart, testStart.Add(minuteDeadline))

	assert.Equal(t, []bool{true, true}, server.dialDeadlines)
}

func TestHealthCheckTruncatesLongErrorsAtTheHeaderLimit(t *testing.T) {
	server := newAttemptServer()
	server.dialErrs = []error{errors.New(strings.Repeat("x", 600))}
	server.pingErrs = []error{errors.New(strings.Repeat("y", 600))}

	_, body := checkHealth(t, context.Background(), healthCheckOn(server), testStart, testStart.Add(minuteDeadline))

	rows := strings.Split(body, "\n")
	assert.Contains(t, rows[1], ",token:"+strings.Repeat("x", MaxHeaderValue-len("token:"))+"...,"+
		"message:"+strings.Repeat("x", MaxHeaderValue-len("message:"))+"...,",
		"connect_error and connect_message, truncated as the closing line's connect_error= is")
	assert.True(t, strings.HasSuffix(rows[2], ","+strings.Repeat("y", MaxHeaderValue)+"..."), "query_error: %s", rows[2])
}

func TestHealthCheckStopsWhenItsContextEnds(t *testing.T) {
	server := newAttemptServer()
	server.dialErrs = []error{errors.New("refused")}

	ctx, cancel := context.WithCancel(context.Background())
	block := healthCheckOn(server)
	block.After = func(time.Duration) <-chan time.Time {
		cancel()

		return nil
	}

	header, _ := checkHealth(t, ctx, block, testStart, testStart.Add(minuteDeadline))

	assert.Equal(t, []HeaderField{
		{"attempts_made", "1"},
		{"attempts_not_made", "0"},
		{"monitoring_user_sessions", "2"},
	}, header.Fields, "the deadline did not stop the two left")
}

func TestHealthCheckAttemptDialingWhenItsContextEndsIsNotStopped(t *testing.T) {
	server := newAttemptServer()
	server.dialErrs = []error{errors.New("refused")}

	ctx, cancel := context.WithCancel(context.Background())

	var dialErr error

	block := healthCheckOn(server)
	block.Dial = func(dialCtx context.Context) (*fakeQuerier, Closer, error) {
		cancel()
		dialErr = dialCtx.Err()

		return server.dial(dialCtx)
	}

	header, body := checkHealth(t, ctx, block, testStart, testStart.Add(minuteDeadline))

	require.NoError(t, dialErr, "the dial runs to its own end")
	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		"1,2026-10-27T09:00:00.001Z,1.0,,token:refused,message:refused,",
	), body, "the row says what the database answered")
	assert.Equal(t, []HeaderField{
		{"attempts_made", "1"},
		{"attempts_not_made", "0"},
		{"monitoring_user_sessions", "2"},
	}, header.Fields, "no attempt starts once the context has ended, and the deadline did not stop them")
}

func TestHealthCheckAttemptQueryingWhenItsContextEndsIsNotStopped(t *testing.T) {
	server := newAttemptServer()

	ctx, cancel := context.WithCancel(context.Background())

	var pingErr error

	block := healthCheckOn(server)
	block.Ping = func(pingCtx context.Context, q *fakeQuerier) error {
		cancel()
		pingErr = pingCtx.Err()

		return server.ping(pingCtx, q)
	}

	_, body := checkHealth(t, ctx, block, testStart, testStart.Add(minuteDeadline))

	require.NoError(t, pingErr, "the statement runs to its own end")
	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		"1,2026-10-27T09:00:00.001Z,1.0,1.0,,,",
	), body)
	require.Len(t, server.conns, 1)
	assert.True(t, server.conns[0].closed)
}

func TestHealthCheckMakesNoAttemptOnceItsContextHasEnded(t *testing.T) {
	server := newAttemptServer()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	header, _ := checkHealth(t, ctx, healthCheckOn(server), testStart, testStart.Add(minuteDeadline))

	assert.Equal(t, "0", header.Fields[0].Value)
	assert.Equal(t, "0", header.Fields[1].Value)
	assert.Empty(t, server.conns)
}

func TestHealthCheckMakesNoAttemptForACycleAlreadyPastItsLastStart(t *testing.T) {
	server := newAttemptServer()

	header, body := checkHealth(t, context.Background(), healthCheckOn(server), testStart,
		testStart.Add(5*time.Second))

	assert.Equal(t, SampleHeader{
		Reads:  monitoringUserRead,
		Status: StatusOK,
		Fields: []HeaderField{
			{"attempts_made", "0"},
			{"attempts_not_made", "3"},
			{"monitoring_user_sessions", "2"},
		},
	}, header, "no attempt, so timed by the monitoring user's read")
	assert.Equal(t, "attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error\n", body)
	assert.Empty(t, server.conns)
}

func TestHealthCheckDialsThroughTheMonitorsEngine(t *testing.T) {
	tm := newTestMonitor(errors.New("refused"))
	block := &HealthCheckBlock[*fakeQuerier, fakeFacts]{Clock: newAttemptServer().clock.from}

	block.Start(context.Background(), tm.Monitor, testStart, testStart.Add(19*time.Second), alreadyDialed())

	var body bytes.Buffer

	_, err := block.Finish(SampleHeader{}, &body)
	require.NoError(t, err)

	assert.Contains(t, body.String(), ",token:refused,message:refused,", "the engine's dial, and the monitor's words")
	assert.Equal(t, []bool{true}, tm.deadlines)
}

func TestHealthCheckReadsTheMonitoringUserOnlyOverALiveConnectionBeforeTheDeadline(t *testing.T) {
	reads := 0
	block := &HealthCheckBlock[*fakeQuerier, fakeFacts]{
		ReadMonitoringUser: func(context.Context, Cycle[*fakeQuerier, fakeFacts]) MonitoringUser {
			reads++

			return MonitoringUser{Sessions: "2", Limit: "6"}
		},
	}

	clock := newAttemptServer().clock.from(testStart)
	connected := Cycle[*fakeQuerier, fakeFacts]{conn: &fakeConn{}, Sample: SampleContext[fakeFacts]{Clock: clock}}
	lost := Cycle[*fakeQuerier, fakeFacts]{conn: &fakeConn{lost: true}}
	refused := Cycle[*fakeQuerier, fakeFacts]{ConnectErr: errors.New("refused")}
	late := Cycle[*fakeQuerier, fakeFacts]{conn: &fakeConn{}, deadline: testStart, now: func() time.Time { return testStart }}
	cancelled := Cycle[*fakeQuerier, fakeFacts]{conn: &fakeConn{}, cancelled: alreadyDialed()}

	for _, cycle := range []Cycle[*fakeQuerier, fakeFacts]{lost, refused, late, cancelled} {
		header, err := block.Read(context.Background(), cycle, nil)
		require.NoError(t, err)
		assert.Equal(t, []HeaderField{{"monitoring_user_sessions", ""}, {"monitoring_user_limit", ""}}, header.Fields,
			"not read, so written empty")
		assert.Zero(t, header.Reads)
	}

	assert.Zero(t, reads)

	header, err := block.Read(context.Background(), connected, nil)
	require.NoError(t, err)
	assert.Equal(t, []HeaderField{{"monitoring_user_sessions", "2"}, {"monitoring_user_limit", "6"}}, header.Fields)
	assert.Equal(t, StatusOK, header.Status)
	assert.Equal(t, Span{Start: testStart.Add(time.Millisecond), End: testStart.Add(2 * time.Millisecond)}, header.Reads,
		"timed by the cycle's clock")
}

func TestHealthCheckReadDoesNotWaitForTheAttempts(t *testing.T) {
	server := newAttemptServer()
	connecting := make(chan struct{}, 1)

	block := healthCheckOn(server)
	block.Dial = func(ctx context.Context) (*fakeQuerier, Closer, error) {
		<-connecting

		return server.dial(ctx)
	}

	block.Start(context.Background(), newTestMonitor().Monitor, testStart, testStart.Add(minuteDeadline), alreadyDialed())

	read := make(chan error, 1)
	go func() {
		_, err := block.Read(context.Background(), Cycle[*fakeQuerier, fakeFacts]{conn: &fakeConn{}}, io.Discard)
		read <- err
	}()

	select {
	case err := <-read:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Read waited for an attempt still connecting")
	}

	connecting <- struct{}{}

	header, err := block.Finish(SampleHeader{Status: StatusOK}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 1, header.Rows)
}

func TestHealthCheckMonitoringUserReadThatFailsSetsTheStatus(t *testing.T) {
	block := &HealthCheckBlock[*fakeQuerier, fakeFacts]{
		ReadMonitoringUser: func(context.Context, Cycle[*fakeQuerier, fakeFacts]) MonitoringUser {
			return MonitoringUser{Err: errors.New("unexpected EOF")}
		},
	}

	header, err := block.Read(context.Background(), Cycle[*fakeQuerier, fakeFacts]{conn: &fakeConn{}}, nil)
	require.NoError(t, err)

	assert.Equal(t, StatusError, header.Status, "ERROR where the engine gave no status")
	assert.Equal(t, HeaderField{"error", "unexpected EOF"}, header.Fields[2])
}

func TestHealthCheckFirstAttemptWaitsForTheCycleToDial(t *testing.T) {
	server := newAttemptServer()
	attempted := make(chan struct{}, 1)

	block := healthCheckOn(server)
	block.Dial = func(ctx context.Context) (*fakeQuerier, Closer, error) {
		attempted <- struct{}{}

		return server.dial(ctx)
	}

	dialed := make(chan struct{})
	block.Start(context.Background(), newTestMonitor().Monitor, testStart, testStart.Add(minuteDeadline), dialed)

	select {
	case <-attempted:
		t.Fatal("the first attempt started while the cycle was still dialing")
	case <-time.After(100 * time.Millisecond):
	}

	close(dialed)

	header, err := block.Finish(SampleHeader{Status: StatusOK}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 1, header.Rows)
}

func TestHealthCheckWaitsForTheCycleToDialAtMostOneSecond(t *testing.T) {
	server := newAttemptServer()
	server.connect = 5 * time.Second
	server.dialErrs = []error{errors.New("refused"), errors.New("refused"), errors.New("refused")}

	block := healthCheckOn(server)
	block.After = server.clock.after

	block.Start(context.Background(), newTestMonitor().Monitor, testStart, testStart.Add(minuteDeadline), make(chan struct{}))

	var body bytes.Buffer

	header, err := block.Finish(SampleHeader{Status: StatusOK}, &body)
	require.NoError(t, err)

	assert.Equal(t, []HeaderField{{"attempts_made", "3"}, {"attempts_not_made", "0"}}, header.Fields)
	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		"1,2026-10-27T09:00:01.001Z,5001.0,,token:refused,message:refused,",
		"2,2026-10-27T09:00:20.003Z,5001.0,,token:refused,message:refused,",
		"3,2026-10-27T09:00:39.005Z,5001.0,,token:refused,message:refused,",
	), body.String(), "at one minute the third still starts before the last start, at 40 seconds")
	assert.Equal(t, time.Second-time.Millisecond, server.clock.waits[0], "until a second after the cycle's start")
}

func TestHealthCheckWaitsForTheCycleToDialNoLaterThanASecondAfterItsStart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		late       time.Duration
		waits      []time.Duration
		firstStart string
	}{
		{"attempts begun half a second late wait the rest", 500 * time.Millisecond, []time.Duration{499 * time.Millisecond}, "09:00:01.001Z"},
		{"attempts begun over a second late do not wait", 1500 * time.Millisecond, nil, "09:00:01.502Z"},
		{"a clock behind the cycle's start waits no more than a second", -2 * time.Second, []time.Duration{time.Second}, "08:59:59.002Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newAttemptServer()

			block := healthCheckOn(server)
			block.After = server.clock.after
			block.Clock = func(at time.Time) func() time.Time { return server.clock.from(at.Add(tc.late)) }

			block.Start(context.Background(), newTestMonitor().Monitor, testStart, testStart.Add(minuteDeadline), make(chan struct{}))

			var body bytes.Buffer

			_, err := block.Finish(SampleHeader{Status: StatusOK}, &body)
			require.NoError(t, err)

			assert.Equal(t, tc.waits, server.clock.waits)
			assert.Contains(t, body.String(), "\n1,2026-10-27T"+tc.firstStart+",")
		})
	}
}

func TestHealthCheckStopsWaitingForTheCycleToDialWhenItsContextEnds(t *testing.T) {
	server := newAttemptServer()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	block := healthCheckOn(server)
	block.Start(ctx, newTestMonitor().Monitor, testStart, testStart.Add(minuteDeadline), make(chan struct{}))

	header, err := block.Finish(SampleHeader{Status: StatusOK}, io.Discard)
	require.NoError(t, err)

	assert.Zero(t, header.Rows)
	assert.Empty(t, server.conns)
}
