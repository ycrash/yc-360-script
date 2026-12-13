package m3

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"yc-agent/internal/agent/ondemand"
	"yc-agent/internal/capture"
	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/capture/mysql"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/config"
	"yc-agent/internal/logger"
)

// databaseSampler writes a database's M3 sample each cycle, passes on how its upload
// was answered, and closes the connection it holds. Each engine's dbcore.Sampler is
// one.
type databaseSampler interface {
	Sample(ctx context.Context, at time.Time, skipped int, w io.Writer,
		onSameHostAnswer func(dbcore.SameHostAnswer)) (dbcore.SampleResult, error)
	Uploaded(result dbcore.SampleResult, ok bool)
	Close()
}

// database is the database an M3 installation monitors: its sampler, which holds the
// connection from one cycle to the next, and how its sample is named and uploaded.
type database struct {
	sampler databaseSampler

	// targetID is the configured id: target_id= on the sample's upload and on m3-fin.
	targetID string

	// engine names the database's engine in console messages, and logName its log.
	engine  string
	logName string

	// fileName is the sample's file in the cycle's directory, and dataType dt= on
	// its upload.
	fileName string
	dataType string

	// hostReasons returns an agent_on_db_host_reason in words, with the step that
	// would let host data be sent where there is one.
	hostReasons func(reason string) dbcore.HostReason

	// lastSameHost is the same-host answer the console last described, and
	// lastMeasured the last of them not carried from an earlier cycle; lastDown is
	// whether the cycle that answer came from could not connect because nothing
	// accepts connections.
	lastSameHost dbcore.SameHostAnswer
	lastMeasured dbcore.SameHostAnswer
	lastDown     bool

	// lastLog is what the console last said of the server log; nil before the first
	// cycle that said anything.
	lastLog *logLineKey

	// failedCycles counts the cycles in a row whose connection was refused, the
	// first of them scheduled at failingSince; connectedBefore reports whether a
	// cycle has connected in this process.
	failedCycles    int
	failingSince    time.Time
	connectedBefore bool

	// stopping ends when monitoring stops, and cancels the cycle in flight; cancel
	// ends it.
	stopping context.Context
	cancel   context.CancelFunc

	// stopWait is the longest shutdown waits for the cycle in flight: the cycle's
	// deadline margin, kept for a read already running to end and for the upload.
	stopWait time.Duration

	// cycleMu orders shutdown against a cycle's start, and guards inFlight, which is
	// closed once shutdown need not wait for the cycle in flight; nil while none is.
	cycleMu  sync.Mutex
	inFlight chan struct{}

	// fullCaptureMu guards fullCaptureStarted: when the full capture running
	// concurrently with the cycles started, zero while none runs.
	fullCaptureMu      sync.Mutex
	fullCaptureStarted time.Time

	// setLastKnown copies what the cycles last read of the database into a full capture's
	// options; nil copies nothing. Called between cycles.
	setLastKnown func(opts *ondemand.CaptureOptions)
}

// newDatabase returns a database for targetID sampled every interval, with the context
// and the wait its stop uses; the caller sets the engine's fields.
func newDatabase(targetID string, interval time.Duration) *database {
	stopping, cancel := context.WithCancel(context.Background())

	return &database{
		targetID: targetID,
		stopping: stopping,
		cancel:   cancel,
		stopWait: dbcore.DeadlineMargin(interval),
	}
}

func newPostgresDatabase(pg *config.Postgres, interval time.Duration) *database {
	d := newDatabase(pg.ID, interval)
	d.engine = "PostgreSQL"
	d.logName = "PostgreSQL server log"
	d.fileName = postgres.M3FileName
	d.dataType = capture.PostgresM3DataType
	d.hostReasons = postgres.HostReasonWords

	sampler := capture.NewPostgresSampler(pg, interval, d.fullCaptureStartedAt)
	d.sampler = sampler
	d.setLastKnown = func(opts *ondemand.CaptureOptions) { opts.PostgresLastKnown = sampler.LastKnown() }

	return d
}

func newMySQLDatabase(my *config.MySQL, interval time.Duration) *database {
	d := newDatabase(my.ID, interval)
	d.engine = "MySQL"
	d.logName = "MySQL error log"
	d.fileName = mysql.M3FileName
	d.dataType = capture.MySQLM3DataType
	d.hostReasons = mysql.HostReasonWords

	sampler := capture.NewMySQLSampler(my, interval, d.fullCaptureStartedAt)
	d.sampler = sampler
	d.setLastKnown = func(opts *ondemand.CaptureOptions) { opts.MySQLLastKnown = sampler.LastKnown() }

	return d
}

// stopped reports whether monitoring has stopped.
func (d *database) stopped() bool { return d.stopping.Err() != nil }

