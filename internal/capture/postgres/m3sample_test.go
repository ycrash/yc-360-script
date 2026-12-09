package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// fakeM3Conn is a held connection that answers the sample's statements.
type fakeM3Conn struct {
	*fakeWindowConn

	sameHostFacts fakeRow
	sameHostReads int

	extension fakeRow

	// log answers the log block's settings and its pg_current_logfile calls.
	log *fakeLogQuerier

	// answers holds each row-set statement's rows or error, by its SQL.
	answers map[string]fakeAnswer

	// closeConnectionOn is a statement during which the server ends the connection.
	closeConnectionOn string

	// onQuery, unless nil, runs as each row-set statement starts, with its context.
	onQuery func(ctx context.Context, sql string)

	// ran lists the row-set statements run, in order, and args the arguments each
	// statement was last run with.
	ran  []string
	args map[string][]any

	// deadlines holds the deadline each statement was last run with, by QueryRow or Query.
	deadlines map[string]time.Time
}

type fakeAnswer struct {
	rows [][]any
	err  error
}

func newFakeM3Conn() *fakeM3Conn {
	return &fakeM3Conn{
		fakeWindowConn: newFakeWindowConn(),
		sameHostFacts:  fakeRow{values: sameHostFactsValues()},
		extension:      fakeRow{values: extensionValues("1.11", ptr("stats_since,toplevel"))},
		log:            remoteLog(),
		answers:        fullAnswers(),
		args:           map[string][]any{},
		deadlines:      map[string]time.Time{},
	}
}

func (c *fakeM3Conn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.deadlines[sql], _ = ctx.Deadline()

	switch sql {
	case sameHostFactsSQL:
		c.sameHostReads++

		return c.sameHostFacts

	case m3ExtensionSQL:
		return c.extension

	case logSettingsSQL, logLocationSQL, logLocationFormatSQL:
		return c.log.QueryRow(ctx, sql, args...)
	}

	return c.fakeWindowConn.QueryRow(ctx, sql, args...)
}

// remoteLog is the log as a pg_monitor role on another machine finds it: the server
// names a file under its data directory, which this machine has not.
func remoteLog() *fakeLogQuerier {
	return &fakeLogQuerier{
		settings: logSettings{
			dataDirectory:    "/var/lib/postgresql/17/main",
			logDirectory:     "log",
			logFilename:      "postgresql-%Y-%m-%d_%H%M%S.log",
			loggingCollector: "on",
			logDestination:   "stderr",
			logLinePrefix:    testLogLinePrefix,
			serverAddr:       "192.0.2.7",
			read:             true,
		},
		logfiles: map[string]string{"stderr": "log/postgresql-2026-11-16_000000.log"},
	}
}

func (c *fakeM3Conn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.ran = append(c.ran, sql)
	c.args[sql] = args
	c.deadlines[sql], _ = ctx.Deadline()

	if c.onQuery != nil {
		c.onQuery(ctx, sql)
	}

	if sql == c.closeConnectionOn {
		c.lost = true
		c.lossErr = terminatedByAdministrator()

		return nil, c.lossErr
	}

	answer, ok := c.answers[sql]
	if !ok {
		return nil, fmt.Errorf("unexpected query: %s", sql)
	}

	if answer.err != nil {
		return nil, answer.err
	}

	return &fakeRows{values: answer.rows}, nil
}

func terminatedByAdministrator() error {
	return &pgconn.PgError{Severity: "FATAL", Code: "57P01", Message: "terminating connection due to administrator command"}
}

// extensionValues is the extension check's row for pg_stat_statements at version,
// installed in public, preloaded, found on the search path and open to the role.
func extensionValues(version string, optional *string) []any {
	return []any{"public", version, true, true, true, version != "1.8", true, optional, true, version != "1.8"}
}

var (
	testM3StatsReset    = time.Date(2026, 10, 30, 2, 11, 10, 0, time.UTC)
	testStatementsReset = time.Date(2026, 10, 30, 2, 11, 10, 0, time.UTC)
	testOrdersSince     = time.Date(2026, 10, 30, 2, 14, 55, 120_000_000, time.UTC)
	testItemsSince      = time.Date(2026, 10, 30, 2, 12, 3, 7_000_000, time.UTC)
)

func settingRows(settings map[string]string) [][]any {
	var rows [][]any

	for _, name := range slices.Sorted(maps.Keys(settings)) {
		rows = append(rows, []any{ptr(name), ptr(settings[name]), ptr("configuration file")})
	}

	return rows
}

