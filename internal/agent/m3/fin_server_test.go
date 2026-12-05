package m3

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/capture"
	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/capture/executils"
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

// monitorUnreachableDatabase monitors a port nothing listens on, against srv, from
// a temporary directory: a cycle then runs end to end with no database or process.
func monitorUnreachableDatabase(t *testing.T, srv *fakeserver.Server) {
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

// newDatabaseApp returns the M3 app for the configured database, whose health check
// retries at once: three refusals from a port nothing listens on would otherwise take
// 28 seconds.
func newDatabaseApp(t *testing.T) *M3App {
	t.Helper()

	app := NewM3App()
	require.NotNil(t, app.database)

	sampler, ok := app.database.sampler.(*postgres.Sampler)
	require.True(t, ok)

	for _, block := range sampler.Blocks {
		if check, ok := block.(*dbcore.HealthCheckBlock[postgres.RowQuerier, postgres.Facts]); ok {
			check.After = func(time.Duration) <-chan time.Time {
				waited := make(chan time.Time, 1)
				waited <- time.Now()

				return waited
			}
		}
	}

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
	monitorUnreachableDatabase(t, srv)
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

func TestAnM3CycleIgnoresCaptureDB(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{
		FinReplies: []fakeserver.FinReply{{Actions: []string{"capture db"}}},
		Secrets:    []string{cyclePassword},
		TargetID:   cycleTargetID,
	})
	monitorUnreachableDatabase(t, srv)

	require.NoError(t, newDatabaseApp(t).RunSingle())

	assert.Equal(t, map[string]int{"pgM3": 1}, uploadsTo(srv, fakeserver.M3Receiver), "the cycle's own sample")
	assert.Equal(t, map[string]int{"": 1}, uploadsTo(srv, fakeserver.M3Fin))
	assert.Empty(t, uploadsTo(srv, fakeserver.Receiver), "no full capture runs")
	assert.Empty(t, uploadsTo(srv, fakeserver.Fin))
	assert.Empty(t, srv.Violations())
}

func TestAnM3DatabaseCycleUploadsItsSampleAndFinUnderTheTargetID(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{Secrets: []string{cyclePassword}, TargetID: cycleTargetID})
	monitorUnreachableDatabase(t, srv)

	require.NoError(t, newDatabaseApp(t).RunSingle())

	requests := srv.Requests()
	require.Len(t, requests, 2, "the sample, then the fin call: off the database's host nothing else")

	upload, fin := requests[0], requests[1]
	assert.Equal(t, string(fakeserver.M3Receiver), upload.Path)
	assert.Equal(t, "pgM3", upload.DT)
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

	files, err := filepath.Glob("yc-*/pg_m3.txt")
	require.NoError(t, err)
	require.Len(t, files, 1, "the sample is written into the cycle's directory")

	written, err := os.ReadFile(files[0])
	require.NoError(t, err)
	assert.Equal(t, string(body), string(written), "the file is what was uploaded")

	assert.Empty(t, srv.Violations(), "the password reaches the server nowhere, and every request is as the server expects")
}

// farFromUTC is 14 hours from UTC, so a ts= written in a zone other than the one the
// agent names fails on any machine, including one set to UTC.
const farFromUTC = "Pacific/Kiritimati"

func TestAScheduledM3DatabaseCycleSendsItsScheduledStartAndTheCyclesSkipped(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{Secrets: []string{cyclePassword}, TargetID: cycleTargetID})
	monitorUnreachableDatabase(t, srv)

	t.Setenv("TZ", farFromUTC)

	clock := &fakeClock{t: t, now: processStart}
	cycles := newTestSchedule(clock)
	app := newDatabaseApp(t)
	logs := captureLogEntries(t)

	require.NoError(t, app.runCycle(cycles.next()))
	assert.Empty(t, messagesContaining(logs(), "Skipped"))

	clock.advance(time.Minute + 30*time.Second)
	require.NoError(t, app.runCycle(cycles.next()))

	assert.Equal(t, []string{"warn: Skipped 1 scheduled cycle: a database cycle starts only at its scheduled time, " +
		"every 1m0s, and the cycle before was still running, the machine was paused, or the clock moved forward. " +
		"The sample counts them in cycles_skipped=."}, messagesContaining(logs(), "Skipped"))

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

// sendHostDataInTurn makes a database cycle's top and df finish before its sample goes
// on: each upload helper writes its TLS settings into http.DefaultTransport, which races.
func sendHostDataInTurn(t *testing.T) {
	t.Helper()

	previous := startHostCaptures
	t.Cleanup(func() { startHostCaptures = previous })

	startHostCaptures = func(cctx capture.CaptureContext, endpoint string) hostCaptures {
		running := previous(cctx, endpoint)
		done := hostCaptures{top: make(chan capture.Result, 1), disk: make(chan capture.Result, 1)}
		done.top <- <-running.top
		done.disk <- <-running.disk

		return done
	}
}

func TestAnM3DatabaseCycleOnTheDatabasesHostSendsHostDataWithoutTheTargetID(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{Secrets: []string{cyclePassword}, TargetID: cycleTargetID})
	monitorUnreachableDatabase(t, srv)
	config.GlobalConfig.Postgres.AgentOnDBHost = true
	withoutTop(t)
	sendHostDataInTurn(t)

	require.NoError(t, newDatabaseApp(t).RunSingle())

	assert.Equal(t, map[string]int{"pgM3": 1, "df": 1}, uploadsTo(srv, fakeserver.M3Receiver))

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
	monitorUnreachableDatabase(t, srv)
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

// urlTS reads a request's ts= in the time zone its timezoneID names.
func urlTS(t *testing.T, query url.Values) time.Time {
	t.Helper()

	zone, err := base64.StdEncoding.DecodeString(query.Get("timezoneID"))
	require.NoError(t, err)

	location, err := time.LoadLocation(string(zone))
	require.NoError(t, err)

	start, err := time.ParseInLocation("2006-01-02T15-04-05", query.Get("ts"), location)
	require.NoError(t, err)

	return start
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
