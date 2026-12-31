package m3

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yc-agent/internal/agent/common"
	"yc-agent/internal/agent/ondemand"
	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/capture/mysql"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/config"
	"yc-agent/internal/fakeserver"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fullCaptureAskedBy reads resp as the configured database's installation does, with
// the reply arriving at arrived.
func fullCaptureAskedBy(t *testing.T, resp string, arrived time.Time) (time.Time, bool) {
	t.Helper()

	reply, err := readM3FinResponse([]byte(resp))
	require.NoError(t, err)

	return testDatabase(&fakeSampler{}).fullCaptureAsked(reply, arrived)
}

func TestFullCaptureAskedTakesTheTimestampAtTheActionsPosition(t *testing.T) {
	t.Setenv("TZ", farFromUTC)

	arrived := time.Date(2026, 12, 6, 2, 0, 30, 0, time.UTC)
	incident := time.Date(2026, 12, 6, 15, 58, 0, 0, loadLocation(t, farFromUTC))

	for _, tt := range []struct {
		name string
		resp string
		want time.Time
	}{
		{"its own entry",
			`{"actions":["capture-db orders-primary"],"timestamps":["2026-12-06T15-58-00"]}`, incident},
		{"after the process captures",
			`{"actions":["capture 4242","capture 4243","capture-db orders-primary"],` +
				`"timestamps":["2026-12-06T16-00-00","2026-12-06T16-01-00","2026-12-06T15-58-00"]}`, incident},
		{"the legacy timestamp",
			`{"actions":["capture-db orders-primary"],"timestamp":"2026-12-06T15-58-00"}`, incident},
		{"no timestamps",
			`{"actions":["capture-db orders-primary"]}`, arrived},
		{"fewer timestamps than actions",
			`{"actions":["capture 4242","capture-db orders-primary"],"timestamps":["2026-12-06T16-00-00"]}`, arrived},
		{"an empty entry",
			`{"actions":["capture 4242","capture-db orders-primary"],"timestamps":["2026-12-06T16-00-00",""]}`, arrived},
		{"the first of two",
			`{"actions":["capture-db orders-primary","capture-db orders-primary"],` +
				`"timestamps":["2026-12-06T15-58-00","2026-12-06T16-00-00"]}`, incident},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLogEntries(t)

			got, asked := fullCaptureAskedBy(t, tt.resp, arrived)

			require.True(t, asked)
			assert.True(t, got.Equal(tt.want), "want %s, got %s", tt.want, got)
			assert.Empty(t, messagesContaining(logs(), "Could not read"), "a missing or empty entry is no error")
		})
	}
}

func TestFullCaptureAskedDatesAnUnreadableTimestampWhenTheActionArrived(t *testing.T) {
	logs := captureLogEntries(t)
	arrived := time.Date(2026, 12, 6, 2, 0, 30, 0, time.UTC)

	got, asked := fullCaptureAskedBy(t, `{"actions":["capture-db orders-primary"],"timestamps":["2026-12-06 15:58:00"]}`, arrived)

	require.True(t, asked)
	assert.True(t, got.Equal(arrived), "got %s", got)
	assert.Equal(t, []string{`warn: Could not read the time "2026-12-06 15:58:00" the server gave for its ` +
		`capture-db action; the capture is dated when the action arrived.`}, messagesContaining(logs(), "Could not read"))
}

func TestFullCaptureAskedLogsAndIgnoresEveryOtherAction(t *testing.T) {
	for _, tt := range []struct {
		action string
		want   string
	}{
		{"capture 4242", `warn: Ignored the server's action "capture 4242": this installation monitors the ` +
			`database orders-primary, and a process is captured by its application's own installation.`},
		{"capture-db orders-replica", `warn: Ignored the server's action "capture-db orders-replica": it names ` +
			`another database; this installation monitors orders-primary.`},
		{"capture-db Orders-Primary", `warn: Ignored the server's action "capture-db Orders-Primary": it names ` +
			`another database; this installation monitors orders-primary.`},
		{"capture db", `warn: Ignored the server's action "capture db": this installation acts only on ` +
			`capture-db orders-primary.`},
		{"capture-db", `warn: Ignored the server's action "capture-db": this installation acts only on ` +
			`capture-db orders-primary.`},
		{"capture-db  orders-primary", `warn: Ignored the server's action "capture-db  orders-primary": this ` +
			`installation acts only on capture-db orders-primary.`},
		{"restart", `warn: Ignored the server's action "restart": this installation acts only on ` +
			`capture-db orders-primary.`},
	} {
		t.Run(tt.action, func(t *testing.T) {
			logs := captureLogEntries(t)

			_, asked := fullCaptureAskedBy(t, `{"actions":["`+tt.action+`"],"timestamps":["2026-12-06T15-58-00"]}`, time.Now())

			assert.False(t, asked)
			assert.Equal(t, []string{tt.want}, messagesContaining(logs(), "Ignored"))
		})
	}
}