func m3Settings() map[string]string {
	return map[string]string{
		"server_version_num":             "170004",
		"max_connections":                "100",
		"superuser_reserved_connections": "3",
		"reserved_connections":           "0",
		"data_directory":                 "/var/lib/postgresql/17/main",
		"logging_collector":              "on",
		"log_destination":                "stderr",
		"log_directory":                  "log",
		"log_filename":                   "postgresql-%Y-%m-%d_%H%M%S.log",
		"log_timezone":                   "UTC",
		"lc_messages":                    "en_US.UTF-8",
		"track_activities":               "on",
		"compute_query_id":               "auto",
		"pg_stat_statements.track":       "top",
	}
}

func int64s(values ...int64) []any {
	cells := make([]any, len(values))
	for i, v := range values {
		cells[i] = ptr(v)
	}

	return cells
}

// fullAnswers is a primary read by a pg_monitor role, with pg_stat_statements 1.11.
func fullAnswers() map[string]fakeAnswer {
	statementsSQL, _ := m3StatementsSQL([]string{"stats_since", "toplevel"})

	return map[string]fakeAnswer{
		m3ServerSettingsSQL: {rows: settingRows(m3Settings())},
		m3ServerStateSQL: {rows: [][]any{
			{ptr(false), ptr(testPostmasterStart), ptr(testM3StatsReset), ptr(true)},
		}},
		m3DatabaseSQL: {rows: [][]any{
			append([]any{ptr("0"), nil}, append(int64s(182044, 9120, 0, 0, 0, 0, 0, 0), nil, ptr(int64(3)))...),
			append([]any{ptr("5"), ptr("postgres")},
				append(int64s(5521003, 4410, 120331, 12, 0, 0, 0, 0), nil, ptr(int64(3)))...),
			append([]any{ptr("16401"), ptr("orders_db")},
				append(int64s(8823401, 158220, 91822311, 12001, 4, 268435456, 3, 3), ptr(testM3StatsReset),
					ptr(int64(3)))...),
		}},
		m3ActivityCountsSQL: {rows: [][]any{
			append(int64s(45, 9, 30, 6, 0, 2, 5, 1, 0, 1, 0),
				ptr("858.412345"), ptr("idle in transaction"), ptr("48.901122"), ptr(int64(0))),
		}},
		m3LockWaitsSQL:      {rows: [][]any{{ptr(int64(5)), ptr("48.200417")}}},
		m3PreparedSQL:       {rows: [][]any{{ptr(int64(0)), nil}}},
		m3MonitoringUserSQL: {rows: [][]any{int64s(2, 6)}},
		m3ByApplicationSQL: {rows: [][]any{
			append([]any{ptr("order-service"), ptr("app_rw"), ptr("10.0.4.21")}, int64s(7, 22, 6, 35, 2)...),
			append([]any{ptr("reporting-job"), ptr("report_ro"), ptr("10.0.4.40")}, int64s(2, 8, 0, 10, 2)...),
		}},
		m3SendersSQL:         {},
		m3SlotsSQL:           {},
		m3WALDirPrivilegeSQL: {rows: [][]any{{ptr(true)}}},
		m3WALDirSQL:          {rows: [][]any{{ptr(int64(41)), ptr("687865856")}}},
		infoSQL:              {rows: [][]any{{ptr(int64(0)), ptr(testStatementsReset)}}},
		statementsSQL: {rows: [][]any{
			{ptr(int64(-5842585100180774615)), ptr("16390"), ptr("16401"), ptr(true), ptr(int64(410233)),
				ptr(7412211.4), ptr(testOrdersSince), ptr(int64(2))},
			{ptr(int64(2129409088583881841)), ptr("16390"), ptr("16401"), ptr(true), ptr(int64(1920551)),
				ptr(4033157.0), ptr(testItemsSince), ptr(int64(2))},
		}},
		m3HiddenStatementsSQL: {rows: [][]any{int64s(0)}},
		m3TextsSQL: {rows: [][]any{
			{ptr(int64(-5842585100180774615)), ptr("16390"), ptr("16401"), ptr(true),
				ptr("UPDATE orders SET status = $1, updated_at = now() WHERE id = $2")},
			{ptr(int64(2129409088583881841)), ptr("16390"), ptr("16401"), ptr(true),
				ptr("SELECT sku, qty FROM items WHERE warehouse = 'north-7' AND qty > $1")},
		}},
	}
}

// sameHostFactsValues is the backend at PID 48211, reached from 10.0.4.9:35484 on
// a server address that is on no machine's interface.
func sameHostFactsValues() []any {
	return []any{
		ptr(int32(48211)),
		ptr("ycrash_monitor"),
		ptr("orders_db"),
		ptr("10.0.4.9"),
		ptr(int32(35484)),
		ptr("192.0.2.7"),
		ptr(testPostmasterStart),
		ptr("on"),
	}
}

const testBackendTitle = "postgres: ycrash_monitor orders_db 10.0.4.9(35484) idle"

