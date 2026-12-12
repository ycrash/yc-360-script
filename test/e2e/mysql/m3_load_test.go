//go:build e2e

package mysql

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/test/e2e/harness"
)

// blockDuration finds the database time each block of a sample took to read.
var blockDuration = regexp.MustCompile(`(?m)^# sample_id=.* duration_ms=(\d+) `)

// databaseTime returns how long the reads of a sample took the database, in total.
func databaseTime(sample string) time.Duration {
	var total time.Duration

	for _, m := range blockDuration.FindAllStringSubmatch(sample, -1) {
		ms, _ := strconv.Atoi(m[1])
		total += time.Duration(ms) * time.Millisecond
	}

	return total
}

// holdConnections opens n connections to d as user, which stay open until the test
// ends; the i-th names its program svc-<i mod programs>.
func holdConnections(t *testing.T, d *database, user, password string, n, programs int) {
	t.Helper()

	pools := make([]*sql.DB, programs)
	for i := range pools {
		cfg := d.connectionConfig(t, user, password)
		cfg.ConnectionAttributes = fmt.Sprintf("program_name:svc-%02d", i)
		pools[i] = d.openWith(t, cfg)
	}

	conns := make([]*sql.Conn, n)
	errs := make([]error, n)

	// Twenty at a time, so that the server's TLS handshakes overlap.
	var wg sync.WaitGroup

	slots := make(chan struct{}, 20)

	for i := range conns {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()

			conns[i], errs[i] = pools[i%programs].Conn(t.Context())
		})
	}

	wg.Wait()

	t.Cleanup(func() {
		for _, conn := range conns {
			if conn != nil {
				_ = conn.Close()
			}
		}
	})

	require.NoError(t, errors.Join(errs...), "opening %d connections", n)
}

func TestM3SamplesStayWithinTheirBudgetUnderLoad(t *testing.T) {
	t.Parallel()

	// The budget of a sample is set for a server with 1,000 sessions and 5,000 statement
	// shapes: under a second of database time, and under 100,000 bytes but for the first
	// sample, which carries the statement texts.
	const (
		connections  = 1000
		programs     = 80
		shapes       = 5000
		appPassword  = "yc-e2e-app-pw"
		budgetBytes  = 100000
		budgetDBTime = time.Second
	)

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{
		DockerOptions: []string{harness.ContainerHostOption},
		ServerOptions: []string{"--max-connections=1100"},
	})
	db.exec(t, "CREATE USER 'app'@'%' IDENTIFIED BY '"+appPassword+"'")
	holdConnections(t, db, "app", appPassword, connections, programs)

	// Each shape differs in its operators, which a statement's digest keeps.
	db.exec(t, "TRUNCATE performance_schema.events_statements_summary_by_digest")

	for k := range shapes {
		var statement strings.Builder

		statement.WriteString("SELECT 1")

		for bit := range 13 {
			if k>>bit&1 == 1 {
				statement.WriteString(" + 1")
			} else {
				statement.WriteString(" - 1")
			}
		}

		db.exec(t, statement.String())
	}

	opts := serverOptions()
	opts.Secrets = append(opts.Secrets, appPassword)
	opts.FinReplies = fullCaptureInReply(3)
	srv, server := harness.StartServerForContainers(t, dir, opts)
	config := db.config(t, dir, onTheHost, hostPeriod, time.Minute)

	agent := startAgentOnTheHost(t, dir, db, monitorArgs(config, server, srv.APIKey()))
	agent.WaitForConsole(t, fullCaptureEnded, 8*time.Minute)
	harness.WaitUntil(t, 2*hostPeriod, "four samples", func() bool { return len(samples(srv)) >= 4 })
	res := agent.Stop(t, syscall.SIGTERM)

	assert.Zero(t, res.ExitCode, "yc's exit code")
	assertSamplesComplete(t, srv, 4)

	for i, sample := range samples(srv) {
		body := harness.RequestBody(t, sample)
		t.Logf("sample %d: %d bytes, %s of database time", sample.Seq, len(body), databaseTime(body))

		assert.Regexp(t, harness.NoCyclesSkipped, harness.ClosingLine(body), "sample %d's closing line", sample.Seq)
		assert.NotContains(t, body, "deadline_exceeded", "sample %d", sample.Seq)
		assert.Less(t, databaseTime(body), budgetDBTime, "sample %d's database time", sample.Seq)

		if i > 0 {
			assert.Less(t, len(body), budgetBytes, "sample %d's size", sample.Seq)
		}
	}

	// The lists are cut, and say so.
	first := harness.RequestBody(t, samples(srv)[0])
	assert.Regexp(t, `^# sample_id=\S+ source=threads_by_application .* rows=50 truncated=true .*rows_total=([89]\d|\d{3,}) `,
		harness.Block(first, "threads_by_application"), "the first sample's threads_by_application")
	assert.Regexp(t, `^# sample_id=\S+ source=events_statements_summary_by_digest .* truncated=true .*rows_total=\d{4,} `,
		harness.Block(first, "events_statements_summary_by_digest"), "the first sample's statement list")

	assertFullCapture(t, srv, res.Console, hostUploads())
	assertConsoleClean(t, res.Console)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}
