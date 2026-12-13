package m3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"yc-agent/internal/capture"
	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/config"
	"yc-agent/internal/fakeserver"
	"yc-agent/internal/logger"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSampler returns its results in turn, one per cycle, writing file each time, and
// records the answers it is given. Each sample passes its result's same-host answer
// on, as the agent block does; onSample, unless nil, runs first with the cycle's
// context and decides when, calling answer.
type fakeSampler struct {
	results  []dbcore.SampleResult
	file     string
	err      error
	onSample func(ctx context.Context, answer func())

	cycles   []time.Time
	skipped  []int
	uploaded []bool
	closed   int
}

func (s *fakeSampler) Sample(ctx context.Context, at time.Time, skipped int, w io.Writer,
	onSameHostAnswer func(dbcore.SameHostAnswer),
) (dbcore.SampleResult, error) {
	result := s.results[len(s.cycles)]
	answer := func() { onSameHostAnswer(result.SameHost) }

	if s.onSample != nil {
		s.onSample(ctx, answer)
	} else {
		answer()
	}

	s.cycles = append(s.cycles, at)
	s.skipped = append(s.skipped, skipped)

	if s.err != nil {
		return result, s.err
	}

	_, err := io.WriteString(w, s.file)

	return result, err
}

func (s *fakeSampler) Uploaded(_ dbcore.SampleResult, ok bool) { s.uploaded = append(s.uploaded, ok) }

func (s *fakeSampler) Close() { s.closed++ }

func testDatabase(sampler *fakeSampler) *database {
	d := newDatabase(cycleTargetID, time.Minute)
	d.sampler = sampler
	d.engine = "PostgreSQL"
	d.logName = "PostgreSQL server log"
	d.fileName = "pg_m3.txt"
	d.dataType = "pgM3"
	d.hostReasons = func(reason string) dbcore.HostReason {
		switch reason {
		case "backend_pid":
			return dbcore.HostReason{Why: "found the database process serving the agent's connection"}
		case "pid_absent":
			return dbcore.HostReason{Why: "no process of it was found here"}
		case "container":
			return dbcore.HostReason{Why: "the agent runs in a container", Step: "Run the agent with --pid=host."}
		}

		return dbcore.HostReason{}
	}

	return d
}

func useFakeServer(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	previous := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = previous })

	config.GlobalConfig = config.Config{}
	config.GlobalConfig.ApiKey = srv.APIKey()
	config.GlobalConfig.VerifySSL = true
	config.GlobalConfig.HttpClientTimeout = config.Duration(10 * time.Second)
}

func sampleResult(status string, answer dbcore.SameHostAnswer) dbcore.SampleResult {
	return dbcore.SampleResult{CycleResult: dbcore.CycleResult{Status: status}, SameHost: answer}
}

var (
	onHostAnswer       = dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostYes, By: "backend_pid"}
	offHostAnswer      = dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: "pid_absent"}
	declaredAnswer     = dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostYes, By: dbcore.OnDBHostByConfigured}
	noConnectionAnswer = dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostUnknown, Reason: dbcore.HostReasonNoConnection}
)

func TestDatabaseSampleTellsTheSamplerHowItsUploadWasAnswered(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{
		TargetID: cycleTargetID,
		Replies:  map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.M3Receiver: {{Status: 500}, {}}},
	})
	useFakeServer(t, srv)

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, offHostAnswer), sampleResult(dbcore.StatusComplete, offHostAnswer)},
		file:    "# engine=postgres source=pg_m3\n",
	}
	db := testDatabase(sampler)
	dir := t.TempDir()

	at := time.Date(2026, 12, 4, 9, 12, 0, 0, time.UTC)
	db.sample(dir, srv.URLFor(fakeserver.M3Receiver), at, 0, nil)
	db.sample(dir, srv.URLFor(fakeserver.M3Receiver), at.Add(2*time.Minute), 1, nil)

	assert.Equal(t, []bool{false, true}, sampler.uploaded, "a 500, then a 200")
	assert.Equal(t, []time.Time{at, at.Add(2 * time.Minute)}, sampler.cycles)
	assert.Equal(t, []int{0, 1}, sampler.skipped)

	for _, r := range srv.Requests() {
		assert.Equal(t, "pgM3", r.DT)
		assert.Equal(t, []string{cycleTargetID}, r.Query["target_id"])

		body, err := r.Body()
		require.NoError(t, err)
		assert.Equal(t, sampler.file, string(body))
	}

	written, err := os.ReadFile(filepath.Join(dir, "pg_m3.txt"))
	require.NoError(t, err)
	assert.Equal(t, sampler.file, string(written))
	assert.Empty(t, srv.Violations())
}

func TestDatabaseSampleThatCouldNotBeWrittenIsNotSent(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, onHostAnswer)},
		err:     errors.New("short write"),
	}

	logs := captureLogEntries(t)

	onHost := false
	testDatabase(sampler).sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, func() { onHost = true })

	assert.True(t, onHost, "host data still starts once the same-host answer is known")
	assert.Equal(t, []bool{false}, sampler.uploaded)
	assert.Empty(t, srv.Requests())
	assert.Equal(t, []string{"warn: The PostgreSQL sample was not sent, because it could not be written: short write"},
		messagesContaining(logs(), "could not be written"))
}