func TestFullCaptureAskedLogsTheSameRequestRepeated(t *testing.T) {
	logs := captureLogEntries(t)

	_, asked := fullCaptureAskedBy(t, `{"actions":["capture-db orders-primary","capture-db orders-primary"]}`, time.Now())

	assert.True(t, asked)
	assert.Equal(t, []string{`warn: Ignored the server's action "capture-db orders-primary": the same reply ` +
		`already asked for this capture.`}, messagesContaining(logs(), "Ignored"))
}

func TestFullCaptureAskedByAReplyWithNoActionsLogsNothing(t *testing.T) {
	logs := captureLogEntries(t)

	_, asked := fullCaptureAskedBy(t, `{"actions":[]}`, time.Now())

	assert.False(t, asked)
	assert.Empty(t, logs())
}

func TestProcessFinResponseStartsNoFullCaptureOnceStopped(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	monitorUnreachablePostgres(t, srv)
	setOneSecondFullCapture(t, &config.GlobalConfig.Postgres.DBTarget)
	logs := captureLogEntries(t)

	d := testDatabase(&fakeSampler{})
	d.cancel()

	require.NoError(t, d.processFinResponse([]byte(`{"actions":["capture-db orders-primary"]}`), time.Now()))

	assert.Zero(t, d.fullCaptureStartedAt())
	assert.Empty(t, srv.Requests())
	assert.Equal(t, []string{"info: The server asked for a full capture of the database orders-primary; it is not " +
		"started, since the agent is stopping."}, messagesContaining(logs(), "asked for a full capture"))
}

func TestProcessFinResponseTagsTheFullCaptureWithTheConfiguredReplyAndEngineTags(t *testing.T) {
	runForEachEngine(t, testProcessFinResponseTagsTheFullCaptureWithTheConfiguredReplyAndEngineTags)
}

func testProcessFinResponseTagsTheFullCaptureWithTheConfiguredReplyAndEngineTags(t *testing.T, e engineCase) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	e.monitor(t, srv)
	setOneSecondFullCapture(t, e.target())
	config.GlobalConfig.Tags = "team-db"

	d := testDatabase(&fakeSampler{})

	resp := `{"actions":["capture-db orders-primary"],"tags":["incident-42"]}`
	require.NoError(t, d.processFinResponse([]byte(resp), time.Now()))
	waitForFullCaptureToEnd(t, d)

	var metas int

	for _, r := range srv.Requests() {
		if r.DT != "meta" {
			continue
		}

		metas++

		body, err := r.Body()
		require.NoError(t, err)
		assert.Contains(t, strings.Split(string(body), "\n"), "tags=team-db,incident-42,"+e.tag,
			"the configured tags, the reply's and the engine's")
	}

	assert.Equal(t, 1, metas)
}

func TestProcessFinResponseOfADatabaseInstallationRefusesAReplyItCannotRead(t *testing.T) {
	err := testDatabase(&fakeSampler{}).processFinResponse([]byte(`{"actions":"capture-db"}`), time.Now())

	assert.ErrorContains(t, err, "reading the m3-fin reply")
}

// waitForFullCaptureToEnd waits up to a minute for d's full capture to end, so that
// nothing it runs is still running after the test.
func waitForFullCaptureToEnd(t *testing.T, d *database) {
	t.Helper()

	require.Eventually(t, func() bool { return d.fullCaptureStartedAt().IsZero() }, time.Minute, 10*time.Millisecond,
		"the full capture ends")
}

// heldFullCaptures stands in for d's full capture: each records the options it was
// given, and returns once release is called, at the latest when the test ends.
type heldFullCaptures struct {
	started  chan ondemand.CaptureOptions
	released chan struct{}
	once     sync.Once
}

func holdFullCaptures(t *testing.T, d *database) *heldFullCaptures {
	t.Helper()

	held := &heldFullCaptures{started: make(chan ondemand.CaptureOptions, 10), released: make(chan struct{})}

	previous := processDatabase
	t.Cleanup(func() { processDatabase = previous })
	t.Cleanup(func() {
		held.release()
		waitForFullCaptureToEnd(t, d)
	})

	processDatabase = func(_ time.Time, _ bool, _ string, opts ...ondemand.CaptureOptions) string {
		held.started <- opts[0]
		<-held.released

		return ""
	}

	return held
}

func (h *heldFullCaptures) release() { h.once.Do(func() { close(h.released) }) }

// useStoragePath gives the test a configuration of its own, empty but for storagePath
// set to dir.
func useStoragePath(t *testing.T, dir string) {
	t.Helper()

	previous := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = previous })

	config.GlobalConfig = config.Config{}
	config.GlobalConfig.StoragePath = dir
}

