package m3

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/agent/common"
	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/capture/executils"
	"yc-agent/internal/capture/mysql"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/config"
	"yc-agent/internal/fakeserver"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	cyclePassword = "s3cr3t-do-not-log"
	cycleTargetID = "orders-primary"
)

// monitorUnreachablePostgres monitors a PostgreSQL target on a port nothing listens on,
// against srv, from a temporary directory: a cycle then runs end to end with no
// database or process.
func monitorUnreachablePostgres(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	previous := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = previous })

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	config.GlobalConfig = config.Config{}
	config.GlobalConfig.M3 = true
	config.GlobalConfig.Server = srv.URL()
	config.GlobalConfig.ApiKey = srv.APIKey()
	config.GlobalConfig.VerifySSL = true
	config.GlobalConfig.HttpClientTimeout = config.Duration(10 * time.Second)
	config.GlobalConfig.M3Frequency = config.Duration(time.Minute)
	config.GlobalConfig.Postgres = &config.Postgres{DBTarget: config.DBTarget{
		ID: cycleTargetID, Host: "127.0.0.1", Port: port, Database: "orders_db",
		Username: "ycrash_monitor", Password: cyclePassword,
	}}

	dir := t.TempDir()

	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { os.Chdir(cwd) })
}

// monitorUnreachableMySQL does what monitorUnreachablePostgres does, with a MySQL target
// in place of the PostgreSQL one.
func monitorUnreachableMySQL(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	monitorUnreachablePostgres(t, srv)

	config.GlobalConfig.MySQL = &config.MySQL{DBTarget: config.GlobalConfig.Postgres.DBTarget}
	config.GlobalConfig.Postgres = nil
}

// engineCase is one engine's settings for the cycle tests run against an unreachable
// database.
type engineCase struct {
	name    string
	monitor func(t *testing.T, srv *fakeserver.Server)

	// target returns the configured target, once monitor has run.
	target func() *config.DBTarget

	// dataType and fileName are the sample's dt= and file name.
	dataType string
	fileName string

	// tag is the engine's tag in meta-info.txt.
	tag string

	// fullCaptureUploads are the dt values a full capture of the unreachable target
	// uploads, once each, and fullCaptureFiles some of the files it writes.
	fullCaptureUploads []string
	fullCaptureFiles   []string
}

var engineCases = []engineCase{
	{
		name:     "PostgreSQL",
		monitor:  monitorUnreachablePostgres,
		target:   func() *config.DBTarget { return &config.GlobalConfig.Postgres.DBTarget },
		dataType: "pgM3",
		fileName: "pg_m3.txt",
		tag:      "postgres",

		// No pgErrors: pg_errors.txt holds only log entries, and with no connection none
		// was read, so it is empty and not sent.
		fullCaptureUploads: []string{
			"meta", "pgBloat", "pgCapacity", "pgCatalogMap", "pgCheckpointLog", "pgDeadlocks", "pgExplain",
			"pgHealth", "pgIndexUsage", "pgLogHistory", "pgMemory", "pgMeta", "pgReplication", "pgSessions",
			"pgSettings", "pgSlowQueries", "pgTablespaces", "pgTimeouts", "pgXidAge",
		},
		fullCaptureFiles: []string{"meta-info.txt", "pg_metadata.txt", "pg_sessions.txt"},
	},
	{
		name:     "MySQL",
		monitor:  monitorUnreachableMySQL,
		target:   func() *config.DBTarget { return &config.GlobalConfig.MySQL.DBTarget },
		dataType: "myM3",
		fileName: "my_m3.txt",
		tag:      "mysql",

		fullCaptureUploads: []string{
			"meta", "myBufferPool", "myCapacity", "myDeadlocks", "myErrors", "myExplain", "myLockWaits",
			"myLogHistory", "myMemory", "myMeta", "myPreparedStatements", "myReplication", "mySessions",
			"mySettings", "mySlowQueries", "myStorage", "myTableStats", "myTimeouts",
		},
		fullCaptureFiles: []string{"meta-info.txt", "my_metadata.txt", "my_sessions.txt"},
	},
}

// runForEachEngine runs test once for each engine in engineCases, as a subtest named
// after it.
func runForEachEngine(t *testing.T, test func(t *testing.T, e engineCase)) {
	t.Helper()

	for _, e := range engineCases {
		t.Run(e.name, func(t *testing.T) { test(t, e) })
	}
}

