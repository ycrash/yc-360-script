package capture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/capture/mysql"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/config"
)

type logEntry struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

// logEntries reads the JSON lines captureLogOutput collected.
func logEntries(t *testing.T, logs *bytes.Buffer) []logEntry {
	t.Helper()

	var entries []logEntry

	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}

		var entry logEntry
		require.NoError(t, json.Unmarshal([]byte(line), &entry), line)
		entries = append(entries, entry)
	}

	return entries
}

// entriesContaining filters entries by message text.
func entriesContaining(entries []logEntry, text string) []logEntry {
	var matched []logEntry

	for _, entry := range entries {
		if strings.Contains(entry.Message, text) {
			matched = append(matched, entry)
		}
	}

	return matched
}

var (
	errTestRefused = errors.New("refused")
	errTestSlots   = errors.New("no slot")
)

func describeTestFailure(err error) dbcore.ConnectFailure {
	switch {
	case errors.Is(err, errTestRefused):
		return dbcore.ConnectFailure{Cause: "nothing is accepting connections at db:5433", Fix: "Check port"}

	case errors.Is(err, errTestSlots):
		return dbcore.ConnectFailure{Cause: "the server has no free connection slot"}
	}

	return dbcore.ConnectFailure{Cause: "the connection failed"}
}

func refusedResult(err error, detail string) dbcore.ArtifactResult {
	return dbcore.ArtifactResult{Status: dbcore.StatusConnectFailed, ConnectErr: err, Err: detail}
}

func TestAConnectFailureOnEveryFileIsOneError(t *testing.T) {
	logs := captureLogOutput(t)

	logConnectFailures("PostgreSQL", []dbcore.ArtifactResult{
		refusedResult(errTestRefused, "dial tcp db:5433: connect: connection refused"),
		refusedResult(errTestRefused, "dial tcp db:5433: connect: connection refused"),
		refusedResult(errTestRefused, "dial tcp db:5433: connect: connection refused"),
	}, describeTestFailure)

	entries := logEntries(t, logs)
	require.Len(t, entries, 1, "one refusal, one line, however many files it emptied")
	assert.Equal(t, "error", entries[0].Level, "nothing was read from the database")
	assert.Equal(t, "PostgreSQL connection failed: nothing is accepting connections at db:5433. Check port. "+
		"No database data was captured. Details: dial tcp db:5433: connect: connection refused", entries[0].Message)
}

func TestAConnectFailureOnEveryFileSaysTheLogWasStillRead(t *testing.T) {
	logs := captureLogOutput(t)

	tail := refusedResult(errTestSlots, "Error 1226: User 'yc_monitor' has exceeded the 'max_user_connections' resource")
	tail.SamplesWithoutConnection = true

	logConnectFailures("MySQL", []dbcore.ArtifactResult{
		refusedResult(errTestSlots, "Error 1226: User 'yc_monitor' has exceeded the 'max_user_connections' resource"),
		tail,
	}, describeTestFailure)

	entries := logEntries(t, logs)
	require.Len(t, entries, 1)
	assert.Equal(t, "error", entries[0].Level, "nothing was read from the database itself")
	assert.Equal(t, "MySQL connection failed: the server has no free connection slot. Only the server log was read, "+
		"from its file. Details: Error 1226: User 'yc_monitor' has exceeded the 'max_user_connections' resource",
		entries[0].Message)
}

func TestAConnectFailureOnSomeFilesIsAWarning(t *testing.T) {
	logs := captureLogOutput(t)

	logConnectFailures("MySQL", []dbcore.ArtifactResult{
		refusedResult(errTestSlots, "Error 1040: Too many connections"),
		{Status: dbcore.StatusComplete},
		refusedResult(errTestSlots, "Error 1040: Too many connections"),
		{Status: dbcore.StatusPartial},
	}, describeTestFailure)

	entries := logEntries(t, logs)
	require.Len(t, entries, 1)
	assert.Equal(t, "warn", entries[0].Level, "the other connections captured their files")
	assert.Equal(t, "MySQL connection failed: the server has no free connection slot. "+
		"2 of 4 files were not captured; the rest were. Details: Error 1040: Too many connections", entries[0].Message,
		"no fix sentence when there is none to give")
}

