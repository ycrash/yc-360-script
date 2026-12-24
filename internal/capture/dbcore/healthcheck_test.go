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

// attemptServer answers a health check's attempt in tests. A dial takes connect on the
// clock and fails with dialErr; nil opens a connection whose statement fails with
// pingErr, nil answering, and whose close takes close on the clock.
type attemptServer struct {
	clock   *attemptClock
	connect time.Duration
	close   time.Duration

	dialErr error
	pingErr error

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

	if s.dialErr != nil {
		return nil, nil, s.dialErr
	}

	conn := &attemptConn{server: s}
	s.conns = append(s.conns, conn)

	return &fakeQuerier{}, conn, nil
}

func (s *attemptServer) ping(context.Context, *fakeQuerier) error {
	return s.pingErr
}

func newAttemptServer() *attemptServer {
	return &attemptServer{clock: &attemptClock{step: time.Millisecond}}
}

// healthCheckOn returns a health check block whose attempts go to server, whose waits
// pass on server's clock, and whose monitoring user has 2 sessions of a limit of 6.
func healthCheckOn(server *attemptServer) *HealthCheckBlock[*fakeQuerier, fakeFacts] {
	return &HealthCheckBlock[*fakeQuerier, fakeFacts]{
		Ping: server.ping,
		ReadMonitoringUser: func(context.Context, Cycle[*fakeQuerier, fakeFacts]) MonitoringUser {
			return MonitoringUser{Sessions: "2", Limit: "6"}
		},
		Dial:  server.dial,
		Clock: server.clock.from,
		After: server.clock.after,
	}
}

// neverPasses is a wait for the cycle to dial that never runs out.
func neverPasses(time.Duration) <-chan time.Time { return nil }

// alreadyDialed is the dialed channel of a cycle that already holds its connection.
func alreadyDialed() <-chan struct{} {
	dialed := make(chan struct{})
	close(dialed)

	return dialed
}

// monitoringUserRead is when the monitoring user's read ran in checkHealth's cycles.
var monitoringUserRead = Span{Start: testStart.Add(20 * time.Millisecond), End: testStart.Add(21 * time.Millisecond)}

// checkHealth runs one cycle's attempt, scheduled for at with its deadline at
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

func TestHealthCheckMakesOneAttemptOnAConnectionOfItsOwn(t *testing.T) {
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
	}, header, "the attempt's counts come first, and the block is timed by the attempt")
	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		"1,2026-10-27T09:00:00.001Z,1.0,1.0,,,",
	), body)

	require.Len(t, server.conns, 1)
	assert.True(t, server.conns[0].closed, "the attempt closes its connection")
}

func TestHealthCheckDoesNotRetryAFailedAttempt(t *testing.T) {
	server := newAttemptServer()
	server.connect = 5 * time.Second
	server.dialErr = errors.New("dial tcp: i/o timeout")

	header, body := checkHealth(t, context.Background(), healthCheckOn(server), testStart, testStart.Add(minuteDeadline))

	assert.Equal(t, []HeaderField{
		{"attempts_made", "1"},
		{"attempts_not_made", "0"},
		{"monitoring_user_sessions", "2"},
	}, header.Fields)
	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		"1,2026-10-27T09:00:00.001Z,5001.0,,token:dial tcp: i/o timeout,message:dial tcp: i/o timeout,",
	), body)

	assert.Equal(t, 1, header.Rows)
	assert.Equal(t, Span{
		Start: testStart.Add(time.Millisecond),
		End:   testStart.Add(5*time.Second + 2*time.Millisecond),
	}, header.Reads, "the block ends with the failed connect")
	assert.Equal(t, []bool{true}, server.dialDeadlines, "one connect, under the connect timeout")
}

func TestHealthCheckStartsNoAttemptInTheFiveSecondsBeforeTheDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deadline time.Duration
		made     string
		notMade  string
	}{
		{"exactly 5 seconds before", 5 * time.Second, "0", "1"},
		{"a millisecond earlier", 5*time.Second + time.Millisecond, "1", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newAttemptServer()
			server.clock.step = 0

			header, _ := checkHealth(t, context.Background(), healthCheckOn(server), testStart, testStart.Add(tc.deadline))

			assert.Equal(t, []HeaderField{
				{"attempts_made", tc.made},
				{"attempts_not_made", tc.notMade},
				{"monitoring_user_sessions", "2"},
			}, header.Fields)
		})
	}
}

func TestHealthCheckStartsNoAttemptAfterAWaitThatEndedPastTheLastStart(t *testing.T) {
	server := newAttemptServer()
	server.clock.late = 40 * time.Second

	block := healthCheckOn(server)

	block.Start(context.Background(), newTestMonitor().Monitor, testStart, testStart.Add(minuteDeadline), make(chan struct{}))

	header, err := block.Finish(SampleHeader{Status: StatusOK}, io.Discard)
	require.NoError(t, err)

	assert.Equal(t, []HeaderField{{"attempts_made", "0"}, {"attempts_not_made", "1"}}, header.Fields,
		"the wait for the cycle to dial ended at 41 seconds, past the last start at 40")
	assert.Empty(t, server.conns)
}

func TestHealthCheckWritesAFailedStatementAndClosesItsConnection(t *testing.T) {
	server := newAttemptServer()
	server.close = time.Second
	server.pingErr = errors.New("ERROR: canceling statement due to statement timeout, password s3cret (SQLSTATE 57014)")

	header, body := checkHealth(t, context.Background(), healthCheckOn(server), testStart, testStart.Add(minuteDeadline))

	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		`1,2026-10-27T09:00:00.001Z,1.0,1.0,,,"ERROR: canceling statement due to statement timeout, password <redacted> (SQLSTATE 57014)"`,
	), body, "the statement's error with the password removed")
	assert.Equal(t, testStart.Add(time.Second+4*time.Millisecond), header.Reads.End, "the attempt ends once its connection has closed")

	require.Len(t, server.conns, 1)
	assert.True(t, server.conns[0].closed)
	assert.True(t, server.conns[0].hasDeadline, "a close that hangs ends by the connect timeout")
}

