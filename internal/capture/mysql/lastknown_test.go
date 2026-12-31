package mysql

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// testLogDirectory replaces a test's temporary data directory in the goldens.
const testLogDirectory = "/var/lib/mysql"

// newErrorLog returns a data directory holding an error log with one entry, and the log.
func newErrorLog(t *testing.T) (datadir, path string) {
	t.Helper()

	dir := t.TempDir()
	path = filepath.Join(dir, "error.log")
	require.NoError(t, os.WriteFile(path, []byte(unrelatedEntry), 0o600))

	return dir + "/", path
}

// lastKnownOnHost returns what a sampler on the database's host last read once its first
// cycle has read settings that name the error log logError in datadir.
func lastKnownOnHost(t *testing.T, logError, datadir string) LastKnown {
	t.Helper()

	conn := newM3HeldConn()
	conn.override("performance_schema.global_variables",
		m3Variables(map[string]string{"log_error": logError, "datadir": datadir}))

	sampler := testSamplerWith(dialTo(conn), onTheDatabasesHost)
	sampleOnce(t, sampler, testCycleStart)

	return sampler.LastKnown()
}

// runRefusedWindow runs collectors, given k, in a 30-second window whose connections are
// all refused, on clock.
func runRefusedWindow(t *testing.T, clock *goldenClock, k LastKnown, collectors ...Collector) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	SetLastKnown(collectors, k)

	target := goldenTarget("root")
	window := &Window{
		Engine:     engine(target, refuseWith(tooManyConnections())),
		Duration:   30 * time.Second,
		Collectors: collectors,
		CaptureID:  goldenCaptureID,
		TargetID:   target.id(),
		Seams:      dbcore.Seams{Now: clock.Now, After: clock.After, StatementClock: goldenStatements},
	}

	results := window.Run(context.Background())

	for _, result := range results {
		if result.File != nil {
			result.File.Close()
		}
	}

	return results
}

func fileText(t *testing.T, result ArtifactResult) string {
	t.Helper()

	content, err := os.ReadFile(result.Artifact.FileName)
	require.NoError(t, err)

	return string(content)
}

// logWriter samples beside the deadlock tail without a connection and appends the next
// of writes to path at each sample, before the tail reads.
type logWriter struct {
	t      *testing.T
	path   string
	writes []string
}

func (l *logWriter) Artifact() Artifact {
	return Artifact{
		Name:       "my_log_writer",
		FileName:   "my_log_writer.txt",
		Scope:      "cluster",
		Schedule:   dbcore.Every(LogTailInterval),
		Format:     dbcore.FormatText,
		Connection: ConnectionNormal,
	}
}

func (l *logWriter) Sample(context.Context, Querier, io.Writer, SampleContext) error {
	if len(l.writes) > 0 {
		appendLog(l.t, l.path, l.writes[0])
		l.writes = l.writes[1:]
	}

	return nil
}

func (l *logWriter) SamplesWithoutConnection() bool { return true }

func TestSamplerLastKnownIsEmptyBeforeItsFirstCycle(t *testing.T) {
	sampler := testSamplerWith(dialTo(newM3HeldConn()), onTheDatabasesHost)

	assert.Equal(t, LastKnown{}, sampler.LastKnown())
}

func TestDeadlocksSampleWithoutAConnectionOnlyWhereTheCyclesSettingsNameAFile(t *testing.T) {
	tests := []struct {
		name     string
		settings errorLogSettings
		want     bool
	}{
		{"no settings from the cycles", errorLogSettings{}, false},
		{"stderr", errorLogSettings{logError: "stderr", datadir: "/var/lib/mysql/", read: true}, false},
		{"a relative path with no data directory", errorLogSettings{logError: "./error.log", read: true}, false},
		{"a file", errorLogSettings{logError: "/var/log/mysql/error.log", read: true}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &Deadlocks{}
			d.SetLastKnown(LastKnown{logSettings: tt.settings})

			assert.Equal(t, tt.want, d.SamplesWithoutConnection())
		})
	}
}