func TestDatabaseSampleIntoADirectoryThatIsGoneIsNotSent(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	sampler := &fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, offHostAnswer)}, file: "x\n"}

	logs := captureLogEntries(t)

	testDatabase(sampler).sample(filepath.Join(t.TempDir(), "gone"), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)

	assert.Equal(t, []bool{false}, sampler.uploaded)
	assert.Empty(t, srv.Requests())

	warnings := messagesContaining(logs(), "could not be written")
	require.Len(t, warnings, 1)
	assert.True(t, strings.HasPrefix(warnings[0], "warn: The PostgreSQL sample was not sent"), warnings[0])
}

type logEntry struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

// lockedBuffer is a buffer that goroutines logging at the same time can share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

// take returns what was written and empties the buffer.
func (b *lockedBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	written := b.buf.String()
	b.buf.Reset()

	return written
}

func captureLogEntries(t *testing.T) func() []logEntry {
	t.Helper()

	previous := logger.GetLogger()
	t.Cleanup(func() { logger.SetLogger(previous) })

	var buf lockedBuffer
	redirected := zerolog.New(&buf)
	logger.SetLogger(&redirected)

	return func() []logEntry {
		var entries []logEntry

		for line := range strings.SplitSeq(strings.TrimSpace(buf.take()), "\n") {
			if line == "" {
				continue
			}

			var entry logEntry
			require.NoError(t, json.Unmarshal([]byte(line), &entry), line)
			entries = append(entries, entry)
		}

		return entries
	}
}

func messagesContaining(entries []logEntry, text string) []string {
	var messages []string

	for _, entry := range entries {
		if strings.Contains(entry.Message, text) {
			messages = append(messages, entry.Level+": "+entry.Message)
		}
	}

	return messages
}

func TestEachEnginesDatabaseUsesItsOwnHostReasonWords(t *testing.T) {
	tests := []struct {
		name     string
		database *database
		reason   string
	}{
		{
			name:     "PostgreSQL",
			database: newPostgresDatabase(&config.Postgres{DBTarget: config.DBTarget{ID: cycleTargetID}}, time.Minute),
			reason:   "pid_absent",
		},
		{
			name:     "MySQL",
			database: newMySQLDatabase(&config.MySQL{DBTarget: config.DBTarget{ID: cycleTargetID}}, time.Minute),
			reason:   "start_time_mismatch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLogEntries(t)

			offHost := dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: tt.reason}
			tt.database.describeSameHost(sampleResult(dbcore.StatusComplete, offHost))

			assert.Equal(t, []string{"info: This machine does not run the database, so host data (top, df) is not sent."},
				messagesContaining(logs(), "host data"))
		})
	}
}

func TestDatabaseSampleDescribesTheSameHostAnswerWhenItChanges(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	contradicted := sampleResult(dbcore.StatusComplete, offHostAnswer)
	contradicted.DeclarationContradicted = true

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{contradicted, contradicted, sampleResult(dbcore.StatusComplete, onHostAnswer)},
		file:    "x\n",
	}
	db := testDatabase(sampler)
	logs := captureLogEntries(t)

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
	first := logs()

	assert.Equal(t, []string{
		"warn: agentOnDbHost: true in the db: block is overridden: the database does not run on this machine " +
			"(no process of it was found here). Host data (top, df) is not sent.",
	}, messagesContaining(first, "agentOnDbHost"), "one line for one fact")
	assert.Empty(t, messagesContaining(first, "Host capture"))
	assert.Equal(t, []string{"info: orders-primary: sample sent; PostgreSQL was read. " +
		"(status=complete sent=true agent_on_db_host=no reason=pid_absent)"},
		messagesContaining(first, "orders-primary:"))

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
	second := logs()

	assert.Empty(t, messagesContaining(second, "agentOnDbHost"), "the same answer is not described again")
	assert.Empty(t, messagesContaining(second, "host data"))
	assert.Len(t, messagesContaining(second, "orders-primary:"), 1, "each cycle says how its sample went")

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
	third := logs()

	assert.Equal(t, []string{"info: This machine runs the database (found the database process serving the agent's connection), " +
		"so host data (top, df) is sent each cycle."}, messagesContaining(third, "runs the database"))
	assert.Equal(t, []string{"info: orders-primary: sample sent; PostgreSQL was read. (status=complete sent=true agent_on_db_host=yes)"},
		messagesContaining(third, "orders-primary:"))
}

func TestDatabaseSampleReportsARefusedConnectionTheSamplerPassesOn(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	refused := sampleResult(dbcore.StatusConnectFailed, dbcore.SameHostAnswer{
		OnDBHost: dbcore.OnDBHostUnknown, Reason: dbcore.HostReasonNoConnection,
	})
	refused.Report = &dbcore.ConnectReport{
		ConnectFailure: dbcore.ConnectFailure{Cause: "nothing is accepting connections at db:5433"},
		Detail:         "dial tcp db:5433: connection refused",
	}

	sampler := &fakeSampler{results: []dbcore.SampleResult{refused}, file: "x\n"}
	logs := captureLogEntries(t)

	testDatabase(sampler).sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)

	assert.Equal(t, []string{
		"error: PostgreSQL connection failed: nothing is accepting connections at db:5433. Each cycle tries again; " +
			"this is shown again only if the error changes. Details: dial tcp db:5433: connection refused",
	}, messagesContaining(logs(), "connection failed"))
}

