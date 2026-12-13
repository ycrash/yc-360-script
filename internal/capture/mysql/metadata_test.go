package mysql

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

func metadataServer(version string, logError string) *fakeQuerier {
	return (&fakeQuerier{}).
		on("SELECT VERSION(), @@version_comment, CURRENT_USER()", fakeResult{
			columns: []string{"v", "c", "u", "id", "db", "utc"},
			rows:    [][]any{{version, "MySQL Community Server - GPL", "yc_monitor@%", 42, nil, "2026-10-27T09:00:00.123456Z"}},
		}).
		on("SHOW GLOBAL VARIABLES", fakeResult{
			columns: []string{"Variable_name", "Value"},
			rows: [][]any{
				{"datadir", "/var/lib/mysql/"},
				{"log_error", logError},
				{"innodb_print_all_deadlocks", "ON"},
				{"performance_schema", "ON"},
			},
		}).
		on("performance_schema.global_status", sameHostResult(logError)).
		on("performance_schema.setup_consumers", fakeResult{
			columns: []string{"cpu", "global", "thread", "digest", "timed", "mem_on", "mem_all"},
			rows:    [][]any{{"YES", "YES", "YES", "YES", 12, 0, 420}},
		}).
		on("information_schema.USER_PRIVILEGES", fakeResult{
			columns: []string{"PRIVILEGE_TYPE"},
			rows:    [][]any{{"PROCESS"}, {"REPLICATION CLIENT"}, {"performance_schema:SELECT"}},
		}).
		on("information_schema.TABLES", fakeResult{
			columns: []string{"ENGINE", "COUNT(*)"}, rows: [][]any{{"InnoDB", 123}, {"MyISAM", 1}},
		})
}

// sameHostResult is the same-host statement's result: the server's clock at testAt and
// an hour of Uptime, so the server started at testAt less an hour.
func sameHostResult(logError string) fakeResult {
	return fakeResult{
		columns: []string{"UNIX_TIMESTAMP()", "uptime", "@@datadir", "@@pid_file", "@@socket", "@@log_error"},
		rows: [][]any{{
			testAt.Unix(), "3600", "/var/lib/mysql/", "/var/run/mysqld/mysqld.pid", "/var/run/mysqld/mysqld.sock", logError,
		}},
	}
}

type fakeProcesses struct {
	processes      []serverProcess
	foreignVisible bool
	container      bool
	unreadable     bool
}

func (f fakeProcesses) serverProcesses(context.Context) ([]serverProcess, bool, bool) {
	return f.processes, f.foreignVisible, !f.unreadable
}

func (f fakeProcesses) inContainer() bool { return f.container }

func TestMetadataRecordsEveryFlagTheSpecAsksFor(t *testing.T) {
	log := filepath.Join(t.TempDir(), "error.log")
	require.NoError(t, os.WriteFile(log, nil, 0o600))

	m := Collect(context.Background(), metadataServer("8.4.3", log), Target{Host: "db"}, testAt, fakeProcesses{foreignVisible: true})

	assert.Equal(t, "8.4.3", m.Version)
	assert.Equal(t, VariantMySQL, m.MySQLVariant)
	assert.Equal(t, "2026-10-27T09:00:00.123Z", m.ServerUTC)
	assert.Equal(t, sessionVariableNames(VariantMySQL), m.AgentSessionVariables)
	assert.Equal(t, "3600", m.UptimeSeconds)
	assert.Equal(t, LogAccessDirect, m.LogAccess)
	assert.Equal(t, "true", m.HasCPUTimeInstrumentEnabled)
	assert.Equal(t, "true", m.HasStatementMemoryTracking)
	assert.Equal(t, "false", m.HasMemoryInstrumentsEnabled, "memory/performance_schema/% is always on and not counted")
	assert.Equal(t, "true", m.HasProcess)
	assert.Equal(t, "true", m.HasReplicationClient)
	assert.Equal(t, "true", m.HasPerformanceSchemaSelect)
	assert.Equal(t, "0.992", m.InnodbTablesShare)
	assert.Equal(t, "MyISAM:1", m.OtherEngines)
	assert.Contains(t, m.SettingsUnavailable, "hostname", "a variable not returned is named, never guessed")
}

