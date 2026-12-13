package postgres

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// lastKnownBy returns what a sampler on the database's host last read once its first
// cycle has opened the log in format, and that log.
func lastKnownBy(t *testing.T, format logFormat) (LastKnown, *logDir) {
	t.Helper()

	conn := newFakeM3Conn()
	dir := onHostLog(t, conn, format)

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), onTheDatabasesHost())
	sampleCycle(t, sampler, 0, 0)

	return sampler.LastKnown(), dir
}

// optionalCollector is a fakeCollector that samples also where its connection could
// not be opened.
type optionalCollector struct {
	*fakeCollector
}

func (optionalCollector) SamplesWithoutConnection() bool { return true }

// unconnectedClock is logGoldenClock for a window whose connection was refused: its
// timeline also reads the clock once its last sample has run, to wait for the window's end.
func unconnectedClock(t *testing.T, samples int) *scriptedClock {
	t.Helper()

	preamble := at(32, 4, 980)
	start := at(32, 5, 0)

	times := []time.Time{preamble, preamble.Add(time.Millisecond), start}

	for i := range samples {
		tick := start.Add(time.Duration(i) * DefaultLogTailInterval)
		times = append(times, tick, tick.Add(20*time.Millisecond), tick.Add(21*time.Millisecond), tick.Add(22*time.Millisecond))
	}

	closing := start.Add(time.Duration(samples) * DefaultLogTailInterval)

	return newScriptedClock(t, append(times, closing, closing.Add(40*time.Millisecond), closing.Add(52*time.Millisecond))...)
}

// runUnconnectedWindow runs collector, given k, in a window whose connection is refused,
// while a writer appends the next of writes to path at each tick.
func runUnconnectedWindow(t *testing.T, collector Collector, k LastKnown, path string, writes []string,
	duration time.Duration, clock *scriptedClock,
) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	writer := newFakeCollector("pg_log_writer")
	writer.artifact.Connection = collector.Artifact().Connection
	writer.artifact.Schedule = Every(DefaultLogTailInterval)

	tick := 0
	writer.sample = func(_ context.Context, s SampleContext, w io.Writer) error {
		if tick < len(writes) {
			appendFile(t, path, writes[tick])
		}

		tick++

		return writeBlockHeader(w, "pg_log_writer", "cluster", []headerField{{"sample", strconv.Itoa(s.Index)}}, s.At)
	}

	collectors := []Collector{collector, optionalCollector{writer}}
	SetLastKnown(collectors, k)

	window := &Window{
		Target:         testTarget(),
		Duration:       duration,
		Collectors:     collectors,
		now:            clock.now,
		CaptureID:      testCaptureID,
		statementClock: steppedStatements,
		after:          clock.after,
		connect:        func(context.Context, Target) (windowConn, error) { return nil, ErrTooManyConnections },
	}

	return window.Run(context.Background())
}

// windowError is an error entry logged during the window, with values to replace.
const windowError = "2026-12-06 10:00:12.410 UTC [51022] ERROR:  duplicate key value violates unique constraint \"orders_pkey\"\n" +
	"2026-12-06 10:00:12.410 UTC [51022] DETAIL:  Key (id)=(42) already exists.\n" +
	"2026-12-06 10:00:12.410 UTC [51022] STATEMENT:  INSERT INTO orders VALUES (42, 'paid')\n"

func TestSamplerLastKnownIsEmptyBeforeItsFirstCycle(t *testing.T) {
	sampler := testSamplerWith(testSamplerOptions(), connectTo(newFakeM3Conn()), onTheDatabasesHost())

	assert.Equal(t, LastKnown{}, sampler.LastKnown())
	assert.False(t, NewErrors().SamplesWithoutConnection(), "with nothing from the cycles, a log tail needs its connection")
}