func TestDatabaseSampleReportsNoStoppedDialOnceMonitoringStops(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	stopped := sampleResult(dbcore.StatusConnectFailed, dbcore.SameHostAnswer{
		OnDBHost: dbcore.OnDBHostUnknown, Reason: dbcore.HostReasonNoConnection,
	})
	stopped.Failure = dbcore.ConnectFailure{Cause: "the run was stopped before the connection opened", Stopped: true}
	stopped.Report = &dbcore.ConnectReport{ConnectFailure: stopped.Failure, Detail: "context canceled"}

	logs := captureLogEntries(t)

	sampler := &fakeSampler{results: []dbcore.SampleResult{stopped}, file: "x\n"}
	d := testDatabase(sampler)

	// The stop arrives while the cycle dials.
	sampler.onSample = func(_ context.Context, answer func()) {
		d.cancel()
		answer()
	}

	d.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)

	require.Len(t, sampler.cycles, 1, "the cycle was sampled")

	entries := logs()
	assert.Empty(t, messagesContaining(entries, "connection failed"), "a stop is not a failed connection")
	assert.Len(t, messagesContaining(entries, cycleTargetID+": sample sent; no database data, since monitoring was stopped "+
		"before the connection to PostgreSQL opened."), 1, "the cycle's line points at no error, since none was printed")
}

func TestDatabaseSampleSaysWhenAMeasurementReplacesAgentOnDbHost(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{
			sampleResult(dbcore.StatusConnectFailed, declaredAnswer),
			sampleResult(dbcore.StatusComplete, onHostAnswer),
		},
		file: "x\n",
	}
	db := testDatabase(sampler)
	logs := captureLogEntries(t)

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
	assert.Equal(t, []string{
		"info: agentOnDbHost: true is set and the check could not answer, so host data (top, df) is sent each cycle as declared.",
	}, messagesContaining(logs(), "host data"), "agentOnDbHost answered: nothing was confirmed")

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
	assert.Equal(t, []string{"info: This machine runs the database (found the database process serving the agent's connection), " +
		"so host data (top, df) is sent each cycle."}, messagesContaining(logs(), "host data"))
}

func TestDatabaseSampleReportsEveryLostConnection(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	lost := sampleResult(dbcore.StatusConnectionLost, noConnectionAnswer)
	lost.ConnectionError = "FATAL: terminating connection due to administrator command (SQLSTATE 57P01)"

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{lost, lost, sampleResult(dbcore.StatusConnectionLost, noConnectionAnswer)},
		file:    "x\n",
	}
	db := testDatabase(sampler)
	logs := captureLogEntries(t)

	for range 3 {
		db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
	}

	lostLine := "warn: PostgreSQL connection lost: FATAL: terminating connection due to administrator command " +
		"(SQLSTATE 57P01). The next cycle opens a new connection."
	assert.Equal(t, []string{lostLine, lostLine, "warn: PostgreSQL connection lost. The next cycle opens a new connection."},
		messagesContaining(logs(), "connection lost"), "each loss is its own event")
}

func TestDatabaseSampleReportsACycleThatReachedItsDeadline(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	stopped := sampleResult(dbcore.StatusDeadlineExceeded, offHostAnswer)
	stopped.BlocksNotRead = []string{"pg_stat_statements", "pg_stat_statements_text"}

	db := testDatabase(&fakeSampler{results: []dbcore.SampleResult{stopped}, file: "x\n"})
	logs := captureLogEntries(t)

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)

	assert.Equal(t, []string{"warn: The PostgreSQL cycle reached its deadline before these reads could start, so the " +
		"sample was sent without them: pg_stat_statements, pg_stat_statements_text. If this repeats, the database is answering slowly, and a " +
		"longer m3Frequency gives the reads more time."},
		messagesContaining(logs(), "reached its deadline"))
	assert.Len(t, srv.Requests(), 1, "the sample is still sent")
	assert.Empty(t, srv.Violations())
}

// stopTestTimeout bounds every wait in the stop tests, so that a stop that does not
// reach the cycle fails the test rather than hanging it.
const stopTestTimeout = 10 * time.Second

// waitFor returns what ch delivers, and fails the test if nothing does in time.
func waitFor[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case v := <-ch:
		return v
	case <-time.After(stopTestTimeout):
		t.Fatalf("nothing arrived within %s", stopTestTimeout)

		var zero T

		return zero
	}
}

// returnsInTime runs f, and fails the test if it has not returned in time.
func returnsInTime(t *testing.T, f func()) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		defer close(done)
		f()
	}()

	waitFor(t, done)
}

// sampleUntilCancelled makes sampler's next sample wait until its cycle is cancelled.
// started is closed once the sample has begun.
func sampleUntilCancelled(sampler *fakeSampler) (started chan struct{}) {
	begun := make(chan struct{})

	sampler.onSample = func(ctx context.Context, answer func()) {
		answer()
		close(begun)
		<-ctx.Done()
	}

	return begun
}