func TestMetadataSaysWhyTheLogDidNotOpen(t *testing.T) {
	dir := t.TempDir()

	denied := filepath.Join(dir, "error.log")
	require.NoError(t, os.WriteFile(denied, nil, 0o000))

	if os.Geteuid() == 0 {
		t.Skip("root opens a 0000 file")
	}

	for log, want := range map[string]string{
		filepath.Join(dir, "missing.log"): logOpenNotFound,
		denied:                            logOpenPermissionDenied,
	} {
		m := Collect(context.Background(), metadataServer("8.4.3", log), Target{}, testAt, fakeProcesses{})

		assert.Equal(t, LogAccessNone, m.LogAccess, log)
		assert.Equal(t, logReasonUnreadable, m.LogAccessReason, log)
		assert.Equal(t, want, m.LogOpenError, log)
	}
}

func TestMetadataGatesTheStatementColumnsOnVersion(t *testing.T) {
	m := Collect(context.Background(), metadataServer("8.0.27", "stderr"), Target{}, testAt, fakeProcesses{})

	assert.Equal(t, "false", m.HasCPUTimeInstrumentEnabled, "sum_cpu_time is 8.0.28")
	assert.Equal(t, cpuReasonVersion, m.CPUTimeReason)
	assert.Equal(t, "false", m.HasStatementMemoryTracking, "max_total_memory is 8.0.31")
	assert.Equal(t, LogAccessNone, m.LogAccess)
	assert.Equal(t, logReasonStderr, m.LogAccessReason, "the official image's default writes no file")
}

func TestMetadataSaysWhyCPUTimeIsNotCounted(t *testing.T) {
	q := metadataServer("8.0.46", "stderr")
	q.results = append([]fakeMatch{{"performance_schema.setup_consumers", fakeResult{
		columns: []string{"cpu", "global", "thread", "digest", "timed", "mem_on", "mem_all"},
		rows:    [][]any{{"NO", "YES", "YES", "YES", 12, 76, 502}},
	}}}, q.results...)

	m := Collect(context.Background(), q, Target{}, testAt, fakeProcesses{})

	assert.Equal(t, "false", m.HasCPUTimeInstrumentEnabled)
	assert.Equal(t, cpuReasonConsumers, m.CPUTimeReason)
	assert.Equal(t, "true", m.HasMemoryInstrumentsEnabled)
}

func TestMetadataSaysPerformanceSchemaIsOff(t *testing.T) {
	q := metadataServer("8.4.13", "stderr")
	q.results = append([]fakeMatch{{"SHOW GLOBAL VARIABLES", fakeResult{
		columns: []string{"Variable_name", "Value"},
		rows:    [][]any{{"performance_schema", "OFF"}},
	}}}, q.results...)

	m := Collect(context.Background(), q, Target{}, testAt, fakeProcesses{})

	assert.Equal(t, "OFF", m.PerformanceSchema)
	assert.Equal(t, "false", m.HasCPUTimeInstrumentEnabled)
	assert.Equal(t, cpuReasonPerformanceSchemaOff, m.CPUTimeReason, "not consumers_off: the setup tables are empty")
	assert.Equal(t, "false", m.HasMemoryInstrumentsEnabled)
	assert.Equal(t, "true", m.HasStatementMemoryTracking, "the columns exist")
	assert.Zero(t, q.count("setup_consumers"), "nothing to read in an empty table")
}

func TestMetadataRecordsARefusedProbeAndKeepsTheRest(t *testing.T) {
	q := metadataServer("8.4.3", "stderr")
	q.results = append([]fakeMatch{{"performance_schema.setup_consumers", fakeResult{
		err: serverError(errTableAccess, "SELECT command denied to user 'yc'@'%' for table 'setup_consumers'"),
	}}}, q.results...)

	m := Collect(context.Background(), q, Target{}, testAt, fakeProcesses{})

	assert.Contains(t, m.CapabilitiesError, "SELECT command denied")
	assert.Empty(t, m.HasCPUTimeInstrumentEnabled, "not read is empty, never false")
	assert.Equal(t, "true", m.HasProcess)
}

func TestErrorLogResolvesAsTheServerWould(t *testing.T) {
	tests := []struct{ logError, datadir, want, reason string }{
		{"/var/log/mysql/error.log", "/var/lib/mysql/", "/var/log/mysql/error.log", ""},
		{"./db1.err", "/var/lib/mysql/", "/var/lib/mysql/db1.err", ""},
		{"stderr", "/var/lib/mysql/", "", logReasonStderr},
		{"./db1.err", "", "", logReasonNoDatadir},
	}

	for _, tt := range tests {
		got, reason := resolveErrorLog(tt.logError, tt.datadir)
		assert.Equal(t, tt.want, got, tt.logError)
		assert.Equal(t, tt.reason, reason, tt.logError)
	}
}