func TestSamplerLastKnownIsWhatItsCyclesLastRead(t *testing.T) {
	conn := newFakeM3Conn()
	dir := onHostLog(t, conn, logFormatStderr)

	settings := m3Settings()
	settings["data_directory"] = dir.dataDirectory
	settings["lc_messages"] = "de_DE.UTF-8"
	conn.answers[m3ServerSettingsSQL] = fakeAnswer{rows: settingRows(settings)}
	conn.log.settings.logTimezone = "Europe/Berlin"

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), onTheDatabasesHost())
	sampleCycle(t, sampler, 0, 0)

	k := sampler.LastKnown()

	assert.Equal(t, OnDBHostYes, k.SameHost.OnDBHost)
	assert.Equal(t, confirmedByBackendPID, k.SameHost.By, "the answer as measured, which the full capture writes as carried")

	assert.Equal(t, logSource{
		path:       dir.path,
		raw:        "log/" + filepath.Base(dir.path),
		format:     logFormatStderr,
		resolvedBy: resolvedByM3,
		route:      resolvedByCurrentLogfiles,
		available:  []logFormat{logFormatStderr},
	}, k.logFile)

	assert.True(t, k.logSettings.read)
	assert.Equal(t, dir.dataDirectory, k.logSettings.dataDirectory)
	assert.Equal(t, "de_DE.UTF-8", k.logSettings.lcMessages, "the language the server block last read")
	assert.Equal(t, "Europe/Berlin", k.logSettings.logTimezone, "the zone the tail last read")
}

func TestSamplerLastKnownKeepsTheAnswerMeasuredBeforeAnOutage(t *testing.T) {
	conn := newFakeM3Conn()
	dir := onHostLog(t, conn, logFormatStderr)

	sampler := testSamplerWith(testSamplerOptions(), dialInOrder(connectTo(conn), refusedForWantOfASlot),
		onTheDatabasesHost())
	sampleCycle(t, sampler, 0, 0)

	conn.lost = true
	_, refused := refusedForWantOfASlot(context.Background(), testTarget())
	sampler.Monitor.NewCaptureID = func() string { return outageCaptureID }
	attemptTo(sampler, &testAttempts{refusals: []error{refused, refused, refused}})

	result, _ := sampleCycle(t, sampler, 1, 0)
	require.Equal(t, StatusConnectFailed, result.Status)

	k := sampler.LastKnown()

	assert.Equal(t, confirmedByBackendPID, k.SameHost.By, "measured, not the carried answer the outage wrote")
	assert.Equal(t, dir.path, k.logFile.path, "the log the cycles read on through the outage")
}

func TestErrorsGoldenFromM3(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)

	collector := NewErrors()
	results := runUnconnectedWindow(t, collector, k, dir.path, []string{windowError, unrelatedTraffic},
		30*time.Second, unconnectedClock(t, 3))

	require.Equal(t, StatusConnectFailed, results[0].Status)

	artifact := artifactText(t, results[0])

	assert.NotContains(t, artifact, "'paid'")
	assert.Equal(t, bloatGolden(t, "pg_errors_from_m3.txt"), artifact)

	assert.Equal(t, TailSummary{Read: true, Entries: 1}, collector.Summary(), "the log was read in every sample, with no connection")
}

func TestErrorsWithoutAConnectionLeaveTheFileEmptyWhereTheLogCannotBeRead(t *testing.T) {
	requireUnprivileged(t)

	k, dir := lastKnownBy(t, logFormatStderr)
	require.NoError(t, os.Chmod(dir.path, 0o000))

	collector := NewErrors()
	results := runUnconnectedWindow(t, collector, k, dir.path, nil, 30*time.Second, unconnectedClock(t, 3))

	require.Equal(t, StatusConnectFailed, results[0].Status)
	assert.Empty(t, artifactText(t, results[0]), "no entry was read, and no line in the file says why")

	summary := collector.Summary()

	assert.False(t, summary.Read)
	assert.Equal(t, 3, summary.UnreadSamples, "the summary does")
	assert.Equal(t, reasonUnreadable, summary.NotRead)
}

func TestTimeoutsGoldenFromM3(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)

	results := runUnconnectedWindow(t, NewTimeouts(), k, dir.path, []string{measuredStatementTimeout, unrelatedTraffic},
		30*time.Second, unconnectedClock(t, 3))

	require.Equal(t, StatusConnectFailed, results[0].Status)

	artifact := artifactText(t, results[0])

	assert.NotContains(t, artifact, "300ms")
	assert.Equal(t, bloatGolden(t, "pg_timeouts_from_m3.txt"), strings.ReplaceAll(artifact, dir.dataDirectory, testDataDirectory))
}

