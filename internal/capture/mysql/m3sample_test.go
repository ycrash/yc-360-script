package mysql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"regexp"
	"slices"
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

// newM3HeldConn answers the sample's statements for an 8.4.13 primary started at
// testServerStart, with binary logging on, the setup_actors row in place and every
// consumer on, whose monitoring user has two sessions under a limit of six.
func newM3HeldConn() *fakeHeldConn {
	conn := newFakeHeldConn()
	conn.on("UNIX_TIMESTAMP()", m3SameHostResult())
	conn.on("monitoring_user_sessions", fakeResult{
		columns: []string{"monitoring_user_sessions", "monitoring_user_limit"}, rows: [][]any{{2, 6}},
	})
	conn.on("performance_schema.global_variables", m3Variables(nil))
	conn.on("AS agent_instrumented", fakeResult{columns: []string{"agent_instrumented"}, rows: [][]any{{"NO"}}})
	conn.on("SELECT NAME, ENABLED", fakeResult{
		columns: []string{"NAME", "ENABLED"},
		rows: [][]any{
			{"events_waits_current", "YES"},
			{"global_instrumentation", "YES"},
			{"statements_digest", "YES"},
			{"thread_instrumentation", "YES"},
		},
	})
	conn.on("'Questions'", fakeResult{
		columns: []string{"Variable_name", "Value"},
		rows: [][]any{
			{"Questions", "88123441"},
			{"Innodb_row_lock_waits", "4410"},
			{"Innodb_row_lock_time", "771230"},
			{"Uptime", "1494051"},
			{"Performance_schema_digest_lost", "0"},
			{"Performance_schema_thread_instances_lost", "0"},
		},
	})
	conn.on("events_statements_summary_global_by_event_name", fakeResult{
		columns: []string{"count_star", "sum_errors", "sum_timer_wait"},
		rows:    [][]any{{"88011230", "5521", "4112230011223344"}},
	})
	conn.on("INNODB_METRICS", fakeResult{
		columns: []string{"name", "count", "status"},
		rows:    [][]any{{"lock_deadlocks", 12, "enabled"}, {"lock_timeouts", 3, "enabled"}},
	})
	conn.on("performance_schema.setup_instruments", fakeResult{
		columns: []string{"wait_group", "instruments_enabled", "instruments_total"},
		rows:    [][]any{{"client", 7, 7}, {"io", 51, 51}, {"latch", 0, 342}},
	})
	conn.on("AS foreground_threads", fakeResult{
		columns: m3ThreadsCountsColumns,
		rows:    [][]any{{64, 11, 53, 0, 0, 3, 1, 6, 0, 1, 0, 64, 1, 4, 12, 9, 67}},
	})
	conn.on("performance_schema.session_connect_attrs", fakeResult{
		columns: append(slices.Clone(m3ThreadsByApplicationColumns), "rows_total"),
		rows: [][]any{
			{"inventory-sync", "inv_rw", "10.0.5.12", 8, 33, 0, 41, 2},
			{nil, "inv_ro", "10.0.5.30", 3, 20, 0, 23, 2},
		},
	})
	conn.on("WHERE DIGEST IS NOT NULL", fakeResult{
		columns: []string{
			"schema_name", "digest", "count_star", "sum_timer_wait", "first_seen", "digest_text", "digest_text_cut",
			"rows_total",
		},
		rows: [][]any{
			{
				"inventory", "44e35cee979ba420eb49a8471f852bbe15b403c89742704817dfbaace0d99dbb", "3100221", "297621216000000",
				"2026-10-30 02:12:44.118203", "SELECT `sku` , `qty` FROM `stock` WHERE `warehouse_id` = ? AND `sku` IN (...)", 0, 2,
			},
			{
				"inventory", "5344299ac677f3f400b670e8ad658b55519f1eca1283a638be4f85389ef979bf", "1400552", "30812144000000",
				"2026-10-30 02:12:09.550911", "UPDATE `stock` SET `qty` = `qty` - ? WHERE `sku` = ?", 0, 2,
			},
		},
	})
	conn.on("WHERE DIGEST IS NULL", fakeResult{columns: []string{"count_star", "sum_timer_wait"}})
	conn.on("SHOW REPLICA STATUS", fakeResult{columns: replicaStatusResultColumns})

	return conn
}