func testSamplerOptions() SamplerOptions {
	return SamplerOptions{Interval: time.Minute, YC360Version: "3.6.1", Runner: "runner-01"}
}

// testAttempts answers a sampler's health check in tests. Each attempt is refused
// with the next of refusals, or connects and answers, on a clock of its own: it
// starts at the cycle's scheduled start, a connect takes 4.1ms and the statement
// 0.6ms, and a wait between attempts moves it on by the time waited. The wait before
// a cycle's first attempt, for the cycle's own dial, never runs out: that dial ends
// at once here.
type testAttempts struct {
	refusals []error

	now       time.Time
	conns     []*fakeAttemptConn
	attempted bool
}

// fakeAttemptConn is an attempt's connection: it answers healthCheckSQL, or fails it
// with err. deadline is the last statement's time limit.
type fakeAttemptConn struct {
	attempts *testAttempts
	err      error
	closed   bool
	deadline time.Time
}

func (c *fakeAttemptConn) QueryRow(ctx context.Context, sql string, _ ...any) pgx.Row {
	c.deadline, _ = ctx.Deadline()
	c.attempts.now = c.attempts.now.Add(600 * time.Microsecond)

	if sql != healthCheckSQL {
		return fakeRow{err: fmt.Errorf("unexpected query: %s", sql)}
	}

	if c.err != nil {
		return fakeRow{err: c.err}
	}

	return fakeRow{values: []any{int32(1)}}
}

func (c *fakeAttemptConn) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("an attempt reads no row set")
}

func (c *fakeAttemptConn) Close(context.Context) error {
	c.closed = true

	return nil
}

func (a *testAttempts) dial(context.Context) (RowQuerier, dbcore.Closer, error) {
	a.attempted = true
	a.now = a.now.Add(4100 * time.Microsecond)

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
		if check, ok := block.(*dbcore.HealthCheckBlock[RowQuerier, Facts]); ok {
			check.Dial, check.Clock, check.After = attempts.dial, attempts.clock, attempts.after
		}
	}
}

// attemptStarted returns a channel closed when sampler's health check first dials.
func attemptStarted(sampler *Sampler) <-chan struct{} {
	started := make(chan struct{})
	once := sync.OnceFunc(func() { close(started) })

	for _, block := range sampler.Blocks {
		if check, ok := block.(*dbcore.HealthCheckBlock[RowQuerier, Facts]); ok {
			dial := check.Dial
			check.Dial = func(ctx context.Context) (RowQuerier, dbcore.Closer, error) {
				once()

				return dial(ctx)
			}
		}
	}

	return started
}

// testSamplerWith returns a sampler of one-minute cycles that connect through dial
// and check the process table sys, and whose deadline clock stays at testCycleStart.
// Its health check's attempts connect and answer.
func testSamplerWith(opts SamplerOptions, dial connectFunc, sys processInspector) *Sampler {
	sampler := newSampler(testTarget(), opts, dial, func(string) processInspector { return sys })
	sampler.Monitor.NewCaptureID = func() string { return testCaptureID }
	sampler.Monitor.StatementClock = steppedStatements
	sampler.Now = func() time.Time { return testCycleStart }
	attemptTo(sampler, &testAttempts{})

	for _, block := range sampler.Blocks {
		if sameHost, ok := block.(*dbcore.SameHostBlock[RowQuerier, Facts]); ok {
			sameHost.RunnerHealth = func() (string, string) { return "0.42", "1.5" }
		}
	}

	measureVolumesWith(sampler, func(string) (dbcore.VolumeUsage, error) { return testVolume, nil })

	return sampler
}

// testVolume is a 1 TiB volume with 402,653,184,000 bytes used.
var testVolume = dbcore.VolumeUsage{Total: 1099511627776, Available: 696858443776}

// measureVolumesWith makes sampler's host_volumes block measure each directory with usage.
func measureVolumesWith(sampler *Sampler, usage func(path string) (dbcore.VolumeUsage, error)) {
	for _, block := range sampler.Blocks {
		if volumes, ok := block.(*dbcore.HostVolumesBlock[RowQuerier, Facts]); ok {
			volumes.Usage = usage
		}
	}
}

func refusedForWantOfASlot(context.Context, Target) (windowConn, error) {
	return nil, classifyConnectError(fmt.Errorf("failed to connect to `user=ycrash_monitor database=orders_db`: %w",
		&pgconn.PgError{Severity: "FATAL", Code: "53300", Message: `too many connections for role "ycrash_monitor"`}))
}

func sampleOnce(t *testing.T, ctx context.Context, sampler *Sampler) (dbcore.SampleResult, string) {
	t.Helper()

	var file bytes.Buffer

	result, err := sampler.Sample(ctx, testCycleStart, 0, &file, nil)
	require.NoError(t, err)

	return result, file.String()
}