func TestErrorsWithoutAConnectionReadTheLogInTheCyclesLanguage(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)
	k.logSettings.lcMessages = "de_DE.UTF-8"

	collector := NewErrors()
	collector.SetLastKnown(k)

	tail := &tailHarness{t: t, collector: collector}
	tail.nextText()

	dir.append(stderrLogLine(48244, "FATAL", "Passwort-Authentifizierung für Benutzer »app_rw« fehlgeschlagen") + unrelatedTraffic)

	body := tail.nextText() + tail.nextText()

	assert.Contains(t, body, "FATAL:  <redacted>\n")
	assert.NotContains(t, body, "app_rw")
}

func TestLogTailFollowsARotationOfTheCyclesLog(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)

	collector := NewTimeouts()
	collector.SetLastKnown(k)

	tail := &tailHarness{t: t, collector: collector}
	opened := tail.next()

	assert.Equal(t, resolvedByM3, opened.fields["log_resolved_by"])
	assert.Equal(t, dir.path, opened.fields["log_path"])

	dir.rotate()
	dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)
	dir.append(measuredStatementTimeout + unrelatedTraffic)

	body := tail.next().body + tail.next().body

	assert.Contains(t, body, "canceling statement due to statement timeout",
		"the cycles' data directory names the new file, as it did for them")
}

func TestLogTailWithoutAConnectionFindsTheLogTheCyclesSettingsName(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)
	k.logFile = logSource{}

	collector := NewTimeouts()
	collector.SetLastKnown(k)

	opened := (&tailHarness{t: t, collector: collector}).next()

	assert.Equal(t, resolvedByCurrentLogfiles, opened.fields["log_resolved_by"])
	assert.Equal(t, dir.path, opened.fields["log_path"])
}

func TestLogTailWithoutAConnectionFallsBackToTheRoutesWhereTheCyclesFileIsGone(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)

	gone := dir.path
	dir.rotate()
	dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)
	require.NoError(t, os.Remove(gone))

	collector := NewTimeouts()
	collector.SetLastKnown(k)

	opened := (&tailHarness{t: t, collector: collector}).next()

	assert.Equal(t, resolvedByCurrentLogfiles, opened.fields["log_resolved_by"])
	assert.Equal(t, dir.path, opened.fields["log_path"])
	assert.False(t, opened.has("reason"))
}

func TestLogTailWithoutAConnectionDoesNotReopenTheCyclesFileAfterARotation(t *testing.T) {
	requireUnprivileged(t)

	k, dir := lastKnownBy(t, logFormatStderr)

	collector := NewErrors()
	collector.SetLastKnown(k)

	tail := &tailHarness{t: t, collector: collector}
	assert.Empty(t, tail.nextText(), "opened at the end of the cycles' file")

	rotated := dir.rotate()
	dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)
	require.NoError(t, os.Chmod(rotated, 0o000))

	for range 2 {
		assert.Empty(t, tail.nextText(), "pg_errors.txt says nothing of a log it cannot read")
	}

	summary := collector.Summary()

	assert.Equal(t, rotated, summary.NotReadPath, "the routes name the new file, and the cycles' file is not opened again")
	assert.Equal(t, reasonUnreadable, summary.NotRead)
}

func TestLogTailWithAConnectionReadsItsOwnSettings(t *testing.T) {
	k, _ := lastKnownBy(t, logFormatStderr)

	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/" + filepath.Base(dir.path))

	collector := NewTimeouts()
	collector.SetLastKnown(k)

	q := deniedQuerier(dir.settings())
	opened := (&tailHarness{t: t, collector: collector, q: q}).next()

	assert.Equal(t, 1, q.settingsReads)
	assert.Equal(t, resolvedByCurrentLogfiles, opened.fields["log_resolved_by"])
	assert.Equal(t, dir.path, opened.fields["log_path"], "the file its own settings name, not the cycles' file")
}