// m3Variables is newM3HeldConn's answer to the server variables' statement, with the
// values in changed in place of its own.
func m3Variables(changed map[string]string) fakeResult {
	values := map[string]string{
		"datadir":            "/srv/mysql/data/",
		"log_bin_basename":   "/srv/mysql/binlog/binlog",
		"log_error":          "/srv/mysql/log/error.log",
		"log_error_services": "log_filter_internal; log_sink_internal",
		"max_connections":    "151",
		"performance_schema": "ON",
		"read_only":          "OFF",
		"server_uuid":        "5f1c2f0e-9a43-11ef-8d21-0242ac120002",
		"version":            "8.4.13",
	}
	maps.Copy(values, changed)

	result := fakeResult{columns: []string{"VARIABLE_NAME", "VARIABLE_VALUE"}}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		result.rows = append(result.rows, []any{name, values[name]})
	}

	return result
}

// replicaStatusResultColumns are some of the columns SHOW REPLICA STATUS returns, in
// its order: the block takes six of them by name.
var replicaStatusResultColumns = []string{
	"Replica_IO_State", "Source_Host", "Replica_IO_Running", "Replica_SQL_Running", "Last_IO_Errno",
	"Last_SQL_Errno", "Seconds_Behind_Source", "Channel_Name",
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

func TestSamplerWhoseReadsAllFailedClosesPartialBesideBlocksThatReadNothing(t *testing.T) {
	failed := mysqlError(1105, "HY000", "Unknown error")

	conn := newM3HeldConn()
	conn.performanceSchema = "0"

	for _, statement := range []string{"performance_schema.global_variables", "'Questions'", "INNODB_METRICS", "SHOW REPLICA STATUS"} {
		conn.override(statement, fakeResult{err: failed})
	}

	result, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

	assert.Equal(t, StatusPartial, result.Status, "a block that writes performance_schema_off is not a read that succeeded")
	assert.Equal(t, 0, result.SamplesWritten)
	assert.Contains(t, file, "source=threads_counts start_ts= end_ts= duration_ms= status=OK rows=0 truncated=false "+
		"scope=cluster reason=performance_schema_off ts=")
}

// clockPastDeadlineAfter is a clock for the minute-long cycle that starts at: it reads
// at until conn is sent a statement containing contains, and the cycle's deadline after.
func clockPastDeadlineAfter(conn *fakeHeldConn, contains string, at time.Time) func() time.Time {
	return func() time.Time {
		if conn.count(contains) > 0 {
			return at.Add(time.Minute - dbcore.DeadlineMargin(time.Minute))
		}

		return at
	}
}

func TestSamplerDeadlineNamesOnlyTheReadsItKeptFromStarting(t *testing.T) {
	conn := newM3HeldConn()
	conn.performanceSchema = "0"

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)
	sampler.Now = clockPastDeadlineAfter(conn, "'Questions'", testCycleStart)

	result, file := sampleOnce(t, sampler, testCycleStart)

	assert.Equal(t, StatusDeadlineExceeded, result.Status)
	assert.Equal(t, []string{"innodb_metrics", "replica_status"}, result.BlocksNotRead,
		"the blocks that write performance_schema_off have nothing to read, so none was kept from it")
	assert.Zero(t, conn.count("INNODB_METRICS"))
	assert.Contains(t, file, "source=events_statements_summary_by_digest start_ts= end_ts= duration_ms= status=OK rows=0 "+
		"truncated=false scope=cluster reason=performance_schema_off ts=")
}

func TestSamplerOnTheDatabasesHost(t *testing.T) {
	sampler := testSamplerWith(dialTo(newM3HeldConn()), onTheDatabasesHost)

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
	conn.override("information_schema.GLOBAL_STATUS", m3SameHostResult())

	_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onTheDatabasesHost), testCycleStart)

	assert.Equal(t, 1, conn.count(mariadbSameHostFactsSQL))
	assert.Zero(t, conn.count(sameHostFactsSQL), "MariaDB has no Uptime row in performance_schema.global_status")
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
		return slowQuerier{Querier: conn, slow: "UNIX_TIMESTAMP()", delay: &delay, clock: &now}, conn, nil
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

			_, measured := sampleOnce(t, sampler, testCycleStart)
			require.Contains(t, measured, "agent_on_db_host_by,process_start_time\n")

			conn.override("UNIX_TIMESTAMP()", fakeResult{err: tt.err})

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

	first, second := newM3HeldConn(), newM3HeldConn()
	for _, conn := range []*fakeHeldConn{first, second} {
		conn.override("monitoring_user_sessions", fakeResult{err: refused})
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
	conn.override("monitoring_user_sessions", fakeResult{err: timedOut})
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
	conn.override("monitoring_user_sessions", fakeResult{
		columns: []string{"monitoring_user_sessions", "monitoring_user_limit"}, rows: [][]any{{0, 6}},
	})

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
	assert.NotContains(t, conn.sent, healthCheckSQL, "never on the held connection")
	assert.Contains(t, file, "attempts_made=1 attempts_not_made=0 monitoring_user_sessions=2 monitoring_user_limit=6")
}