// stoppableDatabaseApp returns the M3 app for a database monitored through sampler,
// against srv, which removes each cycle's directory once the cycle ends.
func stoppableDatabaseApp(t *testing.T, srv *fakeserver.Server, sampler *fakeSampler) *M3App {
	t.Helper()

	monitorUnreachablePostgres(t, srv)
	config.GlobalConfig.DeferDelete = true

	app := NewM3App()
	app.database.sampler = sampler

	return app
}

// cycleDirectories returns the cycle directories left in the working directory.
func cycleDirectories(t *testing.T) []string {
	t.Helper()

	dirs, err := filepath.Glob("yc-*")
	require.NoError(t, err)

	return slices.DeleteFunc(dirs, func(dir string) bool { return strings.HasPrefix(dir, fullCaptureDirPrefix) })
}

// fullCaptureDirectories returns the full captures' directories left in the working
// directory.
func fullCaptureDirectories(t *testing.T) []string {
	t.Helper()

	dirs, err := filepath.Glob(fullCaptureDirPrefix + "*")
	require.NoError(t, err)

	return dirs
}

const fullCaptureDirPrefix = "yc-db-"

func TestAnM3CycleStoppedDuringItsSampleSendsTheSampleAndNoFin(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID, Secrets: []string{cyclePassword}})

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{sampleResult(dbcore.StatusCancelled, offHostAnswer)},
		file:    "# engine=postgres source=pg_m3 status=cancelled\n",
	}
	started := sampleUntilCancelled(sampler)

	app := stoppableDatabaseApp(t, srv, sampler)
	logs := captureLogEntries(t)

	cycle := make(chan error, 1)

	go func() { cycle <- app.RunSingle() }()

	waitFor(t, started)
	returnsInTime(t, app.Shutdown)

	assert.Equal(t, map[string]int{"pgM3": 1}, uploadsTo(srv, fakeserver.M3Receiver), "sent before Shutdown returned")
	assert.Equal(t, []bool{true}, sampler.uploaded)
	assert.Empty(t, cycleDirectories(t), "and the cycle's directory removed")
	assert.Equal(t, 1, sampler.closed, "then the held connection is closed")
	assert.Equal(t, []string{"info: Waiting up to 15s for the PostgreSQL cycle in flight to send its sample."},
		messagesContaining(logs(), "Waiting"))

	require.NoError(t, waitFor(t, cycle))

	assert.Empty(t, uploadsTo(srv, fakeserver.M3Fin), "no closing call")
	assert.Empty(t, srv.Violations())
}

func TestAnM3CycleStoppedAfterStartingItsHostDataLeavesItsDirectoryToIt(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID, Secrets: []string{cyclePassword}})

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{sampleResult(dbcore.StatusCancelled, onHostAnswer)},
		file:    "# engine=postgres source=pg_m3 status=cancelled\n",
	}
	started := sampleUntilCancelled(sampler)

	app := stoppableDatabaseApp(t, srv, sampler)
	host := holdHostCaptures(t)
	logs := captureLogEntries(t)

	cycle := make(chan error, 1)

	go func() { cycle <- app.RunSingle() }()

	waitFor(t, started)
	returnsInTime(t, app.Shutdown)
	require.NoError(t, waitFor(t, cycle), "top and df are not waited for")

	assert.Equal(t, 1, host.starts(), "host data started once the sample found this machine runs the database")
	assert.Equal(t, map[string]int{"pgM3": 1}, uploadsTo(srv, fakeserver.M3Receiver))
	assert.Len(t, cycleDirectories(t), 1, "top and df may still be writing into the cycle's directory")
	assert.Equal(t, 1, sampler.closed)
	assert.Empty(t, uploadsTo(srv, fakeserver.M3Fin), "no closing call")

	host.release()
	require.Eventually(t, func() bool { return len(messagesContaining(logs(), "DISK USAGE DATA")) == 1 },
		10*time.Second, 10*time.Millisecond, "their results are still read")
	assert.Empty(t, srv.Violations())
}

func TestAnM3CycleStoppedIsWaitedForAtMostItsStopWait(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})

	release := make(chan struct{})
	started := make(chan struct{})

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{sampleResult(dbcore.StatusCancelled, offHostAnswer)},
		file:    "x\n",
		onSample: func(_ context.Context, answer func()) {
			answer()
			close(started)
			<-release
		},
	}

	app := stoppableDatabaseApp(t, srv, sampler)
	app.database.stopWait = 20 * time.Millisecond
	logs := captureLogEntries(t)

	cycle := make(chan error, 1)

	go func() { cycle <- app.RunSingle() }()

	waitFor(t, started)
	returnsInTime(t, app.Shutdown)

	assert.Zero(t, sampler.closed, "the cycle still holds the connection")
	assert.Equal(t, []string{"warn: The PostgreSQL cycle in flight did not finish within 20ms of the stop. The agent " +
		"exits without waiting longer, so that cycle's sample may not reach the yCrash server."},
		messagesContaining(logs(), "did not finish"))

	close(release)
	require.NoError(t, waitFor(t, cycle))
}