func TestSameHostIsTheServersOwnStart(t *testing.T) {
	started := testAt.Add(-time.Hour)

	tests := []struct {
		name    string
		procs   fakeProcesses
		verdict string
		reason  string
	}{
		{"a mysqld that started when the server did", fakeProcesses{
			processes: []serverProcess{{pid: 7, started: started.Add(800 * time.Millisecond)}}, foreignVisible: true,
		}, "yes", ""},
		{"another server on this machine", fakeProcesses{
			processes: []serverProcess{{pid: 7, started: started.Add(-time.Hour)}}, foreignVisible: true,
		}, "no", hostReasonStartMismatch},
		{"a mysqld an entrypoint exec'd: older than the server, its threads are not", fakeProcesses{
			processes: []serverProcess{{
				pid: 1, started: started.Add(-6600 * time.Millisecond), threadsStarted: started.Add(380 * time.Millisecond),
			}}, foreignVisible: true,
		}, "yes", ""},
		{"another server's threads are as old as it is", fakeProcesses{
			processes:      []serverProcess{{pid: 7, started: started.Add(-time.Hour), threadsStarted: started.Add(-time.Hour)}},
			foreignVisible: true,
		}, "no", hostReasonStartMismatch},
		{"a process younger than the server is not it, whatever its threads", fakeProcesses{
			processes:      []serverProcess{{pid: 7, started: started.Add(time.Hour), threadsStarted: started}},
			foreignVisible: true,
		}, "no", hostReasonStartMismatch},
		{"no server here at all", fakeProcesses{foreignVisible: true}, "no", hostReasonNoServerProcess},
		{"hidden processes prove nothing", fakeProcesses{}, "unknown", hostReasonForeignProcesses},
		{"a container cannot see the host", fakeProcesses{container: true, foreignVisible: true}, "unknown", hostReasonContainer},
		{"no process table", fakeProcesses{unreadable: true}, "unknown", hostReasonProcessesUnread},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answer, _ := decideSameHost(context.Background(), sameHostFacts{serverStart: started}, tt.procs, sameHostMatch{})

			assert.Equal(t, tt.verdict, answer.OnDBHost)
			assert.Equal(t, tt.reason, answer.Reason)
		})
	}
}

func statLine(pid int, comm string, ticks int) string {
	return fmt.Sprintf("%d (%s) S %s %d 0 0\n", pid, comm, strings.TrimSpace(strings.Repeat("0 ", 18)), ticks)
}