// shutdown stops monitoring. A cycle in flight starts no further read of the database,
// sends its sample as it stands and nothing after it; shutdown waits for that cycle
// at most stopWait, and closes the held connection once it has ended. A cycle whose
// sample was sent before the stop is not waited for.
func (d *database) shutdown() {
	d.cycleMu.Lock()
	d.cancel()
	inFlight := d.inFlight
	d.cycleMu.Unlock()

	if inFlight != nil {
		logger.Log("Waiting up to %s for the %s cycle in flight to send its sample.", d.stopWait, d.engine)

		select {
		case <-inFlight:
		case <-time.After(d.stopWait):
			logger.Warn().Msgf("The %s cycle in flight did not finish within %s of the stop. The agent exits "+
				"without waiting longer, so that cycle's sample may not reach the yCrash server.", d.engine, d.stopWait)

			return
		}
	}

	d.sampler.Close()
}

// startCycle records a cycle in flight, which shutdown waits for, unless monitoring
// has stopped: a cycle does not start after the stop.
func (d *database) startCycle() bool {
	d.cycleMu.Lock()
	defer d.cycleMu.Unlock()

	if d.stopped() {
		return false
	}

	d.inFlight = make(chan struct{})

	return true
}

// sampleSent ends shutdown's wait for the cycle in flight once its sample has been
// sent, unless monitoring stopped first: that cycle sends nothing more, and shutdown
// waits for it to end, its directory removed.
func (d *database) sampleSent() {
	d.cycleMu.Lock()
	defer d.cycleMu.Unlock()

	if !d.stopped() {
		d.clearInFlight()
	}
}

// endCycle ends shutdown's wait for the cycle in flight, if it has not ended yet.
func (d *database) endCycle() {
	d.cycleMu.Lock()
	defer d.cycleMu.Unlock()

	d.clearInFlight()
}

// clearInFlight records that no cycle is in flight. The caller holds cycleMu.
func (d *database) clearInFlight() {
	if d.inFlight != nil {
		close(d.inFlight)
		d.inFlight = nil
	}
}

// sample takes the cycle's sample, scheduled for at with skipped cycles since the one
// before, writes it into dir and uploads it to endpoint. onDBHost, unless nil, is
// called as soon as the sample has found that this machine is the database's host,
// so that the cycle's host data is collected concurrently with the reads; not once
// monitoring has stopped. Once monitoring has stopped it takes no sample; when it
// stops during the sample, the sample closes cancelled and is still uploaded.
func (d *database) sample(dir, endpoint string, at time.Time, skipped int, onDBHost func()) {
	if d.stopped() {
		return
	}
	defer d.sampleSent()

	var file bytes.Buffer

	result, err := d.sampler.Sample(d.stopping, at, skipped, &file, func(answer dbcore.SameHostAnswer) {
		if answer.OnDBHost == dbcore.OnDBHostYes && onDBHost != nil && !d.stopped() {
			onDBHost()
		}
	})

	d.describeIncompleteCycle(result)
	d.describeReconnect(result, at)
	d.describeSameHost(result)
	d.describeLog(result)

	var (
		msg string
		ok  bool
	)

	if err == nil {
		msg, ok, err = d.upload(dir, endpoint, file.Bytes())
	}

	if err != nil {
		msg = err.Error()
		logger.Warn().Msgf("The %s sample was not sent, because it could not be written: %v", d.engine, err)
	}

	d.sampler.Uploaded(result, ok)

	logger.Log("%s", d.cycleLine(result, ok))
	logTransmission(strings.ToUpper(d.engine)+" DATA", ok, msg)
}

// upload writes the sample to its file in dir and posts the file under the sample's
// dt= and target_id=. An error means the file could not be written, and nothing was sent.
func (d *database) upload(dir, endpoint string, sample []byte) (msg string, ok bool, err error) {
	file, err := os.Create(filepath.Join(dir, d.fileName))
	if err != nil {
		return "", false, err
	}
	defer file.Close()

	if _, err = file.Write(sample); err != nil {
		return "", false, err
	}

	msg, ok = capture.PostCustomData(endpoint, "dt="+d.dataType+"&target_id="+url.QueryEscape(d.targetID), file)

	return msg, ok, nil
}