func TestSamplerRefusedForWantOfASlot(t *testing.T) {
	_, refused := refusedForWantOfASlot(context.Background(), testTarget())

	sampler := testSamplerWith(testSamplerOptions(), refusedForWantOfASlot, baseInspector())
	attemptTo(sampler, &testAttempts{refusals: []error{refused, refused, refused}})

	result, file := sampleOnce(t, context.Background(), sampler)

	assert.Equal(t, golden(t, "pg_m3_connect_failed.txt"), file)
	assert.Equal(t, StatusConnectFailed, result.Status)
	assert.False(t, result.OnDBHost())
	require.NotNil(t, result.Report)
	assert.Contains(t, result.Report.Message("PostgreSQL"), "Each cycle tries again")
}

func TestSamplerOffTheDatabasesHost(t *testing.T) {
	conn := newFakeM3Conn()

	result, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	assert.Equal(t, golden(t, "pg_m3_off_host.txt"), file)
	assert.False(t, result.OnDBHost(), "the backend is not among this machine's processes")
	assert.Equal(t, 1, conn.sameHostReads)
}

func TestSamplerOnTheDatabasesHost(t *testing.T) {
	sys := baseInspector()
	sys.byPID[48211] = testBackendTitle

	var title string

	sampler := newSampler(testTarget(), testSamplerOptions(), connectTo(newFakeM3Conn()),
		func(updateProcessTitle string) processInspector {
			title = updateProcessTitle

			return sys
		})
	sampler.Now = func() time.Time { return testCycleStart }
	attemptTo(sampler, &testAttempts{})

	result, file := sampleOnce(t, context.Background(), sampler)

	assert.True(t, result.OnDBHost())
	assert.Equal(t, "on", title, "the inspector is told the server's update_process_title")
	assert.Contains(t, file, "\nagent_on_db_host,yes\nagent_on_db_host_by,backend_pid\nagent_on_db_host_evidence,\n"+
		"agent_on_db_host_reason,\nhost_artifacts,captured\nhost_metrics_available,true\ndeep_capture_running,false\n")
	assert.NotContains(t, file, "runner_load1", "top describes this machine")
}

func TestSamplerSameHostCheckThatRunsOutOfTime(t *testing.T) {
	sys := hangingInspector{fakeInspector: baseInspector()}

	result, file := sampleOnce(t, shortContext(t), testSamplerWith(testSamplerOptions(), connectTo(newFakeM3Conn()), sys))

	assert.False(t, result.OnDBHost())
	assert.Contains(t, file, "\nagent_on_db_host,unknown\nagent_on_db_host_by,\nagent_on_db_host_evidence,\n"+
		"agent_on_db_host_reason,probe_timeout\n")
}

func TestSamplerSameHostFactsUnread(t *testing.T) {
	conn := newFakeM3Conn()
	conn.sameHostFacts = fakeRow{err: statementTimedOut()}

	result, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	assert.Contains(t, file, " source=agent start_ts=2026-11-16T09:12:00.004Z end_ts=2026-11-16T09:12:00.006Z "+
		"duration_ms=2 status=TIMEOUT rows=11 truncated=false scope=cluster "+
		"error=\"ERROR: canceling statement due to statement timeout (SQLSTATE 57014)\" ts=")
	assert.Contains(t, file, "\nagent_on_db_host,unknown\nagent_on_db_host_by,\nagent_on_db_host_evidence,\n"+
		"agent_on_db_host_reason,backend_pid_unread\n", "an unread server address is no evidence")
	assert.False(t, result.OnDBHost())
}

func TestSamplerDeclaredOnDBHostAnswersARefusedCycle(t *testing.T) {
	opts := testSamplerOptions()
	opts.DeclaredOnDBHost = true

	result, file := sampleOnce(t, context.Background(), testSamplerWith(opts, refusedForWantOfASlot, baseInspector()))

	assert.True(t, result.OnDBHost(), "nothing measured in this process, so agentOnDbHost answers")
	assert.Contains(t, file, "\nagent_on_db_host,yes\nagent_on_db_host_by,configured\n")
}

func TestSamplerTargetBlockLeavesTheExplainPolicyOut(t *testing.T) {
	_, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), refusedForWantOfASlot, baseInspector()))

	assert.Contains(t, file, " source=pg_metadata_target start_ts= end_ts= duration_ms= status=OK rows=12 ")
	assert.NotContains(t, file, "explain_", "the explain policy is the deep capture's")
	assert.NotContains(t, file, testPassword)
}

