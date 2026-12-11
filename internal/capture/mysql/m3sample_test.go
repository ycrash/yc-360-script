package mysql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// steppedStatements times a cycle's statements 2 ms apart from its scheduled start.
func steppedStatements(at time.Time) func() time.Time {
	reads := 0

	return func() time.Time {
		reads++

		return at.Add(time.Duration(reads) * 2 * time.Millisecond)
	}
}

// testServerStart is when the M3 tests' server started: 1,494,051 seconds of Uptime
// before testCycleStart.
var testServerStart = testCycleStart.Add(-1494051 * time.Second)

// testVolume is a 1 TiB volume with 402,653,184,000 bytes used.
var testVolume = dbcore.VolumeUsage{Total: 1099511627776, Available: 696858443776}

// onTheDatabasesHost is a process table with the server's mysqld, started 0.4s after
// the server's own start.
var onTheDatabasesHost = fakeProcesses{
	processes:      []serverProcess{{pid: 2817, started: testServerStart.Add(400 * time.Millisecond)}},
	foreignVisible: true,
}

// onAnotherMachine is a process table with no database server in it.
var onAnotherMachine = fakeProcesses{foreignVisible: true}

// newM3HeldConn answers the sample's statements for a server started at
// testServerStart, whose monitoring user has two sessions under a limit of six.
func newM3HeldConn() *fakeHeldConn {
	conn := newFakeHeldConn()
	conn.on("performance_schema.global_status", m3SameHostResult())
	conn.on("monitoring_user_sessions", fakeResult{
		columns: []string{"monitoring_user_sessions", "monitoring_user_limit"}, rows: [][]any{{2, 6}},
	})

	return conn
}

// m3SameHostResult is the same-host statement's result at testCycleStart, for a server
// that started at testServerStart.
func m3SameHostResult() fakeResult {
	return fakeResult{
		columns: []string{"UNIX_TIMESTAMP()", "uptime", "@@datadir", "@@pid_file", "@@socket", "@@log_error"},
		rows: [][]any{{
			testCycleStart.Unix(), "1494051", "/srv/mysql/data/", "/srv/mysql/data/db-prod-02.pid", "/srv/mysql/mysql.sock",
			"/srv/mysql/log/error.log",
		}},
	}
}

func testSamplerOptions() SamplerOptions {
	return SamplerOptions{Interval: time.Minute, YC360Version: "3.6.1", Runner: "runner-01"}
}

// testSamplerWith returns a one-minute sampler that connects through dial and checks
// inspect, with fixed names, clocks, runner load and volumes, whose attempts answer.
func testSamplerWith(dial dialFunc, inspect processLister) *Sampler {
	sampler := newSampler(testMonitorTarget(), testSamplerOptions(), dial, inspect)
	sampler.Monitor.NewCaptureID = func() string { return testCaptureID }
	sampler.Monitor.StatementClock = steppedStatements
	sampler.Now = func() time.Time { return testCycleStart }
	attemptTo(sampler, &testAttempts{})

	for _, block := range sampler.Blocks {
		switch b := block.(type) {
		case *dbcore.SameHostBlock[Querier, Facts]:
			b.RunnerHealth = func() (string, string) { return "0.42", "1.5" }
		case *dbcore.HostVolumesBlock[Querier, Facts]:
			b.Usage = func(string) (dbcore.VolumeUsage, error) { return testVolume, nil }
		}
	}

	return sampler
}

// setVolumeDirectories gives sampler's host_volumes block a data directory and a binary
// log directory to measure, as the server's facts name them.
func setVolumeDirectories(sampler *Sampler) {
	for _, block := range sampler.Blocks {
		if volumes, ok := block.(*dbcore.HostVolumesBlock[Querier, Facts]); ok {
			volumes.Directories.Set([]dbcore.VolumeDirectory{
				{Name: "datadir", Path: "/srv/mysql/data/"},
				{Name: "binary_log", Path: "/srv/mysql/binlog"},
			})
		}
	}
}