// describeIncompleteCycle reports what kept a cycle from reading the database: a
// refused connection, which the sampler passes on only when it is new, every lost one,
// with the error it was lost on, and every cycle whose deadline kept a read from
// starting.
func (d *database) describeIncompleteCycle(result dbcore.SampleResult) {
	// A dial ended by the stop is not a failure, and nothing is tried again.
	stoppedDial := result.Report != nil && result.Report.Stopped && d.stopped()
	if result.Report != nil && !stoppedDial {
		logger.Error().Msg(result.Report.Message(d.engine))
	}

	switch result.Status {
	case dbcore.StatusConnectionLost:
		message := d.engine + " connection lost"
		if result.ConnectionError != "" {
			message += ": " + consoleConnectionError(result.ConnectionError)
		}

		// Once monitoring has stopped there is no next cycle.
		if d.stopped() {
			logger.Warn().Msg(message + ".")
		} else {
			logger.Warn().Msg(message + ". The next cycle opens a new connection.")
		}

	case dbcore.StatusDeadlineExceeded:
		logger.Warn().Msgf("The %s cycle reached its deadline before these reads could start, so the sample "+
			"was sent without them: %s. If this repeats, the database is answering slowly, and a longer "+
			"m3Frequency gives the reads more time.", d.engine, strings.Join(result.BlocksNotRead, ", "))
	}
}

// describeReconnect says, on the first cycle that connects after cycles whose
// connection was refused, how many were refused and since when. The cycle scheduled
// at is the one described.
func (d *database) describeReconnect(result dbcore.SampleResult, at time.Time) {
	switch result.Status {
	case dbcore.StatusConnectFailed:
		if d.failedCycles == 0 {
			d.failingSince = at
		}

		d.failedCycles++

		return

	case dbcore.StatusCancelled:
		return
	}

	if d.failedCycles > 0 {
		cycles := "1 failed cycle"
		if d.failedCycles > 1 {
			cycles = fmt.Sprintf("%d failed cycles", d.failedCycles)
		}

		since := clockTime(d.failingSince, at)

		if d.connectedBefore {
			logger.Log("%s connection restored after %s (unreachable since %s).", d.engine, cycles, since)
		} else {
			logger.Log("Connected to %s after %s (unreachable since %s).", d.engine, cycles, since)
		}
	}

	d.failedCycles = 0
	d.connectedBefore = true
}

// clockTime writes t as a time of day, with its date where it is not now's.
func clockTime(t, now time.Time) string {
	t, now = t.Local(), now.Local()

	if y, m, day := t.Date(); now.Year() != y || now.Month() != m || now.Day() != day {
		return t.Format("2006-01-02 15:04:05")
	}

	return t.Format("15:04:05")
}

// describeSameHost says whether host data is sent, and why not, when the answer
// differs from the last cycle's. A measured answer that is the one measured before
// cycles that carried it, as after an outage, is not said again.
func (d *database) describeSameHost(result dbcore.SampleResult) {
	answer := result.SameHost
	down := result.Failure.NothingListening

	if sameAnswer(answer, d.lastSameHost) && down == d.lastDown {
		return
	}

	carriedBefore := d.lastSameHost.By == dbcore.OnDBHostByCarried
	d.lastSameHost, d.lastDown = answer, down

	if answer.By != dbcore.OnDBHostByCarried {
		if carriedBefore && sameAnswer(answer, d.lastMeasured) {
			return
		}

		d.lastMeasured = answer
	}

	wording := dbcore.HostWording{
		Data:          "host data (top, df)",
		Sent:          "sent each cycle",
		NotSent:       "not sent",
		CouldNotCheck: "This cycle could not check which machine runs the database.",
		LastFound:     "The last check found",
	}

	line, warn, ok := wording.HostLine(answer, result.DeclarationContradicted, down, d.hostReasons)

	switch {
	case !ok:
	case warn:
		logger.Warn().Msg(line)
	default:
		logger.Log("%s", line)
	}
}

// sameAnswer reports whether a and b say the same: the answer, how it was reached and why.
func sameAnswer(a, b dbcore.SameHostAnswer) bool {
	return a.OnDBHost == b.OnDBHost && a.By == b.By && a.Reason == b.Reason
}

// describeLog says, on the first cycle that does not read the server log and whenever
// that changes, why and what would let it be read; a cycle whose connection failed is
// passed over, since its error says why.
func (d *database) describeLog(result dbcore.SampleResult) {
	state := result.Log
	if state == nil {
		return
	}

	if !state.Read {
		switch result.Status {
		case dbcore.StatusConnectFailed, dbcore.StatusConnectionLost, dbcore.StatusCancelled:
			return
		}
	}

	key := newLogLineKey(*state, result.SameHost.OnDBHost)
	if d.lastLog != nil && key == *d.lastLog {
		return
	}

	first := d.lastLog == nil
	d.lastLog = &key

	// A log read from the first cycle on needs no line.
	if state.Read && first {
		return
	}

	line, warn := d.logLine(*state, result.SameHost.OnDBHost)
	if warn {
		logger.Warn().Msg(line)
	} else {
		logger.Log("%s", line)
	}
}