func TestAnM3CycleDoesNotStartAfterTheStop(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})

	sampler := &fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, onHostAnswer)}, file: "x\n"}
	app := stoppableDatabaseApp(t, srv, sampler)
	logs := captureLogEntries(t)

	app.Shutdown()

	assert.Equal(t, 1, sampler.closed, "the held connection is closed at once")
	assert.Empty(t, messagesContaining(logs(), "Waiting"), "nothing in flight to wait for")

	require.NoError(t, app.RunSingle())

	assert.Empty(t, sampler.cycles)
	assert.Empty(t, cycleDirectories(t))
	assert.Empty(t, srv.Requests())
}

func TestDatabaseTakesNoSampleOnceStopped(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	sampler := &fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, onHostAnswer)}, file: "x\n"}
	db := testDatabase(sampler)
	db.shutdown()

	onHost := false
	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, func() { onHost = true })

	assert.False(t, onHost, "no sample, so no host data")
	assert.Empty(t, sampler.cycles)
	assert.Empty(t, srv.Requests())
}

func TestAnM3CycleStoppedWhileItsHealthCheckWaitsToRetrySendsItsSampleAtOnce(t *testing.T) {
	runForEachEngine(t, testCycleStoppedWhileItsHealthCheckWaitsToRetry)
}

func testCycleStoppedWhileItsHealthCheckWaitsToRetry(t *testing.T, e engineCase) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID, Secrets: []string{cyclePassword}})
	e.monitor(t, srv)
	config.GlobalConfig.DeferDelete = true

	app := NewM3App()
	retrying := make(chan struct{}, 1)

	setHealthCheckWait(t, app, func(d time.Duration) <-chan time.Time {
		if d > time.Second {
			select {
			case retrying <- struct{}{}:
			default:
			}
		}

		return time.After(d)
	})

	cycle := make(chan error, 1)

	go func() { cycle <- app.RunSingle() }()

	waitFor(t, retrying)

	stopped := time.Now()
	app.Shutdown()

	assert.Less(t, time.Since(stopped), 5*time.Second, "the 14-second wait ends with the stop")
	assert.Empty(t, cycleDirectories(t), "the cycle's directory is removed before Shutdown returns")
	require.NoError(t, waitFor(t, cycle))

	requests := srv.Requests()
	require.Len(t, requests, 1, "the sample, and no closing call")
	assert.Equal(t, e.dataType, requests[0].DT)

	body, err := requests[0].Body()
	require.NoError(t, err)
	assert.Contains(t, string(body), " attempts_made=1 attempts_not_made=0 ",
		"the attempts the stop kept from starting are not counted")
	assert.Contains(t, string(body), " status=connect_failed ", "the refusal came first")
	assert.Empty(t, srv.Violations())
}

func TestRunLoopOfAStoppedDatabaseInstallationRunsNoCycle(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	monitorUnreachablePostgres(t, srv)

	app := NewM3App()
	app.Shutdown()
	returnsInTime(t, app.RunLoop)

	assert.Empty(t, srv.Requests())
}

// heldHostCaptures stands in for a cycle's top and df: it starts nothing, and its
// captures end only when release is called.
type heldHostCaptures struct {
	started   atomic.Int32
	top, disk chan capture.Result
}

func holdHostCaptures(t *testing.T) *heldHostCaptures {
	t.Helper()

	held := &heldHostCaptures{top: make(chan capture.Result, 1), disk: make(chan capture.Result, 1)}

	previous := startHostCaptures
	t.Cleanup(func() { startHostCaptures = previous })

	startHostCaptures = func(capture.CaptureContext, string) hostCaptures {
		held.started.Add(1)

		return hostCaptures{top: held.top, disk: held.disk}
	}

	return held
}

func (h *heldHostCaptures) starts() int { return int(h.started.Load()) }

func (h *heldHostCaptures) release() {
	h.top <- capture.Result{Ok: true, Msg: "top"}
	h.disk <- capture.Result{Ok: true, Msg: "df"}
}

func TestAnM3DatabaseCycleSendsItsFinOnceItsHostDataIsSent(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID, Secrets: []string{cyclePassword}})

	sampler := &fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, onHostAnswer)}, file: "x\n"}
	app := stoppableDatabaseApp(t, srv, sampler)
	host := holdHostCaptures(t)

	cycle := make(chan error, 1)

	go func() { cycle <- app.RunSingle() }()

	require.Eventually(t, func() bool { return uploadsTo(srv, fakeserver.M3Receiver)["pgM3"] == 1 },
		10*time.Second, 10*time.Millisecond)

	select {
	case <-cycle:
		t.Fatal("the cycle ended before its host data")
	case <-time.After(100 * time.Millisecond):
	}

	assert.Empty(t, uploadsTo(srv, fakeserver.M3Fin), "the m3-fin request waits for top and df")

	host.release()
	require.NoError(t, waitFor(t, cycle))

	assert.Equal(t, 1, host.starts())
	assert.Equal(t, map[string]int{"": 1}, uploadsTo(srv, fakeserver.M3Fin))
	assert.Empty(t, srv.Violations())
}