func TestSamplerNamesTheDatabaseTheConnectionReached(t *testing.T) {
	_, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), connectTo(newFakeM3Conn()), baseInspector()))

	opening, _, _ := strings.Cut(file, "\n")
	assert.Equal(t, "# engine=postgres source=pg_m3 v=1 format=csv scope=cluster db=orders_db dbid=16401 "+
		"status=started schedule=periodic interval=60s samples_expected=1 ts=2026-11-16T09:12:00.000Z", opening)
}

func TestSamplerChecksSameHostOnlyOverALiveConnection(t *testing.T) {
	conn := newFakeM3Conn()
	conn.identifyErr = errors.New("unexpected EOF")
	conn.lost = true

	_, file := sampleOnce(t, context.Background(), testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	assert.Zero(t, conn.sameHostReads, "the connection was lost before the same-host block")
	assert.Contains(t, file, "\nagent_on_db_host_reason,no_connection\n")
}

// loginOnlyAnswers is fullAnswers read by a role with LOGIN alone: superuser-only
// settings absent, other roles' sessions hidden, pg_ls_waldir refused, and no
// statement it may key.
func loginOnlyAnswers() map[string]fakeAnswer {
	answers := fullAnswers()

	settings := m3Settings()
	for _, name := range []string{"data_directory", "log_directory", "log_filename"} {
		delete(settings, name)
	}

	statementsSQL, _ := m3StatementsSQL([]string{"stats_since", "toplevel"})

	answers[m3ServerSettingsSQL] = fakeAnswer{rows: settingRows(settings)}
	answers[m3ServerStateSQL] = fakeAnswer{rows: [][]any{
		{ptr(false), ptr(testPostmasterStart), ptr(testM3StatsReset), ptr(false)},
	}}
	answers[m3ActivityCountsSQL] = fakeAnswer{rows: [][]any{
		append(int64s(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0), nil, nil, nil, ptr(int64(47))),
	}}
	answers[m3ByApplicationSQL] = fakeAnswer{}
	answers[m3SendersSQL] = fakeAnswer{rows: [][]any{{ptr(int64(48302)), ptr("standby-a"), nil, nil, nil, nil}}}
	answers[m3SlotsSQL] = fakeAnswer{rows: [][]any{
		{ptr("standby_a_slot"), ptr("physical"), ptr(true), ptr("reserved"), ptr("16777216")},
	}}
	answers[m3WALDirPrivilegeSQL] = fakeAnswer{rows: [][]any{{ptr(false)}}}
	answers[statementsSQL] = fakeAnswer{}
	answers[m3HiddenStatementsSQL] = fakeAnswer{rows: [][]any{int64s(23)}}

	return answers
}

// loginOnlyLog is the log as a role with LOGIN alone finds it: the settings that say
// where it is are not shown to it, and it may not call pg_current_logfile.
func loginOnlyLog() *fakeLogQuerier {
	return &fakeLogQuerier{
		settings: logSettings{
			loggingCollector:           "on",
			logDestination:             "stderr",
			logLinePrefix:              testLogLinePrefix,
			serverAddr:                 "192.0.2.7",
			currentLogfileDenied:       true,
			currentLogfileFormatDenied: true,
			read:                       true,
		},
	}
}

var testLastReplay = time.Date(2026, 11, 16, 9, 11, 58, 904_000_000, time.UTC)

// standbyAnswers is fullAnswers on a streaming standby with nothing to replay.
func standbyAnswers() map[string]fakeAnswer {
	answers := fullAnswers()

	answers[m3ServerStateSQL] = fakeAnswer{rows: [][]any{
		{ptr(true), ptr(testPostmasterStart), ptr(testM3StatsReset), ptr(true)},
	}}
	answers[m3ReplaySQL] = fakeAnswer{rows: [][]any{
		{ptr("0/5A3F2B8"), ptr("0/5A3F2B8"), ptr(testLastReplay), ptr(0.0)},
	}}
	answers[m3WALReceiverSQL] = fakeAnswer{rows: [][]any{
		{ptr("streaming"), ptr("10.0.4.5"), ptr(int64(5432)), ptr("0/5A3F2B8"), ptr(testLastReplay), ptr(1.096)},
	}}

	return answers
}

func TestSamplerFullSampleOnTheDatabasesHost(t *testing.T) {
	sys := baseInspector()
	sys.byPID[48211] = testBackendTitle

	conn := newFakeM3Conn()

	result, file := sampleOnce(t, context.Background(), testSamplerWith(testSamplerOptions(), connectTo(conn), sys))

	assert.Equal(t, golden(t, "pg_m3_full.txt"), file)
	assert.Equal(t, StatusComplete, result.Status)
	assert.NotContains(t, conn.ran, m3ReplaySQL, "a primary has no replay to read")
	assert.NotContains(t, conn.ran, m3WALReceiverSQL)
}

func TestSamplerRunsEveryStatementWithItsTimeLimit(t *testing.T) {
	conn := newFakeM3Conn()
	started := time.Now()

	sampleOnce(t, context.Background(), testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	for _, sql := range []string{currentDatabaseSQL, sameHostFactsSQL, m3ExtensionSQL, m3TextsSQL} {
		assert.Contains(t, conn.deadlines, sql, "the sample runs it")
	}

	for sql, deadline := range conn.deadlines {
		assert.WithinDuration(t, started.Add(StatementDeadline), deadline, 2*time.Second,
			"the statement runs with the statement time limit: %s", sql)
	}
}

func TestSamplerLoginOnlyRole(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers = loginOnlyAnswers()
	conn.log = loginOnlyLog()

	result, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	assert.Equal(t, golden(t, "pg_m3_login_only.txt"), file)
	assert.Equal(t, StatusComplete, result.Status)
	assert.NotContains(t, conn.ran, m3WALDirSQL, "a refused function is not called")
}

func TestSamplerStandby(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers = standbyAnswers()

	result, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	assert.Equal(t, golden(t, "pg_m3_standby.txt"), file)
	assert.Equal(t, StatusComplete, result.Status)
}

func TestSamplerConnectionLostDuringARead(t *testing.T) {
	conn := newFakeM3Conn()
	conn.closeConnectionOn = m3LockWaitsSQL

	result, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	assert.Equal(t, golden(t, "pg_m3_connection_lost.txt"), file)
	assert.Equal(t, StatusConnectionLost, result.Status)
	assert.Equal(t, []string{
		"pg_prepared_xacts", "pg_stat_activity_by_application", "pg_stat_replication", "pg_replication_slots",
		"pg_ls_waldir", "pg_stat_statements_info", "pg_stat_statements",
	}, result.BlocksNotRead, "the standby reads do not apply to a primary")
	assert.Equal(t, m3LockWaitsSQL, conn.ran[len(conn.ran)-1], "nothing runs after the loss")
}

// reachDeadlineAfter returns a deadline clock for the minute-long cycle that starts
// at: it returns at until conn has run sql, and the cycle's deadline after that.
func reachDeadlineAfter(conn *fakeM3Conn, sql string, at time.Time) func() time.Time {
	return func() time.Time {
		if slices.Contains(conn.ran, sql) {
			return at.Add(45 * time.Second)
		}

		return at
	}
}

func TestSamplerStoppedAtItsDeadline(t *testing.T) {
	conn := newFakeM3Conn()

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())
	sampler.Now = reachDeadlineAfter(conn, m3LockWaitsSQL, testCycleStart)

	result, file := sampleOnce(t, context.Background(), sampler)

	assert.Equal(t, golden(t, "pg_m3_deadline_exceeded.txt"), file)
	assert.Equal(t, StatusDeadlineExceeded, result.Status)
	assert.Equal(t, []string{
		"pg_prepared_xacts", "pg_stat_activity_by_application", "pg_stat_replication", "pg_replication_slots",
		"pg_ls_waldir", "pg_stat_statements_info", "pg_stat_statements",
	}, result.BlocksNotRead, "the standby reads do not apply to a primary")
	assert.Equal(t, m3LockWaitsSQL, conn.ran[len(conn.ran)-1], "no read starts after the deadline")
	assert.NotContains(t, conn.ran, m3MonitoringUserSQL, "nor does the monitoring user's read")
	assert.False(t, conn.closed, "the deadline does not close the connection")
}

func TestSamplerLogBlockReadsNoSettingsAfterTheDeadline(t *testing.T) {
	conn := newFakeM3Conn()

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())
	sampler.Now = reachDeadlineAfter(conn, m3ServerStateSQL, testCycleStart)

	result, file := sampleOnce(t, context.Background(), sampler)

	assert.Equal(t, StatusDeadlineExceeded, result.Status)
	assert.Zero(t, conn.log.settingsReads, "no read of the database starts after the deadline")

	header, _, ok := sampleBlockOf(t, file, m3LogSource)
	require.True(t, ok, "the log block is still written")
	assert.Equal(t, reasonSettingsUnread, header["reason"])
	assert.NotContains(t, result.BlocksNotRead, m3LogSource, "it reads the file whatever the connection allows")
}