func TestEachDistinctConnectFailureIsItsOwnLine(t *testing.T) {
	logs := captureLogOutput(t)

	logConnectFailures("PostgreSQL", []dbcore.ArtifactResult{
		refusedResult(errTestSlots, "first slot refusal"),
		refusedResult(errTestSlots, "second slot refusal"),
		refusedResult(errTestRefused, "refused"),
	}, describeTestFailure)

	entries := logEntries(t, logs)
	require.Len(t, entries, 2, "grouped by what the operator is told, not by the driver's text")
	assert.Contains(t, entries[0].Message, "no free connection slot")
	assert.Contains(t, entries[0].Message, "Details: first slot refusal")
	assert.Contains(t, entries[1].Message, "nothing is accepting connections")
}

func TestNoConnectFailureLogsNothing(t *testing.T) {
	logs := captureLogOutput(t)

	logConnectFailures("PostgreSQL", []dbcore.ArtifactResult{{Status: dbcore.StatusComplete}}, describeTestFailure)
	assert.Empty(t, logs.String())
}

func TestPostgresCaptureRunStatesTheRefusalBeforeTheHostLines(t *testing.T) {
	chdirToCaptureDir(t)
	logs := captureLogOutput(t)

	target := withWindow(t, time.Minute)

	_, err := (&PostgresCapture{Target: target}).Run(CaptureContext{})
	require.NoError(t, err)

	entries := logEntries(t, logs)
	failures := entriesContaining(entries, "connection failed")
	require.Len(t, failures, 1)
	assert.Equal(t, "error", failures[0].Level)

	address := "127.0.0.1:" + strconv.Itoa(target.Port)
	assert.True(t, strings.HasPrefix(failures[0].Message, "PostgreSQL connection failed: nothing is accepting "+
		"connections at "+address+". Check port and host in the db: block, and that the database is running. "+
		"No database data was captured. Details: failed to connect to `user=ycrash_monitor database=orders_db`"),
		failures[0].Message)
	assert.NotContains(t, failures[0].Message, pgTestPassword)

	hint := entriesContaining(entries, "Host capture: ")
	require.Len(t, hint, 1)
	assert.Equal(t, "Host capture: the agent could not connect to the database to check (see the connection error "+
		"above); if the database is down and runs on this machine, set agentOnDbHost: true in the db: block "+
		"to capture host data anyway", hint[0].Message)

	assert.Less(t, strings.Index(logs.String(), "connection failed"), strings.Index(logs.String(), "Host capture skipped"),
		"the cause comes before what it prevented")
}

func TestAnyConnectedNeedsOneFileWhoseConnectionOpened(t *testing.T) {
	refused := refusedResult(errTestSlots, "no slot")

	assert.False(t, anyConnected([]dbcore.ArtifactResult{refused, refused}))
	assert.True(t, anyConnected([]dbcore.ArtifactResult{refused, {Status: dbcore.StatusConnectionLost}}),
		"a connection lost mid-window had opened")
}

func TestTheHostHintAfterAPartialConnectDoesNotCallTheDatabaseDown(t *testing.T) {
	unconnected := postgres.Metadata{AgentOnDBHost: postgres.OnDBHostUnknown, AgentOnDBHostReason: "no_connection"}

	for _, tt := range []struct {
		connected bool
		hint      string
	}{
		{false, "Host capture: the agent could not connect to the database to check (see the connection error " +
			"above); if the database is down and runs on this machine, set agentOnDbHost: true in the db: " +
			"block to capture host data anyway"},
		{true, "Host capture: the connection this check runs on failed, though others opened (see the warning " +
			"above); run the capture again once it can connect, or, if the database runs on this machine, set " +
			"agentOnDbHost: true in the db: block to capture host data anyway"},
	} {
		logs := captureLogOutput(t)

		(&PostgresCapture{}).logHostCaptureSkipped(unconnected, tt.connected)

		hint := entriesContaining(logEntries(t, logs), "Host capture: ")
		require.Len(t, hint, 1)
		assert.Equal(t, tt.hint, hint[0].Message, "connected=%t", tt.connected)
	}
}