// healthCheckBlock returns the health check among blocks, failing the test where there
// is none.
func healthCheckBlock[Q, E any](t *testing.T, blocks []dbcore.SampleBlock[Q, E]) *dbcore.HealthCheckBlock[Q, E] {
	t.Helper()

	for _, block := range blocks {
		if check, ok := block.(*dbcore.HealthCheckBlock[Q, E]); ok {
			return check
		}
	}

	t.Fatal("no health check among the sampler's blocks")

	return nil
}

// setHealthCheckWait replaces the health check's wait before each retry in app's
// sampler with after.
func setHealthCheckWait(t *testing.T, app *M3App, after func(time.Duration) <-chan time.Time) {
	t.Helper()

	switch sampler := app.database.sampler.(type) {
	case *postgres.Sampler:
		healthCheckBlock(t, sampler.Blocks).After = after

	case *mysql.Sampler:
		healthCheckBlock(t, sampler.Blocks).After = after

	default:
		t.Fatalf("no health check in a %T", sampler)
	}
}

// newDatabaseApp returns the M3 app for the configured database, whose health check
// retries at once (three refusals would otherwise take 28 seconds); the test waits at
// its end for any full capture the app started.
func newDatabaseApp(t *testing.T) *M3App {
	t.Helper()

	app := NewM3App()
	require.NotNil(t, app.database)
	t.Cleanup(func() { waitForFullCaptureToEnd(t, app.database) })

	setHealthCheckWait(t, app, func(time.Duration) <-chan time.Time {
		waited := make(chan time.Time, 1)
		waited <- time.Now()

		return waited
	})

	return app
}

func uploadsTo(srv *fakeserver.Server, e fakeserver.Endpoint) map[string]int {
	dts := map[string]int{}

	for _, r := range srv.Requests() {
		if r.Path == string(e) {
			dts[r.DT]++
		}
	}

	return dts
}

// A refused /m3-fin carries an empty body, which the cycle skips as an empty
// reply: the cycle succeeds, and nothing says the key was refused.
func TestAnM3CycleReadsARefusedKeyAsAnEmptyReply(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	monitorUnreachablePostgres(t, srv)
	config.GlobalConfig.ApiKey = "other@00000000-0000-0000-0000-000000000000"

	assert.NoError(t, newDatabaseApp(t).RunSingle())

	requests := srv.Requests()
	require.Len(t, requests, 2, "the cycle's sample, then its fin call")

	assert.Equal(t, string(fakeserver.M3Receiver), requests[0].Path)
	assert.Equal(t, "pgM3", requests[0].DT)
	assert.Equal(t, string(fakeserver.M3Fin), requests[1].Path)

	for _, r := range requests {
		assert.Equal(t, http.StatusUnauthorized, r.Status, r.Path)
	}

	for _, v := range srv.Violations() {
		assert.Equal(t, fakeserver.RuleAuth, v.Rule, "the refused key is all that is wrong: %s", v)
	}
}

func TestAnM3DatabaseCycleStartsNothingForAnotherAction(t *testing.T) {
	runForEachEngine(t, testCycleStartsNothingForAnotherAction)
}

func testCycleStartsNothingForAnotherAction(t *testing.T, e engineCase) {
	for _, action := range []string{"capture 4242", "capture-db orders-replica", "capture db", "restart"} {
		t.Run(action, func(t *testing.T) {
			srv := fakeserver.Start(t, fakeserver.Options{
				FinReplies: []fakeserver.FinReply{{Actions: []string{action}, Timestamps: []string{"2026-12-06T15-58-00"}}},
				Secrets:    []string{cyclePassword},
				TargetID:   cycleTargetID,
			})
			e.monitor(t, srv)
			setOneSecondFullCapture(t, e.target())
			logs := captureLogEntries(t)

			app := newDatabaseApp(t)
			require.NoError(t, app.RunSingle())

			assert.Zero(t, app.database.fullCaptureStartedAt(), "no full capture starts")
			assert.Equal(t, map[string]int{e.dataType: 1}, uploadsTo(srv, fakeserver.M3Receiver), "the cycle's own sample")
			assert.Equal(t, map[string]int{"": 1}, uploadsTo(srv, fakeserver.M3Fin))
			assert.Empty(t, uploadsTo(srv, fakeserver.Receiver), "no full capture runs")
			assert.Empty(t, uploadsTo(srv, fakeserver.Fin))
			assert.Empty(t, srv.Violations())
			assert.Len(t, messagesContaining(logs(), fmt.Sprintf("Ignored the server's action %q", action)), 1)
		})
	}
}