func TestProcessFinResponseStartsTheFullCaptureInADirectoryOfItsOwnAndReturns(t *testing.T) {
	t.Setenv("TZ", farFromUTC)

	storage := t.TempDir()
	useStoragePath(t, storage)

	d := testDatabase(&fakeSampler{})
	held := holdFullCaptures(t, d)
	logs := captureLogEntries(t)

	require.NoError(t, d.processFinResponse([]byte(`{"actions":["capture-db orders-primary"]}`), time.Now()))

	opts := waitFor(t, held.started)
	started := d.fullCaptureStartedAt()

	require.False(t, started.IsZero(), "the full capture runs after processFinResponse has returned")
	assert.Equal(t, filepath.Join(storage, "yc-db-"+common.FormatAgentTimestamp(started)+"-orders-primary"), opts.Dir)
	assert.True(t, opts.CreateDir, "the full capture creates its directory, and removes it with -d")
	assert.Len(t, messagesContaining(logs(), "Starting it in "+opts.Dir+"; the samples continue while it runs."), 1)

	held.release()
	waitForFullCaptureToEnd(t, d)

	assert.Equal(t, []string{"info: The full capture of the database orders-primary has ended."},
		messagesContaining(logs(), "has ended"))
}

func TestProcessFinResponseGivesTheFullCaptureWhatTheCyclesLastReadBeforeItReturns(t *testing.T) {
	useStoragePath(t, t.TempDir())

	lastKnown := postgres.LastKnown{SameHost: dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostYes, By: "backend_pid"}}
	reads := 0

	d := testDatabase(&fakeSampler{})
	d.setLastKnown = func(opts *ondemand.CaptureOptions) {
		reads++
		opts.PostgresLastKnown = lastKnown
	}
	held := holdFullCaptures(t, d)

	require.NoError(t, d.processFinResponse([]byte(`{"actions":["capture-db orders-primary"]}`), time.Now()))
	assert.Equal(t, 1, reads, "read while no cycle runs, since the next cycle changes it")

	assert.Equal(t, lastKnown, waitFor(t, held.started).PostgresLastKnown)
}

func TestAPostgreSQLInstallationGivesTheFullCaptureWhatItsSamplerLastRead(t *testing.T) {
	d := newPostgresDatabase(&config.Postgres{DBTarget: config.DBTarget{ID: cycleTargetID}}, time.Minute)

	sampler, ok := d.sampler.(*postgres.Sampler)
	require.True(t, ok)
	require.NotNil(t, d.setLastKnown)

	var opts ondemand.CaptureOptions
	d.setLastKnown(&opts)

	assert.Equal(t, sampler.LastKnown(), opts.PostgresLastKnown)
}

func TestAMySQLInstallationGivesTheFullCaptureWhatItsSamplerLastRead(t *testing.T) {
	d := newMySQLDatabase(&config.MySQL{DBTarget: config.DBTarget{ID: cycleTargetID}}, time.Minute)

	sampler, ok := d.sampler.(*mysql.Sampler)
	require.True(t, ok)
	require.NotNil(t, d.setLastKnown)

	var opts ondemand.CaptureOptions
	d.setLastKnown(&opts)

	assert.Equal(t, sampler.LastKnown(), opts.MySQLLastKnown)
	assert.Zero(t, opts.PostgresLastKnown)
}

func TestProcessFinResponseIgnoresACaptureDBWhileTheFullCaptureRuns(t *testing.T) {
	useStoragePath(t, t.TempDir())

	d := testDatabase(&fakeSampler{})
	held := holdFullCaptures(t, d)
	logs := captureLogEntries(t)

	resp := []byte(`{"actions":["capture-db orders-primary"]}`)

	require.NoError(t, d.processFinResponse(resp, time.Now()))
	waitFor(t, held.started)

	started := d.fullCaptureStartedAt()

	require.NoError(t, d.processFinResponse(resp, time.Now()))

	assert.Equal(t, []string{`warn: Ignored the server's action "capture-db orders-primary": a full capture of ` +
		`this database has been running since ` + common.FormatAgentTimestamp(started) + `.`}, messagesContaining(logs(), "Ignored"))
	assert.Equal(t, started, d.fullCaptureStartedAt())

	held.release()
	waitForFullCaptureToEnd(t, d)

	require.NoError(t, d.processFinResponse(resp, time.Now()))
	waitFor(t, held.started)
	waitForFullCaptureToEnd(t, d)

	assert.Empty(t, held.started, "one full capture for each request made while none ran")
}

func TestFullCaptureDirNameWritesTheStartInTheAgentsZoneAndTheTargetsID(t *testing.T) {
	t.Setenv("TZ", farFromUTC)

	assert.Equal(t, "yc-db-2026-12-06T16-00-05-orders-primary",
		fullCaptureDirName(time.Date(2026, 12, 6, 2, 0, 5, 0, time.UTC), "orders-primary"))
}
