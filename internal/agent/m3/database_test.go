package m3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/config"
	"yc-agent/internal/fakeserver"
	"yc-agent/internal/logger"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSampler returns its results in turn, one per cycle, writing file each time, and
// records the answers it is given.
type fakeSampler struct {
	results []dbcore.SampleResult
	file    string
	err     error

	cycles   []time.Time
	skipped  []int
	uploaded []bool
}

func (s *fakeSampler) Sample(_ context.Context, at time.Time, skipped int, w io.Writer) (dbcore.SampleResult, error) {
	result := s.results[len(s.cycles)]
	s.cycles = append(s.cycles, at)
	s.skipped = append(s.skipped, skipped)

	if s.err != nil {
		return result, s.err
	}

	_, err := io.WriteString(w, s.file)

	return result, err
}

func (s *fakeSampler) Uploaded(_ dbcore.SampleResult, ok bool) { s.uploaded = append(s.uploaded, ok) }

func testDatabase(sampler *fakeSampler) *database {
	return &database{
		sampler:  sampler,
		targetID: cycleTargetID,
		engine:   "PostgreSQL",
		fileName: "pg_m3.txt",
		dataType: "pgM3",
		hostCaptureHint: func(reason string) string {
			if reason == "pid_absent" {
				return "the database runs on another machine"
			}

			return ""
		},
	}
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
	db.sample(dir, srv.URLFor(fakeserver.M3Receiver), at, 0)
	db.sample(dir, srv.URLFor(fakeserver.M3Receiver), at.Add(2*time.Minute), 1)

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

	onHost := testDatabase(sampler).sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)

	assert.True(t, onHost, "the same-host answer is still returned")
	assert.Equal(t, []bool{false}, sampler.uploaded)
	assert.Empty(t, srv.Requests())
	assert.Equal(t, []string{"warn: The PostgreSQL sample was not sent, because it could not be written: short write"},
		messagesContaining(logs(), "not sent"))
}

func TestDatabaseSampleIntoADirectoryThatIsGoneIsNotSent(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TargetID: cycleTargetID})
	useFakeServer(t, srv)

	sampler := &fakeSampler{results: []dbcore.SampleResult{sampleResult(dbcore.StatusComplete, offHostAnswer)}, file: "x\n"}

	logs := captureLogEntries(t)

	testDatabase(sampler).sample(filepath.Join(t.TempDir(), "gone"), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)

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

func captureLogEntries(t *testing.T) func() []logEntry {
	t.Helper()

	previous := logger.GetLogger()
	t.Cleanup(func() { logger.SetLogger(previous) })

	var buf bytes.Buffer
	redirected := zerolog.New(&buf)
	logger.SetLogger(&redirected)

	return func() []logEntry {
		var entries []logEntry

		for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}

			var entry logEntry
			require.NoError(t, json.Unmarshal([]byte(line), &entry), line)
			entries = append(entries, entry)
		}

		buf.Reset()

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

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)
	first := logs()

	assert.Equal(t, []string{
		"warn: agentOnDbHost is set, but this cycle measured that the database is on another machine (pid_absent); the measurement overrides the setting, so host data is not sent.",
	}, messagesContaining(first, "agentOnDbHost"))
	assert.Equal(t, []string{
		"info: Host data is not sent: this cycle could not establish that this machine runs the database (agent_on_db_host=no, reason=pid_absent).",
	}, messagesContaining(first, "Host data"))
	assert.Equal(t, []string{"info: Host capture: the database runs on another machine"}, messagesContaining(first, "Host capture:"))
	assert.Equal(t, []string{"info: pg_m3.txt: target_id=orders-primary status=complete agent_on_db_host=no reason=pid_absent sent=true"},
		messagesContaining(first, "pg_m3.txt:"))

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)
	second := logs()

	assert.Empty(t, messagesContaining(second, "agentOnDbHost"), "the same answer is not described again")
	assert.Empty(t, messagesContaining(second, "Host"))
	assert.Len(t, messagesContaining(second, "pg_m3.txt:"), 1, "each cycle says how its sample went")

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)
	third := logs()

	assert.Equal(t, []string{"info: Confirmed this machine runs the database (backend_pid); sending host data each cycle."},
		messagesContaining(third, "Confirmed"))
	assert.Equal(t, []string{"info: pg_m3.txt: target_id=orders-primary status=complete agent_on_db_host=yes sent=true"},
		messagesContaining(third, "pg_m3.txt:"))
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

	testDatabase(sampler).sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)

	assert.Equal(t, []string{
		"error: PostgreSQL connection failed: nothing is accepting connections at db:5433. Each cycle tries again; " +
			"this is shown again only if the error changes. Details: dial tcp db:5433: connection refused",
	}, messagesContaining(logs(), "connection failed"))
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

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)
	assert.Equal(t, []string{
		"info: Sending host data each cycle: agentOnDbHost is set, and no check has yet measured which machine runs the database.",
	}, messagesContaining(logs(), "host data"), "agentOnDbHost answered: nothing was confirmed")

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)
	assert.Equal(t, []string{"info: Confirmed this machine runs the database (backend_pid); sending host data each cycle."},
		messagesContaining(logs(), "host data"))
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
		db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)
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

	db.sample(t.TempDir(), srv.URLFor(fakeserver.M3Receiver), time.Now(), 0)

	assert.Equal(t, []string{"warn: The PostgreSQL cycle reached its deadline before these reads could start: " +
		"pg_stat_statements, pg_stat_statements_text. If this repeats, the database is answering slowly, and a " +
		"longer m3Frequency gives the reads more time."},
		messagesContaining(logs(), "reached its deadline"))
	assert.Len(t, srv.Requests(), 1, "the sample is still sent")
	assert.Empty(t, srv.Violations())
}