func TestAnM3DatabaseCycleRunsTheRequestedFullCaptureDatedByItsIncident(t *testing.T) {
	runForEachEngine(t, testCycleRunsTheRequestedFullCaptureDatedByItsIncident)
}

func testCycleRunsTheRequestedFullCaptureDatedByItsIncident(t *testing.T, e engineCase) {
	srv := fakeserver.Start(t, fakeserver.Options{
		FinReplies: []fakeserver.FinReply{{
			Actions:    []string{"capture 4242", "capture-db " + cycleTargetID},
			Timestamps: []string{"2026-12-06T16-00-00", "2026-12-06T15-58-00"},
		}},
		Secrets:  []string{cyclePassword},
		TargetID: cycleTargetID,
	})
	e.monitor(t, srv)
	setOneSecondFullCapture(t, e.target())

	t.Setenv("TZ", farFromUTC)
	logs := captureLogEntries(t)

	app := newDatabaseApp(t)
	require.NoError(t, app.RunSingle())
	waitForFullCaptureToEnd(t, app.database)

	assert.Equal(t, map[string]int{e.dataType: 1}, uploadsTo(srv, fakeserver.M3Receiver), "the cycle's own sample")
	assert.Equal(t, map[string]int{"": 1}, uploadsTo(srv, fakeserver.M3Fin))
	e.assertFullCaptureUploads(t, srv)
	assert.Equal(t, map[string]int{"": 1}, uploadsTo(srv, fakeserver.Fin), "one capture: the database's, not the process's")

	incident := time.Date(2026, 12, 6, 15, 58, 0, 0, loadLocation(t, farFromUTC))

	for _, r := range fullCaptureRequests(srv) {
		assert.Equal(t, "2026-12-06T15-58-00", r.Query.Get("ts"), "%s %s is dated by the incident", r.Path, r.DT)
		assert.True(t, fullCaptureTS(t, r.Query).Equal(incident), "%s %s names the agent's zone", r.Path, r.DT)
	}

	assert.Empty(t, srv.Violations(), "every request of the full capture names the target, and the password reaches the server nowhere")

	entries := logs()
	asked := messagesContaining(entries, "asked for a full capture")
	require.Len(t, asked, 1)
	assert.True(t, strings.HasPrefix(asked[0], "info: The server asked for a full capture of the database orders-primary, "+
		"for the incident at 2026-12-06T15-58-00. Starting it in "), asked[0])
	assert.Len(t, messagesContaining(entries, `Ignored the server's action "capture 4242"`), 1)
}

func TestAnM3DatabaseCycleDatesAFullCaptureWithNoTimestampWhenItsActionArrived(t *testing.T) {
	runForEachEngine(t, testCycleDatesAFullCaptureWithNoTimestampWhenItsActionArrived)
}

func testCycleDatesAFullCaptureWithNoTimestampWhenItsActionArrived(t *testing.T, e engineCase) {
	srv := fakeserver.Start(t, fakeserver.Options{
		FinReplies: []fakeserver.FinReply{{Actions: []string{"capture-db " + cycleTargetID}}},
		Secrets:    []string{cyclePassword},
		TargetID:   cycleTargetID,
	})
	e.monitor(t, srv)
	setOneSecondFullCapture(t, e.target())

	t.Setenv("TZ", farFromUTC)

	app := newDatabaseApp(t)

	before := time.Now().Truncate(time.Second)
	require.NoError(t, app.RunSingle())
	after := time.Now()

	waitForFullCaptureToEnd(t, app.database)

	requests := fullCaptureRequests(srv)
	require.NotEmpty(t, requests)

	for _, r := range requests {
		ts := fullCaptureTS(t, r.Query)
		assert.False(t, ts.Before(before) || ts.After(after),
			"%s %s is dated while the cycle ran, in the zone it names: %s", r.Path, r.DT, r.Query.Get("ts"))
	}

	assert.Empty(t, srv.Violations())
}

