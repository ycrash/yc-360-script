package dbcore

import (
	"cmp"
	"context"
	"io"
	"strconv"
	"time"
)

// healthCheckSource is HealthCheckBlock's source=.
const healthCheckSource = "health_check"

const (
	// healthCheckAttempts is the most connections a cycle's health check opens.
	healthCheckAttempts = 3

	// healthCheckRetryDelay is the wait from a failed attempt's end to the next
	// attempt's start.
	healthCheckRetryDelay = 14 * time.Second

	// healthCheckStartMargin is how long before the cycle's deadline attempts stop
	// starting, as long as an attempt may take to connect: one running at the deadline
	// then ends, like a read, within its statement's time limit after it.
	healthCheckStartMargin = 5 * time.Second

	// healthCheckDialWait is how long after the cycle's scheduled start the first
	// attempt waits, at most, for the cycle to open its held connection: connecting at
	// the same moment, a server one slot from its limit can refuse both. It leaves room
	// for three attempts at a 1-minute period.
	healthCheckDialWait = time.Second
)

// healthCheckColumns head the health check block, one row per attempt.
var healthCheckColumns = []string{
	"attempt", "start_ts", "connect_ms", "query_ms", "connect_error", "connect_message", "query_error",
}

// MonitoringUser is the monitoring user's sessions and connection limit, read over the
// held connection.
type MonitoringUser struct {
	Sessions string
	Limit    string

	// Reason is reason= where the read was not made or was refused, with Status OK.
	Reason string

	// Err is why the read failed, and Status its status=, TIMEOUT or ERROR; ERROR when
	// empty.
	Err    error
	Status string
}

// HealthCheckBlock is the sample's health_check block, in every sample. Each cycle it
// checks that the database takes a new connection and answers on it, which the held
// connection cannot show: up to three attempts, each on a connection of its own,
// started with the cycle and run concurrently with the reads. Its sample line also
// carries the monitoring user's sessions and connection limit, read over the held
// connection when the sampler reaches the block.
type HealthCheckBlock[Q, E any] struct {
	// Ping runs the attempt's statement on the connection it opened, within the
	// engine's statement time limit.
	Ping func(ctx context.Context, q Q) error

	// ReadMonitoringUser reads the monitoring user's sessions and limit over the
	// cycle's held connection.
	ReadMonitoringUser func(ctx context.Context, c Cycle[Q, E]) MonitoringUser

	// Replaced in tests, nil in production: Dial opens an attempt's connection in
	// place of the monitor's engine, Clock times a cycle's attempts from its scheduled
	// start, and After waits before and between attempts.
	Dial  func(ctx context.Context) (Q, Closer, error)
	Clock func(at time.Time) func() time.Time
	After func(time.Duration) <-chan time.Time

	// done receives the cycle's attempts once they have ended; nil before Start.
	done chan healthCheckResult
}

// healthCheck is one cycle's attempts, with what they need of the monitor, so that
// they run concurrently with the reads without sharing anything that changes.
type healthCheck[Q any] struct {
	ping  func(ctx context.Context, q Q) error
	dial  func(ctx context.Context) (Q, Closer, error)
	now   func() time.Time
	after func(time.Duration) <-chan time.Time

	connectTimeout   time.Duration
	connectErrorText func(error) string
	connectMessage   func(error) string
	errorText        func(error) string

	// dialed is closed once the cycle holds its connection or has failed to open one,
	// and dialWaitEnd is when the first attempt stops waiting for it.
	dialed      <-chan struct{}
	dialWaitEnd time.Time

	// lastStart is when attempts stop starting.
	lastStart time.Time
}

// healthCheckResult is what one cycle's health check did.
type healthCheckResult struct {
	attempts []healthCheckAttempt

	// notMade counts the attempts the cycle's deadline did not let start; none when
	// ctx ended first, which stops them for another reason.
	notMade int
}

// healthCheckAttempt is one attempt: a new connection, the statement on it, and its
// close. A duration is zero for a step that did not run.
type healthCheckAttempt struct {
	start time.Time
	end   time.Time

	connect time.Duration
	query   time.Duration

	connectError   string
	connectMessage string
	queryError     string

	succeeded bool
}

// row is the attempt's row, numbered n.
func (a healthCheckAttempt) row(n int) []string {
	return []string{
		strconv.Itoa(n),
		Timestamp(a.start),
		MillisText(a.connect),
		MillisText(a.query),
		a.connectError,
		a.connectMessage,
		a.queryError,
	}
}

// Info implements SampleBlock.
func (b *HealthCheckBlock[Q, E]) Info() BlockInfo { return BlockInfo{Source: healthCheckSource} }

// Start implements BackgroundBlock: it makes the attempts of the cycle scheduled for at
// in a goroutine of their own.
func (b *HealthCheckBlock[Q, E]) Start(ctx context.Context, m *Monitor[Q, E], at, deadline time.Time, dialed <-chan struct{}) {
	check := healthCheck[Q]{
		ping:             b.Ping,
		dial:             m.Engine.Dial,
		now:              time.Now,
		after:            time.After,
		connectTimeout:   m.Engine.ConnectTimeout,
		connectErrorText: m.Engine.ConnectErrorText,
		connectMessage:   m.connectMessage,
		errorText:        m.errorText,
		dialed:           dialed,
		dialWaitEnd:      at.Add(healthCheckDialWait),
		lastStart:        deadline.Add(-healthCheckStartMargin),
	}

	if b.Dial != nil {
		check.dial = b.Dial
	}

	if b.Clock != nil {
		check.now = b.Clock(at)
	}

	if b.After != nil {
		check.after = b.After
	}

	done := make(chan healthCheckResult, 1)
	b.done = done

	go func() { done <- check.run(ctx) }()
}

