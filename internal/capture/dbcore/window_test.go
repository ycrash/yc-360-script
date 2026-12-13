package dbcore

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Window behaviour is tested through postgres; these pin what an engine parameterises.

var testStart = time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)

type fakeFacts struct{ schema string }

type fakeQuerier struct{ closed bool }

func (q *fakeQuerier) Close(context.Context) error {
	q.closed = true

	return nil
}

type fakeCollector struct {
	artifact Artifact
	err      error
}

func (c fakeCollector) Artifact() Artifact { return c.artifact }

func (c fakeCollector) Sample(_ context.Context, _ *fakeQuerier, w io.Writer, s SampleContext[fakeFacts]) error {
	if c.err != nil {
		return c.err
	}

	return WriteSampleHeader(w, "testdb", testLocation(s), c.artifact, s, SampleHeader{
		Source: c.artifact.Name, Status: StatusOK,
	})
}

func testLocation(s SampleContext[fakeFacts]) []HeaderField {
	return []HeaderField{{"db", s.Database}, {"schema", s.Engine.schema}}
}

func testEngine(dial func(context.Context) (*fakeQuerier, Closer, error)) Engine[*fakeQuerier, fakeFacts] {
	return Engine[*fakeQuerier, fakeFacts]{
		Name: "testdb",
		Dial: dial,
		Identify: func(_ context.Context, _ *fakeQuerier, base SampleContext[fakeFacts]) SampleContext[fakeFacts] {
			base.Database = "orders"
			base.EngineVersion = "8.4.3"
			base.Engine.schema = "orders_schema"

			return base
		},
		Location:            testLocation,
		ErrorText:           func(err error) string { return RedactError(err, "s3cret") },
		ConnectErrorText:    func(err error) string { return "refused" },
		ConnectTimeout:      time.Second,
		DefaultSampleBudget: time.Second,
		CloseMargin:         time.Second,
	}
}

func runTestWindow(t *testing.T, engine Engine[*fakeQuerier, fakeFacts], collectors ...Collector[*fakeQuerier, fakeFacts]) []ArtifactResult {
	t.Helper()

	return runWindow(t, context.Background(), testWindow(t, engine, collectors...))
}

// testWindow is a 10-second window over collectors in a directory of the test's own, on
// a clock that moves only when a timeline waits, shared by every timeline.
func testWindow(t *testing.T, engine Engine[*fakeQuerier, fakeFacts], collectors ...Collector[*fakeQuerier, fakeFacts]) *Window[*fakeQuerier, fakeFacts] {
	t.Helper()
	t.Chdir(t.TempDir())

	var mu sync.Mutex

	now := testStart

	return &Window[*fakeQuerier, fakeFacts]{
		Engine:     engine,
		Duration:   10 * time.Second,
		Collectors: collectors,
		CaptureID:  "capture-1",
		TargetID:   "orders-primary",
		Database:   "configured",
		Seams: Seams{
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()

				return now
			},
			After: func(d time.Duration) <-chan time.Time {
				mu.Lock()
				now = now.Add(d)
				ch := make(chan time.Time, 1)
				ch <- now
				mu.Unlock()

				return ch
			},
		},
	}
}

// runWindow runs window under ctx and closes its files when the test ends.
func runWindow(t *testing.T, ctx context.Context, window *Window[*fakeQuerier, fakeFacts]) []ArtifactResult {
	t.Helper()

	results := window.Run(ctx)
	for _, result := range results {
		if result.File != nil {
			t.Cleanup(func() { result.File.Close() })
		}
	}

	return results
}

func fileLines(t *testing.T, result ArtifactResult) []string {
	t.Helper()

	content, err := os.ReadFile(result.Artifact.FileName)
	require.NoError(t, err)

	return strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
}

