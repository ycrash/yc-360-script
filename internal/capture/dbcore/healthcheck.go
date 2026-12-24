package dbcore

import (
	"cmp"
	"context"
	"io"
	"time"
)

// healthCheckSource is HealthCheckBlock's source=.
const healthCheckSource = "health_check"

const (
	// healthCheckStartMargin is how long before the cycle's deadline the attempt may no
	// longer start, as long as it may take to connect: one running at the deadline then
	// ends, like a read, within its statement's time limit after it.
	healthCheckStartMargin = 5 * time.Second

	// healthCheckDialWait is how long after the cycle's scheduled start the attempt
	// waits, at most, for the cycle to open its held connection: connecting at the same
	// moment, a server one slot from its limit can refuse both.
	healthCheckDialWait = time.Second
)

// healthCheckColumns head the health check block, one row for the attempt.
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
// connection cannot show: one attempt, on a connection of its own, started with the
// cycle and run concurrently with the reads. A failed attempt is not retried: the next
// cycle makes its own. Its sample line also carries the monitoring user's sessions and
// connection limit, read over the held connection when the sampler reaches the block.
type HealthCheckBlock[Q, E any] struct {
	// Ping runs the attempt's statement on the connection it opened, within the
	// engine's statement time limit.
	Ping func(ctx context.Context, q Q) error

	// ReadMonitoringUser reads the monitoring user's sessions and limit over the
	// cycle's held connection.
	ReadMonitoringUser func(ctx context.Context, c Cycle[Q, E]) MonitoringUser

	// Replaced in tests, nil in production: Dial opens the attempt's connection in
	// place of the monitor's engine, Clock times a cycle's attempt from its scheduled
	// start, and After waits for the cycle to dial.
	Dial  func(ctx context.Context) (Q, Closer, error)
	Clock func(at time.Time) func() time.Time
	After func(time.Duration) <-chan time.Time

	// done receives the cycle's attempt once it has ended; nil before Start.
	done chan healthCheckResult
}

// healthCheck is one cycle's attempt, with what it needs of the monitor, so that it
// runs concurrently with the reads without sharing anything that changes.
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
	// and dialWaitEnd is when the attempt stops waiting for it.
	dialed      <-chan struct{}
	dialWaitEnd time.Time

	// lastStart is when the attempt may no longer start.
	lastStart time.Time
}

// healthCheckResult is what one cycle's health check did.
type healthCheckResult struct {
	// attempt is nil where none was made.
	attempt *healthCheckAttempt

	// pastDeadline reports that the cycle's deadline kept the attempt from starting;
	// false where ctx ended first, which stops it for another reason.
	pastDeadline bool
}

// healthCheckAttempt is the cycle's attempt: a new connection, the statement on it, and
// its close. A duration is zero for a step that did not run.
type healthCheckAttempt struct {
	start time.Time
	end   time.Time

	connect time.Duration
	query   time.Duration

	connectError   string
	connectMessage string
	queryError     string
}

// row is the attempt's row.
func (a *healthCheckAttempt) row() []string {
	return []string{
		"1",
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

// Start implements BackgroundBlock: it makes the attempt of the cycle scheduled for at
// in a goroutine of its own.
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

// Finish implements BackgroundBlock: it waits for the cycle's attempt and writes its
// row. The block is timed by the attempt, or by the monitoring user's read where none
// was made.
func (b *HealthCheckBlock[Q, E]) Finish(header SampleHeader, body io.Writer) (SampleHeader, error) {
	var result healthCheckResult
	if b.done != nil {
		result = <-b.done
		b.done = nil
	}

	var rows [][]string

	made, notMade := "0", "0"

	switch {
	case result.attempt != nil:
		made = "1"
		rows = append(rows, result.attempt.row())
		header.Reads = Span{Start: result.attempt.start, End: result.attempt.end}

	case result.pastDeadline:
		notMade = "1"
	}

	header.Rows = len(rows)
	header.Fields = append([]HeaderField{
		{"attempts_made", made},
		{"attempts_not_made", notMade},
	}, header.Fields...)

	return header, WriteRows(body, healthCheckColumns, rows)
}

// run makes the attempt once the cycle has dialed, unless ctx has ended or lastStart has
// passed by then. An attempt running when ctx ends is not stopped: it ends on its own
// time limits, as a read does, and its row says what the database did, not that the
// cycle was cancelled.
func (h healthCheck[Q]) run(ctx context.Context) healthCheckResult {
	h.waitForDial(ctx)

	if ctx.Err() != nil {
		return healthCheckResult{}
	}

	start := h.now()
	if !start.Before(h.lastStart) {
		return healthCheckResult{pastDeadline: true}
	}

	return healthCheckResult{attempt: h.attempt(ctx, start)}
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

// attempt opens a connection at start, runs the statement on it and closes it. Errors
// are written as the sample's closing line writes connect_error=, truncated to
// MaxHeaderValue.
func (h healthCheck[Q]) attempt(ctx context.Context, start time.Time) *healthCheckAttempt {
	attempt := &healthCheckAttempt{start: start}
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

	return attempt
}