func TestTheFirstThreadsStartIsReadFromProc(t *testing.T) {
	proc := t.TempDir()

	write := func(path, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	// As on my84-perms: pid 1 an exec'd entrypoint, its first thread 6.62s younger.
	write(filepath.Join(proc, "1", "stat"), statLine(1, "mysqld", 1000))
	write(filepath.Join(proc, "1", "task", "1", "stat"), statLine(1, "mysqld", 1000))
	write(filepath.Join(proc, "1", "task", "214", "stat"), statLine(214, "ib_io_rd-1", 1663))
	write(filepath.Join(proc, "1", "task", "213", "stat"), statLine(213, "ib (io) ibuf", 1662))
	write(filepath.Join(proc, "1", "task", "250", "stat"), statLine(250, "connection", 9000))

	started := testAt.Add(-time.Hour)

	assert.Equal(t, started.Add(6620*time.Millisecond), firstThreadStart(proc, 1, started))
	assert.True(t, firstThreadStart(proc, 2, started).IsZero(), "no such process")

	write(filepath.Join(proc, "3", "stat"), statLine(3, "mysqld", 50))
	write(filepath.Join(proc, "3", "task", "3", "stat"), statLine(3, "mysqld", 50))
	assert.True(t, firstThreadStart(proc, 3, started).IsZero(), "no thread but the first")

	answer, _ := decideSameHost(context.Background(), sameHostFacts{serverStart: testAt.Add(-time.Hour)}, fakeProcesses{
		processes:      []serverProcess{{pid: 1, started: testAt.Add(-3607 * time.Second), threadsStarted: testAt.Add(-3600 * time.Second)}},
		foreignVisible: true,
	}, sameHostMatch{})

	assert.Equal(t, "yes", answer.OnDBHost)
	assert.Equal(t, hostConfirmedByThreadStart, answer.By)
}

func TestADeclarationRaisesOnlyAnUnknown(t *testing.T) {
	collector := NewMetadata(Target{}, "test", testAt, "")
	collector.DeclareOnDBHost(true)
	collector.collected.AgentOnDBHost, collector.collected.AgentOnDBHostReason = "unknown", hostReasonContainer

	m := collector.ResolveHostDecision()
	assert.Equal(t, "yes", m.AgentOnDBHost)
	assert.Equal(t, hostConfirmedByConfigured, m.AgentOnDBHostBy)
	assert.Empty(t, m.AgentOnDBHostReason, "a yes the declaration gives has no reason")
	assert.Equal(t, "captured", m.HostArtifacts)

	collector.collected.AgentOnDBHost = "no"
	m = collector.ResolveHostDecision()
	assert.True(t, m.DeclarationContradicted, "a measurement wins")
	assert.Equal(t, "skipped", m.HostArtifacts)
}

func TestTheTargetBlockSurvivesARefusedConnection(t *testing.T) {
	collector := NewMetadata(Target{ID: "orders", Host: "db", Port: 3306, Username: "yc", Password: "s3cret",
		TLS: TLS{Verify: true, CAFile: "/etc/ca.pem"}}, "1.2.3", testAt, "all")

	var out bytes.Buffer

	require.NoError(t, collector.WriteOpening(&out, SampleContext{At: testAt}))

	assert.Contains(t, out.String(), "target_tls_mode,verify\n")
	assert.Contains(t, out.String(), "target_tls_ca_file,/etc/ca.pem\n")
	assert.Contains(t, out.String(), "explain_mode,all\n")
	assert.NotContains(t, out.String(), "s3cret")
}

func TestSameHostTakesTheServersStartFromItsOwnClock(t *testing.T) {
	row := sameHostRow{
		serverClock: "1793441395",
		uptime:      "14",
		datadir:     "/var/lib/mysql/",
		logError:    "./db1.err",
	}

	facts := row.facts()

	assert.Equal(t, time.Unix(1793441381, 0), facts.serverStart)
	assert.Equal(t, "/var/lib/mysql/db1.err", facts.logPath)
	assert.True(t, sameHostRow{serverClock: "1793441395"}.facts().serverStart.IsZero(), "Uptime not read")
	assert.True(t, sameHostRow{uptime: "14"}.facts().serverStart.IsZero(), "the server's clock not read")
}

func TestSameHostEvidenceIsWhatThisMachineShows(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "mysqld.pid")
	log := filepath.Join(dir, "error.log")

	require.NoError(t, os.WriteFile(pidFile, []byte("2817\n"), 0o600))
	require.NoError(t, os.WriteFile(log, nil, 0o600))

	facts := sameHostFacts{pidFile: pidFile, socket: filepath.Join(dir, "mysqld.sock"), logPath: log}

	assert.Equal(t, []string{evidencePidFile, evidenceLogFile}, sameHostEvidence(facts, 2817))
	assert.Equal(t, []string{evidenceLogFile}, sameHostEvidence(facts, 1), "the pid file names another process")
	assert.Empty(t, sameHostEvidence(sameHostFacts{}, 2817), "the server named no file")
}

// blockingProcesses' process read waits until its context ends, then reports the
// table, and sends the deadline it was given to deadlines unless that is nil.
type blockingProcesses struct {
	fakeProcesses

	deadlines chan time.Time
}

func (h blockingProcesses) serverProcesses(ctx context.Context) ([]serverProcess, bool, bool) {
	if h.deadlines != nil {
		deadline, _ := ctx.Deadline()
		h.deadlines <- deadline
	}

	<-ctx.Done()

	return h.processes, h.foreignVisible, true
}

// contextIgnoringProcesses' process read ignores its context, as a read of /proc can.
type contextIgnoringProcesses struct {
	fakeProcesses

	release chan struct{}
}

func (u contextIgnoringProcesses) serverProcesses(context.Context) ([]serverProcess, bool, bool) {
	<-u.release

	return nil, false, false
}

func shortContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	t.Cleanup(cancel)

	return ctx
}

