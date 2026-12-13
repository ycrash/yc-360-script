package dbcore

import (
	"context"
	"maps"
	"time"

	"github.com/google/uuid"
)

// Monitor is what M3 keeps of one target from one cycle to the next: the connection it
// holds and the run that connection belongs to. A run starts when the connection
// opens, with a capture_id of its own and sample_id 1, and ends when the connection is
// lost or the monitor is closed; the next cycle then opens a new connection and a new
// run. One cycle at a time: a Monitor is not safe for concurrent use.
type Monitor[Q, E any] struct {
	Engine   Engine[Q, E]
	TargetID string

	// Database is the configured database, what a cycle names until its connection
	// says which one it reached.
	Database string

	// ConnectMessage returns connect_message=: the server's own words beside a
	// too_many_connections connect_error, whose bare word says nothing of whose limit
	// was reached. Empty for any other refusal.
	ConnectMessage func(error) string

	// DescribeConnectFailure returns the console's explanation of a refused connection.
	DescribeConnectFailure func(error) ConnectFailure

	// Replaced in tests, nil in production: NewCaptureID names a run, StatementClock
	// times a cycle's statements from its scheduled start.
	NewCaptureID   func() string
	StatementClock func(at time.Time) func() time.Time

	// current is the run in progress; nil between runs.
	current *run[Q]

	// lastReported is the connection failure the console last showed; nil once a
	// connection opens.
	lastReported *ConnectFailure

	// connected records that a cycle has held a connection since the monitor started.
	connected bool
}

type run[Q any] struct {
	querier         Q
	conn            Closer
	connectDuration time.Duration

	captureID string
	sampleID  int

	state RunState
}

// RunState is what a run keeps beyond its connection and numbering. Every run starts
// with it empty, so a new connection sends every statement text again and tries every
// refused statement again.
type RunState struct {
	// TextsAcknowledged holds the statement keys whose text reached the server: an
	// upload of a sample that carried it was answered 200.
	TextsAcknowledged map[string]bool

	// TextRetrySampleID is the sample_id from which a text read runs again after one
	// failed; 0 when none has.
	TextRetrySampleID int

	// Refused holds the statements the database refused because the user lacks a
	// privilege, by the key each block gives them. The run does not send them again,
	// so where the engine has no way to ask first, the database counts each refusal
	// once a run, not once a cycle.
	Refused map[string]bool
}

// MarkRefused records that the database refused statement because the user lacks a
// privilege.
func (r *RunState) MarkRefused(statement string) {
	if r.Refused == nil {
		r.Refused = map[string]bool{}
	}

	r.Refused[statement] = true
}

// TextRetryCycles is how many cycles a failed text read waits before it is retried:
// a read cancelled at its time limit writes an ERROR into the server's log.
const TextRetryCycles = 15

// ForgetTextsNotIn forgets the acknowledged texts whose key is not in listed, a
// successful statement read's keys, so a key that returns has its text sent again.
func (r *RunState) ForgetTextsNotIn(listed []string) {
	keep := make(map[string]bool, len(listed))
	for _, key := range listed {
		keep[key] = true
	}

	maps.DeleteFunc(r.TextsAcknowledged, func(key string, _ bool) bool { return !keep[key] })
}

// AcknowledgeTexts records that the server has the texts of keys.
func (r *RunState) AcknowledgeTexts(keys []string) {
	if r.TextsAcknowledged == nil {
		r.TextsAcknowledged = map[string]bool{}
	}

	for _, key := range keys {
		r.TextsAcknowledged[key] = true
	}
}

// TextReadFailed delays the next text read by TextRetryCycles cycles after sample
// sampleID.
func (r *RunState) TextReadFailed(sampleID int) {
	r.TextRetrySampleID = sampleID + TextRetryCycles + 1
}

// TextReadDelayed reports whether sample sampleID falls within the delay after a
// failed text read.
func (r *RunState) TextReadDelayed(sampleID int) bool {
	return sampleID < r.TextRetrySampleID
}