func TestWindowWritesTheEnginesNameAndLocationOnEveryHeader(t *testing.T) {
	conn := &fakeQuerier{}
	engine := testEngine(func(context.Context) (*fakeQuerier, Closer, error) { return conn, conn, nil })

	results := runTestWindow(t, engine,
		fakeCollector{artifact: Artifact{Name: "t_ok", FileName: "t_ok.txt", Scope: "cluster", Schedule: Periodic(5 * time.Second)}},
		fakeCollector{
			artifact: Artifact{Name: "t_fail", FileName: "t_fail.txt", Scope: "cluster", Schedule: StartEnd()},
			err:      errors.New("denied for s3cret"),
		},
	)

	ok := fileLines(t, results[0])
	assert.Equal(t, "# engine=testdb source=t_ok v=1 format=csv scope=cluster db=configured schema= status=started "+
		"window=10s schedule=periodic interval=5s samples_expected=3 ts=2026-10-27T09:00:00.000Z", ok[0],
		"the preamble is written before the connection names its database")
	assert.Equal(t, "# capture_id=capture-1 target_id=orders-primary engine=testdb engine_version=8.4.3 v=1 "+
		"format=csv db=orders schema=orders_schema", ok[1])
	assert.Equal(t, "# engine=testdb source=t_ok v=1 format=csv scope=cluster db=orders schema=orders_schema "+
		"status=complete samples_expected=3 samples_written=3 samples_skipped=0 ts=2026-10-27T09:00:10.000Z", ok[len(ok)-1])

	failed := fileLines(t, results[1])
	assert.Equal(t, "# engine=testdb source=t_fail v=1 format=csv scope=cluster db=orders schema=orders_schema "+
		`sample=1 sample_error="denied for <redacted>" ts=2026-10-27T09:00:00.000Z`, failed[1],
		"a stub carries the engine's location and its redaction")

	assert.True(t, conn.closed)
}

func TestWindowWritesNoLineIntoAFileWithNoHeaders(t *testing.T) {
	conn := &fakeQuerier{}
	engine := testEngine(func(context.Context) (*fakeQuerier, Closer, error) { return conn, conn, nil })

	results := runTestWindow(t, engine, fakeCollector{
		artifact: Artifact{Name: "t_plain", FileName: "t_plain.txt", Scope: "cluster", Schedule: StartEnd(), NoHeaders: true},
		err:      errors.New("denied for s3cret"),
	})

	content, err := os.ReadFile("t_plain.txt")
	require.NoError(t, err)
	assert.Empty(t, string(content), "no preamble, sample-error block or closing block")

	assert.Equal(t, StatusPartial, results[0].Status, "the outcome is still reported, outside the file")
	assert.Equal(t, "denied for <redacted>", results[0].Err)
}

func TestWindowDialsAgainOnlyAfterARefusedSlot(t *testing.T) {
	dials := 0
	slotRefused := errors.New("too many connections")

	engine := testEngine(func(context.Context) (*fakeQuerier, Closer, error) {
		dials++

		return nil, nil, slotRefused
	})

	fast := fakeCollector{artifact: Artifact{Name: "f", FileName: "f.txt", Schedule: Once(), Connection: ConnectionFast}}
	slow := fakeCollector{artifact: Artifact{Name: "s", FileName: "s.txt", Schedule: Once(), Connection: ConnectionExpensive}}

	results := runTestWindow(t, engine, slow, fast)
	assert.Equal(t, 1, dials, "a refusal the engine does not call a slot refusal is the target's")
	assert.Equal(t, StatusConnectFailed, results[0].Status)

	for _, result := range results {
		assert.ErrorIs(t, result.ConnectErr, slotRefused,
			"%s: an undialled connection carries the refusal that stopped the dialling", result.Artifact.Name)
	}

	dials = 0
	engine.SlotRefused = func(err error) bool { return errors.Is(err, slotRefused) }

	runTestWindow(t, engine, slow, fast)
	assert.Equal(t, 2, dials, "a refused slot fails only its own connection")
}

type losingConn struct {
	fakeQuerier

	lost bool
}

func (c *losingConn) Lost() bool { return c.lost }

func (c *losingConn) LossError() error { return errors.New("connection reset by peer") }

type losingCollector struct {
	fakeCollector

	conn *losingConn
}

func (c losingCollector) Sample(_ context.Context, _ *fakeQuerier, _ io.Writer, _ SampleContext[fakeFacts]) error {
	c.conn.lost = true

	return errors.New("connection reset by peer")
}

func TestWindowKeepsAFileFinishedBeforeALossCompleteOnlyWhereTheEngineSaysSo(t *testing.T) {
	for _, keep := range []bool{false, true} {
		conn := &losingConn{}

		engine := testEngine(func(context.Context) (*fakeQuerier, Closer, error) { return &conn.fakeQuerier, conn, nil })
		engine.KeepsFinishedOnLoss = keep

		results := runTestWindow(t, engine,
			fakeCollector{artifact: Artifact{Name: "t_once", FileName: "t_once.txt", Schedule: Once()}},
			losingCollector{
				fakeCollector: fakeCollector{artifact: Artifact{Name: "t_lost", FileName: "t_lost.txt", Schedule: Periodic(5 * time.Second)}},
				conn:          conn,
			},
		)

		assert.Equal(t, StatusConnectionLost, results[1].Status, "the file the loss cut short")

		once := fileLines(t, results[0])
		if !keep {
			assert.Equal(t, StatusConnectionLost, results[0].Status, "off, the loss overrides every file on the connection")
			assert.Contains(t, once[len(once)-1], `connection_error="connection reset by peer"`)

			continue
		}

		assert.Equal(t, StatusComplete, results[0].Status)
		assert.Empty(t, results[0].Err)
		assert.Contains(t, once[len(once)-1], "status=complete samples_expected=1 samples_written=1")
		assert.NotContains(t, once[len(once)-1], "connection_error=")
	}
}