func TestHealthCheckTruncatesLongErrorsAtTheHeaderLimit(t *testing.T) {
	refused := newAttemptServer()
	refused.dialErr = errors.New(strings.Repeat("x", 600))

	_, body := checkHealth(t, context.Background(), healthCheckOn(refused), testStart, testStart.Add(minuteDeadline))

	assert.Contains(t, body, ",token:"+strings.Repeat("x", MaxHeaderValue-len("token:"))+"...,"+
		"message:"+strings.Repeat("x", MaxHeaderValue-len("message:"))+"...,",
		"connect_error and connect_message, truncated as the closing line's connect_error= is")

	failed := newAttemptServer()
	failed.pingErr = errors.New(strings.Repeat("y", 600))

	_, body = checkHealth(t, context.Background(), healthCheckOn(failed), testStart, testStart.Add(minuteDeadline))

	assert.True(t, strings.HasSuffix(body, ","+strings.Repeat("y", MaxHeaderValue)+"...\n"), "query_error: %s", body)
}

func TestHealthCheckAttemptDialingWhenItsContextEndsIsNotStopped(t *testing.T) {
	server := newAttemptServer()
	server.dialErr = errors.New("refused")

	ctx, cancel := context.WithCancel(context.Background())

	var dialErr error

	block := healthCheckOn(server)
	block.Dial = func(dialCtx context.Context) (*fakeQuerier, Closer, error) {
		cancel()
		dialErr = dialCtx.Err()

		return server.dial(dialCtx)
	}

	_, body := checkHealth(t, ctx, block, testStart, testStart.Add(minuteDeadline))

	require.NoError(t, dialErr, "the dial runs to its own end")
	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		"1,2026-10-27T09:00:00.001Z,1.0,,token:refused,message:refused,",
	), body, "the row says what the database answered")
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
			{"attempts_not_made", "1"},
			{"monitoring_user_sessions", "2"},
		},
	}, header, "no attempt, so timed by the monitoring user's read")
	assert.Equal(t, "attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error\n", body)
	assert.Empty(t, server.conns)
}

func TestHealthCheckDialsThroughTheMonitorsEngine(t *testing.T) {
	tm := newTestMonitor(errors.New("refused"))
	block := &HealthCheckBlock[*fakeQuerier, fakeFacts]{Clock: newAttemptServer().clock.from}

	block.Start(context.Background(), tm.Monitor, testStart, testStart.Add(minuteDeadline), alreadyDialed())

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

func TestHealthCheckReadDoesNotWaitForTheAttempt(t *testing.T) {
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
		t.Fatal("Read waited for the attempt, still connecting")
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

func TestHealthCheckAttemptWaitsForTheCycleToDial(t *testing.T) {
	server := newAttemptServer()
	attempted := make(chan struct{}, 1)

	block := healthCheckOn(server)
	block.After = neverPasses
	block.Dial = func(ctx context.Context) (*fakeQuerier, Closer, error) {
		attempted <- struct{}{}

		return server.dial(ctx)
	}

	dialed := make(chan struct{})
	block.Start(context.Background(), newTestMonitor().Monitor, testStart, testStart.Add(minuteDeadline), dialed)

	select {
	case <-attempted:
		t.Fatal("the attempt started while the cycle was still dialing")
	case <-time.After(100 * time.Millisecond):
	}

	close(dialed)

	header, err := block.Finish(SampleHeader{Status: StatusOK}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 1, header.Rows)
}

func TestHealthCheckWaitsForTheCycleToDialAtMostOneSecond(t *testing.T) {
	server := newAttemptServer()

	block := healthCheckOn(server)

	block.Start(context.Background(), newTestMonitor().Monitor, testStart, testStart.Add(minuteDeadline), make(chan struct{}))

	var body bytes.Buffer

	_, err := block.Finish(SampleHeader{Status: StatusOK}, &body)
	require.NoError(t, err)

	assert.Equal(t, lines(
		"attempt,start_ts,connect_ms,query_ms,connect_error,connect_message,query_error",
		"1,2026-10-27T09:00:01.001Z,1.0,1.0,,,",
	), body.String())
	assert.Equal(t, []time.Duration{time.Second - time.Millisecond}, server.clock.waits, "until a second after the cycle's start")
}

func TestHealthCheckWaitsForTheCycleToDialNoLaterThanASecondAfterItsStart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		late       time.Duration
		waits      []time.Duration
		firstStart string
	}{
		{"an attempt begun half a second late waits the rest", 500 * time.Millisecond, []time.Duration{499 * time.Millisecond}, "09:00:01.001Z"},
		{"an attempt begun over a second late does not wait", 1500 * time.Millisecond, nil, "09:00:01.502Z"},
		{"a clock behind the cycle's start waits no more than a second", -2 * time.Second, []time.Duration{time.Second}, "08:59:59.002Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newAttemptServer()

			block := healthCheckOn(server)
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
	block.After = neverPasses
	block.Start(ctx, newTestMonitor().Monitor, testStart, testStart.Add(minuteDeadline), make(chan struct{}))

	header, err := block.Finish(SampleHeader{Status: StatusOK}, io.Discard)
	require.NoError(t, err)

	assert.Zero(t, header.Rows)
	assert.Empty(t, server.conns)
}