func TestMetadataGoldenFromM3(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)

	collector := NewMetadata(testTarget(), "3.6.1", testConnectFailureNow, ExplainModeAll)
	collector.SetLastKnown(k)

	var started []Metadata
	collector.AfterCollect(func(m Metadata) { started = append(started, m) })

	results := runMetadataWindow(t, connectFailureClock(t), collector,
		func(context.Context, Target) (windowConn, error) { return nil, ErrTooManyConnections })

	require.Equal(t, StatusConnectFailed, results[0].Status)
	assert.Equal(t, bloatGolden(t, "pg_metadata_from_m3.txt"),
		strings.ReplaceAll(artifactText(t, results[0]), dir.dataDirectory, testDataDirectory))

	require.Len(t, started, 1, "host capture starts once the connection was refused, not after the window")
	assert.Equal(t, HostArtifactsCaptured, started[0].HostArtifacts)
	assert.Equal(t, dbcore.OnDBHostByCarried, started[0].AgentOnDBHostBy)
}

func TestMetadataWithoutAConnectionFindsTheLogTheCyclesSettingsName(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)
	k.logFile = logSource{}

	collector := NewMetadata(testTarget(), "3.6.1", testConnectFailureNow, "")
	collector.SetLastKnown(k)

	results := runMetadataWindow(t, connectFailureClock(t), collector,
		func(context.Context, Target) (windowConn, error) { return nil, ErrTooManyConnections })

	_, values, _ := parseArtifact(t, artifactText(t, results[0]))

	assert.Equal(t, resolvedByCurrentLogfiles, values["log_resolved_by"])
	assert.Equal(t, dir.path, values["current_logfile_resolved"])
	assert.Equal(t, LogAccessDirect, values["log_access"])
}

func TestMetadataWithoutAConnectionFallsBackToTheRoutesWhereTheCyclesFileIsGone(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)

	gone := dir.path
	dir.rotate()
	dir.writeCurrentLogfiles("stderr log/" + rotatedLogfile)
	require.NoError(t, os.Remove(gone))

	collector := NewMetadata(testTarget(), "3.6.1", testConnectFailureNow, "")
	collector.SetLastKnown(k)

	results := runMetadataWindow(t, connectFailureClock(t), collector,
		func(context.Context, Target) (windowConn, error) { return nil, ErrTooManyConnections })

	_, values, _ := parseArtifact(t, artifactText(t, results[0]))

	assert.Equal(t, resolvedByCurrentLogfiles, values["log_resolved_by"])
	assert.Equal(t, dir.path, values["current_logfile_resolved"])
	assert.Equal(t, LogAccessDirect, values["log_access"])
}

func TestMetadataWithoutAConnectionStartsNoHostCaptureOnACarriedNo(t *testing.T) {
	collector := NewMetadata(testTarget(), "3.6.1", testConnectFailureNow, "")
	collector.SetLastKnown(LastKnown{SameHost: dbcore.SameHostAnswer{OnDBHost: OnDBHostNo, Reason: hostReasonPIDAbsent}})
	collector.DeclareOnDBHost(true)

	started := 0
	collector.AfterCollect(func(Metadata) { started++ })

	results := runMetadataWindow(t, connectFailureClock(t), collector,
		func(context.Context, Target) (windowConn, error) { return nil, ErrTooManyConnections })

	_, values, _ := parseArtifact(t, artifactText(t, results[0]))

	assert.Zero(t, started)
	assert.Equal(t, OnDBHostNo, values["agent_on_db_host"])
	assert.Equal(t, dbcore.OnDBHostByCarried, values["agent_on_db_host_by"])
	assert.Equal(t, hostReasonPIDAbsent, values["agent_on_db_host_reason"])
	assert.Equal(t, HostArtifactsSkipped, values["host_artifacts"])
	assert.False(t, collector.Collected().DeclarationContradicted, "this run measured nothing to contradict the setting")
}