// logLineKey is what a cycle's line about the server log says, apart from the file it
// names, which a rotation changes.
type logLineKey struct {
	read, notOnDBHost bool
	why               string
}

// newLogLineKey returns what the line for state says, where onDBHost is the cycle's
// same-host answer.
func newLogLineKey(state dbcore.LogState, onDBHost string) logLineKey {
	why := state.Why
	if state.Path != "" {
		why = strings.ReplaceAll(why, state.Path, "")
	}

	return logLineKey{read: state.Read, notOnDBHost: !state.Read && onDBHost == dbcore.OnDBHostNo, why: why}
}

// logLine is the console line for what a cycle found of the server log, and whether it
// is a warning. onDBHost is the cycle's same-host answer.
func (d *database) logLine(state dbcore.LogState, onDBHost string) (line string, warn bool) {
	switch {
	case state.Read:
		return fmt.Sprintf("The %s at %s is read; the samples carry its errors from this cycle on.",
			d.logName, state.Path), false

	case onDBHost == dbcore.OnDBHostNo:
		return fmt.Sprintf("The %s is not read, since the agent does not run on the database's machine. "+
			"The samples carry none of its errors.", d.logName), false
	}

	line = fmt.Sprintf("The %s is not read: %s. The samples carry none of its errors.", d.logName, state.Why)
	if state.Fix != "" {
		line += " " + state.Fix
	}

	return line, true
}

// cycleLine is the console line for how a cycle's sample went and whether it was
// sent, in words, with the file's own keys after it.
func (d *database) cycleLine(result dbcore.SampleResult, sent bool) string {
	var held string

	switch result.Status {
	case dbcore.StatusComplete:
		held = d.engine + " was read"

	case dbcore.StatusPartial:
		held = "the connection opened, but every read of " + d.engine + " failed"

	case dbcore.StatusConnectFailed:
		held = "no database data, since the agent could not connect to " + d.engine + " (the connection error above says why)"
		if result.Failure.Stopped {
			held = "no database data, since monitoring was stopped before the connection to " + d.engine + " opened"
		}

	case dbcore.StatusConnectionLost:
		held = "the connection to " + d.engine + " was lost during the cycle, so the reads after it are missing"

	case dbcore.StatusDeadlineExceeded:
		held = "the cycle's deadline passed before some reads could start, so they are missing"

	case dbcore.StatusCancelled:
		held = "monitoring was stopped during the cycle, so the reads after the stop are missing"

	default:
		held = "status " + result.Status
	}

	keys := fmt.Sprintf("(status=%s sent=%t agent_on_db_host=%s", result.Status, sent, result.SameHost.OnDBHost)
	if reason := result.SameHost.Reason; reason != "" {
		keys += " reason=" + reason
	}

	if sent {
		return fmt.Sprintf("%s: sample sent; %s. %s)", d.targetID, held, keys)
	}

	return fmt.Sprintf("%s: sample not sent, since its upload failed; %s. %s)", d.targetID, held, keys)
}

// consoleConnectionError words a driver's error for the console. The sample file
// keeps the driver's text.
func consoleConnectionError(text string) string {
	text = strings.ReplaceAll(text, "invalid connection: unexpected EOF", "the server closed the connection")

	return strings.ReplaceAll(text, "unexpected EOF", "the server closed the connection")
}

// hostCaptures are a database cycle's host data, top and df, started once its sample
// has found that this machine is the database's host. A nil channel was not started.
type hostCaptures struct {
	top, disk chan capture.Result
}

// startHostCaptures starts top and df, each writing into cctx.Dir and uploading to
// endpoint. Replaced in tests.
var startHostCaptures = func(cctx capture.CaptureContext, endpoint string) hostCaptures {
	logger.Log("Starting collection of top and disk data, concurrently with the database's sample...")

	return hostCaptures{
		top:  capture.GoCapture(endpoint, capture.WrapRun(cctx, &capture.Top4M3{})),
		disk: capture.GoCapture(endpoint, capture.WrapRun(cctx, &capture.Disk{})),
	}
}

// started reports whether top and df were started.
func (h hostCaptures) started() bool { return h.top != nil }

// wait waits for the captures started, and logs how each upload was answered.
func (h hostCaptures) wait() {
	if h.top != nil {
		result := <-h.top
		logTransmission("TOP DATA", result.Ok, result.Msg)
	}

	if h.disk != nil {
		result := <-h.disk
		logTransmission("DISK USAGE DATA", result.Ok, result.Msg)
	}
}

// logTransmission logs how an upload was answered.
func logTransmission(title string, ok bool, msg string) {
	logger.Log(
		`%s
Is transmission completed: %t
Resp: %s

--------------------------------
`, title, ok, msg)
}