func TestAnM3DatabaseCycleOffTheDatabasesHostStartsNoHostData(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})

	sampler := &fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, offHostAnswer)}, file: "x\n"}
	app := stoppableDatabaseApp(t, srv, sampler)
	host := holdHostCaptures(t)
	logs := captureLogEntries(t)

	returnsInTime(t, func() { require.NoError(t, app.RunSingle()) })

	assert.Zero(t, host.starts())
	assert.Equal(t, map[string]int{"": 1}, uploadsTo(srv, fakeserver.M3Fin))
	assert.Equal(t, []string{"info: Skipping collection of top and disk data: this machine is not confirmed to run the database."},
		messagesContaining(logs(), "Skipping collection"))
}

func TestAnM3DatabaseCycleStartsHostDataBeforeItsSampleEnds(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})

	sampler := &fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, onHostAnswer)}, file: "x\n"}
	app := stoppableDatabaseApp(t, srv, sampler)
	host := holdHostCaptures(t)

	var startsAtAnswer, startsAtEnd int

	sampler.onSample = func(_ context.Context, answer func()) {
		startsAtAnswer = host.starts()
		answer()
		startsAtEnd = host.starts()
	}

	host.release()
	require.NoError(t, app.RunSingle())

	assert.Zero(t, startsAtAnswer)
	assert.Equal(t, 1, startsAtEnd, "top and df start once the same-host answer is known, while the sample goes on")
	assert.Equal(t, 1, host.starts(), "once a cycle")
}

func TestDatabaseStartsNoHostDataOnceStopped(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	sampler := &fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusCancelled, onHostAnswer)}, file: "x\n"}
	db := testDatabase(sampler)
	sampler.onSample = func(_ context.Context, answer func()) {
		db.cancel()
		answer()
	}

	onHost := false
	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, func() { onHost = true })

	assert.False(t, onHost, "the stop came before the same-host answer")
	assert.Equal(t, map[string]int{"pgM3": 1}, uploadsTo(srv, fakeserver.M3Receiver), "the sample is still sent")
}

func TestDatabaseSampleDescribesACarriedAnswer(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	carriedYes := dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostYes, By: dbcore.OnDBHostByCarried}
	carriedNo := dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, By: dbcore.OnDBHostByCarried, Reason: "pid_absent"}

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{
			sampleResult(dbcore.StatusComplete, onHostAnswer),
			sampleResult(dbcore.StatusConnectFailed, carriedYes),
			sampleResult(dbcore.StatusConnectFailed, carriedYes),
			sampleResult(dbcore.StatusComplete, offHostAnswer),
			sampleResult(dbcore.StatusConnectFailed, carriedNo),
		},
		file: "x\n",
	}
	db := testDatabase(sampler)
	logs := captureLogEntries(t)

	var described [][]string

	for range sampler.results {
		db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
		described = append(described, messagesContaining(logs(), "host data"))
	}

	assert.Equal(t, [][]string{
		{"info: This machine runs the database (found the database process serving the agent's connection), so host data (top, df) is sent each cycle."},
		{"info: This cycle could not check which machine runs the database. The last check found that it is this machine, so host data (top, df) is sent each cycle."},
		nil,
		{"info: This machine does not run the database, so host data (top, df) is not sent."},
		{"info: This cycle could not check which machine runs the database. The last check found that it is another machine, so host data (top, df) is not sent."},
	}, described)
}

func TestDatabaseSampleSaysNothingOfTheSameHostAnswerItHadBeforeAnOutage(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	carriedNo := dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, By: dbcore.OnDBHostByCarried, Reason: "pid_absent"}

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{
			sampleResult(dbcore.StatusComplete, offHostAnswer),
			sampleResult(dbcore.StatusConnectFailed, carriedNo),
			sampleResult(dbcore.StatusComplete, offHostAnswer),
			sampleResult(dbcore.StatusComplete, onHostAnswer),
		},
		file: "x\n",
	}
	db := testDatabase(sampler)
	logs := captureLogEntries(t)

	var described [][]string

	for range sampler.results {
		db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
		described = append(described, messagesContaining(logs(), "host data"))
	}

	assert.Equal(t, [][]string{
		{"info: This machine does not run the database, so host data (top, df) is not sent."},
		{"info: This cycle could not check which machine runs the database. The last check found that it is another machine, so host data (top, df) is not sent."},
		nil,
		{"info: This machine runs the database (found the database process serving the agent's connection), so host data (top, df) is sent each cycle."},
	}, described, "the answer measured again after the outage is the one said before it")
}

