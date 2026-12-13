package capture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/capture/executils"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/config"
)

// PostgresMetadataFileName and the seventeen below must equal
// YCrashDataType.fromAgentFileName()'s agentFileName exactly, or a -onlyCapture
// bundle's artifact is dropped with no error at either end.
const PostgresMetadataFileName = "pg_metadata.txt"

// pgDTMetadata and the dt consts below are an exact-match contract with the
// receiver; drift drops the artifact silently.
const pgDTMetadata = "pgMeta"

const PostgresBloatFileName = "pg_bloat.txt"

const pgDTBloat = "pgBloat"

const PostgresHealthFileName = "pg_health.txt"

const pgDTHealth = "pgHealth"

const PostgresCapacityFileName = "pg_capacity.txt"

const pgDTCapacity = "pgCapacity"

const PostgresReplicationFileName = "pg_replication.txt"

const pgDTReplication = "pgReplication"

const PostgresSessionsFileName = "pg_sessions.txt"

const pgDTSessions = "pgSessions"

const PostgresSlowQueriesFileName = "pg_slow_queries.txt"

const pgDTSlowQueries = "pgSlowQueries"

const PostgresExplainFileName = "pg_explain.txt"

const pgDTExplain = "pgExplain"

const PostgresDeadlocksFileName = "pg_deadlocks.txt"

const pgDTDeadlocks = "pgDeadlocks"

const PostgresTimeoutsFileName = "pg_timeouts.txt"

const pgDTTimeouts = "pgTimeouts"

// The newest artifacts, from here down, upload under dt values the agent proposed,
// ahead of the receiver having them. A receiver that does not know a dt accepts
// the upload and throws the file away with no error at either end, so a reported
// success for these is not yet proof of arrival; the bundle carries the files
// regardless.
const PostgresIndexUsageFileName = "pg_index_usage.txt"

const pgDTIndexUsage = "pgIndexUsage"

const PostgresTablespacesFileName = "pg_tablespaces.txt"

const pgDTTablespaces = "pgTablespaces"

const PostgresCheckpointLogFileName = "pg_checkpoint_log.txt"

const pgDTCheckpointLog = "pgCheckpointLog"

const PostgresXIDAgeFileName = "pg_xid_age.txt"

const pgDTXIDAge = "pgXidAge"

const PostgresNonDefaultSettingsFileName = "pg_nondefault_settings.txt"

const pgDTNonDefaultSettings = "pgSettings"

const PostgresCatalogMapFileName = "pg_catalog_map.txt"

const pgDTCatalogMap = "pgCatalogMap"

const PostgresMemoryFileName = "pg_memory.txt"

const pgDTMemory = "pgMemory"

const PostgresErrorsFileName = "pg_errors.txt"

const pgDTErrors = "pgErrors"

// PostgresM3DataType is dt= on the upload of the M3 sample, postgres.M3FileName.
const PostgresM3DataType = "pgM3"

const PostgresLogHistoryFileName = "pg_log_history.txt"

const pgDTLogHistory = "pgLogHistory"

// pgSampledDataType returns "" for an artifact with no dt at all: an invented
// value would upload and drop silently, so the caller writes the artifact but
// skips the upload with an explicit reason instead. No shipped artifact takes
// that path today; it is the rule a future one lands under until its value
// exists.
func pgSampledDataType(artifact postgres.Artifact) string {
	switch artifact.Name {
	case "pg_metadata":
		return pgDTMetadata

	case "pg_bloat":
		return pgDTBloat

	case "pg_health":
		return pgDTHealth

	case "pg_capacity":
		return pgDTCapacity

	case "pg_replication":
		return pgDTReplication

	case "pg_sessions":
		return pgDTSessions

	case "pg_slow_queries":
		return pgDTSlowQueries

	case "pg_deadlocks":
		return pgDTDeadlocks

	case "pg_timeouts":
		return pgDTTimeouts

	case "pg_explain":
		return pgDTExplain

	case "pg_index_usage":
		return pgDTIndexUsage

	case "pg_tablespaces":
		return pgDTTablespaces

	case "pg_checkpoint_log":
		return pgDTCheckpointLog

	case "pg_xid_age":
		return pgDTXIDAge

	case "pg_nondefault_settings":
		return pgDTNonDefaultSettings

	case "pg_catalog_map":
		return pgDTCatalogMap

	case "pg_memory":
		return pgDTMemory

	case "pg_errors":
		return pgDTErrors

	case "pg_log_history":
		return pgDTLogHistory
	}

	return ""
}

