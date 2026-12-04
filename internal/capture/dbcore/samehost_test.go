package dbcore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testSameHostBlock is a SameHostBlock whose check returns the next of answers, one
// per call, timing its statement over two clock reads.
type testSameHostBlock struct {
	*SameHostBlock[*fakeQuerier, fakeFacts]

	answers []SameHostCheck
	checks  int
}

func newTestSameHostBlock(answers ...SameHostCheck) *testSameHostBlock {
	sameHost := &testSameHostBlock{answers: answers}

	sameHost.SameHostBlock = &SameHostBlock[*fakeQuerier, fakeFacts]{
		Runner:       "runner-01",
		RunnerHealth: func() (string, string) { return "0.42", "1.5" },
		CheckSameHost: func(_ context.Context, c Cycle[*fakeQuerier, fakeFacts]) SameHostCheck {
			check := sameHost.answers[sameHost.checks]
			sameHost.checks++
			check.Reads = Span{Start: c.Sample.Now(), End: c.Sample.Now()}

			return check
		},
	}

	return sameHost
}

func checked(onDBHost, by, evidence, reason string) SameHostCheck {
	return SameHostCheck{Answer: SameHostAnswer{OnDBHost: onDBHost, By: by, Evidence: evidence, Reason: reason}}
}

// sameHostBlockOf returns the second block's two header lines and body from a sample file.
func sameHostBlockOf(t *testing.T, file string) string {
	t.Helper()

	_, rest, found := strings.Cut(file, "\n# capture_id=")
	require.True(t, found, file)

	_, rest, found = strings.Cut(rest, "\n# capture_id=")
	require.True(t, found, "the same-host block follows the target block:\n%s", file)

	block, _, _ := strings.Cut(rest, "\n# engine=")

	return "# capture_id=" + block + "\n"
}

func samplerWithSameHostBlock(tm *testMonitor, sameHost *testSameHostBlock) *Sampler[*fakeQuerier, fakeFacts] {
	sampler := newTestSampler(tm, targetBlock())
	sampler.Blocks = append(sampler.Blocks, sameHost.SameHostBlock)

	return sampler
}

func TestSameHostBlockWithNoConnectionSaysSoAndSendsTheRunnersHealth(t *testing.T) {
	sameHost := newTestSameHostBlock()

	result, file := sample(t, samplerWithSameHostBlock(newTestMonitor(errors.New("refused")), sameHost), cycleStart(1), 0)

	assert.Equal(t, lines(
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version= v=1 format=csv db=configured schema=",
		"# sample_id=1 source=agent start_ts= end_ts= duration_ms= status=OK rows=11 truncated=false scope=cluster ts=2026-10-27T09:01:00.000Z",
		"key,value",
		"runner,runner-01",
		"agent_on_db_host,unknown",
		"agent_on_db_host_by,",
		"agent_on_db_host_evidence,",
		"agent_on_db_host_reason,no_connection",
		"host_artifacts,skipped",
		"host_metrics_available,false",
		"runner_load1,0.42",
		"agent_cpu_pct,1.5",
		"deep_capture_running,false",
		"deep_capture_started,",
	), sameHostBlockOf(t, file))

	assert.Zero(t, sameHost.checks, "no connection to check over")
	assert.False(t, result.OnDBHost())
}

func TestSameHostBlockOnTheDatabasesHostLeavesTheRunnersHealthOut(t *testing.T) {
	sameHost := newTestSameHostBlock(checked(OnDBHostYes, "backend_pid", "log_file,server_addr_match", ""))

	result, file := sample(t, samplerWithSameHostBlock(newTestMonitor(), sameHost), cycleStart(1), 0)

	assert.Equal(t, lines(
		"# capture_id=run-1 target_id=orders-primary engine=testdb engine_version=8.4.3 v=1 format=csv db=orders schema=orders_schema",
		"# sample_id=1 source=agent start_ts=2026-10-27T09:01:00.001Z end_ts=2026-10-27T09:01:00.002Z duration_ms=1 status=OK rows=9 truncated=false scope=cluster ts=2026-10-27T09:01:00.000Z",
		"key,value",
		"runner,runner-01",
		"agent_on_db_host,yes",
		"agent_on_db_host_by,backend_pid",
		`agent_on_db_host_evidence,"log_file,server_addr_match"`,
		"agent_on_db_host_reason,",
		"host_artifacts,captured",
		"host_metrics_available,true",
		"deep_capture_running,false",
		"deep_capture_started,",
	), sameHostBlockOf(t, file))

	assert.True(t, result.OnDBHost(), "the answer decides whether the cycle sends host data")
	assert.Equal(t, StatusPartial, result.Status, "the check is not one of the sample's reads")
}

func TestSameHostBlockCheckThatCouldNotReadTheConnectionIsAnError(t *testing.T) {
	failed := checked(OnDBHostUnknown, "", "", "backend_pid_unread")
	failed.Err = errors.New("ERROR: canceling statement due to statement timeout, password s3cret (SQLSTATE 57014)")

	result, file := sample(t, samplerWithSameHostBlock(newTestMonitor(), newTestSameHostBlock(failed)), cycleStart(1), 0)

	block := sameHostBlockOf(t, file)
	assert.Contains(t, block, " source=agent start_ts=2026-10-27T09:01:00.001Z end_ts=2026-10-27T09:01:00.002Z duration_ms=1 status=ERROR rows=11 truncated=false scope=cluster error=\"ERROR: canceling statement due to statement timeout, password <redacted> (SQLSTATE 57014)\" ts=")
	assert.Contains(t, block, "\nagent_on_db_host_reason,backend_pid_unread\n", "the rows are still written")
	assert.Contains(t, block, "\nrunner_load1,0.42\n")
	assert.False(t, result.OnDBHost())
}