func TestSameHostCheckRunsOutOfTimeAsUnknown(t *testing.T) {
	started := testAt.Add(-time.Hour)
	inspect := blockingProcesses{fakeProcesses: fakeProcesses{
		processes: []serverProcess{{pid: 7, started: started}}, foreignVisible: true,
	}}

	begun := time.Now()
	answer := checkSameHost(shortContext(t), sameHostFacts{serverStart: started}, inspect)

	assert.Less(t, time.Since(begun), 5*time.Second, "the check returns when its time is up")
	assert.Equal(t, "unknown", answer.OnDBHost)
	assert.Equal(t, hostReasonProbeTimeout, answer.Reason)
	assert.Empty(t, answer.By)
}

// checkSameHost runs one check with a checker of its own.
func checkSameHost(ctx context.Context, f sameHostFacts, inspect processLister) dbcore.SameHostAnswer {
	return (&sameHostChecker{inspect: inspect}).check(ctx, f)
}

func TestSameHostCheckerFindsItsMatchAgainAfterTheClockMovesTheProcessesStart(t *testing.T) {
	started := testAt.Add(-time.Hour)
	facts := sameHostFacts{serverStart: started}
	server := func(gap time.Duration) fakeProcesses {
		return fakeProcesses{processes: []serverProcess{{pid: 7, ticks: 4200, started: started.Add(gap)}}, foreignVisible: true}
	}

	checker := &sameHostChecker{inspect: server(90 * time.Millisecond)}
	require.Equal(t, "yes", checker.check(context.Background(), facts).OnDBHost)

	// The boot time the process's start is worked out from has since moved by 3 seconds.
	checker.inspect = server(-3 * time.Second)
	again := checker.check(context.Background(), facts)

	assert.Equal(t, "yes", again.OnDBHost, "the same process, by its pid and its start in ticks")
	assert.Equal(t, hostConfirmedByStartTime, again.By, "by the test that matched it first")
	assert.Equal(t, hostReasonStartMismatch, checkSameHost(context.Background(), facts, server(-3*time.Second)).Reason,
		"compared by times alone")
}

func TestSameHostDecisionComparesTimesAgainWhereItsMatchIsNotTheSame(t *testing.T) {
	started := testAt.Add(-time.Hour)
	matched := sameHostMatch{serverStart: started, pid: 7, ticks: 4200, by: hostConfirmedByStartTime}
	moved := started.Add(-3 * time.Second)

	tests := []struct {
		name    string
		before  sameHostMatch
		facts   sameHostFacts
		process serverProcess
	}{
		{"another process with the pid", matched, sameHostFacts{serverStart: started}, serverProcess{pid: 7, ticks: 9100, started: moved}},
		{"another pid", matched, sameHostFacts{serverStart: started}, serverProcess{pid: 8, ticks: 4200, started: moved}},
		{"the server restarted", matched, sameHostFacts{serverStart: started.Add(time.Minute)}, serverProcess{pid: 7, ticks: 4200, started: moved}},
		{
			"no ticks to compare, where there is no /proc",
			sameHostMatch{serverStart: started, pid: 7, by: hostConfirmedByStartTime},
			sameHostFacts{serverStart: started},
			serverProcess{pid: 7, started: moved},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answer, match := decideSameHost(context.Background(), tt.facts,
				fakeProcesses{processes: []serverProcess{tt.process}, foreignVisible: true}, tt.before)

			assert.Equal(t, "no", answer.OnDBHost)
			assert.Equal(t, hostReasonStartMismatch, answer.Reason)
			assert.Zero(t, match)
		})
	}
}

func TestTheFullCaptureFindsTheCyclesMatchAgainAfterTheClockMovesTheProcessesStart(t *testing.T) {
	serverStart := testAt.Add(-time.Hour)

	collector := NewMetadata(Target{}, "test", testAt, "")
	collector.inspect = fakeProcesses{
		processes:      []serverProcess{{pid: 7, ticks: 4200, started: serverStart.Add(-3 * time.Second)}},
		foreignVisible: true,
	}
	collector.SetLastKnown(LastKnown{
		SameHost:      dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostYes, By: hostConfirmedByThreadStart},
		sameHostMatch: sameHostMatch{serverStart: serverStart, pid: 7, ticks: 4200, by: hostConfirmedByThreadStart},
	})

	var out bytes.Buffer
	require.NoError(t, collector.Sample(context.Background(), metadataServer("8.4.3", "stderr"), &out, testSample(1, 2)))

	m := collector.Collected()
	assert.Equal(t, "yes", m.AgentOnDBHost)
	assert.Equal(t, hostConfirmedByThreadStart, m.AgentOnDBHostBy, "measured again by the test that matched it, not carried")
	assert.Equal(t, dbcore.HostArtifactsCaptured, m.HostArtifacts)
}