func TestSamplerCancelledDuringARead(t *testing.T) {
	conn := newFakeM3Conn()
	ctx, cancel := context.WithCancel(context.Background())

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())
	attempting := attemptStarted(sampler)

	var lockReadErr error

	conn.onQuery = func(statementCtx context.Context, sql string) {
		if sql == m3LockWaitsSQL {
			// The health check's attempt runs beside the reads, in its own goroutine: wait
			// for it to start, so the cancel does not race it.
			select {
			case <-attempting:
			case <-time.After(10 * time.Second):
				t.Error("the health check made no attempt")
			}

			cancel()

			lockReadErr = statementCtx.Err()
		}
	}

	result, file := sampleOnce(t, ctx, sampler)

	assert.Equal(t, golden(t, "pg_m3_cancelled.txt"), file)
	assert.Equal(t, StatusCancelled, result.Status)
	require.NoError(t, lockReadErr, "the read running when the cycle is cancelled is not stopped")
	assert.Equal(t, []string{
		"pg_prepared_xacts", "pg_stat_activity_by_application", "pg_stat_replication", "pg_replication_slots",
		"pg_ls_waldir", "pg_stat_statements_info", "pg_stat_statements",
	}, result.BlocksNotRead, "the standby reads do not apply to a primary")
	assert.Equal(t, m3LockWaitsSQL, conn.ran[len(conn.ran)-1], "no read starts once the cycle is cancelled")
	assert.NotContains(t, conn.ran, m3MonitoringUserSQL, "nor does the monitoring user's read")
	assert.False(t, conn.closed, "cancelling does not close the connection")
}