func TestAFullCaptureContinuesAfterTheCycleThatAskedForItInADirectoryOfItsOwn(t *testing.T) {
	runForEachEngine(t, testFullCaptureContinuesAfterTheCycleThatAskedForItInADirectoryOfItsOwn)
}

func testFullCaptureContinuesAfterTheCycleThatAskedForItInADirectoryOfItsOwn(t *testing.T, e engineCase) {
	for _, deleteDirs := range []bool{true, false} {
		t.Run(fmt.Sprintf("-d %t", deleteDirs), func(t *testing.T) {
			srv := fakeserver.Start(t, fakeserver.Options{
				FinReplies: []fakeserver.FinReply{{Actions: []string{"capture-db " + cycleTargetID}}},
				Replies:    map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.Receiver: {{Delay: 300 * time.Millisecond}}},
				Secrets:    []string{cyclePassword},
				TargetID:   cycleTargetID,
			})
			e.monitor(t, srv)
			setOneSecondFullCapture(t, e.target())
			config.GlobalConfig.DeferDelete = deleteDirs

			app := newDatabaseApp(t)
			require.NoError(t, app.RunSingle())

			assert.False(t, app.database.fullCaptureStartedAt().IsZero(), "the full capture still runs once the cycle has ended")

			cycleDirs := cycleDirectories(t)
			if deleteDirs {
				assert.Empty(t, cycleDirs, "the cycle's directory is removed when the cycle ends")
			} else {
				require.Len(t, cycleDirs, 1)
				assert.Equal(t, []string{e.fileName}, fileNames(t, cycleDirs[0]))
			}

			waitForFullCaptureToEnd(t, app.database)

			e.assertFullCaptureUploads(t, srv)
			assert.Equal(t, map[string]int{"": 1}, uploadsTo(srv, fakeserver.Fin))

			for _, r := range fullCaptureRequests(srv) {
				assert.Equal(t, []string{cycleTargetID}, r.Query["target_id"], "%s %s names the target", r.Path, r.DT)
			}

			assert.Empty(t, srv.Violations())

			fullCaptureDirs := fullCaptureDirectories(t)
			if deleteDirs {
				assert.Empty(t, fullCaptureDirs, "the full capture removes its directory after its last upload")
				assert.Empty(t, fileNames(t, "."), "nothing is written outside the two directories")

				return
			}

			require.Len(t, fullCaptureDirs, 1)
			assert.True(t, strings.HasSuffix(fullCaptureDirs[0], "-"+cycleTargetID), fullCaptureDirs[0])
			assert.Subset(t, fileNames(t, fullCaptureDirs[0]), e.fullCaptureFiles)
			assert.Equal(t, []string{e.fileName}, fileNames(t, cycleDirectories(t)[0]), "the full capture writes nothing into the cycle's directory")
		})
	}
}

func TestAnM3DatabaseCycleRunsDuringTheFullCaptureAndIgnoresAnotherCaptureDB(t *testing.T) {
	runForEachEngine(t, testCycleRunsDuringTheFullCaptureAndIgnoresAnotherCaptureDB)
}

func testCycleRunsDuringTheFullCaptureAndIgnoresAnotherCaptureDB(t *testing.T, e engineCase) {
	captureDBReply := fakeserver.FinReply{Actions: []string{"capture-db " + cycleTargetID}}

	srv := fakeserver.Start(t, fakeserver.Options{
		FinReplies: []fakeserver.FinReply{captureDBReply, captureDBReply},
		// Each of the full capture's uploads is answered late, so that it is still uploading
		// during the second cycle.
		Replies:  map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.Receiver: {{Delay: 200 * time.Millisecond}}},
		Secrets:  []string{cyclePassword},
		TargetID: cycleTargetID,
	})
	e.monitor(t, srv)
	setOneSecondFullCapture(t, e.target())
	// -d removes the first cycle's directory; the second cycle, started within the same
	// second, would otherwise create a directory of the same name.
	config.GlobalConfig.DeferDelete = true
	logs := captureLogEntries(t)

	app := newDatabaseApp(t)
	require.NoError(t, app.RunSingle())

	started := app.database.fullCaptureStartedAt()
	require.False(t, started.IsZero())

	require.NoError(t, app.RunSingle())
	assert.Equal(t, started, app.database.fullCaptureStartedAt(), "the second cycle ran while the first full capture did")

	waitForFullCaptureToEnd(t, app.database)

	samples := sampleBodies(t, srv, e.dataType)
	require.Len(t, samples, 2, "both cycles send their sample")
	assert.Equal(t, "true", sampleRow(t, samples[1], "deep_capture_running"))
	assert.Equal(t, map[string]int{"": 2}, uploadsTo(srv, fakeserver.M3Fin))

	e.assertFullCaptureUploads(t, srv)
	assert.Equal(t, map[string]int{"": 1}, uploadsTo(srv, fakeserver.Fin), "one full capture")
	assert.Equal(t, []string{`warn: Ignored the server's action "capture-db orders-primary": a full capture of ` +
		`this database has been running since ` + common.FormatAgentTimestamp(started) + `.`},
		messagesContaining(logs(), "Ignored the server's action"))
	assert.Empty(t, srv.Violations())
}