// testAttempts answers a health check: each attempt takes the next refusal, or connects
// in 3.2ms and answers in 0.4ms, on a clock that starts at the cycle's scheduled start.
type testAttempts struct {
	refusals []error

	now       time.Time
	conns     []*fakeAttemptConn
	attempted bool
}

// fakeAttemptConn is an attempt's connection: it answers healthCheckSQL.
type fakeAttemptConn struct {
	attempts *testAttempts
	sent     []string
	closed   bool
}

func (c *fakeAttemptConn) Query(_ context.Context, query string) (Rows, error) {
	c.sent = append(c.sent, query)
	c.attempts.now = c.attempts.now.Add(400 * time.Microsecond)

	if query != healthCheckSQL {
		return nil, errors.New("unexpected statement: " + query)
	}

	return &fakeRows{columns: []string{"1"}, rows: [][]any{{1}}}, nil
}

func (c *fakeAttemptConn) Close(context.Context) error {
	c.closed = true

	return nil
}

func (a *testAttempts) dial(context.Context) (Querier, dbcore.Closer, error) {
	a.attempted = true
	a.now = a.now.Add(3200 * time.Microsecond)

	if len(a.refusals) > 0 {
		err := a.refusals[0]
		a.refusals = a.refusals[1:]

		return nil, nil, err
	}

	conn := &fakeAttemptConn{attempts: a}
	a.conns = append(a.conns, conn)

	return conn, conn, nil
}

func (a *testAttempts) clock(at time.Time) func() time.Time {
	a.now = at
	a.attempted = false

	return func() time.Time { return a.now }
}

// after moves the clock on by d, except before a cycle's first attempt: that waits for
// the cycle's own dial, which ends at once here, so its timer never fires.
func (a *testAttempts) after(d time.Duration) <-chan time.Time {
	if !a.attempted {
		return nil
	}

	a.now = a.now.Add(d)

	waited := make(chan time.Time, 1)
	waited <- a.now

	return waited
}

// attemptTo makes sampler's health check attempts go to attempts.
func attemptTo(sampler *Sampler, attempts *testAttempts) {
	for _, block := range sampler.Blocks {
		if check, ok := block.(*dbcore.HealthCheckBlock[Querier, Facts]); ok {
			check.Dial, check.Clock, check.After = attempts.dial, attempts.clock, attempts.after
		}
	}
}

func sampleOnce(t *testing.T, sampler *Sampler, at time.Time) (dbcore.SampleResult, string) {
	t.Helper()

	var file bytes.Buffer

	result, err := sampler.Sample(context.Background(), at, 0, &file, nil)
	require.NoError(t, err)

	return result, file.String()
}

// oneRowBlock reads one row through the held connection.
type oneRowBlock struct{}

func (oneRowBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: "one_row", NeedsConnection: true}
}

func (oneRowBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	start := c.Sample.Now()

	rows, err := c.Querier.Query(ctx, "SELECT 1 AS one")
	if err != nil {
		return dbcore.SampleHeader{}, err
	}
	defer rows.Close()

	_, err = io.WriteString(body, "one\n1\n")

	return dbcore.SampleHeader{
		Reads:  dbcore.Span{Start: start, End: c.Sample.Now()},
		Status: dbcore.StatusOK,
		Rows:   1,
	}, err
}

func TestSamplerRefusedForTooManyConnections(t *testing.T) {
	sampler := testSamplerWith(refuseWith(tooManyConnections()), onTheDatabasesHost)
	attemptTo(sampler, &testAttempts{refusals: []error{tooManyConnections(), tooManyConnections(), tooManyConnections()}})

	result, file := sampleOnce(t, sampler, testCycleStart)

	assertGoldens(t, map[string]string{M3FileName: file}, "connect_failed")
	assert.Equal(t, StatusConnectFailed, result.Status)
	require.NotNil(t, result.Report)
	assert.Contains(t, result.Report.Message("MySQL"), "Each cycle tries again")
}