func TestSamplerDeadlineDuringTheStatementReadLeavesTheTextsUnread(t *testing.T) {
	conn := newFakeM3Conn()
	statementsSQL, _ := m3StatementsSQL([]string{"stats_since", "toplevel"})

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())
	sampler.Now = reachDeadlineAfter(conn, statementsSQL, testCycleStart)

	result, file := sampleOnce(t, context.Background(), sampler)

	assert.Equal(t, StatusDeadlineExceeded, result.Status)
	assert.Equal(t, []string{"pg_stat_statements_text"}, result.BlocksNotRead, "the texts were pending")
	assert.Contains(t, file, " source=pg_stat_statements ", "the read running at the deadline is not stopped")
	assert.NotContains(t, conn.ran, m3TextsSQL)

	sampler.Uploaded(result, true)

	sampler.Now = func() time.Time { return testCycleStart }
	_, file = sampleCycle(t, sampler, 1, 0)

	_, body, ok := sampleBlockOf(t, file, "pg_stat_statements_text")
	require.True(t, ok, "texts not read are still pending")
	assert.Len(t, body, 3, "a header and both texts")
}

func TestSamplerWritesBackingOffAfterTheDeadline(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3TextsSQL] = fakeAnswer{err: statementTimedOut()}
	statementsSQL, _ := m3StatementsSQL([]string{"stats_since", "toplevel"})

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())
	sampleCycle(t, sampler, 0, 0)

	conn.ran = nil
	sampler.Now = reachDeadlineAfter(conn, statementsSQL, testCycleStart.Add(time.Minute))

	result, file := sampleCycle(t, sampler, 1, 0)

	assert.Equal(t, StatusComplete, result.Status, "every read started before the deadline")
	assert.Empty(t, result.BlocksNotRead)

	header, _, ok := sampleBlockOf(t, file, "pg_stat_statements_text")
	require.True(t, ok, "a block with nothing to read is written after the deadline")
	assert.Equal(t, "backing_off", header["reason"])
	assert.NotContains(t, conn.ran, m3TextsSQL)
}

func TestSamplerChecksSameHostAfterTheDeadline(t *testing.T) {
	conn := newFakeM3Conn()

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())
	sampler.Now = func() time.Time { return testCycleStart.Add(45 * time.Second) }

	result, file := sampleOnce(t, context.Background(), sampler)

	assert.Equal(t, 1, conn.sameHostReads, "the answer decides whether host data is sent")
	assert.Contains(t, file, "\nagent_on_db_host,no\n")
	assert.Equal(t, StatusDeadlineExceeded, result.Status)
	assert.Empty(t, conn.ran, "no read of the database starts")
	assert.Equal(t, "pg_metadata_server", result.BlocksNotRead[0])
}

func TestSamplerAfterACycleThatRanPastItsPeriod(t *testing.T) {
	conn := newFakeM3Conn()
	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	first, _ := sampleCycle(t, sampler, 0, 0)
	sampler.Uploaded(first, true)

	result, file := sampleCycle(t, sampler, 2, 1)

	assert.Equal(t, golden(t, "pg_m3_after_skipped_cycle.txt"), file)
	assert.Equal(t, StatusComplete, result.Status)
}

// sampleBlockOf returns the sample line's keys and the body lines of the block whose
// source= is source; ok is false when the sample has no such block.
func sampleBlockOf(t *testing.T, file, source string) (header map[string]string, body []string, ok bool) {
	t.Helper()

	lines := strings.Split(strings.TrimSuffix(file, "\n"), "\n")

	for i, line := range lines {
		if !strings.HasPrefix(line, "# sample_id=") {
			continue
		}

		fields := headerFields(t, line)
		if fields["source"] != source {
			continue
		}

		for _, next := range lines[i+1:] {
			if strings.HasPrefix(next, "#") {
				break
			}

			body = append(body, next)
		}

		return fields, body, true
	}

	return nil, nil, false
}