func TestTheSampleSaysWhetherAFullCaptureIsRunning(t *testing.T) {
	runForEachEngine(t, testSampleSaysWhetherAFullCaptureIsRunning)
}

func testSampleSaysWhetherAFullCaptureIsRunning(t *testing.T, e engineCase) {
	captureDBReply := fakeserver.FinReply{Actions: []string{"capture-db " + cycleTargetID}}

	srv := fakeserver.Start(t, fakeserver.Options{
		FinReplies: []fakeserver.FinReply{captureDBReply, captureDBReply, {}},
		Secrets:    []string{cyclePassword},
		TargetID:   cycleTargetID,
	})
	e.monitor(t, srv)
	config.GlobalConfig.DeferDelete = true

	app := newDatabaseApp(t)
	held := holdFullCaptures(t, app.database)
	logs := captureLogEntries(t)

	before := time.Now()
	require.NoError(t, app.RunSingle())
	waitFor(t, held.started)
	after := time.Now()

	require.NoError(t, app.RunSingle())

	held.release()
	waitForFullCaptureToEnd(t, app.database)

	require.NoError(t, app.RunSingle())

	samples := sampleBodies(t, srv, e.dataType)
	require.Len(t, samples, 3)

	assert.Equal(t, "false", sampleRow(t, samples[0], "deep_capture_running"), "asked for at the end of the first cycle")
	assert.Empty(t, sampleRow(t, samples[0], "deep_capture_started"))

	assert.Equal(t, "true", sampleRow(t, samples[1], "deep_capture_running"))

	started, err := time.Parse(time.RFC3339Nano, sampleRow(t, samples[1], "deep_capture_started"))
	require.NoError(t, err)
	assert.False(t, started.Before(before.Truncate(time.Millisecond)) || started.After(after),
		"deep_capture_started is when the first cycle started it: %s", started)

	assert.Equal(t, "false", sampleRow(t, samples[2], "deep_capture_running"), "the full capture has ended")
	assert.Empty(t, sampleRow(t, samples[2], "deep_capture_started"))

	assert.Len(t, messagesContaining(logs(), `Ignored the server's action "capture-db orders-primary": a full capture `+
		`of this database has been running since`), 1, "the second cycle's request")
	assert.Empty(t, held.started, "one full capture")
	assert.Equal(t, map[string]int{"": 3}, uploadsTo(srv, fakeserver.M3Fin), "every cycle sends its closing call")
	assert.Empty(t, srv.Violations())
}

// sampleBodies returns the bodies of the samples srv received under dataType, in the
// order they arrived.
func sampleBodies(t *testing.T, srv *fakeserver.Server, dataType string) []string {
	t.Helper()

	var bodies []string

	for _, r := range srv.Requests() {
		if r.DT == dataType {
			body, err := r.Body()
			require.NoError(t, err)

			bodies = append(bodies, string(body))
		}
	}

	return bodies
}

// sampleRow returns the value of key's row in a sample's key,value blocks.
func sampleRow(t *testing.T, sample, key string) string {
	t.Helper()

	_, rest, found := strings.Cut(sample, "\n"+key+",")
	require.True(t, found, "no %s row:\n%s", key, sample)

	value, _, _ := strings.Cut(rest, "\n")

	return value
}