func TestPostgresCaptureWritesTheCyclesSameHostAnswerWhereItCannotCheck(t *testing.T) {
	chdirToCaptureDir(t)
	logs := captureLogOutput(t)

	task := &PostgresCapture{
		Target: withWindow(t, time.Second),
		LastKnown: postgres.LastKnown{SameHost: dbcore.SameHostAnswer{
			OnDBHost: postgres.OnDBHostNo, Reason: "title_mismatch",
		}},
	}

	_, err := task.Run(CaptureContext{})
	require.NoError(t, err)

	assert.Contains(t, readSampledArtifact(t, PostgresMetadataFileName),
		"agent_on_db_host,no\nagent_on_db_host_by,carried\nagent_on_db_host_evidence,\nagent_on_db_host_reason,title_mismatch\n"+
			"host_artifacts,skipped\n")

	skipped := entriesContaining(logEntries(t, logs), "Host capture skipped")
	require.Len(t, skipped, 1)
	assert.Equal(t, "Host capture skipped: this run could not check which machine runs the database, and the M3 "+
		"cycles last found it runs on another machine (reason=title_mismatch).", skipped[0].Message)
}

// countHostCaptures replaces a database capture's host collectors with a stub that
// counts how often they are started.
func countHostCaptures(t *testing.T) *int {
	t.Helper()

	previous := startHostCollectors
	t.Cleanup(func() { startHostCollectors = previous })

	started := new(int)
	startHostCollectors = func(context.Context, CaptureContext, string, time.Duration) []hostCollector {
		*started++

		return nil
	}

	return started
}

func TestPostgresCaptureStartsHostCaptureOnceOnTheCyclesYesAfterStatingTheRefusal(t *testing.T) {
	chdirToCaptureDir(t)
	logs := captureLogOutput(t)
	started := countHostCaptures(t)

	task := &PostgresCapture{
		Target: withWindow(t, time.Second),
		LastKnown: postgres.LastKnown{SameHost: dbcore.SameHostAnswer{
			OnDBHost: postgres.OnDBHostYes, By: "backend_pid",
		}},
	}

	_, err := task.Run(CaptureContext{})
	require.NoError(t, err)

	assert.Equal(t, 1, *started, "started once, when the connection was refused, and not again after the window")
	assert.Contains(t, readSampledArtifact(t, PostgresMetadataFileName),
		"agent_on_db_host,yes\nagent_on_db_host_by,carried\nagent_on_db_host_evidence,\nagent_on_db_host_reason,\n"+
			"host_artifacts,captured\n")

	entries := logEntries(t, logs)
	require.Len(t, entriesContaining(entries, "connection failed"), 1)

	carried := entriesContaining(entries, "could not check which machine runs the database")
	require.Len(t, carried, 1)
	assert.Equal(t, "This run could not check which machine runs the database; the M3 cycles last found it is "+
		"this one, so host data is captured over the 1s window.", carried[0].Message)

	assert.Less(t, strings.Index(logs.String(), "connection failed"), strings.Index(logs.String(), "could not check"),
		"the cause comes before what follows from it")
}

func TestPostgresCaptureWritesTheDeclaredYesWithoutAReasonAfterStatingTheRefusal(t *testing.T) {
	chdirToCaptureDir(t)
	logs := captureLogOutput(t)
	started := countHostCaptures(t)

	target := withWindow(t, time.Second)
	target.AgentOnDBHost = true

	_, err := (&PostgresCapture{Target: target}).Run(CaptureContext{})
	require.NoError(t, err)

	assert.Equal(t, 1, *started)
	assert.Contains(t, readSampledArtifact(t, PostgresMetadataFileName),
		"agent_on_db_host,yes\nagent_on_db_host_by,configured\nagent_on_db_host_evidence,\nagent_on_db_host_reason,\n"+
			"host_artifacts,captured\n")
	assertDeclaredHostCaptureLine(t, logs)
}