func TestSameHostDecisionTakesNoTableReadAfterItsContextEnded(t *testing.T) {
	started := testAt.Add(-time.Hour)
	inspect := blockingProcesses{fakeProcesses: fakeProcesses{
		processes: []serverProcess{{pid: 7, started: started}}, foreignVisible: true,
	}}

	answer, _ := decideSameHost(shortContext(t), sameHostFacts{serverStart: started}, inspect, sameHostMatch{})

	assert.Equal(t, "unknown", answer.OnDBHost, "the table was read after the time ran out, so its match is not taken")
	assert.Equal(t, hostReasonProbeTimeout, answer.Reason)
}

func TestSameHostCheckReturnsAtItsLimitThoughAReadCannotStop(t *testing.T) {
	inspect := contextIgnoringProcesses{release: make(chan struct{})}
	t.Cleanup(func() { close(inspect.release) })

	begun := time.Now()
	answer := checkSameHost(shortContext(t), sameHostFacts{serverStart: testAt}, inspect)

	assert.Less(t, time.Since(begun), 5*time.Second, "the caller is not kept waiting on the read")
	assert.Equal(t, hostReasonProbeTimeout, answer.Reason)
}

func TestSameHostCheckHasALimitOfItsOwn(t *testing.T) {
	inspect := blockingProcesses{deadlines: make(chan time.Time, 1)}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	begun := time.Now()
	answer := checkSameHost(ctx, sameHostFacts{serverStart: testAt}, inspect)

	select {
	case deadline := <-inspect.deadlines:
		assert.WithinDuration(t, begun.Add(sameHostTimeout), deadline, time.Second,
			"the process read is bounded though the caller set no deadline")
	case <-time.After(5 * time.Second):
		t.Fatal("the process read never ran")
	}

	assert.Equal(t, hostReasonProbeTimeout, answer.Reason, "a check stopped by its caller has no answer either")
}

// countingProcesses' process read counts its calls and waits for release.
type countingProcesses struct {
	fakeProcesses

	release chan struct{}
	calls   atomic.Int32
}

func (c *countingProcesses) serverProcesses(context.Context) ([]serverProcess, bool, bool) {
	c.calls.Add(1)
	<-c.release

	return nil, false, false
}

func TestSameHostCheckerStartsNoSecondCheckWhileOneRuns(t *testing.T) {
	inspect := &countingProcesses{release: make(chan struct{})}
	checker := &sameHostChecker{inspect: inspect}
	facts := sameHostFacts{serverStart: testAt}

	assert.Equal(t, hostReasonProbeTimeout, checker.check(shortContext(t), facts).Reason)
	assert.Equal(t, hostReasonProbeTimeout, checker.check(context.Background(), facts).Reason,
		"the check before still waits on its read")
	assert.EqualValues(t, 1, inspect.calls.Load(), "no second read while the first has not returned")

	close(inspect.release)
	require.Eventually(t, func() bool { return !checker.running.Load() }, 5*time.Second, time.Millisecond)

	assert.Equal(t, hostReasonProcessesUnread, checker.check(context.Background(), facts).Reason)
	assert.EqualValues(t, 2, inspect.calls.Load(), "once the read returned, the next check reads again")
}

// startedAtTheFakeServersStart is a process table whose mysqld started 0.3s after the
// server metadataServer answers for.
var startedAtTheFakeServersStart = fakeProcesses{
	processes:      []serverProcess{{pid: 7, started: testAt.Add(-time.Hour).Add(300 * time.Millisecond)}},
	foreignVisible: true,
}

func TestCollectTakesTheServersStartFromItsOwnClock(t *testing.T) {
	now := testAt
	delay := 2500 * time.Millisecond
	q := slowQuerier{Querier: metadataServer("8.4.3", "stderr"), slow: "setup_consumers", delay: &delay, clock: &now}

	m := collect(context.Background(), q, Target{}, testAt, &sameHostChecker{inspect: startedAtTheFakeServersStart},
		func() time.Time { return now })

	assert.Equal(t, "yes", m.AgentOnDBHost, "a slow read after the uptime read does not move the server's start")
	assert.Equal(t, hostConfirmedByStartTime, m.AgentOnDBHostBy)
}

