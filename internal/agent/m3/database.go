package m3

import (
	"bytes"
	"context"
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

	// engine names the database's engine in console messages.
	engine string

	// fileName is the sample's file in the cycle's directory, and dataType dt= on
	// its upload.
	fileName string
	dataType string

	// hostCaptureHint returns the change that would let host data be sent, for an
	// agent_on_db_host_reason; empty where there is none.
	hostCaptureHint func(reason string) string

	// lastSameHost is the same-host answer the console last described.
	lastSameHost dbcore.SameHostAnswer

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
	d.fileName = postgres.M3FileName
	d.dataType = capture.PostgresM3DataType
	d.hostCaptureHint = postgres.HostCaptureHint

	sampler := capture.NewPostgresSampler(pg, interval, d.fullCaptureStartedAt)
	d.sampler = sampler
	d.setLastKnown = func(opts *ondemand.CaptureOptions) { opts.PostgresLastKnown = sampler.LastKnown() }

	return d
}

func newMySQLDatabase(my *config.MySQL, interval time.Duration) *database {
	d := newDatabase(my.ID, interval)
	d.engine = "MySQL"
	d.fileName = mysql.M3FileName
	d.dataType = capture.MySQLM3DataType
	d.hostCaptureHint = mysql.HostCaptureHint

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
			logger.Warn().Msgf("The %s cycle in flight did not send its sample within %s; it is abandoned.",
				d.engine, d.stopWait)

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
	d.describeSameHost(result)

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

	logger.Log("%s: target_id=%s status=%s agent_on_db_host=%s%s sent=%t",
		d.fileName, d.targetID, result.Status, result.SameHost.OnDBHost, reasonText(result.SameHost.Reason), ok)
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
	if result.Report != nil {
		logger.Error().Msg(result.Report.Message(d.engine))
	}

	switch result.Status {
	case dbcore.StatusConnectionLost:
		message := d.engine + " connection lost"
		if result.ConnectionError != "" {
			message += ": " + result.ConnectionError
		}

		logger.Warn().Msg(message + ". The next cycle opens a new connection.")

	case dbcore.StatusDeadlineExceeded:
		logger.Warn().Msgf("The %s cycle reached its deadline before these reads could start: %s. If this "+
			"repeats, the database is answering slowly, and a longer m3Frequency gives the reads more time.",
			d.engine, strings.Join(result.BlocksNotRead, ", "))
	}
}

// describeSameHost says whether host data is sent, and why not, when the answer
// differs from the last cycle's.
func (d *database) describeSameHost(result dbcore.SampleResult) {
	answer := result.SameHost
	if answer.OnDBHost == d.lastSameHost.OnDBHost && answer.By == d.lastSameHost.By &&
		answer.Reason == d.lastSameHost.Reason {
		return
	}

	d.lastSameHost = answer

	if result.DeclarationContradicted {
		logger.Warn().Msgf("agentOnDbHost is set, but this cycle measured that the database is on "+
			"another machine (%s); the measurement overrides the setting, so host data is not sent.", answer.Reason)
	}

	switch {
	case answer.By == dbcore.OnDBHostByConfigured:
		logger.Log("Sending host data each cycle: agentOnDbHost is set, and no check has yet measured " +
			"which machine runs the database.")

	case answer.By == dbcore.OnDBHostByCarried && result.OnDBHost():
		logger.Log("This cycle could not check which machine runs the database; host data is still sent, " +
			"since the last check found it is this one.")

	case answer.By == dbcore.OnDBHostByCarried:
		logger.Log("This cycle could not check which machine runs the database; host data is still not sent, "+
			"since the last check found it runs on another machine (reason=%s).", answer.Reason)

	case result.OnDBHost():
		logger.Log("Confirmed this machine runs the database (%s); sending host data each cycle.", answer.By)

	default:
		logger.Log("Host data is not sent: this cycle could not establish that this machine runs the "+
			"database (agent_on_db_host=%s, reason=%s).", answer.OnDBHost, answer.Reason)

		if hint := d.hostCaptureHint(answer.Reason); hint != "" {
			logger.Log("Host capture: %s", hint)
		}
	}
}

// reasonText is reason= in the cycle's console line; empty where there is no reason.
func reasonText(reason string) string {
	if reason == "" {
		return ""
	}

	return " reason=" + reason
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