// PostgresCapture runs every postgres artifact as one collector each, over one
// connection per speed. Target is a pointer so %v/%+v/%#v route through
// config.Postgres's String/GoString, which redact the password.
type PostgresCapture struct {
	Capture
	Target *config.Postgres

	// RunCtx ends the window early, like Kill but also before Run starts. nil never ends.
	RunCtx context.Context

	// LastKnown is what the M3 cycles that started the capture last read of the
	// database, used where the run cannot read it itself; zero otherwise.
	LastKnown postgres.LastKnown

	// Incident is when the server dated the incident a capture-db asked about; the
	// capture then writes the log from 15 minutes before it. Zero writes none.
	Incident time.Time

	// mu guards cancel, set by Run and read by Kill from another goroutine.
	mu     sync.Mutex
	cancel context.CancelFunc
}

// Run opens the window, writes every artifact, uploads each under its own dt, and
// runs the host collectors where the run established that this machine is the
// database's.
// Only a file-I/O failure returns a non-nil error: a refused connection is a
// successful capture of a failure, and WrapRun overwrites Result.Msg on error,
// which would bury the connect_error the artifacts exist to record.
func (p *PostgresCapture) Run(cctx CaptureContext) (Result, error) {
	if p.Target == nil {
		return Result{Msg: "skipped postgres capture window: no postgres block configured"}, nil
	}

	run := p.RunCtx
	if run == nil {
		run = context.Background()
	}

	ctx, cancel := context.WithCancel(run)
	defer cancel()

	p.setCancel(cancel)
	defer p.setCancel(nil)

	target := postgresTarget(p.Target)
	// The explain mode rides construction so it reaches the pre-connect target block,
	// which is written before dialling and survives a refused connection.
	metadata := postgres.NewMetadata(target, executils.SCRIPT_VERSION, time.Now(), p.explainMode())
	metadata.DeclareOnDBHost(p.Target.AgentOnDBHost)

	duration := p.captureDuration()

	// Three speeds derived from postgres.frequency, each a fixed property of the
	// file: session state at fast, cumulative counters at normal, whole-table
	// reads and settings at expensive.
	normal := p.frequency()
	fast := config.PostgresFastFrequency(normal)
	expensive := config.PostgresExpensiveFrequency(normal)

	// Written by the callback below and read once the window closes. Window.Run is
	// synchronous on this goroutine, so the two never overlap.
	var hostCollectors []hostCollector
	hostStarted := false

	// Set once the connections are dialled, before the host decision reads it.
	nothingListening := false

	// Host capture starts inside the window, once the same-host answer is known, so its
	// readings cover the same span as the database artifacts.
	metadata.AfterCollect(func(m postgres.Metadata) {
		hostStarted = true
		hostCollectors = p.startHostCapture(ctx, cctx, m, duration, nothingListening)
	})

	// Shared, not two collectors: Explain walks the read this one offers each sample,
	// and never re-runs the statement behind it.
	slowQueries := postgres.NewSlowQueries()
	slowQueries.Interval = normal

	explain := postgres.NewExplain(p.explainMode(), slowQueries)
	explain.Interval = normal

	// Kept for the run's summary line, which says what pg_errors.txt's missing headers would.
	errorsLog := postgres.NewErrors()

	window := &postgres.Window{
		Target:   target,
		Duration: duration,
		Dir:      cctx.Dir,

		// Logged once dialled, before a host capture a refused pg_metadata may start.
		AfterDial: func(results []postgres.ArtifactResult) {
			nothingListening = logConnectFailures("PostgreSQL", results, p.LastKnown.LogReadable(), func(err error) dbcore.ConnectFailure {
				return postgres.DescribeConnectFailure(err, target)
			}, func(err error) string {
				return postgres.ConnectDetailText(err, target)
			})
		},

		// Each artifact names its connection, the one for its speed, and the three
		// connections' timelines run at the same time. Within one, registration
		// order is sampling order on a shared tick, not a timing guarantee. Log
		// tails go first on the normal connection, so from_offset is set before
		// that connection's statements reach the log; then the cheap reads, then
		// the whole-table and whole-filesystem reads (capacity, slow queries; on
		// the expensive connection bloat, index usage, tablespaces), so a tick
		// that runs long is late with the expensive reading rather than the cheap
		// ones.
		//
		// The catalog map is read once, at t0, straight after pg_metadata on the
		// expensive connection and before the whole-table reads there.
		//
		// pg_explain goes last on the normal connection: on every tick it walks
		// slowQueries' read of that tick, and at t0 its log tail then opens past
		// that connection's first statements.
		Collectors: []postgres.Collector{
			postgres.NewDeadlocks(),
			postgres.NewTimeouts(),
			postgres.NewCheckpointLog(),
			errorsLog,
			postgres.Sessions{Interval: fast},
			postgres.Health{Interval: normal},
			postgres.XIDAge{Interval: normal},
			postgres.Replication{Interval: normal},
			postgres.NonDefaultSettings{Interval: expensive},
			postgres.Memory{Interval: normal},
			metadata,
			postgres.CatalogMap{},
			postgres.Capacity{Interval: normal},
			postgres.Bloat{Interval: expensive},
			postgres.IndexUsage{Interval: expensive},
			postgres.Tablespaces{Interval: expensive},
			slowQueries,
			explain,
		},
	}

	if !p.Incident.IsZero() {
		window.Collectors = postgres.WithLogHistory(window.Collectors, p.Incident)
	}

	postgres.SetLastKnown(window.Collectors, p.LastKnown)

	results := window.Run(ctx)

	collected := metadata.ResolveHostDecision()

	logState, sampled := errorsLog.Summary().LogState()
	logUnreadServerLog("PostgreSQL server log", p.logLacks(), collected.AgentOnDBHost, logState, sampled)

	// Host capture did not start in the window: the decision skips it, which is
	// logged here, after any refused connection, or the run stopped before deciding.
	if !hostStarted {
		hostCollectors = p.startHostCapture(ctx, cctx, collected, duration, nothingListening)
	}

	hostMessages, hostOK := waitForHostCapture(hostCollectors)

	notes := map[string]string{
		PostgresErrorsFileName:     errorsLog.Summary().String(),
		PostgresLogHistoryFileName: postgres.LogHistorySummary(window.Collectors).String(),
	}

	if mode := p.explainMode(); mode != postgres.ExplainModeLogged && mode != postgres.ExplainModeAll {
		notes[PostgresExplainFileName] = explainOffNote
	}

	result, err := p.uploadArtifacts(results, collected, notes)
	if err != nil {
		return result, err
	}

	return withHostCapture(result, hostMessages, hostOK), nil
}