// Cycle is what one cycle gets from the monitor: the connection, and what every block
// of the cycle says about its run.
type Cycle[Q, E any] struct {
	// Sample is what every block of the cycle says about its run: capture_id,
	// target_id, sample_id (Index), the scheduled start (At), and what the connection
	// read of itself.
	Sample SampleContext[E]

	// Querier is the held connection; zero when the cycle could not connect.
	Querier Q

	// Run is the state of the cycle's run; nil when the cycle could not connect.
	Run *RunState

	// ConnectErr is why the cycle could not connect; nil when it holds the connection.
	ConnectErr error

	// Report is the console message for ConnectErr, set only when the failure is new:
	// the first since a connection last opened, or not the same as the one before it.
	Report *ConnectReport

	// Failure explains ConnectErr, whether or not it is new; zero where the cycle
	// holds a connection.
	Failure ConnectFailure

	conn Closer

	// deadline is when the cycle stops starting reads of the database, and now the
	// clock it is checked against; a cycle without a clock has no deadline.
	deadline time.Time
	now      func() time.Time

	// cancelled is closed when the cycle is cancelled; nil for a cycle that cannot be.
	cancelled <-chan struct{}

	// connectedBefore is whether an earlier cycle of the monitor held a connection.
	connectedBefore bool
}

// Connected reports whether the cycle holds a connection.
func (c Cycle[Q, E]) Connected() bool { return c.ConnectErr == nil }

// ConnectedSinceStart reports whether this cycle or an earlier one has held a
// connection since the monitor started.
func (c Cycle[Q, E]) ConnectedSinceStart() bool { return c.Connected() || c.connectedBefore }

// Lost reports whether the cycle held a connection that the driver has since
// closed. A block that reads the connection without needing it checks this first.
func (c Cycle[Q, E]) Lost() bool { return c.Connected() && connectionLost(c.conn) }

// DeadlineExceeded reports whether the cycle has reached its deadline. No read of the
// database starts after it; one already running is not stopped. A block that does not
// need the connection but still runs a statement checks this before running it.
func (c Cycle[Q, E]) DeadlineExceeded() bool { return c.now != nil && !c.now().Before(c.deadline) }

// Cancelled reports whether the cycle has been cancelled. As after the deadline, no
// read of the database starts after it, and one already running is not stopped.
func (c Cycle[Q, E]) Cancelled() bool {
	select {
	case <-c.cancelled:
		return true
	default:
		return false
	}
}

// ConnectReport is what the console says about a refused connection.
type ConnectReport struct {
	ConnectFailure

	// Detail is the error as the console shows it, password removed.
	Detail string
}

// Message returns the console message. It says the failure is shown again only when
// it changes, since every cycle tries again.
func (r ConnectReport) Message(engine string) string {
	return r.Summary(engine) + " Each cycle tries again; this is shown again only if the error changes. Details: " +
		r.Detail
}

// CycleResult is how a cycle ended, as the sample's closing line says it.
type CycleResult struct {
	Status string

	// SamplesWritten is 1 when a read of the database succeeded in the cycle, 0 when
	// none did.
	SamplesWritten int

	// ConnectError and ConnectMessage are connect_error= and connect_message=.
	ConnectError   string
	ConnectMessage string

	// ConnectionError is connection_error=: the first error the lost connection met.
	// The statements after it fail with a driver error that names nothing.
	ConnectionError string

	// BlocksNotRead is blocks_not_read=: the reads the cycle did not make because the
	// connection was lost, the deadline reached or the cycle cancelled before them.
	BlocksNotRead []string
}

// Begin starts the cycle scheduled for at, with skipped cycles since the last one. A
// cycle with no connection held opens one, which starts a run; one that cannot connect
// is a run of its own, one sample long. Inside a run a skipped cycle uses up its
// sample_id. The connection's own facts are read again every cycle. dialed, unless
// nil, is called once the cycle holds its connection or has failed to open one, before
// those facts are read.
func (m *Monitor[Q, E]) Begin(ctx context.Context, at time.Time, skipped int, dialed func()) Cycle[Q, E] {
	if m.current != nil && connectionLost(m.current.conn) {
		m.closeRun()
	}

	var err error
	if m.current != nil {
		m.current.sampleID += 1 + max(skipped, 0)
	} else {
		err = m.open(ctx)
	}

	if dialed != nil {
		dialed()
	}

	if err != nil {
		return m.failedCycle(at, err)
	}

	sample := m.sampleContext(m.current.captureID, m.current.sampleID, at)
	sample.ConnectDuration = m.current.connectDuration

	if m.Engine.Identify != nil {
		sample = m.Engine.Identify(ctx, m.current.querier, sample)
	}

	return Cycle[Q, E]{Sample: sample, Querier: m.current.querier, Run: &m.current.state, conn: m.current.conn}
}