func TestSamplerSendsEachStatementOnceACycleInReadOrder(t *testing.T) {
	conn := newM3HeldConn()

	sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

	assert.Equal(t, []string{
		identifySQL,
		sameHostFactsSQL,
		m3ServerVariablesSQL,
		m3OwnThreadSQL,
		m3ConsumersSQL,
		m3GlobalStatusSQL,
		m3StatementTotalsSQL,
		m3InnoDBMetricsSQL,
		m3WaitInstrumentsSQL,
		m3ThreadsCountsSQL,
		monitoringUserSQL,
		m3ThreadsByApplicationSQL,
		m3DigestOverflowSQL,
		m3DigestsSQL,
		"SHOW REPLICA STATUS",
	}, conn.sent)
}

func TestSamplerWithPerformanceSchemaOffAsksNoTableItsInstrumentsFill(t *testing.T) {
	conn := newM3HeldConn()
	conn.performanceSchema = "0"
	conn.override("performance_schema.global_variables", m3Variables(map[string]string{"performance_schema": "OFF"}))
	conn.override("monitoring_user_sessions", fakeResult{
		columns: []string{"monitoring_user_sessions", "monitoring_user_limit"}, rows: [][]any{{0, 6}},
	})

	result, file := sampleOnce(t, testSamplerWith(dialTo(conn), onTheDatabasesHost), testCycleStart)

	assertGoldens(t, map[string]string{M3FileName: file}, "performance_schema_off")
	assert.Equal(t, StatusComplete, result.Status)

	for _, statement := range []string{
		"AS agent_instrumented", "SELECT NAME, ENABLED", "events_statements_summary_global_by_event_name",
		"performance_schema.setup_instruments", "AS foreground_threads", "performance_schema.session_connect_attrs",
		"WHERE DIGEST IS NOT NULL", "WHERE DIGEST IS NULL",
	} {
		assert.Zero(t, conn.count(statement), statement)
	}

	assert.Equal(t, 1, conn.count("'Questions'"), "global_status is read with performance_schema off")
	assert.Equal(t, 1, conn.count("INNODB_METRICS"))
	assert.Equal(t, 1, conn.count("SHOW REPLICA STATUS"))
}

// tableRefused is the refusal of a user with no grant on table.
func tableRefused(table string) fakeResult {
	return fakeResult{err: mysqlError(errTableAccess, "42000",
		"SELECT command denied to user 'yc_restricted'@'10.0.0.5' for table '"+table+"'")}
}

// refuseUserWithNoGrants makes conn refuse what MySQL refuses a user with no grants: every
// statement but the server's variables, global_status and the same-host statement.
func refuseUserWithNoGrants(conn *fakeHeldConn) {
	conn.override("AS agent_instrumented", tableRefused("threads"))
	conn.override("SELECT NAME, ENABLED", tableRefused("setup_consumers"))
	conn.override("events_statements_summary_global_by_event_name", tableRefused("events_statements_summary_global_by_event_name"))
	conn.override("INNODB_METRICS", fakeResult{err: mysqlError(errSpecificAccess, "42000",
		"Access denied; you need (at least one of) the PROCESS privilege(s) for this operation")})
	conn.override("performance_schema.setup_instruments", tableRefused("setup_instruments"))
	conn.override("AS foreground_threads", tableRefused("threads"))
	conn.override("monitoring_user_sessions", tableRefused("threads"))
	conn.override("performance_schema.session_connect_attrs", tableRefused("threads"))
	conn.override("WHERE DIGEST IS NOT NULL", tableRefused("events_statements_summary_by_digest"))
	conn.override("WHERE DIGEST IS NULL", tableRefused("events_statements_summary_by_digest"))
	conn.override("SHOW REPLICA STATUS", fakeResult{err: mysqlError(errSpecificAccess, "42000",
		"Access denied; you need (at least one of) the SUPER, REPLICATION CLIENT privilege(s) for this operation")})
}