// assertDeclaredHostCaptureLine checks that the console states the refusal and then the host
// capture the declaration allows, in that order.
func assertDeclaredHostCaptureLine(t *testing.T, logs *bytes.Buffer) {
	t.Helper()

	entries := logEntries(t, logs)
	require.Len(t, entriesContaining(entries, "connection failed"), 1)

	declared := entriesContaining(entries, "Confirmed this machine runs the database")
	require.Len(t, declared, 1)
	assert.Equal(t, "Confirmed this machine runs the database (configured); capturing host data over the 1s window.",
		declared[0].Message)
	assert.Less(t, strings.Index(logs.String(), "connection failed"), strings.Index(logs.String(), "Confirmed"),
		"the cause comes before what follows from it")
}

func TestADatabaseCaptureWarnsWhereItsMeasurementContradictsTheDeclaration(t *testing.T) {
	for _, tt := range []struct {
		engine string
		start  func() []hostCollector
	}{
		{
			engine: "postgres",
			start: func() []hostCollector {
				return (&PostgresCapture{}).startHostCapture(context.Background(), CaptureContext{}, postgres.Metadata{
					AgentOnDBHost: dbcore.OnDBHostNo, AgentOnDBHostReason: "start_mismatch",
					HostArtifacts: dbcore.HostArtifactsSkipped, DeclarationContradicted: true,
				}, time.Second, true)
			},
		},
		{
			engine: "mysql",
			start: func() []hostCollector {
				return (&MySQLCapture{}).startHostCapture(context.Background(), CaptureContext{}, mysql.Metadata{
					AgentOnDBHost: dbcore.OnDBHostNo, AgentOnDBHostReason: "start_mismatch",
					HostArtifacts: dbcore.HostArtifactsSkipped, DeclarationContradicted: true,
				}, time.Second, true)
			},
		},
	} {
		t.Run(tt.engine, func(t *testing.T) {
			logs := captureLogOutput(t)
			started := countHostCaptures(t)

			assert.Empty(t, tt.start())
			assert.Zero(t, *started, "the measurement wins")

			warnings := entriesContaining(logEntries(t, logs), "agentOnDbHost is set")
			require.Len(t, warnings, 1)
			assert.Equal(t, "warn", warnings[0].Level)
			assert.Equal(t, tt.engine+" agentOnDbHost is set, but this run measured that the database is on another "+
				"machine (start_mismatch); host capture stays off - the measurement wins.", warnings[0].Message)
		})
	}
}

func TestMySQLHostHintAfterAPartialConnectDoesNotSayTheDatabaseIsDown(t *testing.T) {
	unconnected := mysql.Metadata{AgentOnDBHost: dbcore.OnDBHostUnknown, AgentOnDBHostReason: "no_connection"}

	for _, tt := range []struct {
		name      string
		connected bool
		hint      string
	}{
		{"none connected", false, "Host capture: the agent could not connect to the database to check (see the " +
			"connection error above); if the database is down and runs on this machine, set agentOnDbHost: true " +
			"in the db: block to capture host data anyway"},
		{"others connected", true, "Host capture: the connection this check runs on failed, though others opened " +
			"(see the warning above); run the capture again once it can connect, or, if the database runs on this " +
			"machine, set agentOnDbHost: true in the db: block to capture host data anyway"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLogOutput(t)

			(&MySQLCapture{}).logHostCaptureSkipped(unconnected, tt.connected)

			skipped := entriesContaining(logEntries(t, logs), "Host capture skipped: ")
			require.Len(t, skipped, 1)
			assert.Contains(t, skipped[0].Message, "(agent_on_db_host=unknown, reason=no_connection)")

			hint := entriesContaining(logEntries(t, logs), "Host capture: ")
			require.Len(t, hint, 1)
			assert.Equal(t, tt.hint, hint[0].Message)
		})
	}
}

// unreachableMySQL returns a MySQL target with a window of d on a port nothing listens on.
func unreachableMySQL(t *testing.T, d time.Duration) *config.MySQL {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	window := config.Duration(d)

	return &config.MySQL{DBTarget: config.DBTarget{
		ID:              "orders",
		Host:            "127.0.0.1",
		Port:            port,
		Username:        "yc_monitor",
		Password:        "s3cr3t-do-not-log",
		CaptureDuration: &window,
	}}
}