// logLacks is what the capture lacks where the server log was not read.
func (p *PostgresCapture) logLacks() string {
	lacks := "This capture has none of the log's errors, deadlocks, lock timeouts or checkpoints"
	if !p.Incident.IsZero() {
		lacks += ", nor its entries from before the incident"
	}

	return lacks
}

// Kill overrides Capture.Kill, which returns nil when Cmd is nil and would
// otherwise ignore teardown and hold the run open.
func (p *PostgresCapture) Kill() error {
	p.mu.Lock()
	cancel := p.cancel
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	return nil
}

func (p *PostgresCapture) setCancel(cancel context.CancelFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.cancel = cancel
}

// unvalidatedCaptureDuration is the window for a block that never went through
// Validate, which refuses one without captureDuration: the application capture's
// nominal span.
const unvalidatedCaptureDuration = 120 * time.Second

// captureDuration returns the configured window.
func (p *PostgresCapture) captureDuration() time.Duration {
	if p.Target.CaptureDuration == nil {
		return unvalidatedCaptureDuration
	}

	return p.Target.CaptureDuration.Duration()
}

// frequency returns the configured cadence, defaulting a nil or zero value (a
// config block that never went through Validate).
func (p *PostgresCapture) frequency() time.Duration {
	if p.Target.Frequency == nil || p.Target.Frequency.Duration() <= 0 {
		return config.DefaultPostgresFrequency
	}

	return p.Target.Frequency.Duration()
}

// explainMode passes config's own value through: the postgres package does not import
// internal/config, and Validate has already rejected everything but the two spellings.
func (p *PostgresCapture) explainMode() string {
	if p.Target == nil {
		return ""
	}

	return p.Target.Explain
}

// explainOffNote tells a reader of the summary why pg_explain.txt holds no plans.
const explainOffNote = "explain is off, so it holds no plans (set explain: logged or explain: all in the db: block to capture them)"

// uploadArtifacts uploads each artifact and sums up how each fared; notes adds what a
// file's own summary cannot say, by file name.
func (p *PostgresCapture) uploadArtifacts(
	artifacts []postgres.ArtifactResult, collected postgres.Metadata, notes map[string]string,
) (Result, error) {
	defer func() {
		for _, artifact := range artifacts {
			if artifact.File != nil {
				artifact.File.Close()
			}
		}
	}()

	var (
		messages []string
		ioErr    error
		ok       = true
	)

	for _, artifact := range artifacts {
		// The one failure the artifact cannot record about itself.
		if artifact.IOErr != nil {
			ioErr = errors.Join(ioErr, artifact.IOErr)
			continue
		}

		summary := postgresArtifactSummary(artifact, collected)

		if note := notes[artifact.Artifact.FileName]; note != "" {
			summary += "; " + note
		}

		dt := pgSampledDataType(artifact.Artifact)
		if dt == "" {
			messages = append(messages, summary+"; not uploaded: the yCrash server has no name for this file yet")
			ok = false

			continue
		}

		// A file with no header lines is empty when nothing was read into it. The
		// upload helper skips an empty file as a failure; here it is not one.
		if artifact.Artifact.NoHeaders && fileEmpty(artifact.File) {
			messages = append(messages, summary+"; empty file, not uploaded")

			continue
		}

		msg, uploaded := PostData(p.Endpoint(), dt, artifact.File)
		if !uploaded {
			ok = false
		}

		messages = append(messages, summary+"; "+msg)
	}

	if ioErr != nil {
		return Result{}, fmt.Errorf("failed to capture postgres artifacts: %w", ioErr)
	}

	return Result{Msg: strings.Join(messages, " | "), Ok: ok}, nil
}

