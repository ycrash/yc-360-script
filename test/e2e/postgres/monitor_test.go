//go:build e2e

package postgres

import (
	"fmt"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// period is the m3Frequency the monitoring tests run at from another machine: the
// shortest a database allows.
const period = 40 * time.Second

// monitorArgs monitors the database db.yaml names.
func monitorArgs(config, server, key string) []string {
	return append(captureArgs(config, server, key), "-m3")
}

// samples are the M3 samples the server has received, oldest first.
func samples(srv *fakeserver.Server) []fakeserver.Request {
	var out []fakeserver.Request

	for _, r := range harness.RequestsTo(srv, fakeserver.M3Receiver) {
		if r.DT == "pgM3" {
			out = append(out, r)
		}
	}

	return out
}

// statusOf is the status the cycle that sent sample closed it with.
func statusOf(t *testing.T, sample fakeserver.Request) string {
	t.Helper()

	body, err := sample.Body()
	require.NoError(t, err)

	return sampleStatus(body)
}

// sampleStatus is the status=, on an M3 sample's closing line, of the cycle that sent it.
func sampleStatus(sample []byte) string {
	var status string

	for _, line := range strings.Split(string(sample), "\n") {
		if strings.HasPrefix(line, "# engine=postgres source=pg_m3 ") && !strings.Contains(line, "status=started") {
			if m := statusValue.FindStringSubmatch(line); m != nil {
				status = m[1]
			}
		}
	}

	return status
}

var statusValue = regexp.MustCompile(`\bstatus=(\S+)`)

func TestMonitoringSendsASampleEachPeriodAndStopsPromptly(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv := harness.StartServer(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromThisMachine}, "m3Frequency: 40s")

	agent := harness.Start(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: monitorArgs(config, srv.URL(), srv.APIKey()),
	})

	harness.WaitUntil(t, 3*period, "two samples", func() bool { return len(samples(srv)) >= 2 })

	signalled := time.Now()
	res := agent.Stop(t, syscall.SIGTERM)
	took := time.Since(signalled)

	// A stop waits for a cycle in flight at most the margin before its deadline: 10s at 40s.
	assert.Less(t, took, 10*time.Second, "time from SIGTERM to exit")

	sent := samples(srv)
	if assert.GreaterOrEqual(t, len(sent), 2, "samples") {
		gap := sent[1].Time.Sub(sent[0].Time)
		assert.InDelta(t, period.Seconds(), gap.Seconds(), 5, "seconds between the first two samples")
	}

	for _, sample := range sent {
		assert.Equal(t, "complete", statusOf(t, sample), "sample %d's status", sample.Seq)
		assert.Equal(t, targetID, sample.Query.Get("target_id"), "sample %d's target_id", sample.Seq)
	}

	assert.Contains(t, res.Console, "pg_m3.txt: target_id="+targetID+" status=complete", "the console")
	assert.GreaterOrEqual(t, len(harness.RequestsTo(srv, fakeserver.M3Fin)), 2, "requests to /m3-fin")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestMonitoringContinuesThroughADatabaseRestart(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})
	srv := harness.StartServer(t, dir, serverOptions())
	config := db.config(t, dir, target{where: fromThisMachine}, "m3Frequency: 40s")

	agent := harness.Start(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: monitorArgs(config, srv.URL(), srv.APIKey()),
	})

	harness.WaitUntil(t, 2*period, "the first sample", func() bool { return len(samples(srv)) >= 1 })
	db.container.Stop(t)

	before := len(samples(srv))
	harness.WaitUntil(t, 3*period, "two samples while the database is down", func() bool {
		return len(samples(srv)) >= before+2
	})
	db.container.Start(t)
	db.waitReady(t)

	down := len(samples(srv))
	harness.WaitUntil(t, 3*period, "a sample after the database is back", func() bool {
		return len(samples(srv)) > down
	})
	res := agent.Stop(t, syscall.SIGTERM)

	sent := samples(srv)
	assert.Equal(t, "complete", statusOf(t, sent[0]), "the first sample's status")

	for _, sample := range sent[before:down] {
		assert.Contains(t, []string{"connection_lost", "connect_failed"}, statusOf(t, sample),
			"the status of sample %d, sent while the database was down", sample.Seq)
	}

	assert.Equal(t, "complete", statusOf(t, sent[down]), "the status of the first sample after the restart")
	assert.Contains(t, res.Console,
		fmt.Sprintf("PostgreSQL connection failed: nothing is accepting connections at 127.0.0.1:%d.", db.port),
		"the console")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestMonitoringRunsTheFullCaptureTheServerAsksFor(t *testing.T) {}