func TestSamplerWritesAConnectedCycleBetweenItsOpeningAndClosingLines(t *testing.T) {
	conn := newFakeHeldConn()
	conn.on("SELECT 1 AS one", fakeResult{columns: []string{"one"}, rows: [][]any{{1}}})

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)
	sampler.Blocks = []dbcore.SampleBlock[Querier, Facts]{oneRowBlock{}}

	var file bytes.Buffer

	result, err := sampler.Sample(context.Background(), testCycleStart, 0, &file, nil)
	require.NoError(t, err)

	assert.Equal(t, StatusComplete, result.Status)
	assert.Equal(t, strings.Join([]string{
		"# engine=mysql source=my_m3 v=1 format=csv scope=cluster db=orders_db status=started schedule=periodic " +
			"interval=60s samples_expected=1 ts=2026-11-16T09:12:00.000Z",
		"# capture_id=" + testCaptureID + " target_id=orders-primary engine=mysql engine_version=8.4.13 v=1 format=csv " +
			"db=orders_db",
		"# sample_id=1 source=one_row start_ts=2026-11-16T09:12:00.002Z end_ts=2026-11-16T09:12:00.004Z duration_ms=2 " +
			"status=OK rows=1 truncated=false scope=cluster ts=2026-11-16T09:12:00.000Z",
		"one",
		"1",
		"# engine=mysql source=my_m3 v=1 format=csv scope=cluster db=orders_db status=complete samples_expected=1 " +
			"samples_written=1 cycles_skipped=0 ts=2026-11-16T09:12:00.006Z",
		"",
	}, "\n"), file.String())
}

func TestSamplerWithNoReadClosesPartial(t *testing.T) {
	sampler := testSamplerWith(dialTo(newM3HeldConn()), onAnotherMachine)

	result, _ := sampleOnce(t, sampler, testCycleStart)

	assert.Equal(t, StatusPartial, result.Status, "a cycle in which no read of the database succeeded")
	assert.Equal(t, 0, result.SamplesWritten)
}

func TestSamplerOnTheDatabasesHost(t *testing.T) {
	sampler := testSamplerWith(dialTo(newM3HeldConn()), onTheDatabasesHost)
	setVolumeDirectories(sampler)

	var answers []dbcore.SameHostAnswer

	var file bytes.Buffer

	_, err := sampler.Sample(context.Background(), testCycleStart, 0, &file, func(answer dbcore.SameHostAnswer) {
		answers = append(answers, answer)
	})
	require.NoError(t, err)

	assertGoldens(t, map[string]string{M3FileName: file.String()}, "on_host")
	require.Len(t, answers, 1)
	assert.Equal(t, dbcore.OnDBHostYes, answers[0].OnDBHost)
}

func TestSamplerOnAnotherMachine(t *testing.T) {
	sampler := testSamplerWith(dialTo(newM3HeldConn()), onAnotherMachine)
	setVolumeDirectories(sampler)

	_, file := sampleOnce(t, sampler, testCycleStart)

	assertGoldens(t, map[string]string{M3FileName: file}, "off_host")
	assert.NotContains(t, file, "source=host_volumes", "host data describes this machine, not the database's")
}

func TestSamplerCarriesTheAnswerThroughAnOutage(t *testing.T) {
	conn := newM3HeldConn()
	dials := []dialFunc{dialTo(conn), refuseWith(tooManyConnections())}
	sampler := testSamplerWith(func(ctx context.Context) (Querier, dbcore.Closer, error) {
		dial := dials[0]
		dials = dials[1:]

		return dial(ctx)
	}, onTheDatabasesHost)
	setVolumeDirectories(sampler)

	_, measured := sampleOnce(t, sampler, testCycleStart)
	require.Contains(t, measured, "agent_on_db_host_by,process_start_time\n")

	conn.lost = true

	result, carried := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))

	assert.Equal(t, StatusConnectFailed, result.Status)
	assertGoldens(t, map[string]string{M3FileName: carried}, "outage_on_host")
}