func sampleWith(t *testing.T, conn *fakeM3Conn) string {
	t.Helper()

	_, file := sampleOnce(t, context.Background(), testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	return file
}

func TestSamplerStandbyReadsFollowEachCycle(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers = standbyAnswers()

	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector())

	var first, second bytes.Buffer

	_, err := sampler.Sample(context.Background(), testCycleStart, 0, &first, nil)
	require.NoError(t, err)

	conn.answers[m3ServerStateSQL] = fakeAnswer{err: statementTimedOut()}

	_, err = sampler.Sample(context.Background(), testCycleStart.Add(time.Minute), 0, &second, nil)
	require.NoError(t, err)

	assert.Contains(t, first.String(), " source=pg_wal_replay ")
	assert.NotContains(t, second.String(), " source=pg_wal_replay ",
		"a cycle that did not read whether the server is a standby does not use the last cycle's answer")
	assert.NotContains(t, second.String(), " source=pg_stat_wal_receiver ")
}

// dialInOrder opens each cycle's connection through the next of dials; the last repeats.
func dialInOrder(dials ...connectFunc) connectFunc {
	return func(ctx context.Context, t Target) (windowConn, error) {
		dial := dials[0]
		if len(dials) > 1 {
			dials = dials[1:]
		}

		return dial(ctx, t)
	}
}

// onTheDatabasesHost is a process table that holds the test connection's backend.
func onTheDatabasesHost() fakeInspector {
	sys := baseInspector()
	sys.byPID[48211] = testBackendTitle

	return sys
}

// outageCaptureID names the run of a refused cycle after testCaptureID's.
const outageCaptureID = "9d1c7e20-55aa-4f0b-8c3e-2b7f6a1d4e88"

func TestSamplerOnTheDatabasesHostThroughAnOutage(t *testing.T) {
	conn := newFakeM3Conn()
	_, refused := refusedForWantOfASlot(context.Background(), testTarget())

	sampler := testSamplerWith(testSamplerOptions(), dialInOrder(connectTo(conn), refusedForWantOfASlot),
		onTheDatabasesHost())

	first, _ := sampleCycle(t, sampler, 0, 0)
	require.True(t, first.OnDBHost())

	conn.lost = true

	sampler.Monitor.NewCaptureID = func() string { return outageCaptureID }
	attemptTo(sampler, &testAttempts{refusals: []error{refused, refused, refused}})

	result, file := sampleCycle(t, sampler, 1, 0)

	assert.Equal(t, golden(t, "pg_m3_outage_on_host.txt"), file)
	assert.Equal(t, StatusConnectFailed, result.Status)
	assert.True(t, result.OnDBHost(), "the yes measured before the outage is carried, so host data is still sent")
}

func TestSamplerMeasuresTheDirectoriesLastNamedWhenTheSettingsReadFails(t *testing.T) {
	conn := newFakeM3Conn()
	sampler := testSamplerWith(testSamplerOptions(), connectTo(conn), onTheDatabasesHost())

	sampleCycle(t, sampler, 0, 0)

	conn.answers[m3ServerSettingsSQL] = fakeAnswer{err: statementTimedOut()}

	_, file := sampleCycle(t, sampler, 1, 0)

	header, body, ok := sampleBlockOf(t, file, "host_volumes")
	require.True(t, ok)
	assert.NotContains(t, header, "reason")
	assert.Equal(t, []string{
		"directory,path,used_bytes,total_bytes,error",
		"data_directory,/var/lib/postgresql/17/main,402653184000,1099511627776,",
		"wal,/var/lib/postgresql/17/main/pg_wal,402653184000,1099511627776,",
	}, body)
}

func TestSamplerOnTheDatabasesHostAsARoleThatMayNotReadTheDataDirectory(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers = loginOnlyAnswers()

	_, file := sampleOnce(t, context.Background(), testSamplerWith(testSamplerOptions(), connectTo(conn), onTheDatabasesHost()))

	header, body, ok := sampleBlockOf(t, file, "host_volumes")
	require.True(t, ok)
	assert.Equal(t, "permission_denied", header["reason"])
	assert.Equal(t, "0", header["rows"])
	assert.Equal(t, []string{"directory,path,used_bytes,total_bytes,error"}, body)
}

func TestSamplerOffTheDatabasesHostHasNoHostVolumes(t *testing.T) {
	_, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), connectTo(newFakeM3Conn()), baseInspector()))

	_, _, ok := sampleBlockOf(t, file, "host_volumes")
	assert.False(t, ok, "the volumes of the agent's own machine are not the database's")
}
