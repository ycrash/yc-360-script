package m3

import (
	"testing"
	"time"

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
	monitorFullCaptureOfUnreachableDatabase(t, srv)
	logs := captureLogEntries(t)

	d := testDatabase(&fakeSampler{})
	d.cancel()

	require.NoError(t, d.processFinResponse(t.TempDir(), []byte(`{"actions":["capture-db orders-primary"]}`), time.Now()))

	assert.Empty(t, srv.Requests())
	assert.Equal(t, []string{"info: The server asked for a full capture of the database orders-primary; it is not " +
		"started, since the agent is stopping."}, messagesContaining(logs(), "asked for a full capture"))
}

func TestProcessFinResponseTagsTheFullCaptureWithTheConfiguredAndTheReplyTags(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	monitorFullCaptureOfUnreachableDatabase(t, srv)
	config.GlobalConfig.Tags = "team-db"

	resp := `{"actions":["capture-db orders-primary"],"tags":["incident-42"]}`
	require.NoError(t, testDatabase(&fakeSampler{}).processFinResponse(t.TempDir(), []byte(resp), time.Now()))

	var metas int

	for _, r := range srv.Requests() {
		if r.DT != "meta" {
			continue
		}

		metas++

		body, err := r.Body()
		require.NoError(t, err)
		assert.Contains(t, string(body), "\ntags=team-db,incident-42")
	}

	assert.Equal(t, 1, metas)
}

func TestProcessFinResponseOfADatabaseInstallationRefusesAReplyItCannotRead(t *testing.T) {
	err := testDatabase(&fakeSampler{}).processFinResponse(t.TempDir(), []byte(`{"actions":"capture-db"}`), time.Now())

	assert.ErrorContains(t, err, "reading the m3-fin reply")
}