func TestSamplerReadsTheServersStartFromInformationSchemaOnMariaDB(t *testing.T) {
	conn := newM3HeldConn()
	conn.version = "10.11.6-MariaDB-1:10.11.6+maria~ubu2204"
	conn.results = append([]fakeMatch{{"information_schema.GLOBAL_STATUS", m3SameHostResult()}}, conn.results...)

	_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onTheDatabasesHost), testCycleStart)

	assert.Equal(t, 1, conn.count("information_schema.GLOBAL_STATUS"))
	assert.Zero(t, conn.count("performance_schema.global_status"), "MariaDB has no Uptime row there")
	assert.Contains(t, file, "agent_on_db_host,yes\n")
}

// slowQuerier moves clock on by delay while it answers a statement containing slow,
// as a server that stalls inside that statement does.
type slowQuerier struct {
	Querier

	slow  string
	delay *time.Duration
	clock *time.Time
}

func (q slowQuerier) Query(ctx context.Context, query string) (Rows, error) {
	if strings.Contains(query, q.slow) {
		*q.clock = q.clock.Add(*q.delay)
	}

	return q.Querier.Query(ctx, query)
}

// slowSameHostSampler is a sampler whose same-host statement takes delay by the cycle's
// statement clock.
func slowSameHostSampler(conn *fakeHeldConn, delay time.Duration) *Sampler {
	var now time.Time

	sampler := testSamplerWith(func(context.Context) (Querier, dbcore.Closer, error) {
		return slowQuerier{Querier: conn, slow: "performance_schema.global_status", delay: &delay, clock: &now}, conn, nil
	}, onTheDatabasesHost)
	sampler.Monitor.StatementClock = func(at time.Time) func() time.Time {
		now = at

		return func() time.Time {
			now = now.Add(2 * time.Millisecond)

			return now
		}
	}

	return sampler
}

func TestSamplerAnswersAfterASlowSameHostStatement(t *testing.T) {
	_, file := sampleOnce(t, slowSameHostSampler(newM3HeldConn(), 2500*time.Millisecond), testCycleStart)

	assert.Contains(t, file, "source=agent start_ts=2026-11-16T09:12:00.004Z end_ts=2026-11-16T09:12:02.506Z")
	assert.Contains(t, file, "agent_on_db_host,yes\n", "the server took its clock and Uptime when it began the statement")
}

func TestSamplerCarriesTheAnswerThroughAFailedSameHostStatement(t *testing.T) {
	for _, tt := range []struct {
		err    error
		status string
	}{
		{mysqlError(errQueryTimeout, "HY000", "Query execution was interrupted, maximum statement execution time exceeded"), "TIMEOUT"},
		{mysqlError(1105, "HY000", "Unknown error"), "ERROR"},
	} {
		t.Run(tt.status, func(t *testing.T) {
			conn := newM3HeldConn()
			sampler := testSamplerWith(dialTo(conn), onTheDatabasesHost)
			setVolumeDirectories(sampler)

			_, measured := sampleOnce(t, sampler, testCycleStart)
			require.Contains(t, measured, "agent_on_db_host_by,process_start_time\n")

			conn.results = append([]fakeMatch{{"performance_schema.global_status", fakeResult{err: tt.err}}}, conn.results...)

			_, failed := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))

			assert.Regexp(t, `source=agent start_ts=\S+ end_ts=\S+ duration_ms=\d+ status=`+tt.status+` `, failed)
			assert.Contains(t, failed, `error="`+tt.err.Error()+`"`)
			assert.Contains(t, failed, "agent_on_db_host,yes\nagent_on_db_host_by,carried\n")
			assert.Contains(t, failed, "source=host_volumes", "the carried yes still measures the volumes")
		})
	}
}

