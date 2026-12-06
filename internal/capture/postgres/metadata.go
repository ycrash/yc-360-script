package postgres

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Log access, detected rather than configured: whether this process can open the file
// the server named. It is a permission, never a location. A hardened
// database host reports none; a shared log mount reports direct from another machine.
// LogAccessUnknown means the test could not run, and is treated as LogAccessNone.
const (
	LogAccessDirect  = "direct"
	LogAccessNone    = "none"
	LogAccessUnknown = "unknown"
)

// Querier is the seam that makes every statement testable without a server.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// RowQuerier is Querier widened to row sets.
type RowQuerier interface {
	Querier
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Metadata is written to pg_metadata.txt one field per row in declaration order.
// Empty string means not read; a missing key (vs. empty) means an old agent, or a run whose
// connection failed - the two are distinguishable by connect_error, since the server block is
// written only after a successful dial.
// No password field.
type Metadata struct {
	// AgentTS and YC360Version are supplied, not read, so golden tests are deterministic.
	AgentTS      time.Time
	YC360Version string

	// TargetID is the target's name, the target_id= on every other file's sample blocks.
	TargetID       string
	TargetHost     string
	TargetPort     int
	TargetDatabase string
	TargetUsername string
	TargetSSLMode  string

	// The tls: settings the connection uses. TargetTLSCAFile is "system" when the
	// certificate is verified against the system's trust store, and empty when it
	// is not verified.
	TargetTLSEnabled    string
	TargetTLSVerify     string
	TargetTLSCAFile     string
	TargetTLSServerName string

	// ExplainMode and ExplainLiterals are policy, not readings; they live in the target
	// block so they survive a refused connection.
	ExplainMode     string
	ExplainLiterals string

	// ConnectError is set by the caller. Non-empty means the file stops here.
	LogAccess       string
	LogAccessReason string
	ConnectError    string

	CurrentDatabase string
	CurrentUser     string
	BackendPID      string
	InetServerAddr  string
	InetServerPort  string

	// The server's view of this connection's near end: inputs to the same-host
	// check, compared against the backend's process title. Not artifact rows.
	InetClientAddr      string
	InetClientPort      string
	IsInRecovery        string
	PostmasterStartTime string

	// UptimeSeconds is now() less postmaster_start_time, in whole seconds, on the
	// server's clock.
	UptimeSeconds string

	StatsReset       string
	Version          string
	ServerVersionNum string

	// Unavailable settings (no permission, or not in this version) are empty and named in
	// SettingsUnavailable.
	MaxConnections          string
	LoggingCollector        string
	LogDestination          string
	LogCheckpoints          string
	LogDirectory            string
	LogFilename             string
	LogLinePrefix           string
	LogRotationAge          string
	LogRotationSize         string
	LogTimezone             string
	LcMessages              string
	LogMinMessages          string
	LogErrorVerbosity       string
	LogMinErrorStatement    string
	LogFileMode             string
	LogMinDurationStatement string
	LogParameterMaxLength   string
	TrackActivityQuerySize  string

	// Effective values behind pg_slow_queries.txt's zeros. PgStatStatementsMax is postmaster-scoped
	// (cluster truth); the other four can be session-overridden, and empty when not preloaded.
	TrackIOTiming                 string
	PgStatStatementsMax           string
	PgStatStatementsTrack         string
	PgStatStatementsTrackPlanning string
	PgStatStatementsTrackUtility  string

	// auto_explain's GUCs, empty when the module is not loaded in this session. They say
	// what pg_explain.txt's LOGGED mode could have found; a per-session LOAD is invisible
	// here.
	AutoExplainLogMinDuration string
	AutoExplainLogVerbose     string
	AutoExplainLogAnalyze     string
	AutoExplainLogFormat      string
	AutoExplainSampleRate     string

	UpdateProcessTitle     string
	SharedPreloadLibraries string
	SettingsUnavailable    string

	// Evidence behind LogAccess. DataDirectory comes from the settings catalogue, so a denied
	// pg_current_logfile() still leaves a relative logfile resolvable. The readable/error pair
	// folded into LogAccess/LogAccessReason; CurrentLogfileError survives as a struct
	// field only, for the agent log line — it is no longer an artifact row.
	DataDirectory          string
	CurrentLogfile         string
	CurrentLogfileResolved string
	CurrentLogfileError    string

	// Whether this role may not execute pg_current_logfile() and pg_current_logfile(text),
	// read with the server facts so log resolution skips a call the server would refuse.
	// CurrentLogfileSkipped says it did, for the agent log line in the refusal's place.
	// None is an artifact row: log_access and its reason carry the outcome.
	CurrentLogfileDenied       bool
	CurrentLogfileFormatDenied bool
	CurrentLogfileSkipped      bool

	// Shared with pg_deadlocks.txt/pg_timeouts.txt: all three run the same log resolution, so they
	// can disagree about a moment (rotation, reload) but never about the method.
	LogResolvedBy string
	LogFormats    string

	// Is the agent on the database's machine? Measured every run, never guessed from
	// the target host. Reason is mandatory whenever the verdict is not yes.
	AgentOnDBHost         string
	AgentOnDBHostBy       string
	AgentOnDBHostEvidence string
	AgentOnDBHostReason   string

	// DeclarationContradicted: agentOnDbHost said yes, the probe measured no. Logged,
	// not written - the rows above already carry the verdict and the reason.
	DeclarationContradicted bool

	// HostArtifacts says whether host files were captured or skipped, so a bundle
	// with none of them says why. Follows AgentOnDBHost.
	HostArtifacts string

	HasPgMonitorRole string

	// Probed with 'usage' not 'member': matches PG15-18's privilege-inheritance gate
	// (has_privs_of_role); under-claims safely on PG14. HasPgMonitorRole uses 'member'.
	HasPgReadAllStats string

	HasPgStatStatements     string
	PgStatStatementsVersion string
	HasPgStatCheckpointer   string
	HasSessionFatalStats    string
	ComputeQueryID          string

	// HasGenericPlan says whether EXPLAIN (GENERIC_PLAN) exists, which is PostgreSQL
	// 16. A server fact the row keeps reporting; nothing branches on it any more, since
	// the generic tier is a prepared statement on every version.
	HasGenericPlan string

	ReplicationConfigured string
	ReplicationProbeError string

	QueryError           string
	ServerNow            string
	ServerClockTimestamp string

	// AgentTSAtClockRead is the agent's clock as the server's was read, so the
	// difference is skew between machines, not time the run spent getting there.
	AgentTSAtClockRead time.Time

	// ClockReadRTTMS is that query's round trip - the error bar on the skew above.
	ClockReadRTTMS string

	// ConnectMS is the dial: TCP, TLS and authentication. What people reach for
	// ping.out expecting. Empty when the connection never happened.
	ConnectMS string

	// Tablespaces are the ones with storage outside the data directory, written
	// as their own block (spcname, location) so the server can set
	// pg_tablespaces.txt's sizes against the mounts df.out measures. Not rows of
	// the server block: one key per tablespace would make a name load-bearing.
	// TablespaceError is that read's failure, carried on the block's header.
	Tablespaces     []Tablespace
	TablespaceError string
}

// MetadataCollector writes the target block before connecting and the server block from the one
// sample Once() gives it. Held by pointer; Collected() is safe because Window.Run is synchronous.
type MetadataCollector struct {
	target       Target
	yc360Version string
	agentNow     time.Time

	// collect is a test seam; nil in production, since mode detection can't be faked through a Querier.
	collect func(ctx context.Context, q RowQuerier, t Target, agentNow time.Time) Metadata

	declaredOnDBHost bool
	lastKnown        LastKnown
	afterCollect     func(Metadata)

	collected Metadata
}

// DeclareOnDBHost records postgres.agentOnDbHost. It only raises an unknown to
// yes; a measured verdict stands.
func (m *MetadataCollector) DeclareOnDBHost(declared bool) { m.declaredOnDBHost = declared }

// SetLastKnown records what the M3 cycles last read: the same-host answer, used where
// this run's check reaches none, and the log, written where the connection was refused.
func (m *MetadataCollector) SetLastKnown(k LastKnown) { m.lastKnown = k }

// AfterCollect runs once host_artifacts is decided inside the window: after the server
// block, or after a refused dial where host data is captured. It must return promptly.
func (m *MetadataCollector) AfterCollect(fn func(Metadata)) { m.afterCollect = fn }

// NewMetadata seeds the collector's pre-connection state, which Collected() returns if the
// connection never happens. explainMode is config's own value; "" means the key was
// omitted, which the bundle records as off.
func NewMetadata(t Target, yc360Version string, agentNow time.Time, explainMode string) *MetadataCollector {
	m := &MetadataCollector{
		target:       t,
		yc360Version: yc360Version,
		agentNow:     agentNow,
	}

	m.collected = withTarget(Metadata{
		AgentTS:            agentNow,
		AgentTSAtClockRead: agentNow,
		YC360Version:       yc360Version,

		ExplainMode: explainModeText(explainMode),

		// Stated rather than assumed: plans and query text carry the customer's literals.
		ExplainLiterals: explainLiteralsRedacted,

		// Unknown until collectLogLocation says otherwise; true for a run whose connection was refused.
		LogAccess:       LogAccessUnknown,
		LogAccessReason: reasonSettingsUnread,

		// Kept by a run whose connection was refused: no backend to look for, so no
		// answer and no host capture - unless the operator declared it.
		AgentOnDBHost:       OnDBHostUnknown,
		AgentOnDBHostReason: hostReasonNoConnection,
		HostArtifacts:       HostArtifactsSkipped,
	}, t)

	return m
}

// withTarget returns m with the configured target's fields set from t.
func withTarget(m Metadata, t Target) Metadata {
	m.TargetID = t.id()
	m.TargetHost = t.Host
	m.TargetPort = t.Port
	m.TargetDatabase = t.Database
	m.TargetUsername = t.Username
	m.TargetSSLMode = t.TLS.SSLMode()

	m.TargetTLSEnabled = strconv.FormatBool(!t.TLS.Disabled)
	m.TargetTLSVerify = strconv.FormatBool(t.TLS.SSLMode() == "verify-full")
	m.TargetTLSCAFile = t.TLS.caFileText()
	m.TargetTLSServerName = t.TLS.ServerName

	return m
}

// String and GoString redact the password; Target's own String/GoString can't, since fmt only
// reaches a nested String method through an exported field, and target isn't one.
func (m *MetadataCollector) String() string {
	return fmt.Sprintf("postgres.MetadataCollector{target=%s yc360_version=%s log_access=%s}",
		m.target, m.yc360Version, m.collected.LogAccess)
}

func (m *MetadataCollector) GoString() string { return m.String() }

func (m *MetadataCollector) Artifact() Artifact {
	return Artifact{
		Name:     "pg_metadata",
		FileName: "pg_metadata.txt",
		Scope:    metadataScope,
		Schedule: Once(),

		// Read once, with the other reads of what changes slowly.
		Connection: ConnectionExpensive,
	}
}

// WriteOpening writes what the run was aimed at, knowable before the network and so survives any
// later failure.
func (m *MetadataCollector) WriteOpening(w io.Writer, s SampleContext) error {
	return writeMetadataBlock(w, "pg_metadata_target", []headerField{
		{"db", s.Database},
		{"dbid", s.Engine.DBID},
	}, targetFields(m.collected), s.At)
}

// Sample writes what the server said, and the tablespace locations beside it;
// Collect never errors (each probe records its own failure), so only the write
// can fail. The two blocks go in one write, so a failure cannot leave the server
// block without the block that names its volumes.
func (m *MetadataCollector) Sample(ctx context.Context, q RowQuerier, w io.Writer, s SampleContext) error {
	collected := m.collectWith(ctx, q)

	// Collect returns a fresh value; these three are intent rather than readings, so they
	// are carried across by hand.
	collected.YC360Version = m.yc360Version
	collected.ExplainMode = m.collected.ExplainMode
	collected.ExplainLiterals = m.collected.ExplainLiterals

	// The window owns the dial - the one reading Collect cannot take.
	collected.ConnectMS = millisText(s.ConnectDuration)

	m.collected = collected
	collected = m.ResolveHostDecision()

	header := []headerField{
		{"db", s.Database},
		{"dbid", s.Engine.DBID},
		{"sample", strconv.Itoa(s.Index)},
	}

	var blocks bytes.Buffer

	err := writeMetadataBlock(&blocks, "pg_metadata_server", header, serverBlockFields(collected), s.At)
	if err == nil {
		err = writeTablespaceBlock(&blocks, header, collected, s.At)
	}

	if err == nil {
		_, err = w.Write(blocks.Bytes())
	}

	// After the blocks, so a failed write cannot also lose the host capture.
	if m.afterCollect != nil {
		m.afterCollect(collected)
	}

	return err
}

// WriteUnconnected writes, in place of the server block, the log's location and the
// host decision as far as they are known without the server, then runs AfterCollect's function.
func (m *MetadataCollector) WriteUnconnected(w io.Writer, s SampleContext) error {
	collectKnownLog(&m.collected, m.lastKnown)
	collected := m.ResolveHostDecision()

	err := writeMetadataBlock(w, "pg_metadata_agent", []headerField{
		{"db", s.Database},
		{"dbid", s.Engine.DBID},
	}, agentBlockFields(collected), s.At)

	// After the block, so a failed write cannot also lose the host capture.
	if collected.HostArtifacts == HostArtifactsCaptured && m.afterCollect != nil {
		m.afterCollect(collected)
	}

	return err
}

func (m *MetadataCollector) Collected() Metadata { return m.collected }

// ResolveHostDecision applies the M3 cycles' last answer and the declaration, and settles
// host_artifacts. Idempotent: Sample calls it, and the caller again after the window.
func (m *MetadataCollector) ResolveHostDecision() Metadata {
	applyCarriedAnswer(&m.collected, m.lastKnown.SameHost)
	m.collected.DeclarationContradicted = applyOnDBHostDeclaration(&m.collected, m.declaredOnDBHost)
	m.collected.HostArtifacts = hostArtifactsDecision(m.collected)

	return m.collected
}

func (m *MetadataCollector) collectWith(ctx context.Context, q RowQuerier) Metadata {
	if m.collect != nil {
		return m.collect(ctx, q, m.target, m.agentNow)
	}

	return Collect(ctx, q, m.target, m.agentNow)
}

// writeMetadataBlock renders whole and writes once, so a failure can't leave a half-written block.
func writeMetadataBlock(w io.Writer, source string, header []headerField, fields []field, at time.Time) error {
	var block bytes.Buffer

	if err := writeBlockHeader(&block, source, metadataScope, header, at); err != nil {
		return err
	}

	if err := writeKeyValueBody(&block, fields); err != nil {
		return err
	}

	_, err := w.Write(block.Bytes())

	return err
}

// metadataScope is "cluster": db=/dbid= mean connected through, not about.
const metadataScope = "cluster"

// Collect runs the four statements and resolves the capture mode; never errors, since each probe
// records its own failure. Split along the privilege boundary, so one missing grant costs one section.
func Collect(ctx context.Context, q RowQuerier, t Target, agentNow time.Time) Metadata {
	m := withTarget(Metadata{
		AgentTS: agentNow,

		// collectLogLocation overwrites these on any completed path; an early return can't look
		// like a determined fact.
		LogAccess:       LogAccessUnknown,
		LogAccessReason: reasonSettingsUnread,
	}, t)

	collectServerFacts(ctx, q, &m, t.Password)

	// Runs after collectServerFacts: mode resolution reads the data_directory setting it collected.
	collectLogLocation(ctx, q, &m, t.Password)

	// Runs after both: the same-host check reads the backend PID and client endpoint from
	// the server facts, and log_access is one of its evidence inputs.
	collectSameHost(ctx, &m, t, newProcessInspector(m.UpdateProcessTitle))

	collectReplication(ctx, q, &m, t.Password)

	collectTablespaces(ctx, q, &m, t.Password)

	return m
}

// collectTablespaces records failure in TablespaceError and leaves the list
// empty; the block is still written, header-only, so an absent block can never
// mean the read never ran.
func collectTablespaces(ctx context.Context, q RowQuerier, m *Metadata, password string) {
	tablespaces, err := readTablespaces(ctx, q)
	if err != nil {
		m.TablespaceError = errorText(err, password)

		return
	}

	m.Tablespaces = tablespaces
}

// collectServerFacts records failure in QueryError and leaves its fields empty; target block and
// capture mode survive.
func collectServerFacts(ctx context.Context, q Querier, m *Metadata, password string) {
	ctx, cancel := statementContext(ctx)
	defer cancel()

	// This query carries clock_timestamp(), so the agent's clock is read beside the
	// server's, and the round trip says how much the pair is worth.
	sent := time.Now()

	var row serverFactsRow
	err := q.QueryRow(ctx, serverFactsSQL, settingNames()).Scan(row.dest()...)

	returned := time.Now()

	if err != nil {
		m.QueryError = errorText(err, password)
		return
	}

	// Stamped at the reply, so late by at most the round trip recorded beside it. A
	// midpoint would claim precision this statement cannot support - it reads
	// settings and role memberships too, so the clock is not read halfway through.
	m.AgentTSAtClockRead = returned
	m.ClockReadRTTMS = millisText(returned.Sub(sent))

	m.CurrentDatabase = text(row.currentDatabase)
	m.CurrentUser = text(row.currentUser)
	m.BackendPID = int32Text(row.backendPID)
	m.InetServerAddr = text(row.inetServerAddr)
	m.InetServerPort = int32Text(row.inetServerPort)
	m.InetClientAddr = text(row.inetClientAddr)
	m.InetClientPort = int32Text(row.inetClientPort)
	m.IsInRecovery = boolText(row.isInRecovery)
	m.PostmasterStartTime = timeText(row.postmasterStart)
	m.UptimeSeconds = int64Text(row.uptimeSeconds)
	m.StatsReset = timeText(row.statsReset)
	m.Version = text(row.version)
	m.ServerVersionNum = text(row.serverVersionNum)

	applySettings(m, row.settings())

	m.HasPgMonitorRole = boolText(row.hasPgMonitorRole)
	m.HasPgReadAllStats = boolText(row.hasPgReadAllStat)
	m.CurrentLogfileDenied = isFalse(row.canLogfile)
	m.CurrentLogfileFormatDenied = isFalse(row.canLogfileFormat)
	m.PgStatStatementsVersion = text(row.pgStatStatements)
	m.HasPgStatStatements = strconv.FormatBool(m.PgStatStatementsVersion != "")
	m.HasPgStatCheckpointer = boolText(row.hasCheckpointer)
	m.HasGenericPlan = boolText(row.hasGenericPlan)
	m.HasSessionFatalStats = boolText(row.hasSessionFatal)

	m.ServerNow = timeText(row.serverNow)
	m.ServerClockTimestamp = timeText(row.serverClock)
}

// applySettings writes each returned setting into its field and names the rest in
// SettingsUnavailable (no permission, or not in this version).
func applySettings(m *Metadata, settings map[string]string) {
	var unavailable []string

	for _, s := range capturedSettings {
		value, ok := settings[s.name]
		if !ok {
			unavailable = append(unavailable, s.name)
			continue
		}

		field := s.field(m)
		*field = value
	}

	m.SettingsUnavailable = strings.Join(unavailable, ",")
}

// collectLogLocation shares resolveLogSource with pg_deadlocks.txt/pg_timeouts.txt so all three
// agree on method. Access is tested (the log file is actually opened), not inferred from the
// configured host.
func collectLogLocation(ctx context.Context, q Querier, m *Metadata, password string) {
	source := resolveLogSource(ctx, q, logSettingsFromMetadata(m),
		func(err error) string { return errorText(err, password) })

	recordLogSource(m, source)
}

// collectKnownLog records the log from what the M3 cycles last read: their tail's file
// where this process can read it, else what the routes that need no server find.
func collectKnownLog(m *Metadata, k LastKnown) {
	settings := k.logSettings

	m.LogTimezone = settings.logTimezone
	m.LcMessages = settings.lcMessages

	if !settings.read {
		return
	}

	m.LoggingCollector = settings.loggingCollector
	m.LogDestination = settings.logDestination
	m.LogDirectory = settings.logDirectory
	m.LogFilename = settings.logFilename
	m.LogLinePrefix = settings.logLinePrefix
	m.DataDirectory = settings.dataDirectory

	source := k.logFile
	if source.path == "" || !isReadable(source.path) {
		source = resolveLogSource(context.Background(), nil, settings, nil)
	}

	recordLogSource(m, source)
}

// recordLogSource records where the log was found, and whether this process can read it.
func recordLogSource(m *Metadata, source logSource) {
	m.LogAccess = source.logAccess()
	m.LogAccessReason = source.logAccessReason()
	m.LogResolvedBy = source.resolvedBy
	m.LogFormats = source.formatNames()

	// Last route's error, not the only route's: before disk routes existed, a denied
	// pg_current_logfile() was the whole story.
	m.CurrentLogfileError = source.err
	m.CurrentLogfileSkipped = source.functionSkipped

	if source.raw != "" {
		m.CurrentLogfile = source.raw
	}

	if source.path == "" {
		return
	}

	m.CurrentLogfileResolved = source.path
}

// logSettingsFromMetadata reuses collectServerFacts's read rather than querying settings again.
// read is false when that statement failed, distinguishing "no path found" from "couldn't resolve".
func logSettingsFromMetadata(m *Metadata) logSettings {
	return logSettings{
		dataDirectory:    m.DataDirectory,
		logDirectory:     m.LogDirectory,
		logFilename:      m.LogFilename,
		loggingCollector: m.LoggingCollector,
		logDestination:   m.LogDestination,
		serverAddr:       m.InetServerAddr,

		currentLogfileDenied:       m.CurrentLogfileDenied,
		currentLogfileFormatDenied: m.CurrentLogfileFormatDenied,

		read: m.QueryError == "",
	}
}

// resolveLogfile turns pg_current_logfile's answer into a path; false when a relative path has
// nothing to resolve against.
func resolveLogfile(logfile, dataDirectory string) (string, bool) {
	if isAbsolutePath(logfile) {
		return logfile, true
	}

	if dataDirectory == "" {
		return "", false
	}

	return filepath.Join(dataDirectory, logfile), true
}

// isAbsolutePath also counts a leading slash, since the agent can be Windows talking to a POSIX server.
func isAbsolutePath(p string) bool {
	return filepath.IsAbs(p) || strings.HasPrefix(p, "/")
}

// isReadable opens rather than stats: permission, not existence, is the question.
func isReadable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	f.Close()

	return true
}

// collectReplication counts connected WAL senders only: false means either a standby (legitimately
// empty) or an abandoned slot. Treat pg_replication.txt as authoritative for whether replication exists.
func collectReplication(ctx context.Context, q Querier, m *Metadata, password string) {
	ctx, cancel := statementContext(ctx)
	defer cancel()

	var count *int64
	if err := q.QueryRow(ctx, replicationSQL).Scan(&count); err != nil {
		m.ReplicationProbeError = errorText(err, password)
		return
	}

	if count == nil {
		return
	}

	m.ReplicationConfigured = strconv.FormatBool(*count > 0)
}

// errorText renders err for an artifact field; redaction is defence in depth (the password isn't
// in any statement or argument today).
func errorText(err error, password string) string {
	if err == nil {
		return ""
	}

	msg := singleLine(err.Error())

	if password != "" {
		msg = strings.ReplaceAll(msg, password, "<redacted>")
	}

	return msg
}