func TestSamplerLastKnownIsWhatItsCyclesLastRead(t *testing.T) {
	sampler := testSamplerWith(dialTo(newM3HeldConn()), onTheDatabasesHost)
	sampleOnce(t, sampler, testCycleStart)

	k := sampler.LastKnown()

	assert.Equal(t, dbcore.OnDBHostYes, k.SameHost.OnDBHost)
	assert.Equal(t, hostConfirmedByStartTime, k.SameHost.By,
		"the answer as measured, which the full capture writes as carried")
	assert.Equal(t, int32(2817), k.sameHostMatch.pid, "the process behind the yes")
	assert.Equal(t, hostConfirmedByStartTime, k.sameHostMatch.by)
	assert.Equal(t, errorLogSettings{
		logError:         "/srv/mysql/log/error.log",
		datadir:          "/srv/mysql/data/",
		logErrorServices: "log_filter_internal; log_sink_internal",
		read:             true,
	}, k.logSettings)
}

func TestSamplerLastKnownKeepsWhatItReadBeforeAnOutage(t *testing.T) {
	conn := newM3HeldConn()
	sampler := testSamplerWith(dialInTurn(dialTo(conn), refuseWith(tooManyConnections())), onTheDatabasesHost)

	sampleOnce(t, sampler, testCycleStart)
	measured := sampler.LastKnown()

	conn.lost = true

	result, _ := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))
	require.Equal(t, StatusConnectFailed, result.Status)

	assert.Equal(t, measured, sampler.LastKnown(), "a cycle with no connection changes neither the answer nor the settings")
	assert.Equal(t, hostConfirmedByStartTime, measured.SameHost.By)
}

func TestMetadataGoldenFromM3(t *testing.T) {
	datadir, path := newErrorLog(t)
	k := lastKnownOnHost(t, path, datadir)

	metadata := NewMetadata(goldenTarget("root"), "golden", goldenStart, goldenExplain)

	var (
		started   []Metadata
		deadlocks []string
	)

	metadata.AfterCollect(func(m Metadata) {
		started = append(started, m)

		content, err := os.ReadFile("my_deadlocks.txt")
		require.NoError(t, err)

		deadlocks = append(deadlocks, string(content))
	})

	results := runRefusedWindow(t, &goldenClock{now: goldenStart}, k, metadata, &Deadlocks{Interval: LogTailInterval})

	require.Equal(t, StatusConnectFailed, results[0].Status)
	assertGoldens(t, map[string]string{
		"my_metadata.txt": strings.ReplaceAll(fileText(t, results[0]), strings.TrimSuffix(datadir, "/"), testLogDirectory),
	}, "from_m3")

	require.Len(t, started, 1, "host capture starts once the connection was refused, not after the window")
	assert.Equal(t, dbcore.HostArtifactsCaptured, started[0].HostArtifacts)
	assert.Equal(t, dbcore.OnDBHostByCarried, started[0].AgentOnDBHostBy)
	require.Len(t, deadlocks, 1)
	assert.NotContains(t, deadlocks[0], " sample=", "host capture starts before the window's first sample")
	assert.Contains(t, fileText(t, results[1]), " sample=1 ", "the deadlock tail sampled after it")
}

func TestDeadlocksGoldenFromM3(t *testing.T) {
	datadir, path := newErrorLog(t)
	k := lastKnownOnHost(t, path, datadir)

	writer := &logWriter{t: t, path: path, writes: []string{"", verbosity3Report, unrelatedEntry}}
	results := runRefusedWindow(t, &goldenClock{now: goldenStart}, k, writer, &Deadlocks{Interval: LogTailInterval})

	require.Equal(t, StatusConnectFailed, results[1].Status)

	text := fileText(t, results[1])

	assert.NotContains(t, text, "status='a'")
	assertGoldens(t, map[string]string{
		"my_deadlocks.txt": strings.ReplaceAll(text, strings.TrimSuffix(datadir, "/"), testLogDirectory),
	}, "from_m3")
}

func TestARefusedWindowEndsAfterDiallingWhereTheCyclesNameNoLogFile(t *testing.T) {
	for _, k := range []LastKnown{
		{SameHost: dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo}},
		{logSettings: errorLogSettings{logError: "stderr", datadir: "/var/lib/mysql/", read: true}},
	} {
		clock := &goldenClock{now: goldenStart}

		results := runRefusedWindow(t, clock, k,
			NewMetadata(goldenTarget("root"), "golden", goldenStart, ""), &Deadlocks{Interval: LogTailInterval})

		assert.Equal(t, goldenStart, clock.Now(), "nothing waits for the window's end: %+v", k)
		assert.Contains(t, fileText(t, results[1]), "status=connect_failed samples_expected=3 samples_written=0 ")
	}
}