func TestSamplerSendsARefusedMonitoringUserStatementOnceARun(t *testing.T) {
	refused := mysqlError(errTableAccess, "42000", "SELECT command denied to user 'yc_monitor'@'10.0.0.5' for table 'threads'")

	first, second := newFakeHeldConn(), newFakeHeldConn()
	for _, conn := range []*fakeHeldConn{first, second} {
		conn.on("performance_schema.global_status", m3SameHostResult())
		conn.on("monitoring_user_sessions", fakeResult{err: refused})
	}

	conns := []*fakeHeldConn{first, second}
	sampler := testSamplerWith(func(context.Context) (Querier, dbcore.Closer, error) {
		conn := conns[0]
		conns = conns[1:]

		return conn, conn, nil
	}, onAnotherMachine)

	_, refusedCycle := sampleOnce(t, sampler, testCycleStart)

	assert.Contains(t, refusedCycle, "monitoring_user_sessions= monitoring_user_limit= reason=permission_denied "+
		"error=\"Error 1142 (42000): SELECT command denied to user 'yc_monitor'@'10.0.0.5' for table 'threads'\"")
	assert.Contains(t, refusedCycle, "source=health_check start_ts=2026-11-16T09:12:00.000Z end_ts=2026-11-16T09:12:00.003Z "+
		"duration_ms=3 status=OK", "a refusal is written as the full capture writes one")

	_, later := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))

	assert.Equal(t, 1, first.count("monitoring_user_sessions"), "the run remembers the refusal")
	assert.Contains(t, later, "monitoring_user_sessions= monitoring_user_limit= reason=permission_denied ts=",
		"each later cycle says why both are empty")
	assert.Contains(t, later, "source=health_check start_ts=2026-11-16T09:13:00.000Z end_ts=2026-11-16T09:13:00.003Z "+
		"duration_ms=3 status=OK")

	first.lost = true

	sampleOnce(t, sampler, testCycleStart.Add(2*time.Minute))

	assert.Equal(t, 1, second.count("monitoring_user_sessions"), "a new run tries it again")
}

func TestSamplerSendsAMonitoringUserStatementThatTimedOutAgainNextCycle(t *testing.T) {
	timedOut := mysqlError(errQueryTimeout, "HY000", "Query execution was interrupted, maximum statement execution time exceeded")

	conn := newM3HeldConn()
	conn.results = append([]fakeMatch{{"monitoring_user_sessions", fakeResult{err: timedOut}}}, conn.results...)
	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	_, first := sampleOnce(t, sampler, testCycleStart)

	assert.Contains(t, first, "monitoring_user_sessions= monitoring_user_limit= error=\""+timedOut.Error()+"\"")
	assert.Contains(t, first, "duration_ms=3 status=TIMEOUT")

	conn.results = conn.results[1:]

	_, next := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))

	assert.Equal(t, 2, conn.count("monitoring_user_sessions"), "a timeout is not remembered as a refusal")
	assert.Contains(t, next, "monitoring_user_sessions=2 monitoring_user_limit=6 ts=")
}

func TestSamplerLeavesTheMonitoringUserCountEmptyWithPerformanceSchemaOff(t *testing.T) {
	conn := newM3HeldConn()
	conn.performanceSchema = "0"
	conn.results = append([]fakeMatch{{"monitoring_user_sessions", fakeResult{
		columns: []string{"monitoring_user_sessions", "monitoring_user_limit"}, rows: [][]any{{0, 6}},
	}}}, conn.results...)

	_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

	assert.Contains(t, file, "monitoring_user_sessions= monitoring_user_limit=6 ts=",
		"an empty threads table counts nothing, so its 0 is not written")
}

func TestSamplerHealthCheckRunsItsStatementOnConnectionsOfItsOwn(t *testing.T) {
	conn := newM3HeldConn()
	attempts := &testAttempts{}

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)
	attemptTo(sampler, attempts)

	_, file := sampleOnce(t, sampler, testCycleStart)

	require.Len(t, attempts.conns, 1)
	assert.Equal(t, []string{healthCheckSQL}, attempts.conns[0].sent)
	assert.True(t, attempts.conns[0].closed)
	assert.Zero(t, conn.count(healthCheckSQL), "never on the held connection")
	assert.Contains(t, file, "attempts_made=1 attempts_not_made=0 monitoring_user_sessions=2 monitoring_user_limit=6")
}