func TestMetadataWritesTheCyclesAnswerOnlyWhereItsOwnCheckReachedNone(t *testing.T) {
	yes := dbcore.SameHostAnswer{OnDBHost: OnDBHostYes, By: confirmedByBackendPID, Evidence: evidenceLogFile}
	no := dbcore.SameHostAnswer{OnDBHost: OnDBHostNo, Reason: hostReasonTitleMismatch}

	tests := []struct {
		name     string
		own      Metadata
		cycles   dbcore.SameHostAnswer
		declared bool
		want     Metadata
	}{
		{
			name:   "no connection",
			own:    Metadata{AgentOnDBHost: OnDBHostUnknown, AgentOnDBHostReason: hostReasonNoConnection},
			cycles: yes,
			want:   Metadata{AgentOnDBHost: OnDBHostYes, AgentOnDBHostBy: dbcore.OnDBHostByCarried, HostArtifacts: HostArtifactsCaptured},
		},
		{
			name:   "the statement failed",
			own:    Metadata{AgentOnDBHost: OnDBHostUnknown, AgentOnDBHostReason: hostReasonBackendPIDUnread},
			cycles: no,
			want: Metadata{AgentOnDBHost: OnDBHostNo, AgentOnDBHostBy: dbcore.OnDBHostByCarried,
				AgentOnDBHostReason: hostReasonTitleMismatch, HostArtifacts: HostArtifactsSkipped},
		},
		{
			name:   "the check ran out of time",
			own:    Metadata{AgentOnDBHost: OnDBHostUnknown, AgentOnDBHostReason: hostReasonProbeTimeout},
			cycles: yes,
			want:   Metadata{AgentOnDBHost: OnDBHostYes, AgentOnDBHostBy: dbcore.OnDBHostByCarried, HostArtifacts: HostArtifactsCaptured},
		},
		{
			name:   "a measured unknown is kept",
			own:    Metadata{AgentOnDBHost: OnDBHostUnknown, AgentOnDBHostReason: hostReasonContainer},
			cycles: yes,
			want:   Metadata{AgentOnDBHost: OnDBHostUnknown, AgentOnDBHostReason: hostReasonContainer, HostArtifacts: HostArtifactsSkipped},
		},
		{
			name:   "a measured no is kept",
			own:    Metadata{AgentOnDBHost: OnDBHostNo, AgentOnDBHostReason: hostReasonPIDAbsent},
			cycles: yes,
			want:   Metadata{AgentOnDBHost: OnDBHostNo, AgentOnDBHostReason: hostReasonPIDAbsent, HostArtifacts: HostArtifactsSkipped},
		},
		{
			name:     "no answer from the cycles leaves the declaration to decide",
			own:      Metadata{AgentOnDBHost: OnDBHostUnknown, AgentOnDBHostReason: hostReasonNoConnection},
			declared: true,
			want:     Metadata{AgentOnDBHost: OnDBHostYes, AgentOnDBHostBy: confirmedByConfigured, HostArtifacts: HostArtifactsCaptured},
		},
		{
			name:     "the cycles' answer is written before the declaration is asked",
			own:      Metadata{AgentOnDBHost: OnDBHostUnknown, AgentOnDBHostReason: hostReasonNoConnection},
			cycles:   no,
			declared: true,
			want: Metadata{AgentOnDBHost: OnDBHostNo, AgentOnDBHostBy: dbcore.OnDBHostByCarried,
				AgentOnDBHostReason: hostReasonTitleMismatch, HostArtifacts: HostArtifactsSkipped},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collector := NewMetadata(testTarget(), "3.6.1", testConnectFailureNow, "")
			collector.collected = tt.own
			collector.SetLastKnown(LastKnown{SameHost: tt.cycles})
			collector.DeclareOnDBHost(tt.declared)

			got := collector.ResolveHostDecision()

			assert.Equal(t, tt.want.AgentOnDBHost, got.AgentOnDBHost)
			assert.Equal(t, tt.want.AgentOnDBHostBy, got.AgentOnDBHostBy)
			assert.Equal(t, tt.want.AgentOnDBHostReason, got.AgentOnDBHostReason)
			assert.Empty(t, got.AgentOnDBHostEvidence, "this run saw no evidence")
			assert.Equal(t, tt.want.HostArtifacts, got.HostArtifacts)
			assert.False(t, got.DeclarationContradicted)
			assert.Equal(t, got, collector.ResolveHostDecision(), "resolving again changes nothing")
		})
	}
}

func TestLastKnownLogIsReadableWhereTheCyclesFileStillOpens(t *testing.T) {
	k, dir := lastKnownBy(t, logFormatStderr)

	assert.True(t, k.LogReadable())

	noFile := k
	noFile.logFile = logSource{}
	assert.False(t, noFile.LogReadable(), "the cycles had no file open")
	assert.False(t, LastKnown{}.LogReadable(), "no settings read")

	require.NoError(t, os.Remove(dir.path))
	assert.False(t, k.LogReadable(), "the file is gone")
}