func TestSameHostBlockWritesTheStatusTheCheckGaveItsFailedRead(t *testing.T) {
	failed := checked(OnDBHostUnknown, "", "", "backend_pid_unread")
	failed.Err, failed.Status = errors.New("canceling statement due to statement timeout"), StatusTimeout

	_, file := sample(t, samplerWithSameHostBlock(newTestMonitor(), newTestSameHostBlock(failed)), cycleStart(1), 0)

	assert.Contains(t, sameHostBlockOf(t, file), " status=TIMEOUT ")
}

func TestSameHostBlockDoesNotCheckOverALostConnection(t *testing.T) {
	tm := newTestMonitor()
	sameHost := newTestSameHostBlock(checked(OnDBHostNo, "", "", "pid_absent"))
	sampler := samplerWithSameHostBlock(tm, sameHost)

	sample(t, sampler, cycleStart(1), 0)

	tm.Engine.Identify = func(_ context.Context, _ *fakeQuerier, base SampleContext[fakeFacts]) SampleContext[fakeFacts] {
		tm.conns[0].lost = true

		return base
	}

	result, file := sample(t, sampler, cycleStart(2), 0)

	assert.Equal(t, 1, sameHost.checks, "the second cycle found the connection lost before the block")
	assert.Contains(t, sameHostBlockOf(t, file), "\nagent_on_db_host_reason,no_connection\n")
	assert.Equal(t, StatusConnectionLost, result.Status)
}

func TestSameHostBlockDeclarationAnswersOnlyUntilSomethingIsMeasured(t *testing.T) {
	tm := newTestMonitor(errors.New("refused"), nil, errors.New("refused"))
	sameHost := newTestSameHostBlock(
		checked(OnDBHostUnknown, "", "client_socket", "container"),
		checked(OnDBHostNo, "", "", "pid_absent"),
	)
	sameHost.DeclaredOnDBHost = true

	sampler := samplerWithSameHostBlock(tm, sameHost)

	refused, file := sample(t, sampler, cycleStart(1), 0)
	assert.True(t, refused.OnDBHost(), "nothing measured yet, so the declaration answers")
	assert.Equal(t, SameHostAnswer{OnDBHost: OnDBHostYes, By: OnDBHostByConfigured}, refused.SameHost)
	assert.Contains(t, sameHostBlockOf(t, file), "\nagent_on_db_host,yes\nagent_on_db_host_by,configured\nagent_on_db_host_evidence,\nagent_on_db_host_reason,\nhost_artifacts,captured\n")

	unknown, file := sample(t, sampler, cycleStart(2), 0)
	assert.True(t, unknown.OnDBHost(), "a measured unknown leaves the declaration in force")
	assert.Contains(t, sameHostBlockOf(t, file), "\nagent_on_db_host,yes\nagent_on_db_host_by,configured\nagent_on_db_host_evidence,client_socket\nagent_on_db_host_reason,\n")

	assert.False(t, unknown.DeclarationContradicted)

	measuredNo, file := sample(t, sampler, cycleStart(3), 0)
	assert.False(t, measuredNo.OnDBHost(), "a measurement beats the declaration")
	assert.True(t, measuredNo.DeclarationContradicted)
	assert.Equal(t, SameHostAnswer{OnDBHost: OnDBHostNo, Reason: "pid_absent"}, measuredNo.SameHost)
	assert.Contains(t, sameHostBlockOf(t, file), "\nagent_on_db_host,no\nagent_on_db_host_by,\nagent_on_db_host_evidence,\nagent_on_db_host_reason,pid_absent\n")

	tm.conns[0].lost = true

	refusedAgain, file := sample(t, sampler, cycleStart(4), 0)
	assert.False(t, refusedAgain.OnDBHost(), "once a no was measured, the declaration no longer answers")
	assert.False(t, refusedAgain.DeclarationContradicted, "nothing was measured in this cycle")
	assert.Contains(t, sameHostBlockOf(t, file), "\nagent_on_db_host,unknown\nagent_on_db_host_by,\nagent_on_db_host_evidence,\nagent_on_db_host_reason,no_connection\n")
}

func TestSameHostBlockMeasuredYesAlsoEndsTheDeclaration(t *testing.T) {
	tm := newTestMonitor(nil, errors.New("refused"))
	sameHost := newTestSameHostBlock(checked(OnDBHostYes, "backend_pid", "", ""))
	sameHost.DeclaredOnDBHost = true

	sampler := samplerWithSameHostBlock(tm, sameHost)
	sample(t, sampler, cycleStart(1), 0)

	tm.conns[0].lost = true

	result, file := sample(t, sampler, cycleStart(2), 0)

	assert.False(t, result.OnDBHost(), "the declaration counts only while nothing has been measured")
	assert.Contains(t, sameHostBlockOf(t, file), "\nagent_on_db_host_reason,no_connection\n")
}

func TestRunnerHealthReadsThisMachine(t *testing.T) {
	load1, cpu := RunnerHealth()

	assert.NotEmpty(t, cpu, "the agent's own CPU is readable everywhere")

	if load1 == "" {
		t.Logf("no load average on this platform")
	}
}