func TestMetadataWithoutAConnectionStartsNoHostCaptureOnACarriedNo(t *testing.T) {
	metadata := NewMetadata(goldenTarget("root"), "golden", goldenStart, "")
	metadata.DeclareOnDBHost(true)

	started := 0
	metadata.AfterCollect(func(Metadata) { started++ })

	results := runRefusedWindow(t, &goldenClock{now: goldenStart},
		LastKnown{SameHost: dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: hostReasonNoServerProcess}}, metadata)

	text := fileText(t, results[0])

	assert.Zero(t, started)
	assert.Contains(t, text, "agent_on_db_host,no\nagent_on_db_host_by,carried\nagent_on_db_host_evidence,\n"+
		"agent_on_db_host_reason,no_server_process\nhost_artifacts,skipped\n")
	assert.Contains(t, text, "log_access,unknown\nlog_access_reason,settings_unread\n", "the cycles read no settings")
	assert.False(t, metadata.Collected().DeclarationContradicted, "this run measured nothing to contradict the setting")
}

func TestMetadataWritesTheCyclesAnswerOnlyWhereItsOwnCheckReachedNone(t *testing.T) {
	yes := dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostYes, By: hostConfirmedByStartTime, Evidence: "pid=2817"}
	no := dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: hostReasonStartMismatch}

	tests := []struct {
		name     string
		own      Metadata
		cycles   dbcore.SameHostAnswer
		declared bool
		want     Metadata
	}{
		{
			name:   "no connection",
			own:    Metadata{AgentOnDBHost: dbcore.OnDBHostUnknown, AgentOnDBHostReason: hostReasonNoConnection},
			cycles: yes,
			want: Metadata{
				AgentOnDBHost: dbcore.OnDBHostYes, AgentOnDBHostBy: dbcore.OnDBHostByCarried,
				HostArtifacts: dbcore.HostArtifactsCaptured,
			},
		},
		{
			name:   "the server's uptime was not read",
			own:    Metadata{AgentOnDBHost: dbcore.OnDBHostUnknown, AgentOnDBHostReason: hostReasonUptimeUnread},
			cycles: no,
			want: Metadata{
				AgentOnDBHost: dbcore.OnDBHostNo, AgentOnDBHostBy: dbcore.OnDBHostByCarried,
				AgentOnDBHostReason: hostReasonStartMismatch, HostArtifacts: dbcore.HostArtifactsSkipped,
			},
		},
		{
			name:   "the check ran out of time",
			own:    Metadata{AgentOnDBHost: dbcore.OnDBHostUnknown, AgentOnDBHostReason: hostReasonProbeTimeout},
			cycles: yes,
			want: Metadata{
				AgentOnDBHost: dbcore.OnDBHostYes, AgentOnDBHostBy: dbcore.OnDBHostByCarried,
				HostArtifacts: dbcore.HostArtifactsCaptured,
			},
		},
		{
			name:   "a measured unknown is kept",
			own:    Metadata{AgentOnDBHost: dbcore.OnDBHostUnknown, AgentOnDBHostReason: hostReasonContainer},
			cycles: yes,
			want: Metadata{
				AgentOnDBHost: dbcore.OnDBHostUnknown, AgentOnDBHostReason: hostReasonContainer,
				HostArtifacts: dbcore.HostArtifactsSkipped,
			},
		},
		{
			name:   "a measured no is kept",
			own:    Metadata{AgentOnDBHost: dbcore.OnDBHostNo, AgentOnDBHostReason: hostReasonNoServerProcess},
			cycles: yes,
			want: Metadata{
				AgentOnDBHost: dbcore.OnDBHostNo, AgentOnDBHostReason: hostReasonNoServerProcess,
				HostArtifacts: dbcore.HostArtifactsSkipped,
			},
		},
		{
			name:     "no answer from the cycles leaves the declaration to decide",
			own:      Metadata{AgentOnDBHost: dbcore.OnDBHostUnknown, AgentOnDBHostReason: hostReasonNoConnection},
			declared: true,
			want: Metadata{
				AgentOnDBHost: dbcore.OnDBHostYes, AgentOnDBHostBy: hostConfirmedByConfigured,
				HostArtifacts: dbcore.HostArtifactsCaptured,
			},
		},
		{
			name:     "the cycles' answer is written before the declaration is asked",
			own:      Metadata{AgentOnDBHost: dbcore.OnDBHostUnknown, AgentOnDBHostReason: hostReasonNoConnection},
			cycles:   no,
			declared: true,
			want: Metadata{
				AgentOnDBHost: dbcore.OnDBHostNo, AgentOnDBHostBy: dbcore.OnDBHostByCarried,
				AgentOnDBHostReason: hostReasonStartMismatch, HostArtifacts: dbcore.HostArtifactsSkipped,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metadata := NewMetadata(goldenTarget("root"), "golden", goldenStart, "")
			metadata.collected = tt.own
			metadata.SetLastKnown(LastKnown{SameHost: tt.cycles})
			metadata.DeclareOnDBHost(tt.declared)

			got := metadata.ResolveHostDecision()

			assert.Equal(t, tt.want.AgentOnDBHost, got.AgentOnDBHost)
			assert.Equal(t, tt.want.AgentOnDBHostBy, got.AgentOnDBHostBy)
			assert.Equal(t, tt.want.AgentOnDBHostReason, got.AgentOnDBHostReason)
			assert.Empty(t, got.AgentOnDBHostEvidence, "this run saw no evidence")
			assert.Equal(t, tt.want.HostArtifacts, got.HostArtifacts)
			assert.False(t, got.DeclarationContradicted)
			assert.Equal(t, got, metadata.ResolveHostDecision(), "resolving again changes nothing")
		})
	}
}