// refusedWithNoGrants are the statements refuseUserWithNoGrants refuses.
var refusedWithNoGrants = []string{
	"AS agent_instrumented", "SELECT NAME, ENABLED", "events_statements_summary_global_by_event_name", "INNODB_METRICS",
	"performance_schema.setup_instruments", "AS foreground_threads", "monitoring_user_sessions",
	"performance_schema.session_connect_attrs", "WHERE DIGEST IS NOT NULL", "WHERE DIGEST IS NULL", "SHOW REPLICA STATUS",
}

func TestSamplerSendsEachRefusedStatementOnceARun(t *testing.T) {
	first, second := newM3HeldConn(), newM3HeldConn()
	refuseUserWithNoGrants(first)
	refuseUserWithNoGrants(second)

	conns := []*fakeHeldConn{first, second}
	sampler := testSamplerWith(func(context.Context) (Querier, dbcore.Closer, error) {
		conn := conns[0]
		conns = conns[1:]

		return conn, conn, nil
	}, onTheDatabasesHost)

	result, refused := sampleOnce(t, sampler, testCycleStart)

	assertGoldens(t, map[string]string{M3FileName: refused}, "least_privilege")
	assert.Equal(t, StatusComplete, result.Status, "the variables and global_status were read")

	result, later := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))

	assertGoldens(t, map[string]string{M3FileName: later}, "least_privilege_later")
	assert.Equal(t, StatusComplete, result.Status)

	for _, statement := range refusedWithNoGrants {
		assert.Equal(t, 1, first.count(statement), "the run remembers the refusal of %s", statement)
	}

	assert.Equal(t, 2, first.count("performance_schema.global_variables"), "read again every cycle")
	assert.Equal(t, 2, first.count("'Questions'"))

	first.lost = true

	sampleOnce(t, sampler, testCycleStart.Add(2*time.Minute))

	for _, statement := range refusedWithNoGrants {
		assert.Equal(t, 1, second.count(statement), "a new run sends %s again", statement)
	}
}

func TestSamplerSendsAReadThatTimedOutAgainNextCycle(t *testing.T) {
	timedOut := mysqlError(errQueryTimeout, "HY000", "Query execution was interrupted, maximum statement execution time exceeded")

	conn := newM3HeldConn()
	conn.override("AS foreground_threads", fakeResult{err: timedOut})

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	result, first := sampleOnce(t, sampler, testCycleStart)

	assert.Equal(t, StatusComplete, result.Status, "a read that failed leaves the cycle complete")
	assert.Regexp(t, `source=threads_counts start_ts=\S+ end_ts=\S+ duration_ms=\d+ status=TIMEOUT rows=0 truncated=false `+
		`scope=cluster error="Error 3024 \(HY000\): Query execution was interrupted, maximum statement execution time exceeded" `+
		`ts=\S+\ntotal,active,`, first)

	conn.results = conn.results[1:]

	_, next := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))

	assert.Equal(t, 2, conn.count("AS foreground_threads"), "a timeout is not remembered as a refusal")
	assert.Regexp(t, `source=threads_counts start_ts=\S+ end_ts=\S+ duration_ms=\d+ status=OK rows=1 `, next)
}

// connectionClosingQuerier loses conn when it is sent a statement containing at, as
// when the server ends the session during that statement.
type connectionClosingQuerier struct {
	*fakeHeldConn

	at string
}

func (q connectionClosingQuerier) Query(ctx context.Context, query string) (Rows, error) {
	if strings.Contains(query, q.at) {
		q.lost, q.lossErr = true, errors.New("invalid connection: unexpected EOF")

		return nil, q.lossErr
	}

	return q.fakeHeldConn.Query(ctx, query)
}

