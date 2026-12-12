package mysql

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// instrumentedThread is the own thread statement's answer where the held connection's
// statements reach the statement tables.
var instrumentedThread = fakeResult{columns: []string{"agent_instrumented"}, rows: [][]any{{"YES"}}}

// newInstrumentedHeldConn is newM3HeldConn whose own thread is instrumented.
func newInstrumentedHeldConn() *fakeHeldConn {
	conn := newM3HeldConn()
	conn.override("AS agent_instrumented", instrumentedThread)

	return conn
}

// heldConnStatements are the statements a cycle sends to newFakeHeldConn's server.
func heldConnStatements(conn *fakeHeldConn) []string {
	return ownStatements(Facts{Version: parseVersion(conn.version)})
}

func TestOwnDigestSQLDoublesEachQuoteOfTheStatement(t *testing.T) {
	assert.Equal(t, "SELECT STATEMENT_DIGEST('SELECT ''a'', ''''') AS digest", ownDigestSQL("SELECT 'a', ''"))
}

func TestOwnStatementsFollowTheServersVersionAndVariant(t *testing.T) {
	tests := []struct {
		name     string
		facts    Facts
		includes []string
		excludes []string
	}{
		{
			name:     "MySQL 8.4",
			facts:    Facts{Version: Version{8, 4, 13}},
			includes: []string{sessionStatement(sessionVariables), sameHostFactsSQL, "SHOW REPLICA STATUS"},
			excludes: []string{sessionStatement(mariadbSessionVariables), mariadbSameHostFactsSQL, "SHOW SLAVE STATUS"},
		},
		{
			name:     "MySQL 8.0.21",
			facts:    Facts{Version: Version{8, 0, 21}},
			includes: []string{"SHOW SLAVE STATUS"},
			excludes: []string{"SHOW REPLICA STATUS"},
		},
		{
			name:  "MariaDB",
			facts: Facts{Version: Version{10, 11, 14}, Variant: VariantMariaDB},
			includes: []string{
				sessionStatement(sessionVariables), sessionStatement(mariadbSessionVariables), mariadbSameHostFactsSQL,
			},
			excludes: []string{sameHostFactsSQL},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			statements := ownStatements(tc.facts)

			assert.Subset(t, statements, tc.includes)

			for _, statement := range tc.excludes {
				assert.NotContains(t, statements, statement)
			}
			assert.Equal(t, ownDigestSQL(""), statements[len(statements)-1], "the digest read lists itself")

			for _, statement := range statements {
				assert.NotContains(t, statement, `\`, "a doubled quote is the only escape the literal needs")
			}
		})
	}
}

func TestSamplerListsTheDigestOfEachStatementACycleSends(t *testing.T) {
	conn := newInstrumentedHeldConn()
	attempts := &testAttempts{}

	sampler := testSamplerWith(dialTo(conn), onTheDatabasesHost)
	attemptTo(sampler, attempts)

	result, file := sampleOnce(t, sampler, testCycleStart)

	sent := slices.Clone(conn.sent)
	for _, attempt := range attempts.conns {
		sent = append(sent, attempt.sent...)
	}

	assert.Equal(t, heldConnStatements(conn), conn.digestsRead)
	assert.Subset(t, conn.digestsRead, sent, "every statement the cycle sent is listed")
	assert.Contains(t, conn.digestsRead, sessionStatement(sessionVariables), "the SET each connection sends first")

	digests := make([]string, len(conn.digestsRead))
	for i, statement := range conn.digestsRead {
		digests[i] = fakeDigest(statement)
	}

	block := blockOf(t, file, m3OwnDigestsSource)
	assert.Equal(t, digests, block.column("digest"))
	assert.Equal(t, slices.Repeat([]string{"orders_db"}, len(digests)), block.column("schema_name"))
	assert.Contains(t, block.line, " status=OK rows=18 truncated=false scope=cluster ts=")
	assert.Equal(t, StatusComplete, result.Status)
}

func TestSamplerListsItsOwnDigestsWhereTheHeldConnectionsThreadIsInstrumentedOrUnknown(t *testing.T) {
	tests := []struct {
		name   string
		thread fakeResult
		listed bool
	}{
		{name: "instrumented", thread: instrumentedThread, listed: true},
		{name: "not instrumented", thread: fakeResult{columns: []string{"agent_instrumented"}, rows: [][]any{{"NO"}}}},
		{name: "no thread row", thread: fakeResult{columns: []string{"agent_instrumented"}}, listed: true},
		{name: "own thread refused", thread: tableRefused("threads"), listed: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn := newM3HeldConn()
			conn.override("AS agent_instrumented", tc.thread)

			_, file := sampleOnce(t, testSamplerWith(dialTo(conn), onAnotherMachine), testCycleStart)

			if !tc.listed {
				assert.NotContains(t, file, " source="+m3OwnDigestsSource+" ")
				assert.Empty(t, conn.digestsRead)

				return
			}

			assert.Len(t, blockOf(t, file, m3OwnDigestsSource).rows(), len(heldConnStatements(conn)))
		})
	}
}

func TestSamplerReadsItsOwnDigestsInOneCycleOfARun(t *testing.T) {
	first, second := newInstrumentedHeldConn(), newInstrumentedHeldConn()
	dials := []dialFunc{dialTo(first), dialTo(second)}

	sampler := testSamplerWith(func(ctx context.Context) (Querier, dbcore.Closer, error) {
		dial := dials[0]
		dials = dials[1:]

		return dial(ctx)
	}, onAnotherMachine)

	_, read := sampleAtMinute(t, sampler, 0)
	_, later := sampleAtMinute(t, sampler, 1)

	statements := len(heldConnStatements(first))
	assert.Len(t, first.digestsRead, statements, "the statements of a run do not change, so it reads their digests once")
	assert.Equal(t, blockOf(t, read, m3OwnDigestsSource).rows(), blockOf(t, later, m3OwnDigestsSource).rows())
	assert.Contains(t, later, " source="+m3OwnDigestsSource+" start_ts= end_ts= duration_ms= status=OK rows=18 ")

	first.lost = true

	sampleAtMinute(t, sampler, 2)

	assert.Len(t, second.digestsRead, statements, "a new run reads them again")
}

func TestSamplerReadsItsOwnDigestsNextCycleWhereTheDeadlineKeptTheirReadFromStarting(t *testing.T) {
	conn := newInstrumentedHeldConn()

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)
	sampler.Now = clockPastDeadlineAfter(conn, "WHERE DIGEST IS NOT NULL", testCycleStart)

	result, file := sampleAtMinute(t, sampler, 0)

	assert.Equal(t, []string{m3OwnDigestsSource, "replica_status"}, result.BlocksNotRead)
	assert.NotContains(t, file, " source="+m3OwnDigestsSource+" ")
	assert.Empty(t, conn.digestsRead)

	sampler.Now = func() time.Time { return testCycleStart.Add(time.Minute) }

	_, file = sampleAtMinute(t, sampler, 1)

	assert.Equal(t, heldConnStatements(conn), conn.digestsRead, "the next cycle on the same connection reads the whole list")
	assert.Len(t, blockOf(t, file, m3OwnDigestsSource).rows(), len(conn.digestsRead))
}

func TestSamplerReadsItsOwnDigestsInEachCycleUntilAReadSucceeds(t *testing.T) {
	conn := newInstrumentedHeldConn()
	conn.digestErr = mysqlError(1305, "42000", "FUNCTION STATEMENT_DIGEST does not exist")

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	_, file := sampleAtMinute(t, sampler, 0)

	block := blockOf(t, file, m3OwnDigestsSource)
	assert.Contains(t, block.line, " status=ERROR rows=0 truncated=false scope=cluster "+
		`error="Error 1305 (42000): FUNCTION STATEMENT_DIGEST does not exist" ts=`)
	assert.Empty(t, block.rows())

	sampleAtMinute(t, sampler, 1)

	require.Len(t, conn.digestsRead, 2, "a server that lacks the function is asked again each cycle, and the read stops at its error")

	conn.digestErr = nil

	sampleAtMinute(t, sampler, 2)
	sampleAtMinute(t, sampler, 3)

	assert.Len(t, conn.digestsRead, 2+len(heldConnStatements(conn)), "once a read succeeds, the run reads none again")
}

func TestSamplerReadsItsOwnDigestsAgainAfterACycleThatCouldNotIdentifyTheServer(t *testing.T) {
	conn := newInstrumentedHeldConn()
	conn.identifyErr = errors.New("identify failed")

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	_, file := sampleAtMinute(t, sampler, 0)

	statements := len(heldConnStatements(conn))
	assert.Len(t, blockOf(t, file, m3OwnDigestsSource).rows(), statements, "the list read is written")

	conn.identifyErr = nil

	sampleAtMinute(t, sampler, 1)
	sampleAtMinute(t, sampler, 2)

	assert.Len(t, conn.digestsRead, 2*statements,
		"the statements depend on the server's version and variant, so a list read without them is read again")
}

func TestSamplerWritesItsOwnDigestsWithoutAReadAfterTheDeadlinePassed(t *testing.T) {
	conn := newInstrumentedHeldConn()

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	sampleAtMinute(t, sampler, 0)

	start := testCycleStart.Add(time.Minute)
	sampler.Now = func() time.Time {
		if conn.count("WHERE DIGEST IS NOT NULL") == 2 {
			return start.Add(time.Minute - dbcore.DeadlineMargin(time.Minute))
		}

		return start
	}

	result, file := sampleAtMinute(t, sampler, 1)

	assert.Equal(t, []string{"replica_status"}, result.BlocksNotRead, "a kept list needs no read")
	assert.Len(t, blockOf(t, file, m3OwnDigestsSource).rows(), len(heldConnStatements(conn)))
}

func TestSamplerWritesNoOwnDigestsInACycleThatCouldNotConnect(t *testing.T) {
	conn := newInstrumentedHeldConn()
	dials := []dialFunc{dialTo(conn), refuseWith(errors.New("connection refused"))}

	sampler := testSamplerWith(func(ctx context.Context) (Querier, dbcore.Closer, error) {
		dial := dials[0]
		dials = dials[1:]

		return dial(ctx)
	}, onAnotherMachine)

	sampleAtMinute(t, sampler, 0)

	conn.lost = true

	_, file := sampleAtMinute(t, sampler, 1)

	assert.Contains(t, file, " status=connect_failed ")
	assert.NotContains(t, file, " source="+m3OwnDigestsSource+" ")
}

func TestSamplerListsNoOwnDigestsAsUnreadWhereTheRunsThreadIsNotInstrumented(t *testing.T) {
	conn := newM3HeldConn()

	sampler := testSamplerWith(dialTo(conn), onAnotherMachine)

	sampleAtMinute(t, sampler, 0)

	start := testCycleStart.Add(time.Minute)
	sampler.Now = func() time.Time {
		if conn.count("UNIX_TIMESTAMP()") == 2 {
			return start.Add(time.Minute - dbcore.DeadlineMargin(time.Minute))
		}

		return start
	}

	result, file := sampleAtMinute(t, sampler, 1)

	assert.Contains(t, result.BlocksNotRead, "my_metadata_server")
	assert.NotContains(t, result.BlocksNotRead, m3OwnDigestsSource,
		"the deadline kept the server block from reading agent_instrumented, so the run's last NO holds")
	assert.NotContains(t, file, " source="+m3OwnDigestsSource+" ")
	assert.Empty(t, conn.digestsRead)
}

func TestSamplerTakesAnUnreadThreadInstrumentationAsYesInANewRun(t *testing.T) {
	first, second := newM3HeldConn(), newInstrumentedHeldConn()
	dials := []dialFunc{dialTo(first), dialTo(second)}

	sampler := testSamplerWith(func(ctx context.Context) (Querier, dbcore.Closer, error) {
		dial := dials[0]
		dials = dials[1:]

		return dial(ctx)
	}, onAnotherMachine)

	sampleAtMinute(t, sampler, 0)

	first.lost = true
	sampler.Now = clockPastDeadlineAfter(second, "UNIX_TIMESTAMP()", testCycleStart.Add(time.Minute))

	result, _ := sampleAtMinute(t, sampler, 1)

	assert.Contains(t, result.BlocksNotRead, "my_metadata_server")
	assert.Contains(t, result.BlocksNotRead, m3OwnDigestsSource,
		"the new run has not read agent_instrumented, and an unknown value counts as YES")
}