func TestMetadataContradictsTheDeclarationOnlyWithANoItMeasured(t *testing.T) {
	metadata := NewMetadata(goldenTarget("root"), "golden", goldenStart, "")
	metadata.collected = Metadata{AgentOnDBHost: dbcore.OnDBHostNo, AgentOnDBHostReason: hostReasonNoServerProcess}
	metadata.SetLastKnown(LastKnown{
		SameHost: dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostYes, By: hostConfirmedByStartTime},
	})
	metadata.DeclareOnDBHost(true)

	got := metadata.ResolveHostDecision()

	assert.True(t, got.DeclarationContradicted)
	assert.Equal(t, dbcore.HostArtifactsSkipped, got.HostArtifacts)
}

func TestDeadlocksWithoutAConnectionOpenTheLogOnceItCanBeRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")

	d := &Deadlocks{Interval: time.Minute}
	d.SetLastKnown(LastKnown{logSettings: errorLogSettings{logError: path, datadir: dir + "/", read: true}})
	require.True(t, d.SamplesWithoutConnection())

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), nil, &out, testSample(1, 3)))
	assert.Contains(t, out.String(), "log_path="+path+" log_access=none reason=log_unreadable ")

	require.NoError(t, os.WriteFile(path, []byte(unrelatedEntry), 0o600))
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), nil, &out, testSample(2, 3)))
	assert.Contains(t, out.String(), "innodb_print_all_deadlocks= log_error_verbosity= ",
		"the server's settings are unknown")
	assert.Contains(t, out.String(), "log_path="+path+" log_access=direct from_offset=106 to_offset=106 matched=0 ",
		"opened at its end")

	appendLog(t, path, verbosity2Report+unrelatedEntry)
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), nil, &out, testSample(3, 3)))
	assert.Contains(t, out.String(), "matched=1 ")
	assert.Contains(t, out.String(), "UPDATE yc_app.orders SET status='<redacted>' WHERE id=<redacted>\n")
}

func TestDeadlocksWithAConnectionReadTheLogTheServerNames(t *testing.T) {
	path, q := deadlockLog(t)

	_, known := newErrorLog(t)

	d := &Deadlocks{Interval: time.Minute}
	d.SetLastKnown(LastKnown{logSettings: errorLogSettings{logError: known, read: true}})

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 2)))
	assert.Contains(t, out.String(), "innodb_print_all_deadlocks=ON log_error_verbosity=2 log_path="+path+" ")

	appendLog(t, known, verbosity2Report+unrelatedEntry)
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(2, 2)))
	assert.Contains(t, out.String(), "matched=0 ", "the cycles' log is not read once the server names one")
}