// fileNames returns the names of the files in dir.
func fileNames(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

// setOneSecondFullCapture sets target's full capture to one second and turns off ping,
// which the full capture runs whatever its target.
func setOneSecondFullCapture(t *testing.T, target *config.DBTarget) {
	t.Helper()

	window := config.Duration(time.Second)
	target.CaptureDuration = &window

	previous := executils.Ping
	executils.Ping = nil
	t.Cleanup(func() { executils.Ping = previous })
}

// assertFullCaptureUploads checks that srv received each of e.fullCaptureUploads once,
// and no other file.
func (e engineCase) assertFullCaptureUploads(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	want := map[string]int{}
	for _, dt := range e.fullCaptureUploads {
		want[dt] = 1
	}

	assert.Equal(t, want, uploadsTo(srv, fakeserver.Receiver), "the full capture uploads each of its files once")
}

// fullCaptureRequests are the requests of the full capture: its uploads and its yc-fin.
func fullCaptureRequests(srv *fakeserver.Server) []fakeserver.Request {
	var requests []fakeserver.Request

	for _, r := range srv.Requests() {
		if r.Path == string(fakeserver.Receiver) || r.Path == string(fakeserver.Fin) {
			requests = append(requests, r)
		}
	}

	return requests
}

func loadLocation(t *testing.T, name string) *time.Location {
	t.Helper()

	location, err := time.LoadLocation(name)
	require.NoError(t, err)

	return location
}

// fullCaptureTS reads a full capture's ts= in the time zone its timezoneId names.
func fullCaptureTS(t *testing.T, query url.Values) time.Time {
	t.Helper()

	return tsInZone(t, query.Get("ts"), query.Get("timezoneId"))
}

func TestAnM3DatabaseCycleUploadsItsSampleAndFinUnderTheTargetID(t *testing.T) {
	runForEachEngine(t, testCycleUploadsItsSampleAndFinUnderTheTargetID)
}

func testCycleUploadsItsSampleAndFinUnderTheTargetID(t *testing.T, e engineCase) {
	srv := fakeserver.Start(t, fakeserver.Options{Secrets: []string{cyclePassword}, TargetID: cycleTargetID})
	e.monitor(t, srv)
	logs := captureLogEntries(t)

	require.NoError(t, newDatabaseApp(t).RunSingle())

	requests := srv.Requests()
	require.Len(t, requests, 2, "the sample, then the fin call: off the database's host nothing else")

	upload, fin := requests[0], requests[1]
	assert.Equal(t, string(fakeserver.M3Receiver), upload.Path)
	assert.Equal(t, e.dataType, upload.DT)
	assert.Equal(t, string(fakeserver.M3Fin), fin.Path)

	for _, r := range requests {
		assert.Equal(t, []string{cycleTargetID}, r.Query["target_id"], r.Path)
	}

	for _, key := range []string{"target_host", "target_port", "target_database", "pids", "m3apptoken"} {
		assert.NotContains(t, fin.Query, key)
	}

	assert.Equal(t, upload.Query.Get("ts"), fin.Query.Get("ts"), "one ts= for the cycle")

	body, err := upload.Body()
	require.NoError(t, err)

	assert.True(t, urlTS(t, upload.Query).Equal(openingTS(t, string(body))),
		"the sample's opening line names the instant the cycle's ts= does:\n%s", body)
	assert.Contains(t, string(body), " schedule=periodic interval=60s ", "m3Frequency is the sample's period")
	assert.Contains(t, string(body), " status=connect_failed ")

	files, err := filepath.Glob("yc-*/" + e.fileName)
	require.NoError(t, err)
	require.Len(t, files, 1, "the sample is written into the cycle's directory")
	assert.Equal(t, "yc-"+upload.Query.Get("ts")+"-"+cycleTargetID, filepath.Dir(files[0]),
		"the directory is named by the cycle's ts= and the target's id")

	written, err := os.ReadFile(files[0])
	require.NoError(t, err)
	assert.Equal(t, string(body), string(written), "the file is what was uploaded")

	entries := logs()
	failed := messagesContaining(entries, e.name+" connection failed: ")
	require.Len(t, failed, 1, "the console's error gives the engine's name")
	assert.True(t, strings.HasPrefix(failed[0], "error: "), failed[0])
	assert.Len(t, messagesContaining(entries, cycleTargetID+": sample sent; no database data, since the agent could not connect to "+e.name+
		" (the connection error above says why). (status=connect_failed sent=true "), 1)
	assert.Len(t, messagesContaining(entries, strings.ToUpper(e.name)+" DATA\nIs transmission completed: true"), 1)

	assert.Empty(t, srv.Violations(), "the password reaches the server nowhere, and every request is as the server expects")
}

func TestAnM3DatabaseCycleListsNoProcesses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("processes are listed without a command on Windows")
	}

	runForEachEngine(t, testCycleListsNoProcesses)
}

