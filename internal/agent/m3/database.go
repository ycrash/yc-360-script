package m3

import (
	"bytes"
	"context"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"yc-agent/internal/capture"
	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/config"
	"yc-agent/internal/logger"
)

// databaseSampler writes a database's M3 sample each cycle and passes on how its
// upload was answered. Each engine's dbcore.Sampler is one.
type databaseSampler interface {
	Sample(ctx context.Context, at time.Time, skipped int, w io.Writer) (dbcore.SampleResult, error)
	Uploaded(result dbcore.SampleResult, ok bool)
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
}

func newPostgresDatabase(pg *config.Postgres, interval time.Duration) *database {
	return &database{
		sampler:         capture.NewPostgresSampler(pg, interval),
		targetID:        pg.ID,
		engine:          "PostgreSQL",
		fileName:        postgres.M3FileName,
		dataType:        capture.PostgresM3DataType,
		hostCaptureHint: postgres.HostCaptureHint,
	}
}

// sample takes the cycle's sample, scheduled for at with skipped cycles since the one
// before, writes it into dir and uploads it to endpoint. It reports whether this
// machine is the database's host, which decides whether the cycle sends host data.
func (d *database) sample(dir, endpoint string, at time.Time, skipped int) bool {
	var file bytes.Buffer

	result, err := d.sampler.Sample(context.Background(), at, skipped, &file)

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
	logger.Log(
		`%s DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, strings.ToUpper(d.engine), ok, msg)

	return result.OnDBHost()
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