func TestMySQLCaptureRunStatesTheRefusal(t *testing.T) {
	chdirToCaptureDir(t)
	logs := captureLogOutput(t)

	target := unreachableMySQL(t, time.Minute)

	_, err := (&MySQLCapture{Target: target}).Run(CaptureContext{})
	require.NoError(t, err)

	failures := entriesContaining(logEntries(t, logs), "connection failed")
	require.Len(t, failures, 1)
	assert.Equal(t, "error", failures[0].Level)
	assert.True(t, strings.HasPrefix(failures[0].Message, "MySQL connection failed: nothing is accepting connections at "+
		"127.0.0.1:"+strconv.Itoa(target.Port)+". Check port and host in the db: block, and that the database is running. "+
		"No database data was captured. Details: "), failures[0].Message)
	assert.NotContains(t, failures[0].Message, "s3cr3t-do-not-log")
}

func TestMySQLCaptureWritesTheCyclesSameHostAnswerWhereItCannotCheck(t *testing.T) {
	chdirToCaptureDir(t)
	logs := captureLogOutput(t)

	task := &MySQLCapture{
		Target: unreachableMySQL(t, time.Second),
		LastKnown: mysql.LastKnown{SameHost: dbcore.SameHostAnswer{
			OnDBHost: dbcore.OnDBHostNo, Reason: "no_server_process",
		}},
	}

	_, err := task.Run(CaptureContext{})
	require.NoError(t, err)

	assert.Contains(t, readSampledArtifact(t, MySQLMetadataFileName),
		"agent_on_db_host,no\nagent_on_db_host_by,carried\nagent_on_db_host_evidence,\n"+
			"agent_on_db_host_reason,no_server_process\nhost_artifacts,skipped\n")

	skipped := entriesContaining(logEntries(t, logs), "Host capture skipped")
	require.Len(t, skipped, 1)
	assert.Equal(t, "Host capture skipped: this run could not check which machine runs the database, and the M3 "+
		"cycles last found it runs on another machine (reason=no_server_process).", skipped[0].Message)
}

func TestMySQLCaptureStartsHostCaptureOnceOnTheCyclesYesAfterStatingTheRefusal(t *testing.T) {
	chdirToCaptureDir(t)
	logs := captureLogOutput(t)
	started := countHostCaptures(t)

	task := &MySQLCapture{
		Target: unreachableMySQL(t, time.Second),
		LastKnown: mysql.LastKnown{SameHost: dbcore.SameHostAnswer{
			OnDBHost: dbcore.OnDBHostYes, By: "process_start_time",
		}},
	}

	_, err := task.Run(CaptureContext{})
	require.NoError(t, err)

	assert.Equal(t, 1, *started)
	assert.Contains(t, readSampledArtifact(t, MySQLMetadataFileName),
		"agent_on_db_host,yes\nagent_on_db_host_by,carried\nagent_on_db_host_evidence,\nagent_on_db_host_reason,\n"+
			"host_artifacts,captured\n")

	entries := logEntries(t, logs)
	require.Len(t, entriesContaining(entries, "connection failed"), 1)

	carried := entriesContaining(entries, "could not check which machine runs the database")
	require.Len(t, carried, 1)
	assert.Equal(t, "This run could not check which machine runs the database; the M3 cycles last found it is "+
		"this one, so host data is captured over the 1s window.", carried[0].Message)

	assert.Less(t, strings.Index(logs.String(), "connection failed"), strings.Index(logs.String(), "could not check"),
		"the cause comes before what follows from it")
}

func TestMySQLCaptureWritesTheDeclaredYesWithoutAReasonAfterStatingTheRefusal(t *testing.T) {
	chdirToCaptureDir(t)
	logs := captureLogOutput(t)
	started := countHostCaptures(t)

	target := unreachableMySQL(t, time.Second)
	target.AgentOnDBHost = true

	_, err := (&MySQLCapture{Target: target}).Run(CaptureContext{})
	require.NoError(t, err)

	assert.Equal(t, 1, *started)
	assert.Contains(t, readSampledArtifact(t, MySQLMetadataFileName),
		"agent_on_db_host,yes\nagent_on_db_host_by,configured\nagent_on_db_host_evidence,\nagent_on_db_host_reason,\n"+
			"host_artifacts,captured\n")
	assertDeclaredHostCaptureLine(t, logs)
}
