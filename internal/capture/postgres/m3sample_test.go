package postgres

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testSamplerWith returns a sampler of one-minute cycles that connect through dial.
func testSamplerWith(dial connectFunc) *Sampler {
	sampler := newSampler(testTarget(), time.Minute, dial)
	sampler.Monitor.NewCaptureID = func() string { return testCaptureID }
	sampler.Monitor.StatementClock = steppedStatements

	return sampler
}

func TestSamplerRefusedForWantOfASlot(t *testing.T) {
	tooMany := classifyConnectError(fmt.Errorf("failed to connect to `user=ycrash_monitor database=orders_db`: %w",
		&pgconn.PgError{Severity: "FATAL", Code: "53300", Message: `too many connections for role "ycrash_monitor"`}))

	sampler := testSamplerWith(func(context.Context, Target) (windowConn, error) { return nil, tooMany })

	var file bytes.Buffer

	result, err := sampler.Sample(context.Background(), testCycleStart, 0, &file)
	require.NoError(t, err)

	assert.Equal(t, golden(t, "pg_m3_connect_failed.txt"), file.String())
	assert.Equal(t, StatusConnectFailed, result.Status)
	require.NotNil(t, result.Report)
	assert.Contains(t, result.Report.Message("PostgreSQL"), "Each cycle tries again")
}

func TestSamplerNamesTheDatabaseTheConnectionReached(t *testing.T) {
	sampler := testSamplerWith(func(context.Context, Target) (windowConn, error) { return newFakeWindowConn(), nil })

	var file bytes.Buffer

	_, err := sampler.Sample(context.Background(), testCycleStart, 0, &file)
	require.NoError(t, err)

	opening, _, _ := strings.Cut(file.String(), "\n")
	assert.Equal(t, "# engine=postgres source=pg_m3 v=1 format=csv scope=cluster db=orders_db dbid=16401 "+
		"status=started schedule=periodic interval=60s samples_expected=1 ts=2026-11-16T09:12:00.000Z", opening)
}