// End returns how the cycle ended. A connection the driver closed during the cycle
// ends the run, and the next cycle opens a new one. readSucceeded reports whether a
// read of the database succeeded.
func (m *Monitor[Q, E]) End(c Cycle[Q, E], readSucceeded bool) CycleResult {
	if c.ConnectErr != nil {
		return CycleResult{
			Status:         StatusConnectFailed,
			ConnectError:   m.Engine.ConnectErrorText(c.ConnectErr),
			ConnectMessage: m.connectMessage(c.ConnectErr),
		}
	}

	if connectionLost(c.conn) {
		result := CycleResult{Status: StatusConnectionLost}
		if readSucceeded {
			result.SamplesWritten = 1
		}

		if reporter, ok := c.conn.(lossReporter); ok {
			result.ConnectionError = m.errorText(reporter.LossError())
		}

		if m.current != nil && m.current.captureID == c.Sample.CaptureID {
			m.closeRun()
		}

		return result
	}

	if !readSucceeded {
		return CycleResult{Status: StatusPartial}
	}

	return CycleResult{Status: StatusComplete, SamplesWritten: 1}
}

// RunState returns the state of run captureID while that run lasts, and nil after
// it, so an upload answered after its run ended changes nothing.
func (m *Monitor[Q, E]) RunState(captureID string) *RunState {
	if m.current == nil || m.current.captureID != captureID {
		return nil
	}

	return &m.current.state
}

// Close ends the run, closing the held connection.
func (m *Monitor[Q, E]) Close() {
	if m.current != nil {
		m.closeRun()
	}
}

func (m *Monitor[Q, E]) open(ctx context.Context) error {
	connectCtx, cancel := context.WithTimeout(ctx, m.Engine.ConnectTimeout)
	defer cancel()

	querier, conn, err := m.Engine.Dial(connectCtx)
	if err != nil {
		return err
	}

	m.lastReported = nil
	m.connected = true
	m.current = &run[Q]{
		querier:         querier,
		conn:            conn,
		connectDuration: connectDuration(conn),
		captureID:       m.newCaptureID(),
		sampleID:        1,
		state:           RunState{TextsAcknowledged: map[string]bool{}},
	}

	return nil
}

// failedCycle returns a cycle that could not connect: a run of its own, one sample
// long.
func (m *Monitor[Q, E]) failedCycle(at time.Time, err error) Cycle[Q, E] {
	var failure ConnectFailure
	if m.DescribeConnectFailure != nil {
		failure = m.DescribeConnectFailure(err)
	}

	cycle := Cycle[Q, E]{
		Sample: m.sampleContext(m.newCaptureID(), 1, at), ConnectErr: err, Failure: failure, connectedBefore: m.connected,
	}

	if m.lastReported == nil || *m.lastReported != failure {
		m.lastReported = &failure
		cycle.Report = &ConnectReport{ConnectFailure: failure, Detail: m.Engine.ConnectDetailText(err)}
	}

	return cycle
}

// closeRun closes the held connection on a fresh context, so it is closed even when
// the cycle's context has ended.
func (m *Monitor[Q, E]) closeRun() {
	ctx, cancel := context.WithTimeout(context.Background(), m.Engine.ConnectTimeout)
	defer cancel()

	_ = m.current.conn.Close(ctx)
	m.current = nil
}

func (m *Monitor[Q, E]) sampleContext(captureID string, sampleID int, at time.Time) SampleContext[E] {
	return SampleContext[E]{
		At:        at,
		Index:     sampleID,
		Database:  m.Database,
		CaptureID: captureID,
		TargetID:  m.TargetID,
		Redact:    m.errorText,
		Clock:     m.statementClock(at),
	}
}

func (m *Monitor[Q, E]) newCaptureID() string {
	if m.NewCaptureID != nil {
		return m.NewCaptureID()
	}

	return uuid.NewString()
}

func (m *Monitor[Q, E]) statementClock(at time.Time) func() time.Time {
	if m.StatementClock != nil {
		return m.StatementClock(at)
	}

	return time.Now
}

func (m *Monitor[Q, E]) connectMessage(err error) string {
	if m.ConnectMessage == nil {
		return ""
	}

	return m.ConnectMessage(err)
}

func (m *Monitor[Q, E]) errorText(err error) string {
	if m.Engine.ErrorText == nil {
		return RedactError(err, "")
	}

	return m.Engine.ErrorText(err)
}
