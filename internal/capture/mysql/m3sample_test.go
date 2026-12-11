package mysql

import (
	"bytes"
	"context"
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

// testSamplerWith returns a sampler of one-minute cycles for testMonitorTarget that
// connect through dial, with fixed run names and clocks.
func testSamplerWith(dial dialFunc) *Sampler {
	sampler := newSampler(testMonitorTarget(), SamplerOptions{Interval: time.Minute}, dial)
	sampler.Monitor.NewCaptureID = func() string { return testCaptureID }
	sampler.Monitor.StatementClock = steppedStatements
	sampler.Now = func() time.Time { return testCycleStart }

	return sampler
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
	sampler := testSamplerWith(refuseWith(tooManyConnections()))

	var file bytes.Buffer

	result, err := sampler.Sample(context.Background(), testCycleStart, 0, &file, nil)
	require.NoError(t, err)

	assertGoldens(t, map[string]string{M3FileName: file.String()}, "connect_failed")
	assert.Equal(t, StatusConnectFailed, result.Status)
	require.NotNil(t, result.Report)
	assert.Contains(t, result.Report.Message("MySQL"), "Each cycle tries again")
}

func TestSamplerWritesAConnectedCycleBetweenItsOpeningAndClosingLines(t *testing.T) {
	conn := newFakeHeldConn()
	conn.on("SELECT 1 AS one", fakeResult{columns: []string{"one"}, rows: [][]any{{1}}})

	sampler := testSamplerWith(dialTo(conn))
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
	sampler := testSamplerWith(dialTo(newFakeHeldConn()))

	var file bytes.Buffer

	result, err := sampler.Sample(context.Background(), testCycleStart, 0, &file, nil)
	require.NoError(t, err)

	assert.Equal(t, StatusPartial, result.Status, "a cycle in which no read of the database succeeded")
	assert.Equal(t, 0, result.SamplesWritten)
}