func testCycleListsNoProcesses(t *testing.T, e engineCase) {
	srv := fakeserver.Start(t, fakeserver.Options{Secrets: []string{cyclePassword}, TargetID: cycleTargetID})
	e.monitor(t, srv)
	logs := captureLogEntries(t)

	previous := executils.PSGetProcessIds
	executils.PSGetProcessIds = executils.Command{filepath.Join(t.TempDir(), "missing-ps")}
	t.Cleanup(func() { executils.PSGetProcessIds = previous })

	require.NoError(t, newDatabaseApp(t).RunSingle())

	assert.Empty(t, messagesContaining(logs(), "processes"), "a host without ps gives a database cycle no warning")
	assert.Empty(t, srv.Violations())
}

// farFromUTC is 14 hours from UTC, so a ts= written in a zone other than the one the
// agent names fails on any machine, including one set to UTC.
const farFromUTC = "Pacific/Kiritimati"

func TestAScheduledM3DatabaseCycleSendsItsScheduledStartAndTheCyclesSkipped(t *testing.T) {
	runForEachEngine(t, testScheduledCycleSendsItsScheduledStartAndTheCyclesSkipped)
}

func testScheduledCycleSendsItsScheduledStartAndTheCyclesSkipped(t *testing.T, e engineCase) {
	srv := fakeserver.Start(t, fakeserver.Options{Secrets: []string{cyclePassword}, TargetID: cycleTargetID})
	e.monitor(t, srv)

	t.Setenv("TZ", farFromUTC)

	clock := &fakeClock{t: t, now: processStart}
	cycles := newTestSchedule(clock)
	app := newDatabaseApp(t)
	logs := captureLogEntries(t)

	require.NoError(t, app.runCycle(cycles.next()))
	assert.Empty(t, messagesContaining(logs(), "Skipped"))

	clock.advance(time.Minute + 30*time.Second)
	require.NoError(t, app.runCycle(cycles.next()))

	skipped := messagesContaining(logs(), "Skipped")
	require.Len(t, skipped, 1)
	assert.Regexp(t, `^warn: Skipped 1 database cycle, due at \d\d:\d\d:\d\d: the cycle before was still running, `+
		`the machine was paused, or the clock moved forward\. If this repeats while the machine runs, raise m3Frequency `+
		`\(now 1m0s\)\. The sample counts the skipped cycles in cycles_skipped=\.$`, skipped[0])

	first := time.Date(2026, 12, 4, 9, 12, 1, 0, time.UTC)
	want := []struct {
		at      time.Time
		skipped int
	}{
		{first, 0},
		{first.Add(2 * time.Minute), 1},
	}

	var samples, fins []fakeserver.Request
	for _, r := range srv.Requests() {
		if r.Path == string(fakeserver.M3Fin) {
			fins = append(fins, r)
		} else {
			samples = append(samples, r)
		}
	}

	require.Len(t, samples, len(want))
	require.Len(t, fins, len(want))

	for i, w := range want {
		assert.Equal(t, e.dataType, samples[i].DT)
		assert.True(t, urlTS(t, samples[i].Query).Equal(w.at), "the sample's ts= is the scheduled start: %s", samples[i].Query.Get("ts"))
		assert.Equal(t, samples[i].Query.Get("ts"), fins[i].Query.Get("ts"), "one ts= for the cycle")

		body, err := samples[i].Body()
		require.NoError(t, err)

		assert.True(t, openingTS(t, string(body)).Equal(w.at), "the opening line's ts= is the scheduled start:\n%s", body)
		assert.Contains(t, string(body), fmt.Sprintf(" cycles_skipped=%d ", w.skipped))
	}

	assert.Empty(t, srv.Violations())
}

// withoutTop skips top, which takes 40 seconds; df goes to the endpoint top uses.
func withoutTop(t *testing.T) {
	t.Helper()

	previous := executils.Top4M3
	executils.Top4M3 = nil
	t.Cleanup(func() { executils.Top4M3 = previous })
}