func fileEmpty(file *os.File) bool {
	info, err := file.Stat()

	return err == nil && info.Size() == 0
}

// postgresArtifactSummary gives pg_metadata.txt a reading rather than a sample
// count: its Once() schedule makes "1/1 samples" true and useless.
func postgresArtifactSummary(artifact postgres.ArtifactResult, collected postgres.Metadata) string {
	if artifact.Artifact.Name != "pg_metadata" {
		return postgresArtifactMessage(artifact)
	}

	// The window holds the only account of why: the collector never reached the server.
	if artifact.Status == postgres.StatusConnectFailed {
		collected.ConnectError = artifact.Err
	}

	return postgresResultMessage(collected)
}

// postgresArtifactMessage interpolates only values the window already redacted.
func postgresArtifactMessage(artifact postgres.ArtifactResult) string {
	summary := fmt.Sprintf("%s written (%d/%d samples)",
		artifact.Artifact.FileName, artifact.SamplesWritten, artifact.SamplesExpected)
	if artifact.SamplesSkipped > 0 {
		summary = fmt.Sprintf("%s written (%d/%d samples, %d skipped as overdue)",
			artifact.Artifact.FileName, artifact.SamplesWritten, artifact.SamplesExpected, artifact.SamplesSkipped)
	}

	switch artifact.Status {
	case postgres.StatusConnectFailed:
		return summary + "; the connection failed (see the error above)"

	case postgres.StatusCancelled:
		return summary + "; stopped early: the agent was stopped before the capture window ended"

	case postgres.StatusDeadlineExceeded:
		return summary + "; cut off at the end of the capture window: a read was still running past it"

	case postgres.StatusPartial:
		// Skipped ticks alone make a file partial with no error to report.
		if artifact.Err == "" {
			return summary
		}

		return summary + "; last sample error: " + artifact.Err

	case postgres.StatusConnectionLost:
		return summary + "; connection lost: " + artifact.Err
	}

	return summary
}

// postgresTarget keeps the capture package free of a config import.
func postgresTarget(pg *config.Postgres) postgres.Target {
	return postgres.Target{
		ID:       pg.ID,
		Host:     pg.Host,
		Port:     pg.Port,
		Database: pg.Database,
		Username: pg.Username,
		Password: pg.Password,
		TLS:      postgresTLS(pg),
	}
}

// postgresTLS is the tls: block as the connection uses it; Validate has filled
// in its defaults.
func postgresTLS(pg *config.Postgres) postgres.TLS {
	settings := postgres.TLS{
		Disabled: !pg.TLSEnabled(),
		Verify:   pg.TLSVerified(),
	}

	if pg.TLS != nil {
		settings.CAFile = pg.TLS.CAFile
		settings.ServerName = pg.TLS.ServerName
	}

	return settings
}

// postgresResultMessage interpolates only values already stripped of the password.
func postgresResultMessage(metadata postgres.Metadata) string {
	if metadata.ConnectError != "" {
		return PostgresMetadataFileName + " written; the connection failed (see the error above)"
	}

	// The two together: log_access is a permission, agent_on_db_host a location, and
	// a run can have either without the other.
	parts := []string{fmt.Sprintf("%s written (log_access=%s, agent_on_db_host=%s)",
		PostgresMetadataFileName, metadata.LogAccess, metadata.AgentOnDBHost)}

	// Named neutrally, not as denials: a statement timeout reaches here identically.
	for _, probe := range []struct{ name, err string }{
		{"server facts query failed", metadata.QueryError},
		{"pg_current_logfile failed", metadata.CurrentLogfileError},
		{"pg_stat_replication probe failed", metadata.ReplicationProbeError},
	} {
		if probe.err != "" {
			parts = append(parts, fmt.Sprintf("%s: %s", probe.name, probe.err))
		}
	}

	// In place of the refusal the call would have been: the reason the route found nothing.
	if metadata.CurrentLogfileSkipped {
		parts = append(parts, "pg_current_logfile not called: this role may not execute it")
	}

	return strings.Join(parts, "; ")
}