type optionalCollector struct {
	fakeCollector

	withoutConnection bool
	queriers          *[]*fakeQuerier
	onSample          func()
}

func (c optionalCollector) SamplesWithoutConnection() bool { return c.withoutConnection }

func (c optionalCollector) Sample(ctx context.Context, q *fakeQuerier, w io.Writer, s SampleContext[fakeFacts]) error {
	*c.queriers = append(*c.queriers, q)

	if c.onSample != nil {
		c.onSample()
	}

	return c.fakeCollector.Sample(ctx, q, w, s)
}

func TestWindowSamplesOnlyTheCollectorsThatNeedNoConnectionWhereItWasRefused(t *testing.T) {
	refused := errors.New("connection refused")
	engine := testEngine(func(context.Context) (*fakeQuerier, Closer, error) { return nil, nil, refused })

	var optional, required []*fakeQuerier

	every := func(name string) fakeCollector {
		return fakeCollector{artifact: Artifact{Name: name, FileName: name + ".txt", Scope: "cluster", Schedule: Every(5 * time.Second)}}
	}

	results := runTestWindow(t, engine,
		optionalCollector{fakeCollector: every("t_optional"), withoutConnection: true, queriers: &optional},
		optionalCollector{fakeCollector: every("t_required"), queriers: &required},
	)

	assert.Equal(t, []*fakeQuerier{nil, nil}, optional, "sampled at each offset, with no connection to query")
	assert.Empty(t, required, "a collector that needs its connection does not sample without it")

	for _, result := range results {
		assert.Equal(t, StatusConnectFailed, result.Status, result.Artifact.Name)
		assert.ErrorIs(t, result.ConnectErr, refused, result.Artifact.Name)
	}

	assert.Equal(t, 2, results[0].SamplesWritten)
	assert.Equal(t, 0, results[1].SamplesWritten)

	lines := fileLines(t, results[0])
	assert.Equal(t, "# engine=testdb source=t_optional v=1 format=csv scope=cluster db=configured schema= "+
		"status=connect_failed samples_expected=2 samples_written=2 samples_skipped=0 connect_error=refused "+
		"ts=2026-10-27T09:00:10.000Z", lines[len(lines)-1],
		"the file closes at the window's end, as a connected one does, and still says the connection was refused")
}

type unconnectedCollector struct {
	fakeCollector

	calls *int
}

func (c unconnectedCollector) WriteUnconnected(w io.Writer, s SampleContext[fakeFacts]) error {
	*c.calls++

	_, err := io.WriteString(w, "unconnected at "+s.At.Format(time.RFC3339)+"\n")

	return err
}

func TestWindowCallsWriteUnconnectedOnlyForTheCollectorsWhoseConnectionWasRefused(t *testing.T) {
	conn := &fakeQuerier{}
	slotRefused := errors.New("too many connections")
	dials := 0

	engine := testEngine(func(context.Context) (*fakeQuerier, Closer, error) {
		dials++
		if dials == 1 {
			return conn, conn, nil
		}

		return nil, nil, slotRefused
	})
	engine.SlotRefused = func(err error) bool { return errors.Is(err, slotRefused) }

	var connectedCalls, refusedCalls int

	results := runTestWindow(t, engine,
		unconnectedCollector{
			fakeCollector: fakeCollector{artifact: Artifact{Name: "t_fast", FileName: "t_fast.txt", Schedule: Once(), Connection: ConnectionFast}},
			calls:         &connectedCalls,
		},
		unconnectedCollector{
			fakeCollector: fakeCollector{artifact: Artifact{Name: "t_slow", FileName: "t_slow.txt", Schedule: Once(), Connection: ConnectionExpensive}},
			calls:         &refusedCalls,
		},
	)

	assert.Equal(t, 0, connectedCalls, "an opened connection's collector samples instead")
	assert.Equal(t, 1, refusedCalls)
	assert.Equal(t, StatusComplete, results[0].Status)
	assert.Equal(t, StatusConnectFailed, results[1].Status)

	lines := fileLines(t, results[1])
	require.Len(t, lines, 3, "preamble, what the collector wrote, closing block")
	assert.Equal(t, "unconnected at 2026-10-27T09:00:00Z", lines[1])
	assert.Contains(t, lines[2], "status=connect_failed samples_expected=1 samples_written=0")
}