func TestDeadlocksReadALogTruncatedInPlaceFromItsStart(t *testing.T) {
	truncations := []struct {
		name string
		text string
	}{
		{"shorter than the position read to", verbosity2Report[:40]},
		{"grown back past the position read to", restartEntry + verbosity3Report + unrelatedEntry},
	}

	for _, connected := range []bool{true, false} {
		for _, truncation := range truncations {
			t.Run(fmt.Sprintf("%s, connected=%t", truncation.name, connected), func(t *testing.T) {
				path, q := deadlockLog(t)

				d := &Deadlocks{Interval: time.Minute}
				d.SetLastKnown(LastKnown{logSettings: errorLogSettings{logError: path, read: true}})

				var querier Querier
				if connected {
					querier = q
				}

				var out bytes.Buffer

				require.NoError(t, d.Sample(context.Background(), querier, &out, testSample(1, 3)))
				require.Contains(t, out.String(), "to_offset=106 ")

				require.NoError(t, os.WriteFile(path, []byte(truncation.text), 0o600))
				out.Reset()

				require.NoError(t, d.Sample(context.Background(), querier, &out, testSample(2, 3)))
				assert.Contains(t, out.String(), fmt.Sprintf("from_offset=106 to_offset=%d ", len(truncation.text)))
				assert.Contains(t, out.String(), "rotated=true")
			})
		}
	}
}

func TestDeadlocksReadAReportWrittenToALogTruncatedInPlace(t *testing.T) {
	path, q := deadlockLog(t)
	d := &Deadlocks{Interval: time.Minute}

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 2)))

	require.NoError(t, os.WriteFile(path, []byte(verbosity3Report+unrelatedEntry), 0o600))
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(2, 2)))
	assert.Contains(t, out.String(), "matched=1 ")
	assert.Contains(t, out.String(), "[MY-012468] [InnoDB] Transactions deadlock detected",
		"read from the report's first line")
	assert.Contains(t, out.String(), "WE ROLL BACK TRANSACTION (1)")
}

func TestDeadlocksCopyAReportOnceAfterARotation(t *testing.T) {
	path, q := deadlockLog(t)
	d := &Deadlocks{Interval: time.Minute}

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 3)))

	require.NoError(t, os.Rename(path, path+".1"))
	require.NoError(t, os.WriteFile(path, []byte(verbosity3Report+unrelatedEntry), 0o600))
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(2, 3)))
	require.Contains(t, out.String(), "rotated=true")
	require.Contains(t, out.String(), "matched=1 ")

	appendLog(t, path, unrelatedEntry)
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(3, 3)))
	assert.Contains(t, out.String(), "matched=0 ", "the new file is not taken for a truncated one")
	assert.NotContains(t, out.String(), "rotated=true")
}

func TestDeadlocksCompareMoreFirstBytesAsTheLogGrows(t *testing.T) {
	path, q := deadlockLog(t)

	const short = "2026-10-27T13:30:00.000000Z 0 [Note] x\n"
	require.NoError(t, os.WriteFile(path, []byte(short), 0o600))

	d := &Deadlocks{Interval: time.Minute}

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 3)))

	appendLog(t, path, unrelatedEntry)
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(2, 3)))
	require.Contains(t, out.String(), fmt.Sprintf("to_offset=%d ", len(short+unrelatedEntry)))

	// The same first line, then other bytes within the first 64.
	require.NoError(t, os.WriteFile(path, []byte(short+verbosity3Report+unrelatedEntry), 0o600))
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(3, 3)))
	assert.Contains(t, out.String(), "rotated=true")
	assert.Contains(t, out.String(), "[MY-012468] [InnoDB] Transactions deadlock detected")
}

func TestLastKnownLogIsReadableWhereTheCyclesSettingsNameAFileThisMachineCanOpen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	k := LastKnown{logSettings: errorLogSettings{logError: path, datadir: dir + "/", read: true}}

	assert.False(t, k.LogReadable(), "no file at the path")

	require.NoError(t, os.WriteFile(path, []byte(unrelatedEntry), 0o600))
	assert.True(t, k.LogReadable())

	assert.False(t, LastKnown{logSettings: errorLogSettings{logError: "stderr", datadir: dir + "/", read: true}}.LogReadable(),
		"a log written to stderr")
	assert.False(t, LastKnown{}.LogReadable(), "no settings read")
}