func TestDatabaseSampleSaysWhenTheConnectionIsBack(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	first := time.Date(2026, 12, 13, 10, 9, 44, 0, time.Local)

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{
			sampleResult(dbcore.StatusComplete, onHostAnswer),
			sampleResult(dbcore.StatusConnectFailed, noConnectionAnswer),
			sampleResult(dbcore.StatusConnectFailed, noConnectionAnswer),
			sampleResult(dbcore.StatusPartial, onHostAnswer),
			sampleResult(dbcore.StatusComplete, onHostAnswer),
			sampleResult(dbcore.StatusConnectFailed, noConnectionAnswer),
			sampleResult(dbcore.StatusConnectionLost, onHostAnswer),
		},
		file: "x\n",
	}
	db := testDatabase(sampler)
	logs := captureLogEntries(t)

	var described [][]string

	for i := range sampler.results {
		db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), first.Add(time.Duration(i)*time.Minute), 0, nil)
		described = append(described, messagesContaining(logs(), "failed cycle"))
	}

	assert.Equal(t, [][]string{
		nil,
		nil,
		nil,
		{"info: PostgreSQL connection restored after 2 failed cycles (unreachable since 10:10:44)."},
		nil,
		nil,
		{"info: PostgreSQL connection restored after 1 failed cycle (unreachable since 10:14:44)."},
	}, described, "a cycle that connects ends the outage, whatever it read after")
}

func TestDatabaseSampleSaysWhenItFirstConnectsAfterFailedCycles(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	first := time.Date(2026, 12, 13, 23, 59, 0, 0, time.Local)

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{
			sampleResult(dbcore.StatusConnectFailed, noConnectionAnswer),
			sampleResult(dbcore.StatusCancelled, noConnectionAnswer),
			sampleResult(dbcore.StatusComplete, onHostAnswer),
		},
		file: "x\n",
	}
	db := testDatabase(sampler)
	logs := captureLogEntries(t)

	for i := range sampler.results {
		db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), first.Add(time.Duration(i)*time.Minute), 0, nil)
	}

	assert.Equal(t, []string{"info: Connected to PostgreSQL after 1 failed cycle (unreachable since 2026-12-13 23:59:00)."},
		messagesContaining(logs(), "failed cycle"), "never connected before; a cancelled cycle neither fails nor connects")
}

func logStateResult(status string, answer dbcore.SameHostAnswer, log dbcore.LogState) dbcore.SampleResult {
	result := sampleResult(status, answer)
	result.Log = &log

	return result
}

func TestDatabaseSampleSaysWhenTheServerLogIsNotRead(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	unreadable := func(path string) dbcore.LogState {
		return dbcore.LogState{Path: path, Why: "the agent cannot open " + path, Fix: "Run the agent as the postgres OS user."}
	}
	settingsUnread := dbcore.LogState{Why: "the server's log settings could not be read"}

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{
			logStateResult(dbcore.StatusComplete, onHostAnswer, unreadable("/log/a.log")),
			logStateResult(dbcore.StatusComplete, onHostAnswer, unreadable("/log/b.log")),
			logStateResult(dbcore.StatusConnectFailed, noConnectionAnswer, settingsUnread),
			logStateResult(dbcore.StatusComplete, onHostAnswer, dbcore.LogState{Read: true, Path: "/log/b.log"}),
			logStateResult(dbcore.StatusComplete, onHostAnswer, dbcore.LogState{Read: true, Path: "/log/c.log"}),
			logStateResult(dbcore.StatusComplete, offHostAnswer, settingsUnread),
			logStateResult(dbcore.StatusComplete, noConnectionAnswer, settingsUnread),
			sampleResult(dbcore.StatusComplete, noConnectionAnswer),
		},
		file: "x\n",
	}
	db := testDatabase(sampler)
	logs := captureLogEntries(t)

	var described [][]string

	for range sampler.results {
		db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
		described = append(described, messagesContaining(logs(), "server log"))
	}

	assert.Equal(t, [][]string{
		{"warn: The PostgreSQL server log is not read: the agent cannot open /log/a.log. The samples carry none of its errors. " +
			"Run the agent as the postgres OS user."},
		nil,
		nil,
		{"info: The PostgreSQL server log at /log/b.log is read; the samples carry its errors from this cycle on."},
		nil,
		{"info: The PostgreSQL server log is not read, since the agent does not run on the database's machine. " +
			"The samples carry none of its errors."},
		{"warn: The PostgreSQL server log is not read: the server's log settings could not be read. " +
			"The samples carry none of its errors."},
		nil,
	}, described, "said on the first cycle and when it changes; not for a new file, nor where a refused "+
		"connection explains it, nor for a sample with no log block")
}

func TestDatabaseSampleSaysNothingOfALogReadFromItsFirstCycle(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	read := dbcore.LogState{Read: true, Path: "/log/a.log"}

	sampler := &fakeSampler{
		results: []dbcore.SampleResult{
			logStateResult(dbcore.StatusConnectFailed, noConnectionAnswer, dbcore.LogState{Why: "the server's log settings could not be read"}),
			logStateResult(dbcore.StatusComplete, onHostAnswer, read),
			logStateResult(dbcore.StatusComplete, onHostAnswer, read),
		},
		file: "x\n",
	}
	db := testDatabase(sampler)
	logs := captureLogEntries(t)

	for range sampler.results {
		db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
	}

	assert.Empty(t, messagesContaining(logs(), "server log"))
}

func TestClockTimeWritesTheDateOnlyForAnotherDay(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.Local)

	assert.Equal(t, "09:58:12", clockTime(time.Date(2026, 12, 13, 9, 58, 12, 0, time.Local), now))
	assert.Equal(t, "2026-12-12 23:59:30", clockTime(time.Date(2026, 12, 12, 23, 59, 30, 0, time.Local), now))
}