// Read implements SampleBlock: it reads the monitoring user's sessions and limit where
// the cycle holds the connection and has neither reached its deadline nor been
// cancelled, and writes nothing yet. A failed read leaves both empty and says why, as
// the agent block does.
func (b *HealthCheckBlock[Q, E]) Read(ctx context.Context, c Cycle[Q, E], _ io.Writer) (SampleHeader, error) {
	var (
		user  MonitoringUser
		reads Span
	)

	if c.Connected() && !c.Lost() && !c.DeadlineExceeded() && !c.Cancelled() {
		reads.Start = c.Sample.Now()
		user = b.ReadMonitoringUser(ctx, c)
		reads.End = c.Sample.Now()
	}

	header := SampleHeader{
		Reads:  reads,
		Status: StatusOK,
		Fields: []HeaderField{
			{"monitoring_user_sessions", user.Sessions},
			{"monitoring_user_limit", user.Limit},
		},
	}

	if user.Reason != "" {
		header.Fields = append(header.Fields, HeaderField{"reason", user.Reason})
	}

	if user.Err != nil {
		header.Status = cmp.Or(user.Status, StatusError)
		header.Fields = append(header.Fields, HeaderField{"error", c.Sample.ErrorText(user.Err)})
	}

	return header, nil
}

// Finish implements BackgroundBlock: it waits for the cycle's attempts and writes one
// row each. The block is timed by its attempts, or by Read's where none was made.
func (b *HealthCheckBlock[Q, E]) Finish(header SampleHeader, body io.Writer) (SampleHeader, error) {
	var result healthCheckResult
	if b.done != nil {
		result = <-b.done
		b.done = nil
	}

	made := len(result.attempts)
	if made > 0 {
		header.Reads = Span{Start: result.attempts[0].start, End: result.attempts[made-1].end}
	}

	header.Rows = made
	header.Fields = append([]HeaderField{
		{"attempts_made", strconv.Itoa(made)},
		{"attempts_not_made", strconv.Itoa(result.notMade)},
	}, header.Fields...)

	rows := make([][]string, made)
	for i, attempt := range result.attempts {
		rows[i] = attempt.row(i + 1)
	}

	return header, WriteRows(body, healthCheckColumns, rows)
}

// run makes the attempts: the first once the cycle has dialed, each next one
// healthCheckRetryDelay after a failed one ended, and none from lastStart on or once
// ctx has ended. It stops at the first that succeeds. An attempt running when ctx
// ends is not stopped: it ends on its own time limits, as a read does, and its row
// says what the database did, not that the cycle was cancelled.
func (h healthCheck[Q]) run(ctx context.Context) healthCheckResult {
	var attempts []healthCheckAttempt

	h.waitForDial(ctx)

	for len(attempts) < healthCheckAttempts {
		if n := len(attempts); n > 0 && !h.waitToRetry(ctx, attempts[n-1].end) {
			break
		}

		start := h.now()
		if ctx.Err() != nil || !start.Before(h.lastStart) {
			break
		}

		attempt := h.attempt(ctx, start)
		attempts = append(attempts, attempt)

		if attempt.succeeded {
			return healthCheckResult{attempts: attempts}
		}
	}

	result := healthCheckResult{attempts: attempts}
	if ctx.Err() == nil {
		result.notMade = healthCheckAttempts - len(attempts)
	}

	return result
}

// waitForDial waits until the cycle has dialed, but not past dialWaitEnd or the end of
// ctx. The wait is never longer than healthCheckDialWait, whatever the clock does.
func (h healthCheck[Q]) waitForDial(ctx context.Context) {
	select {
	case <-h.dialed:
		return
	default:
	}

	wait := min(healthCheckDialWait, h.dialWaitEnd.Sub(h.now()))
	if wait <= 0 {
		return
	}

	select {
	case <-h.dialed:
	case <-h.after(wait):
	case <-ctx.Done():
	}
}

// waitToRetry waits until healthCheckRetryDelay after ended. It reports false at once
// where that is not before lastStart, and when ctx ends first.
func (h healthCheck[Q]) waitToRetry(ctx context.Context, ended time.Time) bool {
	next := ended.Add(healthCheckRetryDelay)
	if !next.Before(h.lastStart) {
		return false
	}

	select {
	case <-h.after(next.Sub(h.now())):
		return true
	case <-ctx.Done():
		return false
	}
}

// attempt opens a connection at start, runs the statement on it and closes it. Errors
// are written as the sample's closing line writes connect_error=, truncated to
// MaxHeaderValue.
func (h healthCheck[Q]) attempt(ctx context.Context, start time.Time) healthCheckAttempt {
	attempt := healthCheckAttempt{start: start}
	ctx = context.WithoutCancel(ctx)

	dialCtx, cancel := context.WithTimeout(ctx, h.connectTimeout)
	q, conn, err := h.dial(dialCtx)

	cancel()

	dialEnd := h.now()
	attempt.connect = dialEnd.Sub(attempt.start)

	if err != nil {
		attempt.connectError = TruncateRunes(h.connectErrorText(err), MaxHeaderValue)
		attempt.connectMessage = TruncateRunes(h.connectMessage(err), MaxHeaderValue)
		attempt.end = dialEnd

		return attempt
	}

	err = h.ping(ctx, q)
	attempt.query = h.now().Sub(dialEnd)

	if err != nil {
		attempt.queryError = TruncateRunes(h.errorText(err), MaxHeaderValue)
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), h.connectTimeout)
	_ = conn.Close(closeCtx)

	cancel()

	attempt.end = h.now()
	attempt.succeeded = err == nil

	return attempt
}