func TestSamplerLeavesTheReadsAfterALostConnectionUnread(t *testing.T) {
	conn := newM3HeldConn()
	sampler := testSamplerWith(func(context.Context) (Querier, dbcore.Closer, error) {
		return connectionClosingQuerier{fakeHeldConn: conn, at: "WHERE DIGEST IS NOT NULL"}, conn, nil
	}, onTheDatabasesHost)

	result, file := sampleOnce(t, sampler, testCycleStart)

	assert.Equal(t, StatusConnectionLost, result.Status)
	assert.Equal(t, []string{"replica_status"}, result.BlocksNotRead)
	assert.Zero(t, conn.count("REPLICA STATUS"))
	assert.Contains(t, file, `status=ERROR rows=0 truncated=false scope=cluster rows_total= error="invalid connection: unexpected EOF"`,
		"the digest read failed with the connection; its count was not read")
	assert.Contains(t, file, " source=host_volumes ", "host_volumes needs no connection")
	assert.Contains(t, file, `connection_error="invalid connection: unexpected EOF" blocks_not_read=replica_status ts=`)
}

func TestSamplerSaysTruncatedWhereAListHadMoreRowsThanItWrote(t *testing.T) {
	conn := newM3HeldConn()
	conn.override("performance_schema.session_connect_attrs", fakeResult{
		columns: append(slices.Clone(m3ThreadsByApplicationColumns), "rows_total"),
		rows:    [][]any{{"inventory-sync", "inv_rw", "10.0.5.12", 8, 33, 0, 41, 51}},
	})

	_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

	assert.Regexp(t, `source=threads_by_application start_ts=\S+ end_ts=\S+ duration_ms=\d+ status=OK rows=1 truncated=true `+
		`scope=cluster rows_total=51 ts=`, file)
}

func TestSamplerForwardsSixReplicaStatusColumnsAsTheServerNamesThem(t *testing.T) {
	for _, tt := range []struct {
		version   string
		statement string
		columns   []string
		want      string
	}{
		{
			version:   "8.4.13",
			statement: "SHOW REPLICA STATUS",
			columns:   replicaStatusResultColumns,
			want: "Channel_Name,Seconds_Behind_Source,Replica_IO_Running,Replica_SQL_Running,Last_IO_Errno,Last_SQL_Errno\n" +
				",,Yes,No,0,1146\n",
		},
		{
			version:   "8.0.21",
			statement: "SHOW SLAVE STATUS",
			columns: []string{
				"Slave_IO_State", "Master_Host", "Slave_IO_Running", "Slave_SQL_Running", "Last_IO_Errno", "Last_SQL_Errno",
				"Seconds_Behind_Master", "Channel_Name",
			},
			want: "Channel_Name,Seconds_Behind_Master,Slave_IO_Running,Slave_SQL_Running,Last_IO_Errno,Last_SQL_Errno\n" +
				",,Yes,No,0,1146\n",
		},
	} {
		t.Run(tt.version, func(t *testing.T) {
			conn := newM3HeldConn()
			conn.version = tt.version
			conn.override(tt.statement, fakeResult{
				columns: tt.columns,
				rows:    [][]any{{"Waiting for source to send event", "10.0.5.1", "Yes", "No", 0, 1146, nil, ""}},
			})

			_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

			assert.Equal(t, 1, conn.count(tt.statement))
			assert.Regexp(t, `source=replica_status start_ts=\S+ end_ts=\S+ duration_ms=\d+ status=OK rows=1 truncated=false `+
				`scope=cluster replication_covered=async ts=\S+\n`+regexp.QuoteMeta(tt.want), file)
		})
	}
}

func TestSamplerNamesTheReplicaStatusColumnsAServerLacks(t *testing.T) {
	conn := newM3HeldConn()
	conn.override("SHOW REPLICA STATUS", fakeResult{columns: []string{
		"Slave_IO_State", "Master_Host", "Slave_IO_Running", "Slave_SQL_Running", "Last_IO_Errno", "Last_SQL_Errno",
		"Seconds_Behind_Master",
	}})

	_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

	assert.Contains(t, file, "replication_covered=async "+
		"unavailable=Channel_Name,Seconds_Behind_Source,Replica_IO_Running,Replica_SQL_Running ts=",
		"MariaDB names its columns as MySQL did before 8.0.22, and has no channel name there")
}

func TestServerBlockStopsAtAStatementThatFailedOtherThanByRefusal(t *testing.T) {
	failed := mysqlError(1105, "HY000", "Unknown error")

	conn := newM3HeldConn()
	conn.override("AS agent_instrumented", fakeResult{err: failed})

	_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

	assert.Zero(t, conn.count("SELECT NAME, ENABLED"), "the block stops at its first failure")
	assert.Regexp(t, `source=my_metadata_server start_ts=\S+ end_ts=\S+ duration_ms=\d+ status=ERROR rows=14 truncated=false `+
		`scope=cluster error="Error 1105 \(HY000\): Unknown error" ts=`, file)
	assert.Contains(t, file, "server_uuid,5f1c2f0e-9a43-11ef-8d21-0242ac120002\nagent_instrumented,\n"+
		"global_instrumentation_consumer,\n", "what was read before the failure is written")
}