func TestCollectAnswersAfterASlowSameHostStatement(t *testing.T) {
	now := testAt
	delay := 2500 * time.Millisecond
	q := slowQuerier{
		Querier: metadataServer("8.4.3", "stderr"), slow: "performance_schema.global_status", delay: &delay, clock: &now,
	}

	m := collect(context.Background(), q, Target{}, testAt, &sameHostChecker{inspect: startedAtTheFakeServersStart},
		func() time.Time { return now })

	assert.Equal(t, "3600", m.UptimeSeconds)
	assert.Equal(t, "yes", m.AgentOnDBHost, "the server took its clock and Uptime when it began the statement")
	assert.Equal(t, hostConfirmedByStartTime, m.AgentOnDBHostBy)
}

func TestASlowSameHostStatementStillContradictsADeclaration(t *testing.T) {
	now := testAt
	delay := 2500 * time.Millisecond
	q := slowQuerier{
		Querier: metadataServer("8.4.3", "stderr"), slow: "performance_schema.global_status", delay: &delay, clock: &now,
	}

	collector := NewMetadata(Target{}, "test", testAt, "")
	collector.inspect = fakeProcesses{foreignVisible: true}
	collector.DeclareOnDBHost(true)

	var out bytes.Buffer
	require.NoError(t, collector.Sample(context.Background(), q, &out, SampleContext{Clock: func() time.Time { return now }}))

	m := collector.Collected()
	assert.Equal(t, "no", m.AgentOnDBHost, "no mysqld runs on this machine")
	assert.Equal(t, hostReasonNoServerProcess, m.AgentOnDBHostReason)
	assert.True(t, m.DeclarationContradicted)
	assert.Equal(t, "skipped", m.HostArtifacts, "host data stays off")
}

func TestCollectReadsUptimeFromInformationSchemaOnMariaDB(t *testing.T) {
	q := metadataServer("10.11.6-MariaDB-1:10.11.6+maria~ubu2204", "stderr")
	q.results = append([]fakeMatch{{"information_schema.GLOBAL_STATUS", sameHostResult("stderr")}}, q.results...)

	m := Collect(context.Background(), q, Target{}, testAt, startedAtTheFakeServersStart)

	assert.Equal(t, "3600", m.UptimeSeconds)
	assert.Equal(t, 1, q.count("information_schema.GLOBAL_STATUS"))
	assert.Zero(t, q.count("performance_schema.global_status"), "MariaDB has no Uptime row there")
}

func TestCollectStopsTheSameHostCheckWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	m := Collect(ctx, metadataServer("8.4.3", "stderr"), Target{}, testAt, startedAtTheFakeServersStart)

	assert.Equal(t, "3600", m.UptimeSeconds, "the statement was read, so only the check was cut short")
	assert.Equal(t, "unknown", m.AgentOnDBHost)
	assert.Equal(t, hostReasonProbeTimeout, m.AgentOnDBHostReason)
}

func TestHostCaptureHintCoversEveryReason(t *testing.T) {
	for _, reason := range []string{
		hostReasonNoConnection,
		hostReasonUptimeUnread,
		hostReasonProcessesUnread,
		hostReasonContainer,
		hostReasonNoServerProcess,
		hostReasonStartMismatch,
		hostReasonForeignProcesses,
		hostReasonProbeTimeout,
	} {
		assert.NotEmpty(t, HostCaptureHint(reason), "reason %q has no line for the agent log", reason)
	}

	assert.Empty(t, HostCaptureHint(""), "a yes carries no reason and needs no hint")
}

func TestHostCaptureHintSomeConnectedChangesOnlyNoConnection(t *testing.T) {
	for _, reason := range []string{
		hostReasonUptimeUnread,
		hostReasonProcessesUnread,
		hostReasonContainer,
		hostReasonNoServerProcess,
		hostReasonStartMismatch,
		hostReasonForeignProcesses,
		hostReasonProbeTimeout,
		"",
	} {
		assert.Equal(t, HostCaptureHint(reason), HostCaptureHintSomeConnected(reason), "reason %q", reason)
	}

	hint := HostCaptureHintSomeConnected(hostReasonNoConnection)
	assert.Contains(t, hint, "though others opened")
	assert.NotContains(t, hint, "is down", "the database answered on the other connections")
}