func TestAnM3DatabaseCycleLeavesTheWorkingDirectoryAlone(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})

	sampler := &fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, offHostAnswer)}, file: "x\n"}
	app := stoppableDatabaseApp(t, srv, sampler)

	start, err := os.Getwd()
	require.NoError(t, err)

	var (
		during   string
		getwdErr error
	)

	sampler.onSample = func(_ context.Context, answer func()) {
		during, getwdErr = os.Getwd()
		answer()
	}

	require.NoError(t, app.RunSingle())
	require.NoError(t, getwdErr)

	assert.Equal(t, start, during, "the cycle writes under its directory without changing into it")
}

func TestDatabaseSampleSaysInWordsHowEachKindOfCycleWent(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	tests := []struct {
		status string
		want   string
	}{
		{dbcore.StatusComplete, "PostgreSQL was read."},
		{dbcore.StatusPartial, "the connection opened, but every read of PostgreSQL failed."},
		{dbcore.StatusConnectFailed, "no database data, since the agent could not connect to PostgreSQL (the connection error above says why)."},
		{dbcore.StatusConnectionLost, "the connection to PostgreSQL was lost during the cycle, so the reads after it are missing."},
		{dbcore.StatusDeadlineExceeded, "the cycle's deadline passed before some reads could start, so they are missing."},
		{dbcore.StatusCancelled, "monitoring was stopped during the cycle, so the reads after the stop are missing."},
	}

	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			db := testDatabase(&fakeSampler{results: []dbcore.SampleResult{sampleResult(tt.status, offHostAnswer)}, file: "x\n"})
			logs := captureLogEntries(t)

			db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)

			assert.Equal(t, []string{"info: orders-primary: sample sent; " + tt.want +
				" (status=" + tt.status + " sent=true agent_on_db_host=no reason=pid_absent)"},
				messagesContaining(logs(), "orders-primary:"))
		})
	}
}

func TestDatabaseSampleSaysInWordsThatItsSampleWasNotSent(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{
		TargetID: cycleTargetID,
		Replies:  map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.M3Receiver: {{Status: 500}}},
	})
	useFakeServer(t, srv)

	db := testDatabase(&fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, onHostAnswer)}, file: "x\n"})
	logs := captureLogEntries(t)

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)

	assert.Equal(t, []string{"info: orders-primary: sample not sent, since its upload failed; PostgreSQL was read. " +
		"(status=complete sent=false agent_on_db_host=yes)"},
		messagesContaining(logs(), "orders-primary:"), "the upload path keeps its level")
}

func TestDatabaseSampleDoesNotPromiseANextCycleOnceStopped(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	lost := sampleResult(dbcore.StatusConnectionLost, noConnectionAnswer)
	lost.ConnectionError = "invalid connection: unexpected EOF"

	db := testDatabase(&fakeSampler{results: []dbcore.SampleResult{lost, lost}, file: "x\n"})
	logs := captureLogEntries(t)

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
	assert.Equal(t, []string{"warn: PostgreSQL connection lost: the server closed the connection. " +
		"The next cycle opens a new connection."}, messagesContaining(logs(), "connection lost"))

	// A cycle that was already in flight when monitoring stopped.
	db.cancel()
	db.describeIncompleteCycle(lost)

	assert.Equal(t, []string{"warn: PostgreSQL connection lost: the server closed the connection."},
		messagesContaining(logs(), "connection lost"))
}

func TestDatabaseSampleSaysNothingOfHostDataWhereAConnectionErrorExplainsTheAnswer(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	wrongPassword := sampleResult(dbcore.StatusConnectFailed, noConnectionAnswer)
	wrongPassword.Failure = dbcore.ConnectFailure{Cause: "the password was refused"}

	down := sampleResult(dbcore.StatusConnectFailed, noConnectionAnswer)
	down.Failure = dbcore.ConnectFailure{Cause: "nothing is accepting connections at db:5432", NothingListening: true}

	db := testDatabase(&fakeSampler{
		results: []dbcore.SampleResult{wrongPassword, wrongPassword, down, down},
		file:    "x\n",
	})
	logs := captureLogEntries(t)

	var described [][]string

	for range 4 {
		db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)
		described = append(described, messagesContaining(logs(), "agentOnDbHost"))
	}

	assert.Equal(t, [][]string{
		nil,
		nil,
		{"info: If the database is down and runs on this machine, set agentOnDbHost: true in the db: block to capture host data anyway."},
		nil,
	}, described, "the hint comes with a database that may be down, and only once")
}

func TestDatabaseSampleWarnsWhereTheUserCanFixWhyItCannotTellTheHost(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	container := dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostUnknown, Reason: "container"}
	db := testDatabase(&fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, container)}, file: "x\n"})
	logs := captureLogEntries(t)

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0, nil)

	assert.Equal(t, []string{"warn: Could not tell whether this machine runs the database: the agent runs in a " +
		"container. Run the agent with --pid=host. Host data (top, df) is not sent."},
		messagesContaining(logs(), "Could not tell"))
}