func TestAnM3DatabaseCycleOnTheDatabasesHostSendsHostDataWithoutTheTargetID(t *testing.T) {
	runForEachEngine(t, testCycleOnTheDatabasesHostSendsHostDataWithoutTheTargetID)
}

func testCycleOnTheDatabasesHostSendsHostDataWithoutTheTargetID(t *testing.T, e engineCase) {
	srv := fakeserver.Start(t, fakeserver.Options{Secrets: []string{cyclePassword}, TargetID: cycleTargetID})
	e.monitor(t, srv)
	e.target().AgentOnDBHost = true
	withoutTop(t)

	require.NoError(t, newDatabaseApp(t).RunSingle())

	assert.Equal(t, map[string]int{e.dataType: 1, "df": 1}, uploadsTo(srv, fakeserver.M3Receiver))

	requests := srv.Requests()
	for _, r := range requests {
		assert.Equal(t, requests[0].Query.Get("ts"), r.Query.Get("ts"), "the sample, df and the fin call share the cycle's ts=")

		if r.DT == "df" {
			assert.NotContains(t, r.Query, "target_id", "host data describes the machine, not the database")
		}
	}
	assert.Empty(t, srv.Violations())
}

func TestAnApplicationM3CycleSendsNoTargetID(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{})
	monitorUnreachablePostgres(t, srv)
	config.GlobalConfig.Postgres = nil
	withoutTop(t)

	require.NoError(t, NewM3App().RunSingle())

	assert.Equal(t, map[string]int{"df": 1}, uploadsTo(srv, fakeserver.M3Receiver))
	assert.Equal(t, map[string]int{"": 1}, uploadsTo(srv, fakeserver.M3Fin))

	for _, r := range srv.Requests() {
		assert.NotContains(t, r.Query, "target_id", r.Path)
	}

	assert.Empty(t, srv.Violations())
}

func TestAnApplicationM3CycleRunsItsCommandsInItsDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("df is not run as a command on Windows")
	}

	srv := fakeserver.Start(t, fakeserver.Options{})
	monitorUnreachablePostgres(t, srv)
	config.GlobalConfig.Postgres = nil
	withoutTop(t)

	previous := executils.Disk
	executils.Disk = executils.Command{"pwd"}
	t.Cleanup(func() { executils.Disk = previous })

	start, err := os.Getwd()
	require.NoError(t, err)

	require.NoError(t, NewM3App().RunSingle())

	var uploads []fakeserver.Request

	for _, r := range srv.Requests() {
		if r.Path == string(fakeserver.M3Receiver) && r.DT == "df" {
			uploads = append(uploads, r)
		}
	}

	require.Len(t, uploads, 1)

	body, err := uploads[0].Body()
	require.NoError(t, err)

	want, err := filepath.EvalSymlinks(filepath.Join(start, "yc-"+uploads[0].Query.Get("ts")))
	require.NoError(t, err)

	assert.Equal(t, want, strings.TrimSpace(string(body)), "relative input paths resolve against the cycle's directory")

	cwd, err := os.Getwd()
	require.NoError(t, err)
	assert.Equal(t, start, cwd, "the cycle changes back once it has ended")
}

// urlTS reads a request's ts= in the time zone its timezoneID names.
func urlTS(t *testing.T, query url.Values) time.Time {
	t.Helper()

	return tsInZone(t, query.Get("ts"), query.Get("timezoneID"))
}

// tsInZone reads ts in the time zone whose name zoneBase64 encodes.
func tsInZone(t *testing.T, ts, zoneBase64 string) time.Time {
	t.Helper()

	name, err := base64.StdEncoding.DecodeString(zoneBase64)
	require.NoError(t, err)

	at, err := time.ParseInLocation("2006-01-02T15-04-05", ts, loadLocation(t, string(name)))
	require.NoError(t, err)

	return at
}

// openingTS reads ts= on a sample's opening line.
func openingTS(t *testing.T, sample string) time.Time {
	t.Helper()

	opening, _, _ := strings.Cut(sample, "\n")
	_, value, found := strings.Cut(opening, " ts=")
	require.True(t, found, opening)

	ts, err := time.Parse(time.RFC3339Nano, value)
	require.NoError(t, err)

	return ts
}