func TestWindowCallsAfterDialOnceWithTheRefusedConnectionsBeforeAnySample(t *testing.T) {
	conn := &fakeQuerier{}
	slotRefused := errors.New("too many connections")
	dials := 0

	engine := testEngine(func(context.Context) (*fakeQuerier, Closer, error) {
		dials++
		if dials == 1 {
			return conn, conn, nil
		}

		return nil, nil, slotRefused
	})
	engine.SlotRefused = func(err error) bool { return errors.Is(err, slotRefused) }

	every := func(name, connection string) fakeCollector {
		return fakeCollector{artifact: Artifact{
			Name: name, FileName: name + ".txt", Scope: "cluster", Schedule: Every(5 * time.Second), Connection: connection,
		}}
	}

	var connected, unconnected []*fakeQuerier

	window := testWindow(t, engine,
		optionalCollector{fakeCollector: every("t_fast", ConnectionFast), queriers: &connected},
		optionalCollector{fakeCollector: every("t_normal", ConnectionNormal), withoutConnection: true, queriers: &unconnected},
	)

	var calls [][]ArtifactResult

	window.AfterDial = func(results []ArtifactResult) {
		assert.Empty(t, connected, "before any sample")
		assert.Empty(t, unconnected)

		calls = append(calls, results)
	}

	results := runWindow(t, context.Background(), window)

	require.Len(t, calls, 1)
	assert.Empty(t, calls[0][0].Status, "a connection that opened has no outcome yet")
	assert.Equal(t, StatusConnectFailed, calls[0][1].Status)
	assert.ErrorIs(t, calls[0][1].ConnectErr, slotRefused)
	assert.Equal(t, "too many connections", calls[0][1].Err, "the error as the closing pass records it")
	assert.True(t, calls[0][1].SamplesWithoutConnection, "the refused file's collector samples without its connection")
	assert.False(t, calls[0][0].SamplesWithoutConnection, "a connection that opened")

	assert.Equal(t, []*fakeQuerier{conn, conn}, connected)
	assert.Equal(t, []*fakeQuerier{nil, nil}, unconnected, "the refused timeline samples concurrently with the connected one")
	assert.Equal(t, StatusComplete, results[0].Status)
	assert.Equal(t, StatusConnectFailed, results[1].Status)
	assert.Equal(t, 2, results[1].SamplesWritten)
}

func TestWindowStopsATimelineWithoutAConnectionWithoutWaitingForTheWindowsEnd(t *testing.T) {
	engine := testEngine(func(context.Context) (*fakeQuerier, Closer, error) {
		return nil, nil, errors.New("connection refused")
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var queriers []*fakeQuerier

	results := runWindow(t, ctx, testWindow(t, engine, optionalCollector{
		fakeCollector: fakeCollector{artifact: Artifact{
			Name: "t_optional", FileName: "t_optional.txt", Scope: "cluster", Schedule: Every(5 * time.Second),
		}},
		withoutConnection: true,
		queriers:          &queriers,
		onSample:          cancel,
	}))

	assert.Len(t, queriers, 1)
	assert.Equal(t, StatusConnectFailed, results[0].Status, "the refusal still says why the file is short")

	lines := fileLines(t, results[0])
	assert.Equal(t, "# engine=testdb source=t_optional v=1 format=csv scope=cluster db=configured schema= "+
		"status=connect_failed samples_expected=2 samples_written=1 samples_skipped=0 connect_error=refused "+
		"ts=2026-10-27T09:00:00.000Z", lines[len(lines)-1])
}

func TestWindowSkipsWriteUnconnectedForAFileThatCouldNotBeCreated(t *testing.T) {
	engine := testEngine(func(context.Context) (*fakeQuerier, Closer, error) {
		return nil, nil, errors.New("connection refused")
	})

	calls := 0

	results := runTestWindow(t, engine, unconnectedCollector{
		fakeCollector: fakeCollector{artifact: Artifact{
			Name: "t_lost", FileName: filepath.Join("missing", "t_lost.txt"), Schedule: Once(),
		}},
		calls: &calls,
	})

	assert.Zero(t, calls)
	assert.ErrorContains(t, results[0].IOErr, "failed to create")
}