func TestSamplerMeasuresTheVolumesLastNamedWhenTheVariablesFail(t *testing.T) {
	conn := newM3HeldConn()
	sampler := testSamplerWith(dialTo(conn), onTheDatabasesHost)

	_, named := sampleOnce(t, sampler, testCycleStart)
	require.Contains(t, named, "datadir,/srv/mysql/data,402653184000,1099511627776,\n"+
		"binary_log,/srv/mysql/binlog,402653184000,1099511627776,\n")

	conn.override("performance_schema.global_variables", fakeResult{err: mysqlError(1105, "HY000", "Unknown error")})

	_, unnamed := sampleOnce(t, sampler, testCycleStart.Add(time.Minute))

	assert.Contains(t, unnamed, "datadir,/srv/mysql/data,402653184000,1099511627776,\n"+
		"binary_log,/srv/mysql/binlog,402653184000,1099511627776,\n")
}

func TestSamplerMeasuresNoBinaryLogDirectoryWhereBinaryLoggingIsOff(t *testing.T) {
	conn := newM3HeldConn()
	conn.override("performance_schema.global_variables", m3Variables(map[string]string{"log_bin_basename": ""}))

	_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onTheDatabasesHost), testCycleStart)

	assert.Contains(t, file, "rows=1 truncated=false scope=cluster ts=2026-11-16T09:12:00.000Z\n"+
		"directory,path,used_bytes,total_bytes,error\ndatadir,/srv/mysql/data,402653184000,1099511627776,\n# engine=")
}

func TestSamplerCountsNoRefusedReadAsOneThatSucceededInAnyCycle(t *testing.T) {
	failed := fakeResult{err: mysqlError(1105, "HY000", "Unknown error")}

	for name, variables := range map[string]fakeResult{
		"variables failed":  failed,
		"variables refused": tableRefused("global_variables"),
	} {
		t.Run(name, func(t *testing.T) {
			conn := newM3HeldConn()
			refuseUserWithNoGrants(conn)
			conn.override("performance_schema.global_variables", variables)
			conn.override("'Questions'", failed)

			sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

			for i, start := range []time.Time{testCycleStart, testCycleStart.Add(time.Minute)} {
				result, _ := sampleOnce(t, sampler, start)

				assert.Equal(t, StatusPartial, result.Status, "cycle %d: every read was refused or failed", i+1)
				assert.Equal(t, 0, result.SamplesWritten, "cycle %d", i+1)
			}
		})
	}
}

func TestSamplerMeasuresNoVolumeWhereTheVariablesAreRefused(t *testing.T) {
	refused := tableRefused("global_variables")

	conn := newM3HeldConn()
	conn.override("performance_schema.global_variables", refused)
	conn.override("AS agent_instrumented", tableRefused("threads"))
	conn.override("SELECT NAME, ENABLED", tableRefused("setup_consumers"))

	sampler := testSamplerWith(dialTo(conn), onTheDatabasesHost)

	_, first := sampleOnce(t, sampler, testCycleStart)

	assert.Contains(t, first, "source=host_volumes start_ts= end_ts= duration_ms= status=OK rows=0 truncated=false "+
		"scope=cluster reason=permission_denied ts=")

	later := testCycleStart.Add(time.Minute)
	sampler.Now = func() time.Time { return later.Add(time.Minute - dbcore.DeadlineMargin(time.Minute)) }

	result, next := sampleOnce(t, sampler, later)

	assert.Equal(t, StatusDeadlineExceeded, result.Status)
	assert.NotContains(t, result.BlocksNotRead, "my_metadata_server", "its three statements are known refused")
	assert.Equal(t, 1, conn.count("performance_schema.global_variables"), "not sent again in the run")
	assert.Contains(t, next, "source=my_metadata_server start_ts= end_ts= duration_ms= status=OK rows=14 truncated=false "+
		"scope=cluster reason=permission_denied ts=")
	assert.Contains(t, next, "source=host_volumes start_ts= end_ts= duration_ms= status=OK rows=0 truncated=false "+
		"scope=cluster reason=permission_denied ts=")
}
