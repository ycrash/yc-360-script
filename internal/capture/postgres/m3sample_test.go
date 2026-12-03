package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// fakeM3Conn is a held connection that also answers the same-host check's
// statement.
type fakeM3Conn struct {
	*fakeWindowConn

	sameHostFacts fakeRow
	sameHostReads int
}

func newFakeM3Conn() *fakeM3Conn {
	return &fakeM3Conn{fakeWindowConn: newFakeWindowConn(), sameHostFacts: fakeRow{values: sameHostFactsValues()}}
}

func (c *fakeM3Conn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if sql == sameHostFactsSQL {
		c.sameHostReads++

		return c.sameHostFacts
	}

	return c.fakeWindowConn.QueryRow(ctx, sql, args...)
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

// testSamplerWith returns a sampler of one-minute cycles that connect through dial
// and check the process table sys.
func testSamplerWith(opts SamplerOptions, dial connectFunc, sys processInspector) *Sampler {
	sampler := newSampler(testTarget(), opts, dial, func(string) processInspector { return sys })
	sampler.Monitor.NewCaptureID = func() string { return testCaptureID }
	sampler.Monitor.StatementClock = steppedStatements

	for _, block := range sampler.Blocks {
		if sameHost, ok := block.(*dbcore.SameHostBlock[RowQuerier, Facts]); ok {
			sameHost.RunnerHealth = func() (string, string) { return "0.42", "1.5" }
		}
	}

	return sampler
}

func refusedForWantOfASlot(context.Context, Target) (windowConn, error) {
	return nil, classifyConnectError(fmt.Errorf("failed to connect to `user=ycrash_monitor database=orders_db`: %w",
		&pgconn.PgError{Severity: "FATAL", Code: "53300", Message: `too many connections for role "ycrash_monitor"`}))
}

func sampleOnce(t *testing.T, ctx context.Context, sampler *Sampler) (dbcore.SampleResult, string) {
	t.Helper()

	var file bytes.Buffer

	result, err := sampler.Sample(ctx, testCycleStart, 0, &file)
	require.NoError(t, err)

	return result, file.String()
}

func TestSamplerRefusedForWantOfASlot(t *testing.T) {
	result, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), refusedForWantOfASlot, baseInspector()))

	assert.Equal(t, golden(t, "pg_m3_connect_failed.txt"), file)
	assert.Equal(t, StatusConnectFailed, result.Status)
	assert.False(t, result.OnDBHost)
	require.NotNil(t, result.Report)
	assert.Contains(t, result.Report.Message("PostgreSQL"), "Each cycle tries again")
}

func TestSamplerOffTheDatabasesHost(t *testing.T) {
	conn := newFakeM3Conn()

	result, file := sampleOnce(t, context.Background(),
		testSamplerWith(testSamplerOptions(), connectTo(conn), baseInspector()))

	assert.Equal(t, golden(t, "pg_m3_off_host.txt"), file)
	assert.False(t, result.OnDBHost, "the backend is not among this machine's processes")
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

	result, file := sampleOnce(t, context.Background(), sampler)

	assert.True(t, result.OnDBHost)
	assert.Equal(t, "on", title, "the inspector is told the server's update_process_title")
	assert.Contains(t, file, "\nagent_on_db_host,yes\nagent_on_db_host_by,backend_pid\nagent_on_db_host_evidence,\n"+
		"agent_on_db_host_reason,\nhost_artifacts,captured\nhost_metrics_available,true\ndeep_capture_running,false\n")
	assert.NotContains(t, file, "runner_load1", "top describes this machine")
}

func TestSamplerSameHostCheckThatRunsOutOfTime(t *testing.T) {
	sys := hangingInspector{fakeInspector: baseInspector()}

	result, file := sampleOnce(t, shortContext(t), testSamplerWith(testSamplerOptions(), connectTo(newFakeM3Conn()), sys))

	assert.False(t, result.OnDBHost)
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
	assert.False(t, result.OnDBHost)
}

func TestSamplerDeclaredOnDBHostAnswersARefusedCycle(t *testing.T) {
	opts := testSamplerOptions()
	opts.DeclaredOnDBHost = true

	result, file := sampleOnce(t, context.Background(), testSamplerWith(opts, refusedForWantOfASlot, baseInspector()))

	assert.True(t, result.OnDBHost, "nothing measured in this process, so agentOnDbHost answers")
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
