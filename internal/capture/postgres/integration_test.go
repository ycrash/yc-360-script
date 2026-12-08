//go:build pgintegration

package postgres

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

type matrixServer struct {
	major int
	port  int
}

var matrixServers = []matrixServer{
	{major: 14, port: 15414},
	{major: 15, port: 15415},
	{major: 16, port: 15416},
	{major: 17, port: 15417},
	{major: 18, port: 15418},
	{major: 19, port: 15419},
}

type matrixRole struct {
	user     string
	password string

	superuser bool
	monitor   bool
}

var matrixRoles = []matrixRole{
	{user: "postgres", password: "yc-superuser-pw", superuser: true},
	{user: "yc_monitor", password: "yc-monitor-pw", monitor: true},
	{user: "yc_restricted", password: "yc-restricted-pw"},
}

func (r matrixRole) privileged() bool { return r.superuser || r.monitor }

var superuserOnlySettings = []string{
	"data_directory",
	"log_directory",
	"log_filename",
	"shared_preload_libraries",
}

func matrixHost() string {
	if host := os.Getenv("YC_PG_MATRIX_HOST"); host != "" {
		return host
	}

	return "127.0.0.1"
}

func matrixTarget(server matrixServer, role matrixRole) Target {
	return Target{
		Host:     matrixHost(),
		Port:     server.port,
		Database: "postgres",
		Username: role.user,
		Password: role.password,

		TLS: TLS{Disabled: true},
	}
}

func collectFromMatrix(t *testing.T, target Target) Metadata {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	if err != nil {
		t.Fatalf("connect to %s: %v\n\nIs the matrix running? docker compose -f compose.pg.yaml up -d --wait", target, err)
	}

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		assert.NoError(t, conn.Close(closeCtx))
	}()

	return Collect(ctx, conn, target, time.Now())
}

func TestMatrix(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)
				m := collectFromMatrix(t, target)

				values := assertArtifactComplete(t, target, m)

				assertServerFacts(t, server, role, values)
				assertCapabilities(t, server, values)
				assertSettingsVisibility(t, role, values)
				assertLogLocation(t, server, role, values)
				assertSameHost(t, server, role, values)
				assertReplicationProbe(t, values)
				assertClockRead(t, server, role, values)
			})
		}
	}
}

const matrixCaptureSessionsSQL = `SELECT count(*)
FROM pg_catalog.pg_stat_activity
WHERE application_name = $1 AND pid <> pg_backend_pid()`

const matrixMetadataWindow = 3 * time.Second

func runMatrixMetadataWindow(t *testing.T, target Target) ([]ArtifactResult, int64) {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration: matrixMetadataWindow,
		Target:   target,
		Collectors: []Collector{
			NewMetadata(target, "matrix", time.Now(), ""),
			Health{Interval: time.Second},
			Sessions{Interval: time.Second},
		},
	}

	var (
		wg       sync.WaitGroup
		sessions int64
		countErr error
	)

	wg.Add(1)

	go func() {
		defer wg.Done()

		time.Sleep(matrixMetadataWindow / 3)
		sessions, countErr = matrixCountCaptureSessions(target)
	}()

	results := window.Run(context.Background())
	wg.Wait()

	require.NoError(t, countErr)

	return results, sessions
}

// A backend terminated under the window is a mid-capture disconnect. What the driver
// reports for it, and that the window stops at the tick that
// found out rather than ticking against a closed connection to the end, are facts only
// a server can give.
func TestMatrixWindowStopsWhenTheBackendIsTerminated(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			t.Chdir(t.TempDir())

			window := &Window{
				Duration:   6 * time.Second,
				Target:     matrixTarget(server, matrixMonitor(t)),
				Collectors: []Collector{Health{Interval: time.Second}},
			}

			terminated := make(chan error, 1)

			go func() {
				time.Sleep(1500 * time.Millisecond)

				terminated <- matrixTerminateCaptureSessions(matrixTarget(server, matrixSuperuser(t)))
			}()

			started := time.Now()
			results := window.Run(context.Background())
			elapsed := time.Since(started)

			require.NoError(t, <-terminated, "pg_terminate_backend on the capture's session")
			require.Len(t, results, 1)

			assert.Equal(t, StatusConnectionLost, results[0].Status)
			assert.Less(t, elapsed, window.Duration,
				"the timeline stopped at the tick that found the connection gone")
			assert.GreaterOrEqual(t, results[0].SamplesWritten, 1, "what was written before stays")
			assert.Less(t, results[0].SamplesWritten, results[0].SamplesExpected)
			assert.Contains(t, results[0].Err, "SQLSTATE 57P01", "the server's own message")
			assert.NotContains(t, results[0].Err, "deallocate",
				"not pgx's cleanup of a cached statement against the closed socket")

			t.Logf("pg%d: the driver reported %q", server.major, results[0].Err)

			text := matrixArtifactText(t, results[0])
			assert.Contains(t, text, "sample_error=")
			assert.Contains(t, text, "status=connection_lost")
			assert.Contains(t, text, terminatedConnectionError)
		})
	}
}

const terminatedConnectionError = `connection_error="FATAL: terminating connection due to administrator command (SQLSTATE 57P01)"`

// A capture's cadence leaves the connections idle between ticks, so the kill lands on
// no statement and each connection's next first statement is what meets it - the
// sessions collector's SET on the fast one - whose error its artifacts must carry.
func TestMatrixWindowStopsWhenTheBackendIsTerminatedBetweenTicks(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			t.Chdir(t.TempDir())

			window := &Window{
				Duration: 6 * time.Second,
				Target:   matrixTarget(server, matrixMonitor(t)),
				Collectors: []Collector{
					Sessions{Interval: 2 * time.Second},
					Health{Interval: 2 * time.Second},
				},
			}

			terminated := make(chan error, 1)

			go func() {
				time.Sleep(time.Second)

				terminated <- matrixTerminateCaptureSessions(matrixTarget(server, matrixSuperuser(t)))
			}()

			results := window.Run(context.Background())

			require.NoError(t, <-terminated, "pg_terminate_backend on the capture's session")
			require.Len(t, results, 2)

			for _, result := range results {
				assert.Equal(t, StatusConnectionLost, result.Status, result.Artifact.Name)
				assert.Equal(t, 1, result.SamplesWritten,
					"%s: the opening sample, then the kill, then the tick that met it", result.Artifact.Name)
				assert.Contains(t, result.Err, "SQLSTATE 57P01", result.Artifact.Name)
				assert.NotContains(t, result.Err, "deallocate", result.Artifact.Name)

				text := matrixArtifactText(t, result)
				assert.Contains(t, text, terminatedConnectionError, result.Artifact.Name)
				assert.NotContains(t, text, "deallocate", result.Artifact.Name)
			}

			t.Logf("pg%d: the driver reported %q", server.major, results[0].Err)
		})
	}
}

// Killing one of the capture's backends stops only the collectors on that connection.
func TestMatrixALostConnectionStopsOnlyItsOwnTimeline(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			t.Chdir(t.TempDir())

			window := &Window{
				Duration: 6 * time.Second,
				Target:   matrixTarget(server, matrixMonitor(t)),
				Collectors: []Collector{
					Health{Interval: time.Second},
					Sessions{Interval: time.Second},
				},
			}

			terminated := make(chan int64, 1)

			go func() {
				time.Sleep(1500 * time.Millisecond)

				// The backend whose last statement was health's read is the normal connection.
				killed, err := matrixTerminateCaptureSessionsWhere(matrixTarget(server, matrixSuperuser(t)),
					"query LIKE '%pg_stat_database%'")
				if err != nil {
					t.Error(err)
				}

				terminated <- killed
			}()

			results := window.Run(context.Background())

			require.EqualValues(t, 1, <-terminated, "one backend, the normal connection's")
			require.Len(t, results, 2)

			health, sessions := results[0], results[1]

			assert.Equal(t, StatusConnectionLost, health.Status)
			assert.Less(t, health.SamplesWritten, health.SamplesExpected)
			assert.Contains(t, health.Err, "SQLSTATE 57P01")
			assert.Contains(t, matrixArtifactText(t, health), terminatedConnectionError)

			assert.Equal(t, StatusComplete, sessions.Status, "the fast connection went on")
			assert.Equal(t, sessions.SamplesExpected, sessions.SamplesWritten)
			assert.NotContains(t, matrixArtifactText(t, sessions), "connection_error=")
		})
	}
}

// A role's CONNECTION LIMIT refuses the third connection with the server's own
// 53300; the two that opened run.
func TestMatrixARefusedConnectionFailsOnlyItsOwnArtifacts(t *testing.T) {
	const limited = "yc_360_matrix_limited"

	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			t.Chdir(t.TempDir())

			matrixDDL(t, server, "postgres",
				"DROP ROLE IF EXISTS "+limited,
				"CREATE ROLE "+limited+" LOGIN CONNECTION LIMIT 2 PASSWORD 'yc-limited-pw'")

			t.Cleanup(func() { matrixDDL(t, server, "postgres", "DROP ROLE IF EXISTS "+limited) })

			window := &Window{
				Duration: 2 * time.Second,
				Target:   matrixTarget(server, matrixRole{user: limited, password: "yc-limited-pw"}),
				Collectors: []Collector{
					Health{Interval: time.Second},
					Sessions{Interval: time.Second},
					NonDefaultSettings{Interval: time.Second},
				},
			}

			results := window.Run(context.Background())
			require.Len(t, results, 3)

			health, sessions, settings := results[0], results[1], results[2]

			assert.Equal(t, StatusComplete, sessions.Status, "fast is dialled first")
			assert.Equal(t, StatusComplete, health.Status, "then normal")

			assert.Equal(t, StatusConnectFailed, settings.Status, "expensive, third, is over the limit")
			assert.Equal(t, 0, settings.SamplesWritten)
			assert.Contains(t, settings.Err, "too many connections for role", "the server's own words, for the log")
			assert.Contains(t, settings.Err, "SQLSTATE 53300")
			assert.Contains(t, matrixArtifactText(t, settings), "connect_error=too_many_connections")

			t.Logf("pg%d: the third dial reported %q", server.major, settings.Err)

			matrixArtifactText(t, health)
			matrixArtifactText(t, sessions)
		})
	}
}

func TestMatrixMonitorHoldsOneConnectionForARun(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			ctx := context.Background()

			monitor := NewMonitor(matrixTarget(server, matrixRestricted(t)))
			t.Cleanup(monitor.Close)

			backendPID := func(cycle MonitorCycle) int32 {
				var pid int32

				require.NoError(t, cycle.Querier.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))

				return pid
			}

			first := monitor.Begin(ctx, time.Now(), 0, nil)
			require.True(t, first.Connected(), "%v", first.ConnectErr)
			firstPID := backendPID(first)
			assert.Equal(t, StatusComplete, monitor.End(first, true).Status)

			second := monitor.Begin(ctx, time.Now(), 0, nil)
			require.True(t, second.Connected())
			assert.Equal(t, first.Sample.CaptureID, second.Sample.CaptureID)
			assert.Equal(t, 2, second.Sample.Index)
			assert.Equal(t, firstPID, backendPID(second), "the same backend: the connection is held")
			assert.True(t, strings.HasPrefix(second.Sample.EngineVersion, strconv.Itoa(server.major)),
				"engine_version=%s, read by a LOGIN-only role", second.Sample.EngineVersion)
			assert.NotEmpty(t, second.Sample.Engine.DBID)
			monitor.End(second, true)

			killed, err := matrixTerminateCaptureSessionsWhere(matrixTarget(server, matrixSuperuser(t)), "true")
			require.NoError(t, err)
			require.EqualValues(t, 1, killed, "the held connection is the agent's one session")

			lost := monitor.Begin(ctx, time.Now(), 0, nil)
			require.True(t, lost.Connected(), "the cycle does not know yet")

			result := monitor.End(lost, false)
			assert.Equal(t, StatusConnectionLost, result.Status)
			assert.Contains(t, result.ConnectionError, "SQLSTATE 57P01", "the server's own message")
			assert.NotContains(t, result.ConnectionError, "deallocate")

			t.Logf("pg%d: connection_error=%q", server.major, result.ConnectionError)

			next := monitor.Begin(ctx, time.Now(), 0, nil)
			require.True(t, next.Connected(), "%v", next.ConnectErr)
			assert.NotEqual(t, first.Sample.CaptureID, next.Sample.CaptureID, "a new connection, a new run")
			assert.Equal(t, 1, next.Sample.Index)
			assert.NotEqual(t, firstPID, backendPID(next))
			assert.Equal(t, StatusComplete, monitor.End(next, true).Status)
		})
	}
}

func TestMatrixMonitorRefusedAtARolesLimit(t *testing.T) {
	const limited = "yc_360_matrix_no_slots"

	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixDDL(t, server, "postgres",
				"DROP ROLE IF EXISTS "+limited,
				"CREATE ROLE "+limited+" LOGIN CONNECTION LIMIT 0 PASSWORD 'yc-no-slots-pw'")

			t.Cleanup(func() { matrixDDL(t, server, "postgres", "DROP ROLE IF EXISTS "+limited) })

			monitor := NewMonitor(matrixTarget(server, matrixRole{user: limited, password: "yc-no-slots-pw"}))
			t.Cleanup(monitor.Close)

			cycle := monitor.Begin(context.Background(), time.Now(), 0, nil)
			require.False(t, cycle.Connected())

			result := monitor.End(cycle, false)
			assert.Equal(t, StatusConnectFailed, result.Status)
			assert.Equal(t, "too_many_connections", result.ConnectError)
			assert.Equal(t, `FATAL: too many connections for role "`+limited+`" (SQLSTATE 53300)`, result.ConnectMessage)
			require.NotNil(t, cycle.Report)

			again := monitor.Begin(context.Background(), time.Now(), 0, nil)
			assert.Nil(t, again.Report, "the console says it once")
			assert.NotEqual(t, cycle.Sample.CaptureID, again.Sample.CaptureID, "each refused cycle is a run of its own")
		})
	}
}

func TestMatrixSamplerHealthCheckRefusedAtTheRolesLimit(t *testing.T) {
	const limited = "yc_360_matrix_one_slot"

	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixDDL(t, server, "postgres",
				"DROP ROLE IF EXISTS "+limited,
				"CREATE ROLE "+limited+" LOGIN CONNECTION LIMIT 1 PASSWORD 'yc-one-slot-pw'")

			t.Cleanup(func() { matrixDDL(t, server, "postgres", "DROP ROLE IF EXISTS "+limited) })

			sampler := NewSampler(matrixTarget(server, matrixRole{user: limited, password: "yc-one-slot-pw"}),
				SamplerOptions{Interval: time.Minute, YC360Version: "matrix", Runner: "matrix-runner"})
			t.Cleanup(sampler.Monitor.Close)

			for _, block := range sampler.Blocks {
				if check, ok := block.(*dbcore.HealthCheckBlock[RowQuerier, Facts]); ok {
					retryAtOnce(sampler, check)
				}
			}

			var file bytes.Buffer

			result, err := sampler.Sample(context.Background(), time.Now(), 0, &file, nil)
			require.NoError(t, err)

			t.Logf("pg%d:\n%s", server.major, file.String())

			assert.Equal(t, StatusComplete, result.Status,
				"the held connection connects first and takes the free slot, so the reads go on")

			_, blocks := matrixM3Blocks(t, file.String())
			health := blocks["health_check"]

			assert.Equal(t, statusOK, health.header["status"])
			assert.Equal(t, "3", health.header["attempts_made"])
			assert.Equal(t, "0", health.header["attempts_not_made"])
			assert.Equal(t, "1", health.header["monitoring_user_sessions"], "the held connection")
			assert.Equal(t, "1", health.header["monitoring_user_limit"])
			require.Len(t, health.rows, 3)

			for _, row := range health.rows {
				assert.Equal(t, "too_many_connections", health.cell(t, row, "connect_error"))
				assert.Equal(t, `FATAL: too many connections for role "`+limited+`" (SQLSTATE 53300)`,
					health.cell(t, row, "connect_message"))
				assert.NotEmpty(t, health.cell(t, row, "connect_ms"), "a refusal is timed too")
				assert.Empty(t, health.cell(t, row, "query_ms"))
			}
		})
	}
}

func TestMatrixSamplerCancelledKeepsItsConnection(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			sampler := NewSampler(matrixTarget(server, matrixRestricted(t)),
				SamplerOptions{Interval: time.Minute, YC360Version: "matrix", Runner: "matrix-runner"})
			t.Cleanup(sampler.Close)

			cancelled, cancel := context.WithCancel(context.Background())
			cancel()

			var file bytes.Buffer

			first, err := sampler.Sample(cancelled, time.Now(), 0, &file, nil)
			require.NoError(t, err)

			t.Logf("pg%d:\n%s", server.major, file.String())

			assert.Equal(t, StatusCancelled, first.Status, "the dial and the connection's facts are read to their end")
			assert.Equal(t, "pg_metadata_server", first.BlocksNotRead[0], "no read of the database starts")
			assert.Contains(t, file.String(), " engine_version="+strconv.Itoa(server.major))

			_, blocks := matrixM3Blocks(t, file.String())
			assert.Equal(t, "0", blocks["health_check"].header["attempts_made"], "no attempt starts once cancelled")
			assert.Equal(t, "0", blocks["health_check"].header["attempts_not_made"])

			file.Reset()

			second, err := sampler.Sample(context.Background(), time.Now(), 0, &file, nil)
			require.NoError(t, err)

			assert.Equal(t, StatusComplete, second.Status)
			assert.Equal(t, first.CaptureID, second.CaptureID, "the connection was kept, so the run goes on")
			assert.Contains(t, file.String(), "\n# sample_id=2 source=pg_metadata_server ")
		})
	}
}

// retryAtOnce makes check's retries start at once. The wait for the cycle's own dial
// runs as it does in production.
func retryAtOnce(sampler *Sampler, check *dbcore.HealthCheckBlock[RowQuerier, Facts]) {
	dial := sampler.Monitor.Engine.Dial
	attempted := false

	check.Dial = func(ctx context.Context) (RowQuerier, dbcore.Closer, error) {
		attempted = true

		return dial(ctx)
	}

	check.After = func(d time.Duration) <-chan time.Time {
		if !attempted {
			return time.After(d)
		}

		waited := make(chan time.Time, 1)
		waited <- time.Now()

		return waited
	}
}

func TestMatrixSamplerChecksSameHostOverTheHeldConnection(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			if role.superuser {
				continue
			}

			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				sampler := NewSampler(matrixTarget(server, role),
					SamplerOptions{Interval: time.Minute, YC360Version: "matrix", Runner: "matrix-runner"})
				t.Cleanup(sampler.Monitor.Close)

				var file bytes.Buffer

				result, err := sampler.Sample(context.Background(), time.Now(), 0, &file, nil)
				require.NoError(t, err)

				t.Logf("pg%d/%s:\n%s", server.major, role.user, file.String())

				assert.Equal(t, StatusComplete, result.Status)

				blocks := matrixSampleHeaderBlocks(t, file.String())
				require.GreaterOrEqual(t, len(blocks), 2)

				target, agent := blocks[0], blocks[1]
				assert.Contains(t, target.sample, " source=pg_metadata_target start_ts= end_ts= duration_ms= status=OK rows=12 ")

				assert.Contains(t, agent.sample, " source=agent ")
				assert.Contains(t, agent.sample, " status=OK ", "the facts statement needs only LOGIN")
				assert.NotContains(t, agent.sample, " start_ts= ", "the statement is timed")

				rows := matrixAgentRows(t, file.String())

				assertSameHost(t, server, role, rows)
				assert.NotContains(t, []string{hostReasonBackendPIDUnread, hostReasonNoConnection, hostReasonProbeTimeout},
					rows["agent_on_db_host_reason"], "the backend's PID was read and looked for")
				assert.Equal(t, rows["agent_on_db_host"] == OnDBHostYes, result.OnDBHost(),
					"OnDBHost matches the block's answer")
			})
		}
	}
}

// matrixAgentRows returns the key,value rows of an M3 sample's agent block.
func matrixAgentRows(t *testing.T, sample string) map[string]string {
	t.Helper()

	for _, block := range matrixSampleHeaderBlocks(t, sample) {
		if !strings.Contains(block.sample, " source=agent ") {
			continue
		}

		require.NotEmpty(t, block.body, "the agent block has a column header")

		rows := map[string]string{}
		for _, line := range block.body[1:] {
			key, value, _ := strings.Cut(line, ",")
			rows[key] = value
		}

		return rows
	}

	require.Fail(t, "the sample has an agent block")

	return nil
}

// matrixTerminateCaptureSessions is the DBA's kill, from another connection.
func matrixTerminateCaptureSessions(target Target) error {
	_, err := matrixTerminateCaptureSessionsWhere(target, "true")

	return err
}

// matrixTerminateCaptureSessionsWhere kills the capture's backends that match a
// condition on pg_stat_activity, and says how many.
func matrixTerminateCaptureSessionsWhere(target Target, condition string) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	if err != nil {
		return 0, err
	}

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	var terminated int64

	err = conn.QueryRow(ctx,
		`SELECT count(pg_terminate_backend(pid)) FROM pg_catalog.pg_stat_activity
		  WHERE application_name = $1 AND pid <> pg_backend_pid() AND (`+condition+`)`, ApplicationName).
		Scan(&terminated)

	return terminated, err
}

func matrixCountCaptureSessions(target Target) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	if err != nil {
		return 0, err
	}

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	var sessions int64
	if err := conn.QueryRow(ctx, matrixCaptureSessionsSQL, ApplicationName).Scan(&sessions); err != nil {
		return 0, err
	}

	return sessions, nil
}

func TestMatrixMetadataWindow(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				direct := collectFromMatrix(t, target)

				results, sessions := runMatrixMetadataWindow(t, target)
				require.Len(t, results, 3)
				require.NoError(t, results[0].IOErr)

				require.Equal(t, StatusComplete, results[0].Status,
					"the capability read must complete for every role on every version")
				require.Equal(t, 1, results[0].SamplesWritten, "Once() is one reading")

				assert.EqualValues(t, 3, sessions,
					"one connection per speed: metadata on the expensive one, health on the "+
						"normal one, sessions on the fast one, and none dialled of its own")

				content, err := os.ReadFile(results[0].Artifact.FileName)
				require.NoError(t, err)

				for _, result := range results {
					result.File.Close()
				}

				artifact := string(content)
				assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

				headers, values, keys := parseArtifact(t, artifact)

				require.Len(t, headers, 5, "preamble, target block, server block, tablespace block, closing block")
				for i, source := range []string{
					"source=pg_metadata ",
					"source=pg_metadata_target ",
					"source=pg_metadata_server ",
					"source=pg_metadata_tablespaces ",
					"source=pg_metadata ",
				} {
					assert.Contains(t, headers[i], source, "block %d", i)
				}

				_, directValues, directKeys := parseArtifact(t, writeArtifact(t, direct))
				assert.Equal(t, directKeys, keys,
					"the window writes exactly the keys the direct call does")

				assert.Equal(t, directValues["log_access"], values["log_access"],
					"and reaches the same conclusion about the mode by either route")

				assert.Equal(t, "matrix", values["yc360_version"],
					"the version stamped before the connection survives Collect's fresh value")
				assert.Equal(t, role.user, values["current_user"])
				assert.NotContains(t, values, "connect_error",
					"the key exists only in the closing block's header")
			})
		}
	}
}

func assertArtifactComplete(t *testing.T, target Target, m Metadata) map[string]string {
	t.Helper()

	m.YC360Version = "matrix"

	artifact := writeArtifact(t, m)

	assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

	_, values, keys := parseArtifact(t, artifact)

	_, _, wantKeys := parseArtifact(t, golden(t, "pg_metadata_full.txt"))
	require.Equal(t, wantKeys, keys,
		"the key set must not depend on the server version or the role's privileges")

	assert.Empty(t, values["connect_error"], "a collected capture has no connect error")

	return values
}

func assertServerFacts(t *testing.T, server matrixServer, role matrixRole, values map[string]string) {
	t.Helper()

	assert.Empty(t, values["query_error"],
		"serverFactsSQL must succeed for every role, including one holding only LOGIN")

	assert.Equal(t, "postgres", values["current_database"])
	assert.Equal(t, role.user, values["current_user"])
	assert.Equal(t, "false", values["is_in_recovery"])
	assert.Contains(t, values["version"], "PostgreSQL")

	versionNum, err := strconv.Atoi(values["server_version_num"])
	require.NoError(t, err, "server_version_num must be an integer")
	assert.GreaterOrEqual(t, versionNum, server.major*10000)
	assert.Less(t, versionNum, (server.major+1)*10000)

	uptime, err := strconv.ParseInt(values["uptime_seconds"], 10, 64)
	require.NoError(t, err, "uptime_seconds is a whole number, for every role")

	started, err := time.Parse(timestampLayout, values["postmaster_start_time"])
	require.NoError(t, err)
	serverNow, err := time.Parse(timestampLayout, values["server_now"])
	require.NoError(t, err)
	assert.InDelta(t, serverNow.Sub(started).Seconds(), float64(uptime), 1,
		"now() less the start, read in the same statement and rounded to the second")

	for _, key := range []string{
		"backend_pid",
		"postmaster_start_time",
		"server_now",
		"server_clock_timestamp",
		"agent_ts_at_clock_read",
		"max_connections",
		"compute_query_id",
	} {
		assert.NotEmpty(t, values[key], "%s is readable by every role", key)
	}

	assert.NotEmpty(t, values["inet_server_addr"])

	assert.Equal(t, "5432", values["inet_server_port"])
	assert.NotEqual(t, strconv.Itoa(server.port), values["inet_server_port"])

	assert.Equal(t, strconv.FormatBool(role.superuser || role.monitor), values["has_pg_monitor_role"],
		"pg_has_role(..., 'member') is true for a superuser as well as for a member")

	assert.Equal(t, strconv.FormatBool(role.superuser || role.monitor), values["has_pg_read_all_stats"],
		"the gate pg_stat_activity actually applies, where pg_monitor merely includes it - a "+
			"role granted pg_read_all_stats directly reads everything while the monitor flag "+
			"says false. Probed with 'usage' rather than 'member', because since PostgreSQL 15 "+
			"the server gates on privilege inheritance and a NOINHERIT member under 'member' "+
			"reads true while every foreign query is masked - a divergence the three matrix "+
			"roles cannot exhibit, since all of them are INHERIT")

	querySize, err := strconv.Atoi(values["track_activity_query_size"])
	assert.NoError(t, err,
		"pg_settings.setting is raw internal units, so this is a number of bytes and never "+
			"SHOW's 1kB - which is what lets a report tell a server-truncated query from a "+
			"malformed one")
	assert.Positive(t, querySize)
}

func assertCapabilities(t *testing.T, server matrixServer, values map[string]string) {
	t.Helper()

	assert.Equal(t, strconv.FormatBool(server.major >= 17), values["has_pg_stat_checkpointer"],
		"pg_stat_checkpointer landed in PostgreSQL 17")

	assert.Equal(t, "true", values["has_session_fatal_stats"])

	assert.Equal(t, "true", values["has_pg_stat_statements"])
	assert.NotEmpty(t, values["pg_stat_statements_version"])
	t.Logf("pg%d: pg_stat_statements %s, server_version_num %s",
		server.major, values["pg_stat_statements_version"], values["server_version_num"])
}

func assertSettingsVisibility(t *testing.T, role matrixRole, values map[string]string) {
	t.Helper()

	assert.Equal(t, "on", values["logging_collector"])
	assert.NotEmpty(t, values["log_destination"])
	assert.NotEmpty(t, values["log_line_prefix"])

	// auto_explain's GUCs exist only while the module is loaded, and the fixture does not
	// preload it, so they are absent for every role - what a customer running without the
	// module sees too.
	if role.privileged() {
		assert.ElementsMatch(t, autoExplainSettings,
			splitSettingList(values["settings_unavailable"]),
			"a role with pg_read_all_settings sees every setting that exists; what is "+
				"missing is the unloaded module's")

		for _, name := range superuserOnlySettings {
			assert.NotEmpty(t, values[name], "%s is visible to this role", name)
		}

		assert.Contains(t, values["shared_preload_libraries"], "pg_stat_statements")
		assert.NotContains(t, values["shared_preload_libraries"], "auto_explain",
			"and the fixture says why those five are missing")

		return
	}

	unavailable := splitSettingList(values["settings_unavailable"])
	assert.ElementsMatch(t, append(slices.Clone(superuserOnlySettings), autoExplainSettings...),
		unavailable,
		"the superuser-only settings and the unloaded module's, and they are all named")

	for _, name := range superuserOnlySettings {
		assert.Empty(t, values[name], "%s must be written empty rather than erroring the statement", name)
	}
}

func matrixFunctionAllowed(server matrixServer, role matrixRole) bool {
	return role.superuser || (role.monitor && server.major >= 17)
}

func assertSameHost(t *testing.T, server matrixServer, role matrixRole, values map[string]string) {
	t.Helper()

	verdict := values["agent_on_db_host"]
	reason := values["agent_on_db_host_reason"]

	t.Logf("pg%d/%s: agent_on_db_host=%s by=%s reason=%s evidence=%q host_artifacts=%s",
		server.major, role.user, verdict, values["agent_on_db_host_by"],
		reason, values["agent_on_db_host_evidence"], values["host_artifacts"])

	require.Contains(t, []string{OnDBHostYes, OnDBHostNo, OnDBHostUnknown}, verdict,
		"the verdict is always one of the three")

	require.Contains(t, []string{HostArtifactsCaptured, HostArtifactsSkipped}, values["host_artifacts"],
		"the gate always records what it did")
	assert.Equal(t, strconv.FormatBool(values["host_artifacts"] == HostArtifactsCaptured), values["host_metrics_available"],
		"host_metrics_available says the same as host_artifacts")

	if verdict == OnDBHostYes {
		assert.Empty(t, reason, "a yes carries no reason")
		assert.NotEmpty(t, values["agent_on_db_host_by"], "a yes always names the test behind it")
		assert.Equal(t, HostArtifactsCaptured, values["host_artifacts"])

		return
	}

	assert.NotEmpty(t, reason, "%s must always be paired with a reason", verdict)
	assert.Equal(t, HostArtifactsSkipped, values["host_artifacts"],
		"host files describe the runner, so anything short of a yes leaves them out")
	assert.Empty(t, values["agent_on_db_host_by"], "only a yes names the test that produced it")

	// The suite connects to a container over TCP, so a yes from a title match on a
	// PID belonging to another namespace would be wrong.
	assert.NotEqual(t, confirmedByBackendPID, values["agent_on_db_host_by"])
}

// assertClockRead pins what a fake Querier cannot produce: a clock read taken
// beside the server's own, across a real network stack.
func assertClockRead(t *testing.T, server matrixServer, role matrixRole, values map[string]string) {
	t.Helper()

	t.Logf("pg%d/%s: server_clock_timestamp=%s agent_ts_at_clock_read=%s clock_read_rtt_ms=%s",
		server.major, role.user, values["server_clock_timestamp"],
		values["agent_ts_at_clock_read"], values["clock_read_rtt_ms"])

	require.NotEmpty(t, values["agent_ts_at_clock_read"],
		"the server answered, so the agent's clock was read beside its own")

	rtt, err := strconv.ParseFloat(values["clock_read_rtt_ms"], 64)
	require.NoError(t, err, "clock_read_rtt_ms must parse as a number")
	assert.Positive(t, rtt, "a query that crossed a socket took some measurable time")

	// Both stamps are the agent's own clock, so this holds whatever the container's
	// clock does - Docker Desktop's VM drifts, and comparing agent against server
	// would measure that instead.
	builtAt, err := time.Parse(timestampLayout, values["agent_ts"])
	require.NoError(t, err)

	readAt, err := time.Parse(timestampLayout, values["agent_ts_at_clock_read"])
	require.NoError(t, err)

	// The fix as an inequality: stamped after the query returned, so it trails the
	// collector's construction by at least the round trip. Before, the two were one
	// instant. Tolerance is the millisecond each rendered stamp rounds to.
	gap := readAt.Sub(builtAt)

	assert.GreaterOrEqual(t, gap, time.Duration(rtt*float64(time.Millisecond))-2*time.Millisecond,
		"agent_ts_at_clock_read must be stamped at the query, not when the collector was built")

	t.Logf("pg%d/%s: clock read %s after the collector was built, round trip %s ms",
		server.major, role.user, gap, values["clock_read_rtt_ms"])
}

func assertLogLocation(t *testing.T, server matrixServer, role matrixRole, values map[string]string) {
	t.Helper()

	t.Logf("pg%d/%s: log_access=%s reason=%s resolved_by=%s current_logfile=%q",
		server.major, role.user, values["log_access"], values["log_access_reason"],
		values["log_resolved_by"], values["current_logfile"])

	if !role.privileged() {
		assert.Equal(t, LogAccessNone, values["log_access"],
			"no route produced a path, which is remote rather than unknown")
		assert.Empty(t, values["log_resolved_by"])
		assert.Equal(t, reasonUnresolved, values["log_access_reason"],
			"pg_current_logfile() is denied to a bare LOGIN role on every supported version, "+
				"so no route produced a path; the denial text itself is now agent-log only")

		return
	}

	want := resolvedByGlob
	if matrixFunctionAllowed(server, role) {
		want = resolvedByFunction
	}

	assert.Equal(t, want, values["log_resolved_by"])

	assert.Equal(t, LogAccessDirect, values["log_access"],
		"before this slice, pg%d with this role reported pg-remote from the database host itself",
		server.major)

	assert.NotEmpty(t, values["current_logfile_resolved"])
	assert.Empty(t, values["log_access_reason"], "direct access leaves the reason empty")
	assert.Equal(t, "stderr", values["log_formats"])

	assert.NotEmpty(t, values["data_directory"],
		"data_directory rides in the settings catalogue whatever the function does")
}

func assertReplicationProbe(t *testing.T, values map[string]string) {
	t.Helper()

	assert.Empty(t, values["replication_probe_error"],
		"count(*) on pg_stat_replication needs no grant")
	assert.Equal(t, "false", values["replication_configured"],
		"a standalone container has no replicas")
}

func splitSettingList(value string) []string {
	if value == "" {
		return nil
	}

	return strings.Split(value, ",")
}

const (
	matrixCountedTables    = 2
	matrixPartitionedRelns = 3
	matrixBulkTables       = 200

	matrixUserTables = matrixCountedTables + matrixPartitionedRelns + matrixBulkTables

	matrixOrdersInserted = 500
	matrixOrdersDead     = 100
	matrixOrdersLive     = matrixOrdersInserted - matrixOrdersDead
	matrixNoIdxLive      = 250
)

type sampleBlock struct {
	header  map[string]string
	rawHead string
	columns []string
	rows    map[string][]string
}

func parseBloatBlocks(t *testing.T, artifact string) []sampleBlock {
	t.Helper()

	return parseSampleBlocks(t, artifact, "pg_stat_user_tables")
}

func parseHealthBlocks(t *testing.T, artifact string) []sampleBlock {
	t.Helper()

	return parseSampleBlocks(t, artifact, "pg_stat_database")
}

func parseSampleBlocks(t *testing.T, artifact, source string) []sampleBlock {
	t.Helper()

	var (
		blocks  []sampleBlock
		current *sampleBlock
		capture string
	)

	for _, line := range strings.Split(strings.TrimSuffix(artifact, "\n"), "\n") {
		if strings.HasPrefix(line, "# capture_id=") {
			current, capture = nil, line

			continue
		}

		if strings.HasPrefix(line, "#") {
			current = nil

			head := line
			if capture != "" {
				head = capture + "\n" + line
			}

			capture = ""

			if !strings.Contains(line, "source="+source+" ") {
				continue
			}

			header := map[string]string{}
			for _, token := range strings.Fields(strings.ReplaceAll(head, "# ", " ")) {
				key, value, found := strings.Cut(token, "=")
				if found {
					header[key] = value
				}
			}

			blocks = append(blocks, sampleBlock{
				header: header, rawHead: head, rows: map[string][]string{},
			})
			current = &blocks[len(blocks)-1]

			continue
		}

		if current == nil {
			continue
		}

		cells := strings.Split(line, ",")
		if current.columns == nil {
			current.columns = cells
			continue
		}

		current.rows[cells[0]] = cells
	}

	return blocks
}

func (b sampleBlock) cell(t *testing.T, relid, column string) string {
	t.Helper()

	row, ok := b.rows[relid]
	require.True(t, ok, "relid %s is not in the block", relid)

	for i, name := range b.columns {
		if name == column {
			return row[i]
		}
	}

	t.Fatalf("column %s is not in the block", column)

	return ""
}

// schema is matched, not assumed: two schemas can hold same-named tables, and a lookup
// that ignored it would return whichever the map iterated first.
//
//nolint:unparam // every fixture table happens to live in public; the match is the point
func (b sampleBlock) relidOf(t *testing.T, schema, name string) string {
	t.Helper()

	for relid, row := range b.rows {
		if row[1] == schema && row[2] == name {
			return relid
		}
	}

	t.Fatalf("%s.%s is not in the block", schema, name)

	return ""
}

func runMatrixBloatWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{

		Duration:   time.Second,
		Target:     target,
		Collectors: []Collector{Bloat{}},
	}

	return window.Run(context.Background())
}

func TestMatrixBloat(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				results := runMatrixBloatWindow(t, target)
				require.Len(t, results, 1)
				require.NoError(t, results[0].IOErr)

				require.Equal(t, StatusComplete, results[0].Status,
					"the artifact must be complete for every role on every version")
				require.Equal(t, 2, results[0].SamplesWritten)

				content, err := os.ReadFile(results[0].Artifact.FileName)
				require.NoError(t, err)
				results[0].File.Close()

				artifact := string(content)
				assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

				blocks := parseBloatBlocks(t, artifact)
				require.Len(t, blocks, 2, "start and end")

				assert.Equal(t, bloatColumns, blocks[0].columns)
				assert.Equal(t, blocks[0].columns, blocks[1].columns,
					"both samples carry identical column sets")

				for i, block := range blocks {
					assert.Equal(t, strconv.Itoa(matrixUserTables), block.header["tables_total"],
						"block %d: tables_total is every table the lists were chosen from", i)
					assert.Equal(t, strconv.Itoa(len(block.rows)), block.header["tables_written"],
						"block %d: tables_written counts the rows written", i)
					assert.GreaterOrEqual(t, len(block.rows), DefaultTopTables,
						"block %d: the fixture has more tables than one list holds", i)
					assert.LessOrEqual(t, len(block.rows), 2*DefaultTopTables,
						"block %d: two lists at most", i)
					assert.Equal(t, "true", block.header["truncated"],
						"block %d: tables_total counts tables the lists left out", i)

					assert.NotContains(t, block.rawHead, "sizes=unavailable",
						"block %d: pg_table_size/pg_indexes_size must need no grant", i)
				}

				// Each sample ranks afresh, so the two need not hold the same tables.
				assert.Equal(t, matrixRankedKeys(t, target, DefaultTopTables, matrixBloatRankings...),
					rowKeys(blocks[1]), "the end sample is the union of the two ranked lists")

				assertMatrixKnownTables(t, blocks[1])
				assertMatrixTopBoundsTheLists(t, target)
			})
		}
	}
}

func assertMatrixDeadTuples(t *testing.T, block sampleBlock, orders string) {
	t.Helper()

	updated, err := strconv.Atoi(block.cell(t, orders, "n_tup_upd"))
	require.NoError(t, err, "n_tup_upd must be a number")

	dead, err := strconv.Atoi(block.cell(t, orders, "n_dead_tup"))
	require.NoError(t, err, "n_dead_tup must be a number")

	assert.GreaterOrEqual(t, dead, matrixOrdersDead,
		"autovacuum is disabled on the fixture, so the %d tuples its DELETE made dead "+
			"are still here", matrixOrdersDead)

	assert.LessOrEqual(t, dead, matrixOrdersDead+updated,
		"every dead tuple is accounted for by the fixture's DELETE or by an UPDATE the "+
			"block itself reports")
}

// n_mod_since_analyze counts every row inserted, updated or deleted since the last
// analyze. The fixture never analyzes, so that is its own DML plus any update the
// block reports.
func assertMatrixModsSinceAnalyze(t *testing.T, block sampleBlock, relid string, fixtureDML int) {
	t.Helper()

	updated, err := strconv.Atoi(block.cell(t, relid, "n_tup_upd"))
	require.NoError(t, err, "n_tup_upd must be a number")

	mods, err := strconv.Atoi(block.cell(t, relid, "n_mod_since_analyze"))
	require.NoError(t, err, "n_mod_since_analyze must be a number")

	assert.Equal(t, fixtureDML+updated, mods)
}

// The fixture's tables hold the lowest relids, so the relid tie-break puts every
// one of them in the dead-tuple list.
func assertMatrixKnownTables(t *testing.T, block sampleBlock) {
	t.Helper()

	orders := block.relidOf(t, "public", "yc_bloat_orders")
	noIndexes := block.relidOf(t, "public", "yc_bloat_no_indexes")

	for _, relid := range []string{orders, noIndexes} {
		_, err := strconv.ParseInt(block.cell(t, relid, "seq_tup_read"), 10, 64)
		assert.NoError(t, err, "seq_tup_read is a number on every table, 0 included")
	}

	assert.Equal(t, strconv.Itoa(matrixOrdersLive), block.cell(t, orders, "n_live_tup"))
	assertMatrixDeadTuples(t, block, orders)
	assert.Equal(t, strconv.Itoa(matrixNoIdxLive), block.cell(t, noIndexes, "n_live_tup"))

	assert.Equal(t, "", block.cell(t, noIndexes, "idx_scan"),
		"a table with no indexes reports NULL, which must be written empty")
	assert.NotEqual(t, "", block.cell(t, orders, "idx_scan"),
		"an indexed table reports a number, even when it is 0")

	assert.Equal(t, "", block.cell(t, noIndexes, "last_autovacuum"))
	assert.Equal(t, "", block.cell(t, noIndexes, "last_vacuum"))

	for _, relid := range []string{orders, noIndexes} {
		assert.Equal(t, "", block.cell(t, relid, "last_analyze"),
			"the fixture never analyzes its bloat tables, so both analyze times are empty")
		assert.Equal(t, "", block.cell(t, relid, "last_autoanalyze"))
	}

	assertMatrixModsSinceAnalyze(t, block, orders, matrixOrdersInserted+matrixOrdersDead)
	assertMatrixModsSinceAnalyze(t, block, noIndexes, matrixNoIdxLive)

	assert.NotEmpty(t, block.cell(t, orders, "table_size_bytes"))
	assert.NotEmpty(t, block.cell(t, orders, "index_size_bytes"))
	assert.NotEmpty(t, block.cell(t, noIndexes, "table_size_bytes"))
	assert.Equal(t, "0", block.cell(t, noIndexes, "index_size_bytes"))

	parent := block.relidOf(t, "public", "yc_bloat_parted")
	block.relidOf(t, "public", "yc_bloat_parted_p1")
	block.relidOf(t, "public", "yc_bloat_parted_p2")

	assert.Equal(t, "0", block.cell(t, parent, "table_size_bytes"),
		"a relation with no storage is 0, not empty: empty stays reserved for one that vanished")
	assert.Equal(t, "0", block.cell(t, parent, "index_size_bytes"))
}

// matrixBloatRankings and matrixIndexRankings are the two collectors' ranked
// lists as separate queries, the selection asked another way.
var (
	matrixBloatRankings = []string{
		`SELECT relid FROM pg_catalog.pg_stat_user_tables ORDER BY n_dead_tup DESC, relid LIMIT $1`,
		`SELECT relid FROM pg_catalog.pg_stat_user_tables ORDER BY seq_tup_read DESC, relid LIMIT $1`,
	}

	matrixIndexRankings = []string{
		`SELECT s.indexrelid FROM pg_catalog.pg_stat_user_indexes s
		 JOIN pg_catalog.pg_index i ON i.indexrelid = s.indexrelid
		 WHERE NOT i.indisprimary AND NOT i.indisunique
		 ORDER BY s.idx_scan, pg_relation_size(s.indexrelid) DESC NULLS LAST, s.indexrelid LIMIT $1`,
		`SELECT indexrelid FROM pg_catalog.pg_stat_user_indexes ORDER BY idx_scan DESC, indexrelid LIMIT $1`,
	}
)

// matrixRankedKeys runs each ranked query with LIMIT top and returns the keys
// they found between them, sorted as rowKeys sorts a block's.
func matrixRankedKeys(t *testing.T, target Target, top int, queries ...string) []string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err)

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		assert.NoError(t, conn.Close(closeCtx))
	}()

	found := map[string]bool{}

	for _, query := range queries {
		rows, err := conn.Query(ctx, query, top)
		require.NoError(t, err)

		for rows.Next() {
			var key uint32
			require.NoError(t, rows.Scan(&key))

			found[strconv.FormatUint(uint64(key), 10)] = true
		}

		require.NoError(t, rows.Err())
		rows.Close()
	}

	keys := make([]string, 0, len(found))
	for key := range found {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}

// matrixSampleTop takes one sample from collector on a connection of its own.
func matrixSampleTop(t *testing.T, target Target, collector Collector) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err)

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		assert.NoError(t, conn.Close(closeCtx))
	}()

	var buf strings.Builder
	require.NoError(t, collector.Sample(ctx, conn, &buf, SampleContext{
		At: time.Now(), Index: 1, Database: "postgres", Engine: Facts{DBID: "0"},
	}))

	return buf.String()
}

func assertMatrixTopBoundsTheLists(t *testing.T, target Target) {
	t.Helper()

	blocks := parseBloatBlocks(t, matrixSampleTop(t, target, Bloat{Top: 1}))
	require.Len(t, blocks, 1)

	block := blocks[0]

	assert.Equal(t, matrixRankedKeys(t, target, 1, matrixBloatRankings...), rowKeys(block),
		"each list holds Top tables")
	block.relidOf(t, "public", "yc_bloat_orders")

	assert.Equal(t, strconv.Itoa(len(block.rows)), block.header["tables_written"])
	assert.Equal(t, strconv.Itoa(matrixUserTables), block.header["tables_total"],
		"the total is what the lists were chosen from, however short they are")
	assert.Equal(t, "true", block.header["truncated"], "tables_total counts tables the lists left out")
}

// matrixUnusedIndex is created by TestMatrixIndexUsage and dropped after it: an
// index nothing scans, which is the finding pg_index_usage.txt exists for, and a
// second index beside the fixture's yc_bloat_orders_pkey so the ranked lists
// have two indexes to order. matrixUniqueIndex is a third: unique, unscanned
// too, and larger than the first (500 distinct keys against one deduplicated
// value), which the least-used list must still pass over. Test-time rather
// than in pg_matrix_init.sql, which only runs when a container is first created.
const (
	matrixUnusedIndex = "yc_bloat_orders_status_idx"
	matrixUniqueIndex = "yc_bloat_orders_id_status_key"
)

func parseIndexUsageBlocks(t *testing.T, artifact string) []sampleBlock {
	t.Helper()

	return parseSampleBlocks(t, artifact, "pg_stat_user_indexes")
}

// indexrelidOf matches on indexrelname alone: the artifact carries no schema
// column of its own - relid is the join into pg_bloat.txt for that - and the
// fixture has one index by each name.
func (b sampleBlock) indexrelidOf(t *testing.T, name string) string {
	t.Helper()

	for indexrelid, row := range b.rows {
		if row[2] == name {
			return indexrelid
		}
	}

	t.Fatalf("index %s is not in the block", name)

	return ""
}

// runMatrixIndexUsageWindow samples bloat alongside so relid can be checked
// against the table it names, the join the column exists for.
func runMatrixIndexUsageWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   time.Second,
		Target:     target,
		Collectors: []Collector{Bloat{}, IndexUsage{}},
	}

	return window.Run(context.Background())
}

func TestMatrixIndexUsage(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				matrixDDL(t, server, target.Database,
					"CREATE INDEX IF NOT EXISTS "+matrixUnusedIndex+" ON yc_bloat_orders (status)",
					"CREATE UNIQUE INDEX IF NOT EXISTS "+matrixUniqueIndex+" ON yc_bloat_orders (id, status)")
				t.Cleanup(func() {
					matrixDDL(t, server, target.Database,
						"DROP INDEX IF EXISTS "+matrixUnusedIndex,
						"DROP INDEX IF EXISTS "+matrixUniqueIndex)
				})

				results := runMatrixIndexUsageWindow(t, target)
				require.Len(t, results, 2)

				tables, usage := results[0], results[1]
				require.NoError(t, usage.IOErr)

				require.Equal(t, StatusComplete, usage.Status,
					"the artifact must be complete for every role on every version")
				require.Equal(t, 2, usage.SamplesWritten)

				artifact := matrixArtifactText(t, usage)
				assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

				blocks := parseIndexUsageBlocks(t, artifact)
				require.Len(t, blocks, 2, "start and end")

				assert.Equal(t, indexUsageColumns, blocks[0].columns)
				assert.Equal(t, blocks[0].columns, blocks[1].columns,
					"both samples carry identical column sets")

				assert.Equal(t, rowKeys(blocks[0]), rowKeys(blocks[1]),
					"every fixture index fits in the lists, so both samples hold them all")

				for i, block := range blocks {
					assert.Equal(t, block.header["indexes_total"], block.header["indexes_written"],
						"block %d: the fixture's indexes all fit in the lists", i)
					assert.Equal(t, "false", block.header["truncated"],
						"block %d: the lists leave out no index", i)
				}

				require.NoError(t, tables.IOErr)
				tableBlocks := parseBloatBlocks(t, matrixArtifactText(t, tables))
				require.Len(t, tableBlocks, 2)

				assertMatrixKnownIndexes(t, blocks[1], tableBlocks[1])
				assertMatrixIndexTopRanks(t, target)
			})
		}
	}
}

func assertMatrixKnownIndexes(t *testing.T, block, tables sampleBlock) {
	t.Helper()

	orders := tables.relidOf(t, "public", "yc_bloat_orders")

	pkey := block.indexrelidOf(t, "yc_bloat_orders_pkey")
	unused := block.indexrelidOf(t, matrixUnusedIndex)
	unique := block.indexrelidOf(t, matrixUniqueIndex)

	assert.Equal(t, orders, block.cell(t, pkey, "relid"),
		"relid is the table's OID, the join key into pg_bloat.txt")
	assert.Equal(t, orders, block.cell(t, unused, "relid"))
	assert.Equal(t, orders, block.cell(t, unique, "relid"))

	assert.Equal(t, "true", block.cell(t, pkey, "indisprimary"), "a primary key index")
	assert.Equal(t, "true", block.cell(t, pkey, "indisunique"), "which is unique by nature")
	assert.Equal(t, "false", block.cell(t, unique, "indisprimary"))
	assert.Equal(t, "true", block.cell(t, unique, "indisunique"), "a unique index that is no primary key")
	assert.Equal(t, "false", block.cell(t, unused, "indisprimary"))
	assert.Equal(t, "false", block.cell(t, unused, "indisunique"), "an index that could be dropped")

	_, err := strconv.Atoi(block.cell(t, pkey, "idx_scan"))
	assert.NoError(t, err, "idx_scan is a number on every index, 0 included")

	assert.Equal(t, "0", block.cell(t, unused, "idx_scan"),
		"an index created moments ago and never scanned reports 0, not empty: the finding")
	assert.Equal(t, "0", block.cell(t, unused, "idx_tup_read"))
	assert.Equal(t, "0", block.cell(t, unused, "idx_tup_fetch"))

	for _, indexrelid := range []string{pkey, unused, unique} {
		size, err := strconv.Atoi(block.cell(t, indexrelid, "index_size_bytes"))
		require.NoError(t, err, "index_size_bytes must be a number")
		assert.Positive(t, size, "an index on 500 rows has at least a metapage and a root page")
	}
}

// With one index per list, the least-used pick is the plain index however the
// scan counts tie: the primary key and the unique index are left out of that
// list, and the unique index is the larger of the two unscanned ones.
func assertMatrixIndexTopRanks(t *testing.T, target Target) {
	t.Helper()

	blocks := parseIndexUsageBlocks(t, matrixSampleTop(t, target, IndexUsage{Top: 1}))
	require.Len(t, blocks, 1)

	block := blocks[0]

	assert.Equal(t, matrixRankedKeys(t, target, 1, matrixIndexRankings...), rowKeys(block),
		"each list holds Top indexes")

	unused := block.indexrelidOf(t, matrixUnusedIndex)
	assert.Equal(t, "false", block.cell(t, unused, "indisunique"),
		"the one least-used slot goes to the index that could be dropped, past the larger unique index")

	assert.Equal(t, strconv.Itoa(len(block.rows)), block.header["indexes_written"])

	total, err := strconv.Atoi(block.header["indexes_total"])
	require.NoError(t, err)
	assert.GreaterOrEqual(t, total, 3,
		"the fixture's primary key and the test's two indexes, however short the lists are")
	assert.Equal(t, "true", block.header["truncated"], "indexes_total counts indexes the lists left out")
}

// A tablespace with storage of its own, for pg_tablespaces.txt and the location
// block in pg_metadata.txt. Created at test time and dropped after: CREATE
// TABLESPACE needs an empty directory the server's OS user owns, which only a
// command inside the container can make, so the cases that need it are skipped
// where docker is not on PATH. The two every cluster has, pg_default and
// pg_global, are enough for the privilege split the guard exists for.
const (
	matrixTablespace    = "yc_matrix_ts"
	matrixTablespaceDir = "/var/lib/postgresql/yc_matrix_ts"
)

// matrixExecInContainer runs a command inside the server's container and reports
// whether it could: false when docker is not on PATH. A command that runs and
// fails is a test failure. Call it before anything changes the working directory:
// the compose file is found relative to the package.
func matrixExecInContainer(t *testing.T, server matrixServer, args ...string) bool {
	t.Helper()

	if _, err := exec.LookPath("docker"); err != nil {
		return false
	}

	compose := os.Getenv("YC_PG_COMPOSE")
	if compose == "" {
		compose = filepath.Join("..", "..", "..", "compose.pg.yaml")
	}

	cmd := exec.Command("docker", append([]string{
		"compose", "-f", compose, "exec", "-T", fmt.Sprintf("pg%d", server.major),
	}, args...)...)

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "docker compose exec %s: %s", strings.Join(args, " "), out)

	return true
}

// matrixCreateTablespace makes the directory in the container and the tablespace
// on it, and drops the tablespace after the test. The directory stays: it is
// empty again once the tablespace is dropped, and install -d is idempotent.
func matrixCreateTablespace(t *testing.T, server matrixServer) bool {
	t.Helper()

	if !matrixExecInContainer(t, server, "install", "-d", "-o", "postgres", "-g", "postgres", "-m", "700", matrixTablespaceDir) {
		return false
	}

	matrixDDL(t, server, "postgres",
		"DROP TABLESPACE IF EXISTS "+matrixTablespace,
		fmt.Sprintf("CREATE TABLESPACE %s LOCATION '%s'", matrixTablespace, matrixTablespaceDir))
	t.Cleanup(func() {
		matrixDDL(t, server, "postgres", "DROP TABLESPACE IF EXISTS "+matrixTablespace)
	})

	return true
}

func parseTablespaceBlocks(t *testing.T, artifact string) []sampleBlock {
	t.Helper()

	return parseSampleBlocks(t, artifact, "pg_tablespace_size")
}

func runMatrixTablespacesWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   time.Second,
		Target:     target,
		Collectors: []Collector{Tablespaces{}},
	}

	return window.Run(context.Background())
}

func TestMatrixTablespaces(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)
				created := matrixCreateTablespace(t, server)

				// pg_metadata.txt's location block.
				deepDive := collectFromMatrix(t, target)
				assert.Empty(t, deepDive.TablespaceError, "pg_tablespace_location needs no grant")

				if created {
					assert.Contains(t, deepDive.Tablespaces,
						Tablespace{Name: matrixTablespace, Location: matrixTablespaceDir},
						"every role lists the tablespace and where it lives")
				} else {
					t.Log("docker is not on PATH: the location block is checked empty, not populated")
					assert.Empty(t, deepDive.Tablespaces,
						"pg_default and pg_global live in the data directory and are not listed")
				}

				results := runMatrixTablespacesWindow(t, target)
				require.Len(t, results, 1)
				require.NoError(t, results[0].IOErr)

				require.Equal(t, StatusComplete, results[0].Status,
					"complete for every role: the guard turns a size the role may not read into "+
						"an empty cell, never into a failed statement")
				require.Equal(t, 2, results[0].SamplesWritten)

				artifact := matrixArtifactText(t, results[0])
				assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

				blocks := parseTablespaceBlocks(t, artifact)
				require.Len(t, blocks, 2, "start and end")

				assert.Equal(t, tablespaceColumns, blocks[0].columns)
				assert.Equal(t, rowKeys(blocks[0]), rowKeys(blocks[1]), "spcname is stable across the two samples")

				// pg_read_all_stats reaches every size; pg_monitor carries it. A LOGIN-only
				// role reads the database's own default tablespace and nothing else.
				readsAll := role.superuser || role.monitor

				for i, block := range blocks {
					assertMatrixTablespaceSize(t, block, "pg_default", true)
					assertMatrixTablespaceSize(t, block, "pg_global", readsAll)

					unread := 0
					if !readsAll {
						unread++
					}

					if created {
						assertMatrixTablespaceSize(t, block, matrixTablespace, readsAll)

						if !readsAll {
							unread++
						}
					}

					assert.Equal(t, strconv.Itoa(unread), block.header["sizes_unread"],
						"block %d: the header counts the refusals", i)
					assert.Equal(t, strconv.Itoa(len(block.rows)), block.header["tablespaces"], "block %d", i)
				}
			})
		}
	}
}

func runMatrixXIDAgeWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   time.Second,
		Target:     target,
		Collectors: []Collector{XIDAge{}},
	}

	return window.Run(context.Background())
}

func TestMatrixXIDAge(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				databases := matrixQuery(t, target, `SELECT string_agg(datname::text, ',' ORDER BY datname COLLATE "C")
FROM pg_catalog.pg_database`)
				require.NotNil(t, databases[0])

				results := runMatrixXIDAgeWindow(t, target)
				require.Len(t, results, 1)
				require.NoError(t, results[0].IOErr)

				require.Equal(t, StatusComplete, results[0].Status,
					"complete for every role: pg_database needs no grant")
				require.Equal(t, 2, results[0].SamplesWritten)

				artifact := matrixArtifactText(t, results[0])
				assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

				blocks := parseCapacityBlocks(t, artifact, "pg_database")
				require.Len(t, blocks, 2, "start and end")

				for i, block := range blocks {
					assert.Equal(t, xidAgeColumns, block.columns, "block %d", i)

					var (
						names    []string
						previous int64
					)

					for n, row := range block.rows {
						names = append(names, row[colXIDAgeDatName])

						age, err := strconv.ParseInt(row[colXIDAgeAge], 10, 64)
						require.NoError(t, err, "block %d: %s's xid_age is a number", i, row[colXIDAgeDatName])
						assert.Positive(t, age, "block %d: %s", i, row[colXIDAgeDatName])

						if n > 0 {
							assert.LessOrEqual(t, age, previous, "block %d: oldest first", i)
						}

						previous = age
					}

					sort.Strings(names)
					assert.Equal(t, *databases[0], strings.Join(names, ","),
						"block %d: every database in the cluster, template0 included", i)
				}
			})
		}
	}
}

func runMatrixNonDefaultSettingsWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   time.Second,
		Target:     target,
		Collectors: []Collector{NonDefaultSettings{}},
	}

	return window.Run(context.Background())
}

func TestMatrixNonDefaultSettings(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				// Connect sends the agent's own startup settings, so this session sees
				// the same rows the collector's does.
				names := matrixQuery(t, target, `SELECT string_agg(name, ',' ORDER BY name)
FROM pg_catalog.pg_settings
WHERE source != 'default' AND source != 'override'`)
				require.NotNil(t, names[0])

				results := runMatrixNonDefaultSettingsWindow(t, target)
				require.Len(t, results, 1)
				require.NoError(t, results[0].IOErr)

				require.Equal(t, StatusComplete, results[0].Status,
					"complete for every role: pg_settings needs no grant")
				require.Equal(t, 2, results[0].SamplesWritten)

				artifact := matrixArtifactText(t, results[0])
				assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

				blocks := parseCapacityBlocks(t, artifact, "pg_settings")
				require.Len(t, blocks, 2, "start and end")

				for i, block := range blocks {
					assert.Equal(t, nonDefaultSettingsColumns, block.columns, "block %d", i)
					assert.Equal(t, "0", block.header["redacted"], "block %d: no setting here holds a password", i)

					rows := map[string][]string{}
					order := make([]string, 0, len(block.rows))

					for _, row := range block.rows {
						rows[row[colSettingName]] = row
						order = append(order, row[colSettingName])
					}

					assert.Equal(t, *names[0], strings.Join(order, ","),
						"block %d: every setting changed from its default, in the statement's order", i)

					for name, want := range map[string][]string{
						"application_name":              {ApplicationName, ""},
						"statement_timeout":             {strconv.FormatInt(StatementTimeout.Milliseconds(), 10), "ms"},
						"default_transaction_read_only": {"on", ""},
					} {
						require.Contains(t, rows, name, "block %d: the agent's own session settings are listed", i)
						assert.Equal(t, want, []string{rows[name][colSettingValue], rows[name][colSettingUnit]},
							"block %d: %s", i, name)
						assert.Equal(t, "client", rows[name][colSettingSource], "block %d: %s", i, name)
					}

					if !role.privileged() {
						assert.NotContains(t, rows, "shared_preload_libraries",
							"block %d: a setting needing pg_read_all_settings is absent, not empty", i)

						continue
					}

					require.Contains(t, rows, "shared_preload_libraries", "block %d", i)
					assert.Equal(t, "pg_stat_statements", rows["shared_preload_libraries"][colSettingValue], "block %d", i)
					assert.Equal(t, "postmaster", rows["shared_preload_libraries"][colSettingContext], "block %d", i)
				}
			})
		}
	}
}

func runMatrixCatalogMapWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   time.Second,
		Target:     target,
		Collectors: []Collector{CatalogMap{}},
	}

	return window.Run(context.Background())
}

// matrixCatalogMap runs a capture and returns its pg_class, pg_namespace and
// pg_database blocks, each checked for its scope and columns.
func matrixCatalogMap(t *testing.T, target Target) (classes, namespaces, databases capacityMatrixBlock) {
	t.Helper()

	results := runMatrixCatalogMapWindow(t, target)
	require.Len(t, results, 1)
	require.NoError(t, results[0].IOErr)

	require.Equal(t, StatusComplete, results[0].Status, "complete for every role: the catalogs need no grant")
	require.Equal(t, 1, results[0].SamplesWritten, "read once")

	artifact := matrixArtifactText(t, results[0])
	assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

	blocks := make([]capacityMatrixBlock, len(catalogBlocks))

	for i, want := range catalogBlocks {
		found := parseCapacityBlocks(t, artifact, want.source)
		require.Len(t, found, 1, "one %s block", want.source)

		blocks[i] = found[0]
		assert.Equal(t, want.scope, blocks[i].header["scope"], want.source)
		assert.Equal(t, want.columns, blocks[i].columns, want.source)
		assert.NotContains(t, blocks[i].header, "error", want.source)
		assert.Equal(t, target.Database, blocks[i].header["db"], want.source)
		assert.Equal(t, "1", blocks[i].header["sample"], want.source)
	}

	return blocks[0], blocks[1], blocks[2]
}

func catalogNamesByOID(block capacityMatrixBlock) map[string]string {
	names := map[string]string{}

	for _, row := range block.rows {
		names[row[0]] = row[1]
	}

	return names
}

func TestMatrixCatalogMap(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				want := matrixQuery(t, target, `SELECT
    (SELECT count(*) FROM pg_catalog.pg_class WHERE relkind IN ('r', 'i', 'm', 'p'))::text,
    (SELECT count(*) FROM pg_catalog.pg_namespace)::text,
    (SELECT string_agg(datname::text, ',' ORDER BY datname COLLATE "C") FROM pg_catalog.pg_database)`)

				classes, namespaces, databases := matrixCatalogMap(t, target)

				assert.Equal(t, *want[0], strconv.Itoa(len(classes.rows)), "every table, index, materialized view and partitioned table")
				assert.Equal(t, *want[1], strconv.Itoa(len(namespaces.rows)), "every schema")

				databaseNames := slices.Sorted(maps.Values(catalogNamesByOID(databases)))
				assert.Equal(t, *want[2], strings.Join(databaseNames, ","), "every database in the cluster")
				assert.Equal(t, "postgres", catalogNamesByOID(databases)[classes.header["dbid"]],
					"the connected database is among them, under the oid the header gives")

				schemas := catalogNamesByOID(namespaces)
				byName := map[string][]string{}

				for _, row := range classes.rows {
					assert.Contains(t, []string{"r", "i", "m", "p"}, row[3], "%s's relkind", row[1])
					assert.Contains(t, schemas, row[2], "%s's schema is in the namespace block", row[1])

					byName[schemas[row[2]]+"."+row[1]] = row
				}

				require.Contains(t, byName, "public.yc_bloat_parted")
				assert.Equal(t, "p", byName["public.yc_bloat_parted"][3], "a partitioned table")
				require.Contains(t, byName, "public.yc_bloat_parted_p1")
				assert.Equal(t, "r", byName["public.yc_bloat_parted_p1"][3], "and its partition")
				assert.Contains(t, byName, "yc_bulk.t001", "a table in a schema of its own")
				assert.Contains(t, byName, "pg_catalog.pg_class_oid_index", "the system catalogs too")
			})
		}
	}
}

func TestMatrixCatalogMapNamesOnlyTheConnectedDatabasesObjects(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			classes, namespaces, databases := matrixCatalogMap(t,
				matrixTargetDB(server, matrixRoles[len(matrixRoles)-1], matrixSecondDB))

			for _, row := range classes.rows {
				assert.NotEqual(t, "yc_bloat_parted", row[1], "postgres' tables are not in %s's pg_class", matrixSecondDB)
			}

			assert.NotContains(t, slices.Collect(maps.Values(catalogNamesByOID(namespaces))), "yc_bulk",
				"nor its schemas in pg_namespace")
			assert.Contains(t, slices.Collect(maps.Values(catalogNamesByOID(databases))), "postgres",
				"while pg_database is the cluster's, from any database")
		})
	}
}

func runMatrixMemoryWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   time.Second,
		Target:     target,
		Collectors: []Collector{Memory{}},
	}

	return window.Run(context.Background())
}

func TestMatrixMemory(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				// Measured: pg_read_all_stats, and so pg_monitor, was granted the view in
				// PostgreSQL 15; before that it was superuser only.
				readable := role.superuser || (role.monitor && server.major >= 15)

				granted := matrixQuery(t, target,
					`SELECT has_table_privilege('pg_catalog.pg_shmem_allocations', 'SELECT')::text`)
				require.Equal(t, strconv.FormatBool(readable), *granted[0], "the server's own answer agrees")

				results := runMatrixMemoryWindow(t, target)
				require.Len(t, results, 1)
				require.NoError(t, results[0].IOErr)

				require.Equal(t, StatusComplete, results[0].Status,
					"complete for every role: a refusal is a written sample")
				require.Equal(t, 2, results[0].SamplesWritten)
				assert.Empty(t, results[0].Err, "and no sample error")

				artifact := matrixArtifactText(t, results[0])
				assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

				blocks := parseCapacityBlocks(t, artifact, "pg_shmem_allocations")
				require.Len(t, blocks, 2, "start and end")

				for i, block := range blocks {
					assert.Equal(t, memoryColumns, block.columns, "block %d", i)
					assert.NotContains(t, block.header, "error", "block %d", i)

					if !readable {
						assert.Equal(t, "permission_denied", block.header["reason"], "block %d", i)
						assert.Empty(t, block.rows, "block %d: no rows", i)

						continue
					}

					assert.NotContains(t, block.header, "reason", "block %d", i)
					require.NotEmpty(t, block.rows, "block %d", i)

					var (
						previous int64
						unnamed  int
						names    = map[string]bool{}
					)

					for n, row := range block.rows {
						allocated, err := strconv.ParseInt(row[colMemoryAllocatedSize], 10, 64)
						require.NoError(t, err, "block %d: %s's allocated_size", i, row[colMemoryName])

						_, err = strconv.ParseInt(row[colMemorySize], 10, 64)
						require.NoError(t, err, "block %d: %s's size", i, row[colMemoryName])

						if n > 0 {
							assert.LessOrEqual(t, allocated, previous, "block %d: largest first", i)
						}

						previous = allocated

						if row[colMemoryName] == "" {
							unnamed++
						}

						names[row[colMemoryName]] = true
					}

					assert.Equal(t, 1, unnamed, "block %d: one unnamed row, the unallocated remainder", i)
					assert.True(t, names["Buffer Blocks"], "block %d: the buffer pool", i)
					assert.True(t, names["<anonymous>"], "block %d", i)
				}
			})
		}
	}
}

func assertMatrixTablespaceSize(t *testing.T, block sampleBlock, name string, readable bool) {
	t.Helper()

	cell := block.cell(t, name, "pg_reported_size_bytes")

	if !readable {
		assert.Equal(t, "", cell, "%s: a size the role may not read is empty, never 0", name)

		return
	}

	size, err := strconv.Atoi(cell)
	require.NoError(t, err, "%s: pg_reported_size_bytes must be a number", name)

	if name == matrixTablespace {
		assert.GreaterOrEqual(t, size, 0, "%s holds nothing yet", name)

		return
	}

	assert.Positive(t, size, "%s: pg_default holds the fixture's databases and pg_global the shared catalogues", name)
}

// matrixHealthWindow is three one-second steps; matrixHealthSamples counts the
// close as well, which is the sample Periodic adds.
const (
	matrixHealthWindow  = 3 * time.Second
	matrixHealthSamples = 4
)

const matrixDatabases = 5

func runMatrixHealthWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   matrixHealthWindow,
		Target:     target,
		Collectors: []Collector{Health{Interval: time.Second}},
	}

	return window.Run(context.Background())
}

func TestMatrixHealth(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				stop := matrixKeepCommitting(t, target)
				results := runMatrixHealthWindow(t, target)
				stop()

				require.Len(t, results, 1)
				require.NoError(t, results[0].IOErr)

				require.Equal(t, StatusComplete, results[0].Status,
					"pg_stat_database masks nothing, so the artifact is complete for every role")
				require.Equal(t, matrixHealthSamples, results[0].SamplesWritten)

				content, err := os.ReadFile(results[0].Artifact.FileName)
				require.NoError(t, err)
				results[0].File.Close()

				artifact := string(content)
				assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

				blocks := parseHealthBlocks(t, artifact)
				require.Len(t, blocks, matrixHealthSamples)

				connected := blocks[0].header["dbid"]
				require.NotEmpty(t, connected, "identify read no OID for the connected database")

				for i, block := range blocks {
					assert.Equal(t, healthColumns, block.columns,
						"block %d: every sample carries an identical column set", i)

					assert.NotContains(t, block.rawHead, "sessions_fatal=unavailable",
						"block %d: sessions_fatal exists on 14-18, so the 42703 path is dead code "+
							"across the supported range", i)

					assert.Equal(t, strconv.Itoa(matrixDatabases), block.header["databases_total"])
					assert.Equal(t, strconv.Itoa(matrixDatabases), block.header["databases_written"])
					assert.Equal(t, "false", block.header["truncated"])

					assert.Equal(t, "", block.cell(t, "0", "datname"),
						"block %d: the shared-objects row accounts for shared relations, not a "+
							"database, and its NULL datname is written empty", i)

					second := matrixDatidOf(t, block, "yc_second")
					assert.NotEqual(t, connected, second,
						"block %d: the capture is connected to postgres and sees yc_second anyway - "+
							"unfiltered, observed rather than argued", i)
				}

				assert.Equal(t, rowKeys(blocks[0]), rowKeys(blocks[len(blocks)-1]),
					"datid is stable across the samples, which is what the server merges on")

				first := matrixCounter(t, blocks[0], connected, "xact_commit")
				last := matrixCounter(t, blocks[len(blocks)-1], connected, "xact_commit")
				assert.Greater(t, last, first,
					"xact_commit for the connected database must climb across the window")

				assertMatrixHealthCapKeepsTheProtectedRows(t, target)
			})
		}
	}
}

func matrixKeepCommitting(t *testing.T, target Target) (stop func()) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())

	conn, err := Connect(ctx, target)
	require.NoError(t, err)

	done := make(chan struct{})

	go func() {
		defer close(done)

		for ctx.Err() == nil {
			var one int
			if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
				return
			}

			time.Sleep(20 * time.Millisecond)
		}
	}()

	return func() {
		cancel()
		<-done

		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}
}

func assertMatrixHealthCapKeepsTheProtectedRows(t *testing.T, target Target) {
	t.Helper()

	target.Database = "yc_second"

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err)

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		assert.NoError(t, conn.Close(closeCtx))
	}()

	var (
		database              string
		dbid                  *string
		hasPgStatCheckpointer bool
		engineVersion         string
	)
	require.NoError(t, conn.QueryRow(ctx, currentDatabaseSQL).
		Scan(&database, &dbid, &hasPgStatCheckpointer, &engineVersion))
	require.Equal(t, "yc_second", database)
	require.NotNil(t, dbid)

	const capped = 2

	var buf strings.Builder
	require.NoError(t, Health{MaxDatabases: capped}.Sample(ctx, conn, &buf, SampleContext{
		At: time.Now(), Index: 1, Database: database, Engine: Facts{DBID: *dbid},
	}))

	blocks := parseHealthBlocks(t, buf.String())
	require.Len(t, blocks, 1)

	assert.Equal(t, strconv.Itoa(capped), blocks[0].header["databases_written"])
	assert.Equal(t, strconv.Itoa(matrixDatabases), blocks[0].header["databases_total"],
		"the real total survives the cap, so a capped block cannot read as complete")
	assert.Equal(t, "true", blocks[0].header["truncated"])

	assert.Equal(t, []string{"0", *dbid}, rowKeys(blocks[0]),
		"the shared row and the connected database survive - yc_second has the highest OID, "+
			"so ordering on datid alone would have dropped the database the header names")
}

func matrixDatidOf(t *testing.T, block sampleBlock, datname string) string {
	t.Helper()

	for datid, row := range block.rows {
		if row[1] == datname {
			return datid
		}
	}

	t.Fatalf("database %s is not in the block", datname)

	return ""
}

func matrixCounter(t *testing.T, block sampleBlock, datid, column string) int64 {
	t.Helper()

	value, err := strconv.ParseInt(block.cell(t, datid, column), 10, 64)
	require.NoError(t, err, "%s must be a number", column)

	return value
}

func rowKeys(b sampleBlock) []string {
	relids := make([]string, 0, len(b.rows))
	for relid := range b.rows {
		relids = append(relids, relid)
	}

	sort.Strings(relids)

	return relids
}

// matrixCapacityWindow at matrixCapacityInterval is one step and the close, so
// the periodic shape is proven against a real server and not only a fake.
const (
	matrixCapacityWindow   = 3 * time.Second
	matrixCapacityInterval = 2 * time.Second
	matrixCapacitySamples  = 3
)

type capacityMatrixBlock struct {
	header  map[string]string
	rawHead string
	columns []string
	rows    [][]string
}

func parseCapacityBlocks(t *testing.T, artifact, source string) []capacityMatrixBlock {
	t.Helper()

	var (
		blocks  []capacityMatrixBlock
		current *capacityMatrixBlock
		capture string
	)

	for _, line := range strings.Split(strings.TrimSuffix(artifact, "\n"), "\n") {
		if strings.HasPrefix(line, "# capture_id=") {
			current, capture = nil, line

			continue
		}

		if strings.HasPrefix(line, "#") {
			current = nil

			head := line
			if capture != "" {
				head = capture + "\n" + line
			}

			capture = ""

			if !strings.Contains(line, "source="+source+" ") {
				continue
			}

			header := map[string]string{}
			for _, token := range strings.Fields(strings.ReplaceAll(head, "# ", " ")) {
				if key, value, found := strings.Cut(token, "="); found {
					header[key] = value
				}
			}

			blocks = append(blocks, capacityMatrixBlock{header: header, rawHead: head})
			current = &blocks[len(blocks)-1]

			continue
		}

		if current == nil {
			continue
		}

		cells := parseCSVRecord(t, line)

		if current.columns == nil {
			current.columns = cells
			continue
		}

		current.rows = append(current.rows, cells)
	}

	return blocks
}

func parseCSVRecord(t *testing.T, line string) []string {
	t.Helper()

	reader := csv.NewReader(strings.NewReader(line))
	reader.FieldsPerRecord = -1

	record, err := reader.Read()
	require.NoError(t, err, "not a CSV record: %s", line)

	return record
}

func (b capacityMatrixBlock) index(t *testing.T, column string) int {
	t.Helper()

	for i, name := range b.columns {
		if name == column {
			return i
		}
	}

	t.Fatalf("column %s is not in the block", column)

	return -1
}

func (b capacityMatrixBlock) only(t *testing.T, column string) string {
	t.Helper()

	require.Len(t, b.rows, 1, "%s is a one-row block", b.header["source"])

	return b.rows[0][b.index(t, column)]
}

func runMatrixCapacityWindow(t *testing.T, target Target, between func()) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   matrixCapacityWindow,
		Target:     target,
		Collectors: []Collector{Capacity{Interval: matrixCapacityInterval}},
	}

	var wg sync.WaitGroup

	if between != nil {
		wg.Add(1)

		go func() {
			defer wg.Done()

			time.Sleep(matrixCapacityWindow / 3)
			between()
		}()
	}

	results := window.Run(context.Background())
	wg.Wait()

	return results
}

func TestMatrixCapacity(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				var between func()
				if role.superuser {
					between = func() { matrixExec(t, target, "CHECKPOINT") }
				}

				results := runMatrixCapacityWindow(t, target, between)

				require.Len(t, results, 1)
				require.NoError(t, results[0].IOErr)

				require.Equal(t, StatusComplete, results[0].Status,
					"a denied read costs its own block, never the artifact")
				require.Equal(t, matrixCapacitySamples, results[0].SamplesWritten,
					"one step and the close, against a real server")

				artifact := matrixArtifactText(t, results[0])
				assert.NotContains(t, artifact, target.Password, "the artifact carries the password")

				checkpoints := assertMatrixCheckpointShape(t, server, artifact)
				assertMatrixCheckpointCounters(t, server, role, checkpoints)

				databases := parseCapacityBlocks(t, artifact, "pg_stat_database")
				require.Len(t, databases, matrixCapacitySamples, "the connected database is read on every sample")

				assertMatrixDatabaseBlocks(t, target, databases)

				assert.NotContains(t, artifact, "pg_stat_activity",
					"connections are counted by the server from pg_sessions.txt")

				wal := parseCapacityBlocks(t, artifact, "pg_ls_waldir")
				require.Len(t, wal, matrixCapacitySamples)

				for _, block := range wal {
					assertMatrixWAL(t, role, block)
				}

				if role.superuser {
					assertMatrixEachViewKeepsItsResetClock(t, server, target)
				}
			})
		}
	}
}

// assertMatrixCheckpointShape returns each checkpoint view's blocks, one per sample.
func assertMatrixCheckpointShape(t *testing.T, server matrixServer, artifact string) map[string][]capacityMatrixBlock {
	t.Helper()

	blocks := map[string][]capacityMatrixBlock{}

	for _, want := range checkpointBlocks(server.major >= 17) {
		blocks[want.source] = parseCapacityBlocks(t, artifact, want.source)
		require.Len(t, blocks[want.source], matrixCapacitySamples, "%s is read on every sample", want.source)

		for i, block := range blocks[want.source] {
			assert.NotContains(t, block.rawHead, "error=",
				"%s block %d: reading the checkpoint counters needs no grant", want.source, i)
			assert.Equal(t, "4", block.header["v"], "%s block %d", want.source, i)
			assert.Equal(t, want.columns, block.columns,
				"%s block %d: the view's own column names, on the server that has the view", want.source, i)

			for _, column := range want.columns {
				assert.NotEmpty(t, block.only(t, column),
					"%s block %d: %s is a reading, buffers_backend included, which on 17 and above "+
						"comes from pg_stat_io and every role may read", want.source, i, column)
			}
		}
	}

	if server.major < 17 {
		assert.Empty(t, parseCapacityBlocks(t, artifact, "pg_stat_checkpointer"), "no such view before 17")
		assert.Empty(t, parseCapacityBlocks(t, artifact, "pg_stat_io"), "and one view holds every counter")
	}

	return blocks
}

func assertMatrixCheckpointCounters(t *testing.T, server matrixServer, role matrixRole,
	blocks map[string][]capacityMatrixBlock,
) {
	t.Helper()

	requested, requestedColumn := blocks["pg_stat_bgwriter"], "checkpoints_req"
	backend := blocks["pg_stat_bgwriter"]

	if server.major >= 17 {
		requested, requestedColumn = blocks["pg_stat_checkpointer"], "num_requested"
		backend = blocks["pg_stat_io"]
	}

	firstBackend := matrixCheckpointCounter(t, backend[0], "buffers_backend")
	lastBackend := matrixCheckpointCounter(t, backend[len(backend)-1], "buffers_backend")
	assert.GreaterOrEqual(t, lastBackend, firstBackend, "buffers_backend is a cumulative counter")

	first := matrixCheckpointCounter(t, requested[0], requestedColumn)
	last := matrixCheckpointCounter(t, requested[len(requested)-1], requestedColumn)

	if role.superuser {
		assert.Greater(t, last, first,
			"the run issued a CHECKPOINT between the endpoints, so the requested count climbs")

		return
	}

	assert.GreaterOrEqual(t, last, first,
		"an unprivileged role cannot force a checkpoint, so only the direction is assertable")
}

func assertMatrixDatabaseBlocks(t *testing.T, target Target, blocks []capacityMatrixBlock) {
	t.Helper()

	for i, block := range blocks {
		assert.NotContains(t, block.rawHead, "error=", "block %d: reading pg_stat_database needs no grant", i)
		assert.Equal(t, "database", block.header["scope"], "block %d: one database's row", i)
		assert.Equal(t, target.Database, block.header["db"], "block %d: the connected one", i)
		assert.Equal(t, databaseColumns, block.columns, "block %d", i)

		for _, column := range databaseColumns {
			matrixCheckpointCounter(t, block, column)
		}
	}

	first := matrixCheckpointCounter(t, blocks[0], "xact_commit")
	last := matrixCheckpointCounter(t, blocks[len(blocks)-1], "xact_commit")
	assert.GreaterOrEqual(t, last, first, "xact_commit is a cumulative counter")
}

func matrixCheckpointCounter(t *testing.T, block capacityMatrixBlock, column string) int64 {
	t.Helper()

	value, err := strconv.ParseInt(block.only(t, column), 10, 64)
	require.NoError(t, err, "%s must be a number", column)

	return value
}

func assertMatrixWAL(t *testing.T, role matrixRole, block capacityMatrixBlock) {
	t.Helper()

	assert.Equal(t, walColumns, block.columns,
		"the column header is written whether or not the read succeeded")

	if role.privileged() {
		assert.NotContains(t, block.rawHead, "error=",
			"pg_ls_waldir() is granted to pg_monitor, so the recommended role reads it")
		assert.NotContains(t, block.rawHead, "reason=")

		value, err := strconv.ParseInt(block.only(t, "wal_bytes"), 10, 64)
		require.NoError(t, err, "wal_bytes must be a number")
		assert.Positive(t, value, "a running server always has WAL")

		return
	}

	assert.Contains(t, block.rawHead, "reason=permission_denied",
		"a role holding only LOGIN is denied, which the privilege check says before the call")
	assert.NotContains(t, block.rawHead, "error=", "the call is not made, so nothing fails")
	assert.Empty(t, block.rows,
		"the column header with no row: captured nothing, and the header says why")
}

// The agent's own reads that a role can be refused. Each refusal would be an ERROR and
// its STATEMENT in the server's log on every sample, so each is asked first and skipped.
func TestMatrixRefusedReadsLeaveNoErrorInTheServerLog(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		for _, role := range matrixRoles {
			if role.superuser {
				continue
			}

			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				superuser := matrixTarget(server, matrixSuperuser(t))

				logfile := matrixQuery(t, superuser, `SELECT pg_current_logfile('stderr')`)[0]
				require.NotNil(t, logfile, "the matrix servers write a stderr log")

				from := matrixLogSize(t, *logfile)

				target := matrixTarget(server, role)

				ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
				defer cancel()

				conn, err := Connect(ctx, target)
				require.NoError(t, err)

				defer func() {
					closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
					defer closeCancel()

					_ = conn.Close(closeCtx)
				}()

				// As a run starts its samples: the capability flags pick each statement's variant.
				sc := (&Window{Target: target}).identify(ctx, conn)
				sc.At, sc.Index, sc.Total = time.Now(), 1, 2

				require.NoError(t, Memory{}.Sample(ctx, conn, io.Discard, sc))
				require.NoError(t, Capacity{}.Sample(ctx, conn, io.Discard, sc))
				require.NoError(t, NewDeadlocks().Sample(ctx, conn, io.Discard, sc))

				m := Collect(ctx, conn, target, time.Now())
				assert.Empty(t, m.CurrentLogfileError, "no call was refused")

				sampler := NewSampler(target, SamplerOptions{Interval: time.Minute, Runner: "matrix-runner"})
				_, err = sampler.Sample(ctx, time.Now(), 0, io.Discard, nil)
				sampler.Monitor.Close()
				require.NoError(t, err)

				// The method's control: a refusal of this role's own reaches this file.
				var password *string
				require.Error(t, conn.QueryRow(ctx, `SELECT rolpassword FROM pg_catalog.pg_authid LIMIT 1`).Scan(&password))

				marker := fmt.Sprintf("yc-360 refusal check %d", time.Now().UnixNano())
				matrixDDL(t, server, "postgres",
					fmt.Sprintf("DO $$ BEGIN RAISE WARNING '%s'; END $$", marker))

				var errorLines []string

				for line := range strings.SplitSeq(matrixLogUntil(t, *logfile, from, marker), "\n") {
					if strings.Contains(line, "ERROR:") {
						errorLines = append(errorLines, line)
					}
				}

				require.Len(t, errorLines, 1,
					"the control's refusal and nothing else, on pg%d as %s", server.major, role.user)
				assert.Contains(t, errorLines[0], "permission denied for table pg_authid")
			})
		}
	}
}

func matrixLogSize(t *testing.T, path string) int64 {
	t.Helper()

	info, err := os.Stat(path)
	require.NoError(t, err)

	return info.Size()
}

// matrixLogUntil returns what the server logged from offset on, once marker is in it: the
// logging collector writes behind the session that logged.
func matrixLogUntil(t *testing.T, path string, offset int64, marker string) string {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		require.GreaterOrEqual(t, int64(len(content)), offset, "the log rotated or shrank under the test")

		written := string(content[offset:])
		if strings.Contains(written, marker) {
			return written
		}

		if time.Now().After(deadline) {
			t.Fatalf("the marker never reached %s", path)
		}

		time.Sleep(200 * time.Millisecond)
	}
}

func assertMatrixEachViewKeepsItsResetClock(t *testing.T, server matrixServer, target Target) {
	t.Helper()

	results := runMatrixCapacityWindow(t, target, func() {
		matrixExec(t, target, "SELECT pg_stat_reset_shared('bgwriter')")
	})

	require.Len(t, results, 1)
	require.NoError(t, results[0].IOErr)

	artifact := matrixArtifactText(t, results[0])

	// The reset fires between the opening sample and the first step, so the
	// endpoints straddle it whatever the cadence.
	clock := func(source string) (first, last string) {
		t.Helper()

		blocks := parseCapacityBlocks(t, artifact, source)
		require.Len(t, blocks, matrixCapacitySamples, source)

		return blocks[0].only(t, "stats_reset"), blocks[len(blocks)-1].only(t, "stats_reset")
	}

	first, last := clock("pg_stat_bgwriter")
	assert.NotEqual(t, first, last, "resetting bgwriter must move bgwriter's own clock")

	if server.major < 17 {
		return
	}

	for _, source := range []string{"pg_stat_checkpointer", "pg_stat_io"} {
		first, last := clock(source)
		assert.Equal(t, first, last,
			"%s: and leave the other views' clocks where they were - three views, three clocks, "+
				"which is why one column would leave the others' counters with an undetectable reset", source)
	}
}

func matrixExec(t *testing.T, target Target, sql string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	if !assert.NoError(t, err) {
		return
	}

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	rows, err := conn.Query(ctx, sql)
	if !assert.NoError(t, err, "%s", sql) {
		return
	}

	rows.Close()
	assert.NoError(t, rows.Err(), "%s", sql)
}

func matrixArtifactText(t *testing.T, result ArtifactResult) string {
	t.Helper()

	content, err := os.ReadFile(result.Artifact.FileName)
	require.NoError(t, err)
	result.File.Close()

	return string(content)
}

const matrixReplicationWindow = 2 * time.Second

const matrixWALSenderName = "yc-360-matrix-walsender"

const (
	matrixPlainSlot    = "yc_matrix_plain"
	matrixReservedSlot = "yc_matrix_reserved"
)

var matrixOptionalColumns = map[int]string{
	14: "",
	15: "",
	16: "conflicting",
	17: "conflicting,failover,inactive_since,invalidation_reason,synced",
	18: "conflicting,failover,inactive_since,invalidation_reason,synced,two_phase_at",
	19: "conflicting,failover,inactive_since,invalidation_reason,slotsync_skip_reason,synced,two_phase_at",
}

func matrixSuperuser(t *testing.T) matrixRole {
	t.Helper()

	for _, role := range matrixRoles {
		if role.superuser {
			return role
		}
	}

	t.Fatal("the matrix has no superuser role, and creating a WAL sender needs REPLICATION")

	return matrixRole{}
}

func matrixMonitor(t *testing.T) matrixRole {
	t.Helper()

	for _, role := range matrixRoles {
		if role.monitor {
			return role
		}
	}

	t.Fatal("the matrix has no pg_monitor role")

	return matrixRole{}
}

func matrixRestricted(t *testing.T) matrixRole {
	t.Helper()

	for _, role := range matrixRoles {
		if !role.privileged() {
			return role
		}
	}

	t.Fatal("the matrix has no floor role")

	return matrixRole{}
}

func matrixStartWALSender(t *testing.T, server matrixServer) (stop func()) {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))

	config, err := pgconn.ParseConfig(fmt.Sprintf(
		"host=%s port=%d user=%s password=%s database=%s sslmode=%s",
		target.Host, target.Port, target.Username, target.Password,
		target.Database, target.TLS.SSLMode()))
	require.NoError(t, err)

	config.RuntimeParams["replication"] = "database"
	config.RuntimeParams["application_name"] = matrixWALSenderName

	ctx, cancel := context.WithCancel(context.Background())

	conn, err := pgconn.ConnectConfig(ctx, config)
	if err != nil {
		cancel()
		t.Fatalf("open a replication connection to %s: %v", target, err)
	}

	identified, err := conn.Exec(ctx, "IDENTIFY_SYSTEM").ReadAll()
	require.NoError(t, err)
	require.NotEmpty(t, identified)
	require.NotEmpty(t, identified[0].Rows)

	lsn := string(identified[0].Rows[0][2])

	streaming := make(chan struct{})

	go func() {
		defer close(streaming)

		_, _ = conn.Exec(ctx, "START_REPLICATION "+lsn+" TIMELINE 1").ReadAll()
	}()

	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true

		cancel()
		<-streaming

		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}

	require.Eventually(t, func() bool {
		return matrixWALSenderState(t, target) == "streaming"
	}, ModuleDeadline, 100*time.Millisecond,
		"the WAL sender never reached streaming, so the masking assertions would prove nothing")

	return stop
}

const matrixWALSenderStateSQL = `SELECT state FROM pg_catalog.pg_stat_replication
WHERE application_name = $1`

func matrixWALSenderState(t *testing.T, target Target) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), StatementTimeout)
	defer cancel()

	conn, err := Connect(ctx, target)
	if !assert.NoError(t, err) {
		return ""
	}

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	var state *string
	if err := conn.QueryRow(ctx, matrixWALSenderStateSQL, matrixWALSenderName).Scan(&state); err != nil {
		return ""
	}

	if state == nil {
		return ""
	}

	return *state
}

func matrixCreateSlot(t *testing.T, server matrixServer, name string, reserve bool) (drop func()) {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))

	matrixExec(t, target, fmt.Sprintf(
		"SELECT pg_create_physical_replication_slot(%s, %t)", quoteLiteral(name), reserve))

	return func() {
		matrixExec(t, target, fmt.Sprintf(
			"SELECT pg_drop_replication_slot(%s)", quoteLiteral(name)))
	}
}

func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func runMatrixReplicationWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   matrixReplicationWindow,
		Target:     target,
		Collectors: []Collector{Replication{Interval: time.Second}},
	}

	return window.Run(context.Background())
}

func (b capacityMatrixBlock) rowWhere(t *testing.T, column, value string) []string {
	t.Helper()

	at := b.index(t, column)

	for _, row := range b.rows {
		if row[at] == value {
			return row
		}
	}

	t.Fatalf("%s: no row with %s=%s", b.header["source"], column, value)

	return nil
}

func (b capacityMatrixBlock) cell(t *testing.T, row []string, column string) string {
	t.Helper()

	return row[b.index(t, column)]
}

func TestMatrixReplication(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			defer matrixCreateSlot(t, server, matrixPlainSlot, false)()
			defer matrixCreateSlot(t, server, matrixReservedSlot, true)()
			defer matrixStartWALSender(t, server)()

			assertMatrixViewColumns(t, server)

			for _, role := range matrixRoles {
				t.Run(role.user, func(t *testing.T) {
					target := matrixTarget(server, role)

					results := runMatrixReplicationWindow(t, target)
					require.Len(t, results, 1)
					require.NoError(t, results[0].IOErr)

					require.Equal(t, StatusComplete, results[0].Status,
						"neither view needs a grant: pg_replication_slots is open to a role "+
							"holding only LOGIN, and pg_stat_replication masks columns rather "+
							"than refusing the statement")
					require.Equal(t, 3, results[0].SamplesWritten,
						"one step and the close, against a real server")

					artifact := matrixArtifactText(t, results[0])
					assert.NotContains(t, artifact, target.Password,
						"the artifact carries the password")

					senders := parseCapacityBlocks(t, artifact, "pg_stat_replication")
					require.Len(t, senders, 3, "one senders block on every sample")

					slots := parseCapacityBlocks(t, artifact, "pg_replication_slots")
					require.Len(t, slots, 3)

					assertMatrixSenderColumns(t, senders[0])
					assertMatrixMasking(t, senders[0], role)

					assertMatrixOptionalColumns(t, slots[0], server)
					assertMatrixSlotsRoundTrip(t, slots[0])
				})
			}
		})
	}
}

var matrixSenderViewColumns = []string{
	"pid", "usesysid", "usename", "application_name", "client_addr",
	"client_hostname", "client_port", "backend_start", "backend_xmin", "state",
	"sent_lsn", "write_lsn", "flush_lsn", "replay_lsn",
	"write_lag", "flush_lag", "replay_lag",
	"sync_priority", "sync_state", "reply_time",
}

func matrixSlotViewColumns(server matrixServer) []string {
	optional := matrixOptionalColumns[server.major]
	if optional == "" {
		return stableSlotColumns
	}

	return append(slices.Clone(stableSlotColumns), strings.Split(optional, ",")...)
}

const matrixViewColumnsSQL = `SELECT attname::text FROM pg_catalog.pg_attribute
WHERE attrelid = to_regclass($1) AND attnum > 0 AND NOT attisdropped`

func matrixViewColumns(t *testing.T, target Target, view string) []string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err)

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	rows, err := conn.Query(ctx, matrixViewColumnsSQL, view)
	require.NoError(t, err)

	defer rows.Close()

	var columns []string

	for rows.Next() {
		var name string

		require.NoError(t, rows.Scan(&name))

		columns = append(columns, name)
	}

	require.NoError(t, rows.Err())

	return columns
}

func assertMatrixViewColumns(t *testing.T, server matrixServer) {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))

	assert.ElementsMatch(t, matrixSenderViewColumns,
		matrixViewColumns(t, target, "pg_catalog.pg_stat_replication"),
		"pg_stat_replication is no longer column-identical across the supported range, so the "+
			"collector needs Capacity's treatment: one capability flag, two statements")

	assert.ElementsMatch(t, matrixSlotViewColumns(server),
		matrixViewColumns(t, target, "pg_catalog.pg_replication_slots"),
		"pg_replication_slots gained or lost a column: a new one needs an optionalSlotColumns "+
			"entry, which is what keeps one statement covering every version")
}

func assertMatrixSenderColumns(t *testing.T, block capacityMatrixBlock) {
	t.Helper()

	assert.NotContains(t, block.rawHead, "error=",
		"the statement ran, which is what says every column it names exists on this version")
	assert.Equal(t, replicationColumns, block.columns)

	assert.Contains(t, block.rawHead, "source=pg_stat_replication ")
	assert.Contains(t, block.rawHead, "scope=cluster ")
}

func assertMatrixMasking(t *testing.T, block capacityMatrixBlock, role matrixRole) {
	t.Helper()

	row := block.rowWhere(t, "application_name", matrixWALSenderName)

	assert.NotEmpty(t, block.cell(t, row, "pid"))
	assert.NotEmpty(t, block.cell(t, row, "usesysid"))
	assert.NotEmpty(t, block.cell(t, row, "usename"))

	if role.privileged() {
		assert.Equal(t, "streaming", block.cell(t, row, "state"))
		assert.NotEmpty(t, block.cell(t, row, "sent_lsn"))
		assert.NotEmpty(t, block.cell(t, row, "client_addr"))
		assert.NotEmpty(t, block.cell(t, row, "backend_start"))
		assert.Equal(t, "async", block.cell(t, row, "sync_state"))

		return
	}

	for _, column := range replicationColumns[4:] {
		assert.Empty(t, block.cell(t, row, column),
			"%s is masked for a role without pg_monitor", column)
	}

	assert.Len(t, replicationColumns[4:], 16,
		"and there are sixteen of them, which is the measurement this assertion encodes")
}

func assertMatrixOptionalColumns(t *testing.T, block capacityMatrixBlock, server matrixServer) {
	t.Helper()

	assert.NotContains(t, block.rawHead, "error=",
		"pg_replication_slots needs no grant, and the to_jsonb extraction of a column the "+
			"server does not have yields NULL rather than raising")
	assert.Equal(t, slotColumns, block.columns,
		"the same columns on every version, which is the whole point of the union")

	want, known := matrixOptionalColumns[server.major]
	require.True(t, known, "pg%d has no expected optional set recorded", server.major)

	if want == "" {
		assert.NotContains(t, block.rawHead, "optional_columns",
			"absent rather than empty: string_agg over no matching rows is NULL, and a NULL "+
				"header value is never written")

		return
	}

	assert.Contains(t, block.rawHead, "optional_columns="+want+" ",
		"exactly the columns this version has that the capture reads; a column the view gains "+
			"is caught by assertMatrixViewColumns")
}

func assertMatrixSlotsRoundTrip(t *testing.T, block capacityMatrixBlock) {
	t.Helper()

	plain := block.rowWhere(t, "slot_name", matrixPlainSlot)

	assert.Equal(t, "physical", block.cell(t, plain, "slot_type"))
	assert.Empty(t, block.cell(t, plain, "restart_lsn"),
		"a slot that never reserved WAL has no restart_lsn")
	assert.Empty(t, block.cell(t, plain, "wal_status"),
		"and a NULL wal_status beside it, which is the empty-versus-zero rule one level up: "+
			"this is not a lost slot, it is a slot that has reserved nothing")
	assert.Empty(t, block.cell(t, plain, "plugin"),
		"NULL for a physical slot by definition, never an empty plugin name")
	assert.Empty(t, block.cell(t, plain, "retained_bytes"),
		"with no restart_lsn there is nothing to measure, which is not zero")

	reserved := block.rowWhere(t, "slot_name", matrixReservedSlot)

	assert.Equal(t, "reserved", block.cell(t, reserved, "wal_status"))
	assert.NotEmpty(t, block.cell(t, reserved, "restart_lsn"),
		"immediately_reserve is what puts a value in both columns")

	retained, err := strconv.ParseInt(block.cell(t, reserved, "retained_bytes"), 10, 64)
	require.NoError(t, err, "retained_bytes is a whole number of bytes")
	assert.GreaterOrEqual(t, retained, int64(0),
		"on a primary the current WAL position is never behind a slot's restart_lsn")

	for _, row := range [][]string{plain, reserved} {
		assert.Empty(t, block.cell(t, row, "safe_wal_size"),
			"max_slot_wal_keep_size is at its -1 default on every matrix container, and it is a "+
				"cluster GUC rather than a per-slot property - so this column is empty for "+
				"every slot, never mixed")
	}
}

const matrixSessionsWindow = 2 * time.Second

const matrixChainAppName = "yc-360-matrix-chain"

const (
	matrixChainRowSQL    = "SELECT id FROM yc_bloat_orders ORDER BY id LIMIT 1 FOR UPDATE"
	matrixAdvisoryFirst  = 1
	matrixAdvisorySecond = 2
)

func TestMatrixSessions(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			assertMatrixSessionViewColumns(t, server)

			chain := matrixHoldBlockingChain(t, server)
			defer chain.release()

			sessions := map[string]capacityMatrixBlock{}
			locks := map[string]capacityMatrixBlock{}

			for _, role := range matrixRoles {
				t.Run(role.user, func(t *testing.T) {
					target := matrixTarget(server, role)

					results := runMatrixSessionsWindow(t, target)
					require.Len(t, results, 1)
					require.NoError(t, results[0].IOErr)

					require.Equal(t, StatusComplete, results[0].Status,
						"neither view needs a grant: pg_locks is open to a role holding only "+
							"LOGIN, and pg_stat_activity masks columns rather than refusing "+
							"the statement or dropping the row")
					require.Equal(t, 3, results[0].SamplesWritten,
						"one step and the close, against a real server")

					artifact := matrixArtifactText(t, results[0])
					assert.NotContains(t, artifact, target.Password,
						"the artifact carries the password")

					activityBlocks := parseCapacityBlocks(t, artifact, "pg_stat_activity")
					require.Len(t, activityBlocks, 3, "one activity block on every sample")

					lockBlocks := parseCapacityBlocks(t, artifact, "pg_locks")
					require.Len(t, lockBlocks, 3, "and one locks block beside it")

					for _, block := range append(activityBlocks, lockBlocks...) {
						assert.NotContains(t, block.rawHead, "error=",
							"%s: the statement ran, which is what says every column it names "+
								"exists on this version", block.header["source"])
					}

					assert.Equal(t, sessionColumns, activityBlocks[0].columns)
					assert.Equal(t, lockColumns, lockBlocks[0].columns)

					assertMatrixSessionsCapturesItsOwnBackend(t, role, activityBlocks[0])

					sessions[role.user] = activityBlocks[0]
					locks[role.user] = lockBlocks[0]
				})
			}

			t.Run("the chain round-trips", func(t *testing.T) {
				assertMatrixChainRoundTrips(t, sessions, locks, chain)
			})

			t.Run("every cast column carries a live value", func(t *testing.T) {
				assertMatrixSessionsCastsScanLiveValues(t, sessions, locks)
			})

			t.Run("the privilege floor", func(t *testing.T) {
				assertMatrixSessionsMasking(t, sessions, chain)
				assertMatrixLocksNeedNoGrant(t, locks, chain)
			})

			t.Run("a timed-out statement costs the statement", func(t *testing.T) {
				assertMatrixSessionsTimeoutSparesTheConnection(t, server)
			})
		})
	}
}

func runMatrixSessionsWindow(t *testing.T, target Target) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   matrixSessionsWindow,
		Target:     target,
		Collectors: []Collector{Sessions{Interval: time.Second}},
	}

	return window.Run(context.Background())
}

func assertMatrixSessionViewColumns(t *testing.T, server matrixServer) {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))

	assert.ElementsMatch(t, sessionColumns,
		matrixViewColumns(t, target, "pg_catalog.pg_stat_activity"),
		"pg_stat_activity is no longer column-identical across the supported range, or the "+
			"collector stopped taking every column of it")

	assert.ElementsMatch(t, lockColumns,
		matrixViewColumns(t, target, "pg_catalog.pg_locks"),
		"pg_locks is no longer column-identical across the supported range, or the collector "+
			"stopped taking every column of it")
}

type matrixChain struct {
	blockerPID string
	waiterPID  string

	release func()
}

func matrixHoldBlockingChain(t *testing.T, server matrixServer) matrixChain {
	t.Helper()

	blocker := matrixWritableConn(t, server)
	waiter := matrixWritableConn(t, server)

	matrixChainExec(t, blocker, "BEGIN")
	matrixChainExec(t, blocker, matrixChainRowSQL)
	matrixChainExec(t, blocker, fmt.Sprintf("SELECT pg_advisory_lock(%d), pg_advisory_lock(%d)",
		matrixAdvisoryFirst, matrixAdvisorySecond))

	blocked := make(chan struct{})

	go func() {
		defer close(blocked)

		_, _ = waiter.Exec(context.Background(), "BEGIN; "+matrixChainRowSQL).ReadAll()
	}()

	target := matrixTarget(server, matrixSuperuser(t))

	blockerPID := strconv.FormatUint(uint64(blocker.PID()), 10)
	waiterPID := strconv.FormatUint(uint64(waiter.PID()), 10)

	require.Eventually(t, func() bool {
		return matrixUngrantedLocks(t, target, waiterPID) > 0
	}, ModuleDeadline, 100*time.Millisecond,
		"the waiter never blocked, so every assertion below would prove nothing")

	release := func() {
		ctx, cancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer cancel()

		_, _ = blocker.Exec(ctx, "ROLLBACK").ReadAll()
		<-blocked
		_, _ = waiter.Exec(ctx, "ROLLBACK").ReadAll()

		_ = blocker.Close(ctx)
		_ = waiter.Close(ctx)
	}

	return matrixChain{blockerPID: blockerPID, waiterPID: waiterPID, release: release}
}

func matrixWritableConn(t *testing.T, server matrixServer) *pgconn.PgConn {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))

	config, err := pgconn.ParseConfig(fmt.Sprintf(
		"host=%s port=%d user=%s password=%s database=%s sslmode=%s",
		target.Host, target.Port, target.Username, target.Password,
		target.Database, target.TLS.SSLMode()))
	require.NoError(t, err)

	config.RuntimeParams["application_name"] = matrixChainAppName

	ctx, cancel := context.WithTimeout(context.Background(), ConnectTimeout)
	defer cancel()

	conn, err := pgconn.ConnectConfig(ctx, config)
	require.NoError(t, err, "open a writable connection to %s", target)

	return conn
}

func matrixChainExec(t *testing.T, conn *pgconn.PgConn, sql string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	_, err := conn.Exec(ctx, sql).ReadAll()
	require.NoError(t, err, "%s", sql)
}

func matrixUngrantedLocks(t *testing.T, target Target, pid string) int {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err)

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	var count int
	require.NoError(t, conn.QueryRow(ctx,
		"SELECT count(*)::int FROM pg_catalog.pg_locks WHERE pid = $1::int AND NOT granted",
		pid).Scan(&count))

	return count
}

func assertMatrixSessionsCapturesItsOwnBackend(t *testing.T, role matrixRole, block capacityMatrixBlock) {
	t.Helper()

	row := block.rowWhere(t, "application_name", ApplicationName)

	assert.NotEmpty(t, block.cell(t, row, "pid"),
		"the statement has no WHERE clause, so the capture's own backend is in the block like "+
			"any other - and application_name survives masking, which is what makes this "+
			"comparison work at every privilege level")
	assert.Equal(t, "client backend", block.cell(t, row, "backend_type"),
		"every role sees its own backend's type")

	if !role.privileged() {
		return
	}

	types := map[string]bool{}
	for _, other := range block.rows {
		types[block.cell(t, other, "backend_type")] = true
	}

	assert.True(t, types["checkpointer"],
		"a privileged role sees the server's own processes typed, which is what lets the "+
			"server count only client backends as connections")
	assert.False(t, types[""], "and no backend's type is masked")
}

func assertMatrixChainRoundTrips(t *testing.T, sessions, locks map[string]capacityMatrixBlock,
	chain matrixChain,
) {
	t.Helper()

	block, ok := locks["yc_monitor"]
	require.True(t, ok, "the monitor role's capture is missing")

	var waiting, holding []string

	for _, row := range block.rows {
		if block.cell(t, row, "locktype") != "transactionid" {
			continue
		}

		switch block.cell(t, row, "pid") {
		case chain.waiterPID:
			if block.cell(t, row, "granted") == "false" {
				waiting = row
			}

		case chain.blockerPID:
			if block.cell(t, row, "granted") == "true" {
				holding = row
			}
		}
	}

	require.NotNil(t, waiting, "no ungranted transactionid row for the blocked backend")
	require.NotNil(t, holding, "no granted transactionid row for the blocking backend")

	assert.Equal(t, block.cell(t, holding, "transactionid"),
		block.cell(t, waiting, "transactionid"),
		"the first hop: the ungranted row and the granted row for the same transaction id "+
			"name the blocker, with one equi-join and no pg_blocking_pids()")

	assert.NotEmpty(t, block.cell(t, waiting, "waitstart"),
		"and the wait's clock is on the ungranted row, so one sample carries its duration")
	assert.Empty(t, block.cell(t, holding, "waitstart"),
		"where a granted row has none")

	activity, ok := sessions["yc_monitor"]
	require.True(t, ok)

	blocked := activity.rowWhere(t, "pid", chain.waiterPID)
	assert.Equal(t, "Lock", activity.cell(t, blocked, "wait_event_type"),
		"and the other block agrees about the same backend, which is the cross-block join the "+
			"server performs within one sample")
}

func assertMatrixSessionsCastsScanLiveValues(t *testing.T, sessions, locks map[string]capacityMatrixBlock) {
	t.Helper()

	populated := func(block capacityMatrixBlock, column string) bool {
		at := block.index(t, column)

		for _, row := range block.rows {
			if at < len(row) && row[at] != "" {
				return true
			}
		}

		return false
	}

	activity, ok := sessions["yc_monitor"]
	require.True(t, ok)

	for _, column := range []string{
		"datid", "usesysid", "backend_xid", "backend_xmin", "client_addr", "client_port",
		"query_id",
	} {
		assert.True(t, populated(activity, column),
			"%s was NULL on every row, so this run proves nothing about its cast", column)
	}

	block, ok := locks["yc_monitor"]
	require.True(t, ok)

	for _, column := range []string{
		"database", "relation", "page", "tuple", "transactionid",
		"classid", "objid", "objsubid", "waitstart",
	} {
		assert.True(t, populated(block, column),
			"%s was NULL on every row, so this run proves nothing about its cast", column)
	}

	assertMatrixAdvisoryLocksAreTotallyOrdered(t, block)
}

func assertMatrixAdvisoryLocksAreTotallyOrdered(t *testing.T, block capacityMatrixBlock) {
	t.Helper()

	var advisory [][]string

	for _, row := range block.rows {
		if block.cell(t, row, "locktype") == "advisory" {
			advisory = append(advisory, row)
		}
	}

	require.Len(t, advisory, 2, "the fixture's two advisory locks")

	for _, column := range []string{"pid", "locktype", "relation", "page", "tuple", "mode"} {
		assert.Equal(t, block.cell(t, advisory[0], column), block.cell(t, advisory[1], column),
			"%s: the two rows tie on the first draft's sort key, which is why the ordering "+
				"carries the full lock identity - a nondeterministic cap boundary is exactly "+
				"what the ordering rule exists to prevent", column)
	}

	assert.Equal(t, strconv.Itoa(matrixAdvisoryFirst), block.cell(t, advisory[0], "objid"))
	assert.Equal(t, strconv.Itoa(matrixAdvisorySecond), block.cell(t, advisory[1], "objid"),
		"and objid is what separates them, in the order the statement asked for")
}

func assertMatrixSessionsMasking(t *testing.T, sessions map[string]capacityMatrixBlock,
	chain matrixChain,
) {
	t.Helper()

	monitor, ok := sessions["yc_monitor"]
	require.True(t, ok)

	restricted, ok := sessions["yc_restricted"]
	require.True(t, ok)

	for _, pid := range []string{chain.blockerPID, chain.waiterPID} {
		monitorRow := monitor.rowWhere(t, "pid", pid)
		restrictedRow := restricted.rowWhere(t, "pid", pid)

		for _, column := range []string{
			"pid", "datid", "datname", "usesysid", "usename", "application_name",
		} {
			assert.NotEmpty(t, restricted.cell(t, restrictedRow, column),
				"%s is the measured identity floor: a least-privilege capture still says "+
					"which database, which role and which application", column)
			assert.Equal(t, monitor.cell(t, monitorRow, column),
				restricted.cell(t, restrictedRow, column),
				"%s reads the same at both privilege levels", column)
		}

		for _, column := range []string{
			"backend_type", "state", "wait_event_type", "backend_start", "xact_start",
			"query_start", "state_change", "query_id", "client_addr", "client_port",
		} {
			assert.NotEmpty(t, monitor.cell(t, monitorRow, column),
				"%s: the monitor role reads it, which is what makes the emptiness below a "+
					"privilege result rather than an absent value", column)
			assert.Empty(t, restricted.cell(t, restrictedRow, column),
				"%s is masked without pg_read_all_stats", column)
		}

		query := restricted.cell(t, restrictedRow, "query")
		assert.NotEmpty(t, query,
			"query masks to a sentence rather than to NULL - the one column in the feature "+
				"where an empty cell is not what a denial looks like")
		assert.NotEqual(t, monitor.cell(t, monitorRow, "query"), query,
			"and it is not the statement the monitor role reads")
		t.Logf("masked query renders as %q", query)
	}

	blockerAsMonitor := monitor.rowWhere(t, "pid", chain.blockerPID)
	blockerAsRestricted := restricted.rowWhere(t, "pid", chain.blockerPID)

	assert.NotEmpty(t, restricted.cell(t, blockerAsRestricted, "backend_xid"))
	assert.Equal(t, monitor.cell(t, blockerAsMonitor, "backend_xid"),
		restricted.cell(t, blockerAsRestricted, "backend_xid"),
		"which is what lets a least-privilege capture still name the session holding the "+
			"transaction a chain is queued behind")

	assert.Empty(t, restricted.cell(t, restricted.rowWhere(t, "pid", chain.waiterPID), "backend_xid"))
	assert.Empty(t, monitor.cell(t, monitor.rowWhere(t, "pid", chain.waiterPID), "backend_xid"),
		"and the waiter has none to lose")
}

func assertMatrixLocksNeedNoGrant(t *testing.T, locks map[string]capacityMatrixBlock,
	chain matrixChain,
) {
	t.Helper()

	monitor, ok := locks["yc_monitor"]
	require.True(t, ok)

	restricted, ok := locks["yc_restricted"]
	require.True(t, ok)

	fixture := func(block capacityMatrixBlock) [][]string {
		var rows [][]string

		for _, row := range block.rows {
			switch block.cell(t, row, "pid") {
			case chain.blockerPID, chain.waiterPID:
				rows = append(rows, row)
			}
		}

		return rows
	}

	held := fixture(monitor)
	require.NotEmpty(t, held, "the chain holds no locks, so this proves nothing")

	assert.Equal(t, held, fixture(restricted),
		"a role holding nothing but LOGIN reads the same rows and the same columns a "+
			"pg_monitor member does - so at the privilege floor the capture still shapes the "+
			"chain while being unable to quote a single statement")
}

func assertMatrixSessionsTimeoutSparesTheConnection(t *testing.T, server matrixServer) {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err)

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	setSessionsTimeout(ctx, conn)
	defer resetSessionsTimeout(ctx, conn)

	sleep := (SessionsStatementTimeout + time.Second).Seconds()

	rows, err := conn.Query(ctx, "SELECT pg_sleep($1)", sleep)
	if err == nil {
		for rows.Next() {
		}

		err = rows.Err()
		rows.Close()
	}

	require.Error(t, err, "pg_sleep(%.1f) outran the sample's own statement timeout", sleep)
	assert.True(t, hasSQLState(err, "57014"),
		"the server cancelled the statement and said so through the normal protocol: %v", err)

	var alive int
	require.NoError(t, conn.QueryRow(ctx, "SELECT 1").Scan(&alive),
		"the connection did not survive its own statement timeout, which is the failure the "+
			"server-side SET exists to prevent")
	assert.Equal(t, 1, alive)
}

const matrixSlowQueriesWindow = 2 * time.Second

const (
	matrixSecondDB     = "yc_second"
	matrixExtSchema    = "yc_ext"
	matrixAnchorMarker = "yc_360_matrix_anchor"
)

var matrixStatementOptionalColumns = map[int]string{
	14: "blk_read_time,blk_write_time,toplevel",
	15: "blk_read_time,blk_write_time,temp_blk_read_time,temp_blk_write_time,toplevel",
	16: "blk_read_time,blk_write_time,temp_blk_read_time,temp_blk_write_time,toplevel",
	17: "local_blk_read_time,local_blk_write_time,minmax_stats_since,shared_blk_read_time," +
		"shared_blk_write_time,stats_since,temp_blk_read_time,temp_blk_write_time,toplevel",
	18: "local_blk_read_time,local_blk_write_time,minmax_stats_since,shared_blk_read_time," +
		"shared_blk_write_time,stats_since,temp_blk_read_time,temp_blk_write_time,toplevel",
	19: "local_blk_read_time,local_blk_write_time,minmax_stats_since,shared_blk_read_time," +
		"shared_blk_write_time,stats_since,temp_blk_read_time,temp_blk_write_time,toplevel",
}

func matrixTargetDB(server matrixServer, role matrixRole, database string) Target {
	target := matrixTarget(server, role)
	target.Database = database

	return target
}

func matrixDDL(t *testing.T, server matrixServer, database string, statements ...string) {
	t.Helper()

	target := matrixTargetDB(server, matrixSuperuser(t), database)

	config, err := pgconn.ParseConfig(fmt.Sprintf(
		"host=%s port=%d user=%s password=%s database=%s sslmode=%s",
		target.Host, target.Port, target.Username, target.Password,
		target.Database, target.TLS.SSLMode()))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := pgconn.ConnectConfig(ctx, config)
	require.NoError(t, err, "open a writable connection to %s", target)

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	for _, sql := range statements {
		_, err := conn.Exec(ctx, sql).ReadAll()
		require.NoError(t, err, "%s", sql)
	}
}

func matrixQuery(t *testing.T, target Target, sql string, args ...any) []*string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err)

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	rows, err := conn.Query(ctx, sql, args...)
	require.NoError(t, err, "%s", sql)

	defer rows.Close()

	require.True(t, rows.Next(), "no row: %s", sql)

	values := make([]*string, len(rows.FieldDescriptions()))

	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}

	require.NoError(t, rows.Scan(dest...))
	rows.Close()
	require.NoError(t, rows.Err())

	return values
}

func runMatrixSlowQueriesWindow(t *testing.T, target Target, collector *SlowQueries) []ArtifactResult {
	t.Helper()
	t.Chdir(t.TempDir())

	window := &Window{
		Duration:   matrixSlowQueriesWindow,
		Target:     target,
		Collectors: []Collector{collector},
	}

	return window.Run(context.Background())
}

func matrixSlowQueriesBlocks(t *testing.T, target Target,
	collector *SlowQueries,
) (statements, info []capacityMatrixBlock) {
	t.Helper()

	results := runMatrixSlowQueriesWindow(t, target, collector)
	require.Len(t, results, 1)
	require.NoError(t, results[0].IOErr)
	require.Equal(t, StatusComplete, results[0].Status)

	artifact := matrixArtifactText(t, results[0])

	for _, source := range []string{"pg_stat_statements", "pg_stat_statements_info"} {
		for _, block := range parseCapacityBlocks(t, artifact, source) {
			assert.NotContains(t, block.rawHead, target.Password,
				"%s: a block header carries the connection password", source)
		}
	}

	return parseCapacityBlocks(t, artifact, "pg_stat_statements"),
		parseCapacityBlocks(t, artifact, "pg_stat_statements_info")
}

// matrixAnchor runs the statements the matrix finds again in the capture. The sleep makes
// one of them the heaviest statement in a freshly reset view, so it leads every top.
func matrixAnchor(t *testing.T, server matrixServer) {
	t.Helper()

	matrixDDL(t, server, "postgres",
		"CREATE TABLE yc_360_matrix_anchor_tbl (n int)",
		"INSERT INTO yc_360_matrix_anchor_tbl SELECT g AS "+matrixAnchorMarker+
			" FROM generate_series(1, 11) g",
		"SELECT count(*) AS "+matrixAnchorMarker+", pg_sleep(1) FROM yc_360_matrix_anchor_tbl",
		"DROP TABLE yc_360_matrix_anchor_tbl",
	)
}

func TestMatrixSlowQueries(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			assertMatrixStatementViewColumns(t, server)

			// An empty view puts every statement this test runs inside the top 100.
			matrixDDL(t, server, "postgres", "SELECT pg_stat_statements_reset()")
			matrixAnchor(t, server)

			statements := map[string]capacityMatrixBlock{}
			infos := map[string]capacityMatrixBlock{}
			closing := map[string]capacityMatrixBlock{}

			for _, role := range matrixRoles {
				t.Run(role.user, func(t *testing.T) {
					target := matrixTarget(server, role)

					statementBlocks, infoBlocks := matrixSlowQueriesBlocks(t, target, NewSlowQueries())

					require.Len(t, statementBlocks, 2, "one statements block on every sample")
					require.Len(t, infoBlocks, 2, "and one info block beside it")

					for _, block := range append(statementBlocks, infoBlocks...) {
						assert.NotContains(t, block.rawHead, "error=",
							"%s: the statement ran, which is what says every column it names "+
								"exists on this extension version", block.header["source"])
						assert.NotContains(t, block.rawHead, "reason=",
							"%s: the extension is installed and reachable here",
							block.header["source"])
					}

					assert.Equal(t, statementColumns, statementBlocks[0].columns,
						"the same 38 columns on every extension version, which is what one "+
							"statement covering 1.8 through 1.12 buys")
					assert.Equal(t, infoColumns, infoBlocks[0].columns)

					assert.Equal(t, matrixStatementOptionalColumns[server.major],
						statementBlocks[0].header["optional_columns"],
						"the header is not lying about which columns the server had")

					assertMatrixInfoReadsAtTheFloor(t, infoBlocks)

					for _, block := range statementBlocks {
						assertMatrixStatementsRanked(t, block)
					}

					statements[role.user] = statementBlocks[0]
					infos[role.user] = infoBlocks[0]
					closing[role.user] = statementBlocks[1]
				})
			}

			t.Run("the privilege floor", func(t *testing.T) {
				assertMatrixStatementMasking(t, statements)
			})

			t.Run("every cell round-trips", func(t *testing.T) {
				assertMatrixStatementCellsRoundTrip(t, server, statements[matrixSuperuser(t).user])
			})

			t.Run("every cast column carries a live value", func(t *testing.T) {
				assertMatrixStatementCasts(t, statements[matrixSuperuser(t).user])
			})

			t.Run("the agent's own read appears in the closing sample", func(t *testing.T) {
				assertMatrixCaptureIsInItsOwnArtifact(t, closing[matrixSuperuser(t).user])
			})

			t.Run("the top is the heaviest statements", func(t *testing.T) {
				assertMatrixStatementTop(t, server)
			})

			t.Run("the settings hold at the privilege floor", func(t *testing.T) {
				assertMatrixStatementSettings(t, server)
			})

			t.Run("the extension is installed per database", func(t *testing.T) {
				assertMatrixExtensionIsPerDatabase(t, server)
			})

			t.Run("the floor, both sides", func(t *testing.T) {
				assertMatrixExtensionMinVersion(t, server)
			})

			t.Run("an extension outside search_path", func(t *testing.T) {
				assertMatrixExtensionNotInSearchPath(t, server)
			})

			t.Run("resets", func(t *testing.T) {
				assertMatrixStatementResets(t, server)
			})
		})
	}
}

func assertMatrixStatementViewColumns(t *testing.T, server matrixServer) {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))
	columns := matrixViewColumns(t, target, "pg_stat_statements")

	require.NotEmpty(t, columns, "the extension is not installed in the entrypoint database")

	has := func(name string) bool { return slices.Contains(columns, name) }

	pre111 := server.major <= 16

	assert.Equal(t, pre111, has("blk_read_time"), "pg%d: blk_read_time", server.major)
	assert.Equal(t, pre111, has("blk_write_time"), "pg%d: blk_write_time", server.major)
	assert.Equal(t, !pre111, has("shared_blk_read_time"), "pg%d: shared_blk_read_time", server.major)
	assert.Equal(t, !pre111, has("shared_blk_write_time"), "pg%d: shared_blk_write_time", server.major)
	assert.Equal(t, !pre111, has("local_blk_read_time"), "pg%d: local_blk_read_time", server.major)
	assert.Equal(t, !pre111, has("stats_since"), "pg%d: stats_since", server.major)
	assert.Equal(t, !pre111, has("minmax_stats_since"), "pg%d: minmax_stats_since", server.major)

	assert.Equal(t, server.major >= 15, has("temp_blk_read_time"), "pg%d: temp_blk_read_time", server.major)

	assert.True(t, has("toplevel"), "pg%d: toplevel", server.major)

	assert.True(t, has("total_exec_time"), "pg%d: total_exec_time", server.major)

	present := []string{}

	for _, name := range optionalStatementColumns {
		if has(name) {
			present = append(present, name)
		}
	}

	sort.Strings(present)

	assert.Equal(t, matrixStatementOptionalColumns[server.major], strings.Join(present, ","),
		"pg%d: the recorded expectation and the catalogue disagree", server.major)
}

func assertMatrixInfoReadsAtTheFloor(t *testing.T, blocks []capacityMatrixBlock) {
	t.Helper()

	for _, block := range blocks {
		require.Len(t, block.rows, 1, "one row, two columns, no cap and no ordering")
		assert.NotEmpty(t, block.only(t, "dealloc"),
			"dealloc is readable by a role holding only LOGIN")
	}

	assert.Equal(t, blocks[0].only(t, "stats_reset"), blocks[1].only(t, "stats_reset"),
		"nothing reset the counters inside this window, so every delta in the file is a delta")
}

func assertMatrixStatementMasking(t *testing.T, blocks map[string]capacityMatrixBlock) {
	t.Helper()

	privileged := blocks["yc_monitor"]
	restricted := blocks["yc_restricted"]

	var anchor []string

	for _, row := range privileged.rows {
		if strings.Contains(privileged.cell(t, row, "query"), matrixAnchorMarker) {
			anchor = row
			break
		}
	}

	require.NotNil(t, anchor, "the anchor statement is not in the privileged capture")

	var (
		queryid   = privileged.cell(t, anchor, "queryid")
		userid    = privileged.cell(t, anchor, "userid")
		calls     = privileged.cell(t, anchor, "calls")
		execTime  = privileged.cell(t, anchor, "total_exec_time")
		anchorSQL = privileged.cell(t, anchor, "query")
	)

	assert.NotEmpty(t, queryid, "a role with pg_read_all_stats reads the key")

	var masked []string

	for _, row := range restricted.rows {
		if restricted.cell(t, row, "userid") == userid &&
			restricted.cell(t, row, "calls") == calls &&
			restricted.cell(t, row, "total_exec_time") == execTime {
			masked = row
			break
		}
	}

	require.NotNil(t, masked,
		"the row is returned to every role - masking takes columns, never rows")

	assert.Empty(t, restricted.cell(t, masked, "queryid"),
		"and the column it takes is the key, which is what makes this artifact's "+
			"least-privilege capture unmergeable")

	maskedSQL := restricted.cell(t, masked, "query")

	assert.NotEmpty(t, maskedSQL,
		"the server substitutes a sentence rather than an absence")
	assert.NotEqual(t, anchorSQL, maskedSQL,
		"asserted by inequality rather than against the sentinel's wording, so a future "+
			"rewording fails informatively instead of pinning the agent to a message it "+
			"never reads")

	assert.Equal(t, calls, restricted.cell(t, masked, "calls"),
		"and every counter is exact - which is why the report rule here is a bucket rather "+
			"than a suppression: these numbers are real and unattributable")
	assert.Equal(t, execTime, restricted.cell(t, masked, "total_exec_time"))

	var keyed int

	for _, row := range restricted.rows {
		if restricted.cell(t, row, "queryid") != "" {
			keyed++
		}
	}

	assert.NotZero(t, keyed, "the capture's own reads are the role's own statements")
	assert.Less(t, keyed, len(restricted.rows), "and most of the block is not")
}

// assertMatrixStatementsRanked checks a block is in total_exec_time order, highest first.
func assertMatrixStatementsRanked(t *testing.T, block capacityMatrixBlock) {
	t.Helper()

	previous := math.Inf(1)

	for i, row := range block.rows {
		value, err := strconv.ParseFloat(block.cell(t, row, "total_exec_time"), 64)
		require.NoError(t, err)

		assert.LessOrEqual(t, value, previous, "row %d: ranked by total_exec_time, highest first", i)

		previous = value
	}
}

func assertMatrixStatementCellsRoundTrip(t *testing.T, server matrixServer, block capacityMatrixBlock) {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))
	present := matrixViewColumns(t, target, "pg_stat_statements")

	var anchor []string

	for _, row := range block.rows {
		if strings.Contains(block.cell(t, row, "query"), matrixAnchorMarker) {
			anchor = row
			break
		}
	}

	require.NotNil(t, anchor, "the anchor statement is not in the capture")

	var (
		selects []string
		names   []string
	)

	for _, spec := range statementColumnSpecs {
		if !slices.Contains(present, spec.name) {
			assert.Empty(t, block.cell(t, anchor, spec.name),
				"%s: absent from this extension version, so the cell is empty rather than zero",
				spec.name)

			continue
		}

		names = append(names, spec.name)

		switch spec.name {
		case "stats_since", "minmax_stats_since":
			selects = append(selects, fmt.Sprintf(
				`to_char(%s AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`, spec.name))

		case "query":
			selects = append(selects, `replace(replace(query, chr(13), ' '), chr(10), ' ')`)

		default:
			selects = append(selects, spec.name+"::text")
		}
	}

	sql := "SELECT " + strings.Join(selects, ", ") + ` FROM pg_stat_statements
WHERE queryid = $1::bigint AND userid = $2::oid AND dbid = $3::oid`

	values := matrixQuery(t, target, sql,
		block.cell(t, anchor, "queryid"),
		block.cell(t, anchor, "userid"),
		block.cell(t, anchor, "dbid"))

	require.Len(t, values, len(names))

	for i, name := range names {
		want := ""
		if values[i] != nil {
			want = *values[i]
		}

		assertMatrixSameCell(t, name, want, block.cell(t, anchor, name))
	}
}

func assertMatrixSameCell(t *testing.T, name, want, got string) {
	t.Helper()

	if want == got {
		return
	}

	wantFloat, wantErr := strconv.ParseFloat(want, 64)
	gotFloat, gotErr := strconv.ParseFloat(got, 64)

	if wantErr == nil && gotErr == nil && wantFloat == gotFloat {
		return
	}

	assert.Failf(t, "cell does not round-trip",
		"%s: the artifact says %q where an independent read of the same entry says %q",
		name, got, want)
}

func assertMatrixStatementCasts(t *testing.T, block capacityMatrixBlock) {
	t.Helper()

	var walWritten int

	for _, row := range block.rows {
		assert.NotEmpty(t, block.cell(t, row, "userid"), "oid, cast to text")
		assert.NotEmpty(t, block.cell(t, row, "dbid"), "oid, cast to text")

		wal := block.cell(t, row, "wal_bytes")
		require.NotEmpty(t, wal, "numeric, cast to text")

		if wal != "0" {
			walWritten++
		}
	}

	assert.NotZero(t, walWritten,
		"wal_bytes is the one cast in this package taken on principle rather than after a "+
			"measured scan failure - numeric is unbounded where int64 is not - so a live "+
			"non-zero value is what says the cast is doing its job rather than sitting unused")
}

func assertMatrixCaptureIsInItsOwnArtifact(t *testing.T, block capacityMatrixBlock) {
	t.Helper()

	for _, row := range block.rows {
		// The view keeps the first text it saw for an entry, which carries the marker
		// unless the entry predates it.
		query := strings.TrimPrefix(block.cell(t, row, "query"), statementMarker)

		if strings.HasPrefix(query, "WITH m AS MATERIALIZED") {
			assert.NotEmpty(t, block.cell(t, row, "queryid"),
				"a role always sees the statements it executed itself")

			return
		}
	}

	t.Fatal("the opening read is not in the closing sample: this view has no application_name, " +
		"so the agent's own rows are identified by their statement text and the capture role's userid")
}

func assertMatrixStatementTop(t *testing.T, server matrixServer) {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))

	blocks, _ := matrixSlowQueriesBlocks(t, target, &SlowQueries{Top: 5})
	block := blocks[0]

	assert.Equal(t, "5", block.header["statements_written"])
	assert.Equal(t, "true", block.header["truncated"],
		"statements_total counts statements the list left out")

	total, err := strconv.ParseInt(block.header["statements_total"], 10, 64)
	require.NoError(t, err)
	assert.Greater(t, total, int64(5),
		"count(*) OVER () is inside the CTE, so it counts the whole view")

	require.Len(t, block.rows, 5)
	assertMatrixStatementsRanked(t, block)

	lead := block.cell(t, block.rows[0], "query")
	assert.Contains(t, lead, matrixAnchorMarker,
		"the anchor's one-second sleep is the heaviest statement since the reset, so it leads")
	assert.Contains(t, lead, "pg_sleep")
}

func assertMatrixStatementSettings(t *testing.T, server matrixServer) {
	t.Helper()

	var restricted matrixRole

	for _, role := range matrixRoles {
		if !role.privileged() {
			restricted = role
		}
	}

	m := collectFromMatrix(t, matrixTarget(server, restricted))

	assert.Equal(t, "off", m.TrackIOTiming)
	assert.Equal(t, "5000", m.PgStatStatementsMax)
	assert.Equal(t, "top", m.PgStatStatementsTrack,
		"the default, which is why toplevel is true on every row of these containers")
	assert.Equal(t, "off", m.PgStatStatementsTrackPlanning,
		"the default, which is why plans and the three plan-time columns are structurally zero")
	assert.Equal(t, "on", m.PgStatStatementsTrackUtility)

	for _, name := range []string{
		"track_io_timing",
		"pg_stat_statements.max",
		"pg_stat_statements.track",
		"pg_stat_statements.track_planning",
		"pg_stat_statements.track_utility",
	} {
		assert.NotContains(t, splitSettingList(m.SettingsUnavailable), name,
			"%s reads at the privilege floor, so it carries no superuser-only caveat", name)
	}
}

func assertMatrixExtensionIsPerDatabase(t *testing.T, server matrixServer) {
	t.Helper()

	target := matrixTargetDB(server, matrixSuperuser(t), matrixSecondDB)

	statements, info := matrixSlowQueriesBlocks(t, target, NewSlowQueries())

	require.Len(t, statements, 2)
	require.Len(t, info, 2)

	for _, block := range append(statements, info...) {
		assert.Equal(t, reasonExtensionAbsent, block.header["reason"],
			"%s: one cause reads as one cause", block.header["source"])
		assert.NotContains(t, block.rawHead, "error=",
			"%s: an extension nobody created is not a read that failed", block.header["source"])
		assert.Empty(t, block.rows, "%s: header-only", block.header["source"])
	}

	assert.Equal(t, "true", statements[0].header["library_loaded"],
		"the second half of the diagnosis: this cluster's problem is CREATE EXTENSION and "+
			"not shared_preload_libraries")

	assert.Equal(t, statementColumns, statements[0].columns,
		"the column contract is written even with no rows, which is what keeps the file "+
			"non-empty and out of the upload path's zero-byte drop")
}

func assertMatrixExtensionMinVersion(t *testing.T, server matrixServer) {
	t.Helper()

	target := matrixTargetDB(server, matrixSuperuser(t), matrixSecondDB)

	defer matrixDDL(t, server, matrixSecondDB, "DROP EXTENSION IF EXISTS pg_stat_statements")

	matrixDDL(t, server, matrixSecondDB, "CREATE EXTENSION pg_stat_statements VERSION '1.7'")

	statements, info := matrixSlowQueriesBlocks(t, target, NewSlowQueries())

	for _, block := range append(statements, info...) {
		assert.Equal(t, reasonExtensionTooOld, block.header["reason"], block.header["source"])
		assert.Equal(t, "1.7", block.header["extension_version"],
			"%s: named, so the operator knows which of ALTER EXTENSION ... UPDATE's "+
				"preconditions they are on", block.header["source"])
		assert.NotContains(t, block.rawHead, "error=", block.header["source"])
		assert.Empty(t, block.rows, block.header["source"])
	}

	matrixDDL(t, server, matrixSecondDB,
		"DROP EXTENSION pg_stat_statements",
		"CREATE EXTENSION pg_stat_statements VERSION '1.8'")

	statements, info = matrixSlowQueriesBlocks(t, target, NewSlowQueries())

	assert.NotContains(t, statements[0].rawHead, "reason=",
		"1.8 is a supported extension, not a refused one")
	assert.NotContains(t, statements[0].rawHead, "error=")
	assert.Equal(t, "1.8", statements[0].header["extension_version"])
	assert.Equal(t, "blk_read_time,blk_write_time", statements[0].header["optional_columns"],
		"the pre-rename pair is what 1.8 has of the eleven, and toplevel is not among them")
	assert.NotEmpty(t, statements[0].rows, "the floor's accept side returns rows")

	for _, row := range statements[0].rows {
		assert.Empty(t, statements[0].cell(t, row, "toplevel"),
			"toplevel arrives at 1.9, so the fourth component of the merge key is a NULL "+
				"the receiver has to treat as a key value")
		assert.NotEmpty(t, statements[0].cell(t, row, "total_exec_time"),
			"which is the column the floor is drawn at")
	}

	assert.Equal(t, reasonViewAbsent, info[0].header["reason"],
		"and it is the only state where the two blocks of a sample carry different reasons")
	assert.NotContains(t, info[0].rawHead, "error=")
}

func assertMatrixExtensionNotInSearchPath(t *testing.T, server matrixServer) {
	t.Helper()

	target := matrixTargetDB(server, matrixSuperuser(t), matrixSecondDB)

	defer matrixDDL(t, server, matrixSecondDB,
		"DROP EXTENSION IF EXISTS pg_stat_statements",
		"DROP SCHEMA IF EXISTS "+matrixExtSchema)

	matrixDDL(t, server, matrixSecondDB,
		"CREATE SCHEMA "+matrixExtSchema,
		"CREATE EXTENSION pg_stat_statements SCHEMA "+matrixExtSchema)

	statements, info := matrixSlowQueriesBlocks(t, target, NewSlowQueries())

	for _, block := range append(statements, info...) {
		assert.Equal(t, reasonNotInSearchPath, block.header["reason"], block.header["source"])
		assert.NotContains(t, block.rawHead, "error=", block.header["source"])
	}

	assert.Equal(t, matrixExtSchema, statements[0].header["extension_schema"],
		"named, because the remedy is a search_path the operator has to write")
	assert.Equal(t, "true", statements[0].header["schema_usage"],
		"the superuser has USAGE, so this is a path problem and not a grant one - which is "+
			"the whole reason the key is here")
}

func assertMatrixStatementResets(t *testing.T, server matrixServer) {
	t.Helper()

	target := matrixTarget(server, matrixSuperuser(t))

	before := matrixQuery(t, target, `SELECT stats_reset::text, dealloc::text FROM pg_stat_statements_info`)
	require.NotNil(t, before[0])

	entry := matrixQuery(t, target,
		`SELECT userid::text, dbid::text, queryid::text FROM pg_stat_statements
		  WHERE queryid IS NOT NULL AND query LIKE '%'||$1||'%' LIMIT 1`, matrixAnchorMarker)
	require.NotNil(t, entry[2], "the anchor entry is gone before the reset item ran")

	matrixDDL(t, server, "postgres", fmt.Sprintf(
		"SELECT pg_stat_statements_reset(%s, %s, %s)", *entry[0], *entry[1], *entry[2]))

	after := matrixQuery(t, target, `SELECT stats_reset::text, dealloc::text FROM pg_stat_statements_info`)

	assert.Equal(t, *before[0], *after[0],
		"a targeted reset moves stats_reset not at all - pinned live so a future version "+
			"that changes the semantics is noticed rather than silently trusted")
	assert.Equal(t, *before[1], *after[1], "and deallocates nothing")

	matrixDDL(t, server, "postgres", "SELECT pg_stat_statements_reset()")

	full := matrixQuery(t, target, `SELECT stats_reset::text FROM pg_stat_statements_info`)

	assert.NotEqual(t, *before[0], *full[0],
		"which is the only in-band signal that every delta in a file spans a counter reset")
}

func matrixLogDir(server matrixServer) string {
	return fmt.Sprintf("/tmp/yc-pglogs/pg%d", server.major)
}

func requireMatrixLogDir(t *testing.T, server matrixServer) {
	t.Helper()

	if _, err := os.Stat(matrixLogDir(server)); err != nil {
		t.Skipf("the log bind mount is missing: run\n\n"+
			"  mkdir -p /tmp/yc-pglogs/pg{14,15,16,17,18,19} && chmod 777 /tmp/yc-pglogs/pg*\n"+
			"  docker compose -f compose.pg.yaml down -v && docker compose -f compose.pg.yaml up -d --wait\n\n%v", err)
	}
}

type matrixTail struct {
	t    *testing.T
	conn *Conn

	collector interface {
		Sample(ctx context.Context, q RowQuerier, w io.Writer, s SampleContext) error
		WriteClosing(w io.Writer, s SampleContext) error
	}

	index int
}

func newMatrixTail(t *testing.T, target Target, collector interface {
	Sample(ctx context.Context, q RowQuerier, w io.Writer, s SampleContext) error
	WriteClosing(w io.Writer, s SampleContext) error
},
) *matrixTail {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err, "connect to %s", target)

	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	})

	return &matrixTail{t: t, conn: conn, collector: collector}
}

func (m *matrixTail) sample() textBlock {
	m.t.Helper()

	blocks := parseTextArtifact(m.t, m.sampleText())
	require.Len(m.t, blocks, 1)

	return blocks[0]
}

// sampleText is one sample as written, which for pg_errors.txt is the entries alone.
func (m *matrixTail) sampleText() string {
	m.t.Helper()

	m.index++

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	var buf bytes.Buffer
	require.NoError(m.t, m.collector.Sample(ctx, m.conn, &buf, SampleContext{
		At:       time.Now(),
		Index:    m.index,
		Total:    12,
		Database: "postgres",
		Redact:   func(err error) string { return errorText(err, "") },
	}))

	return buf.String()
}

func (m *matrixTail) drain() []textBlock {
	m.t.Helper()

	var buf bytes.Buffer
	require.NoError(m.t, m.collector.WriteClosing(&buf, SampleContext{At: time.Now(), Database: "postgres"}))

	return parseTextArtifact(m.t, buf.String())
}

//nolint:unparam // yc_second is where the fixtures live today, not a property of the helper
func matrixLogConn(t *testing.T, server matrixServer, database string) *pgconn.PgConn {
	t.Helper()

	return matrixPgConn(t, matrixTargetDB(server, matrixSuperuser(t), database))
}

// matrixPgConn opens a plain connection as target, closed when the test ends.
func matrixPgConn(t *testing.T, target Target) *pgconn.PgConn {
	t.Helper()

	config, err := pgconn.ParseConfig(fmt.Sprintf(
		"host=%s port=%d user=%s password=%s database=%s sslmode=%s",
		target.Host, target.Port, target.Username, target.Password,
		target.Database, target.TLS.SSLMode()))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := pgconn.ConnectConfig(ctx, config)
	require.NoError(t, err)

	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	})

	return conn
}

func matrixLogExec(t *testing.T, conn *pgconn.PgConn, sql string) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	_, err := conn.Exec(ctx, sql).ReadAll()

	return err
}

func matrixDeadlockTable(t *testing.T, server matrixServer) {
	t.Helper()

	matrixDDL(t, server, "yc_second",
		"CREATE TABLE yc_dl (id int PRIMARY KEY, v int)",
		"INSERT INTO yc_dl VALUES (1, 1), (2, 2), (3, 3)")

	t.Cleanup(func() { matrixDDL(t, server, "yc_second", "DROP TABLE IF EXISTS yc_dl") })
}

func matrixGenerateDeadlock(t *testing.T, server matrixServer) {
	t.Helper()

	a := matrixLogConn(t, server, "yc_second")
	b := matrixLogConn(t, server, "yc_second")

	require.NoError(t, matrixLogExec(t, a, "BEGIN; UPDATE yc_dl SET v = v + 1 WHERE id = 1"))
	require.NoError(t, matrixLogExec(t, b, "BEGIN; UPDATE yc_dl SET v = v + 1 WHERE id = 2"))

	var (
		wg            sync.WaitGroup
		errA, errB    error
		crossedFirst  = "UPDATE yc_dl SET v = v + 1 WHERE id = 2"
		crossedSecond = "UPDATE yc_dl SET v = v + 1 WHERE id = 1"
	)

	wg.Add(2)

	go func() { defer wg.Done(); errA = matrixLogExec(t, a, crossedFirst) }()
	go func() { defer wg.Done(); errB = matrixLogExec(t, b, crossedSecond) }()

	wg.Wait()

	require.False(t, errA == nil && errB == nil, "one of the two crossed updates must be the victim")

	_ = matrixLogExec(t, a, "ROLLBACK")
	_ = matrixLogExec(t, b, "ROLLBACK")
}

func TestMatrixLogTailResolution(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)

				block := newMatrixTail(t, target, NewDeadlocks()).sample()

				_, err := matrixCurrentLogfile(t, target)
				if matrixFunctionAllowed(server, role) {
					assert.NoError(t, err, "pg_current_logfile() is granted here")
				} else {
					require.Error(t, err, "pg_current_logfile() is denied to %s on pg%d",
						role.user, server.major)
					assert.Contains(t, err.Error(), "permission denied for function pg_current_logfile")
				}

				if !role.privileged() {
					assert.Equal(t, reasonUnresolved, block.fields["reason"],
						"the privilege floor has no route at all")
					assert.False(t, block.has("matched"))

					return
				}

				assert.Equal(t, LogAccessDirect, block.fields["log_access"],
					"Mode H resolves on 14 through 18 alike - which it did not before this slice")

				want := resolvedByGlob
				if matrixFunctionAllowed(server, role) {
					want = resolvedByFunction
				}

				assert.Equal(t, want, block.fields["log_resolved_by"],
					"route 1 cannot fire from the host: current_logfiles is in the container's "+
						"private data directory")

				assert.Equal(t, "stderr", block.fields["log_format"])
				assert.Equal(t, matchedByMessage, block.fields["matched_by"])
				assert.Equal(t, "0", block.fields["matched"], "sample 1 seeks to EOF")
				assert.True(t, strings.HasPrefix(block.fields["log_path"], matrixLogDir(server)))
			})
		}
	}
}

func matrixCurrentLogfile(t *testing.T, target Target) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err)

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	}()

	var logfile *string
	if err := conn.QueryRow(ctx, logLocationSQL).Scan(&logfile); err != nil {
		return "", err
	}

	return text(logfile), nil
}

func TestMatrixLogTailDeadlock(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixDeadlockTable(t, server)

			tail := newMatrixTail(t, matrixTarget(server, matrixMonitor(t)), NewDeadlocks())
			require.Equal(t, LogAccessDirect, tail.sample().fields["log_access"])

			matrixGenerateDeadlock(t, server)

			block := matrixTailUntilMatched(t, server, tail)

			assert.Equal(t, "1", block.fields["matched"])
			assert.Contains(t, block.body, "deadlock detected")
			assert.Equal(t, 2, strings.Count(block.body, " waits for ShareLock"),
				"both participants of the wait cycle")
			assert.Equal(t, 4, strings.Count(block.body, "Process "),
				"the DETAIL is four lines - two waits and two statements - and three of them "+
					"are TAB continuations a line-oriented reader would mis-attribute")
			assert.Contains(t, block.body, "CONTEXT:",
				"and the line a DETAIL-only rule stops before, which names the relation and the tuple")
			assert.Contains(t, block.body, "STATEMENT:  UPDATE yc_dl SET v = v + <redacted> WHERE id = <redacted>")

			assert.NotContains(t, block.body, "SET v = v + 1", "no statement's values are written")
			assert.Equal(t, "6", block.fields["redacted"], "two values in each process's statement and in the victim's")

			size, err := strconv.Atoi(block.fields["bytes"])
			require.NoError(t, err)
			assert.Equal(t, size, len(block.body))
		})
	}
}

func matrixLogMarker(t *testing.T, server matrixServer) {
	t.Helper()

	matrixDDL(t, server, "postgres",
		"DO $$ BEGIN RAISE WARNING 'yc-360 log tail marker'; END $$")
}

func matrixTailUntilMatched(t *testing.T, server matrixServer, tail *matrixTail) textBlock {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for {
		matrixLogMarker(t, server)

		block := tail.sample()
		if block.fields["matched"] != "0" && block.fields["matched"] != "" {
			return block
		}

		if time.Now().After(deadline) {
			t.Fatalf("no event reached the log within the deadline: %s", block.header)
		}

		time.Sleep(500 * time.Millisecond)
	}
}

func TestMatrixLogTailTimeouts(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixDeadlockTable(t, server)

			tail := newMatrixTail(t, matrixTarget(server, matrixMonitor(t)), NewTimeouts())
			require.Equal(t, LogAccessDirect, tail.sample().fields["log_access"])

			worker := matrixLogConn(t, server, "yc_second")
			require.Error(t, matrixLogExec(t, worker,
				"SET statement_timeout = '300ms'; SELECT pg_sleep(2)"))
			require.NoError(t, matrixLogExec(t, worker, "RESET statement_timeout"))

			holder := matrixLogConn(t, server, "yc_second")
			require.NoError(t, matrixLogExec(t, holder, "BEGIN; UPDATE yc_dl SET v = v + 1 WHERE id = 3"))

			require.Error(t, matrixLogExec(t, worker,
				"SET lock_timeout = '300ms'; UPDATE yc_dl SET v = v + 1 WHERE id = 3"))
			require.NoError(t, matrixLogExec(t, holder, "ROLLBACK"))

			idle := matrixLogConn(t, server, "yc_second")
			require.NoError(t, matrixLogExec(t, idle,
				"SET idle_in_transaction_session_timeout = '400ms'; BEGIN; SELECT 1"))
			time.Sleep(1500 * time.Millisecond)

			matrixLogMarker(t, server)

			body := matrixDrainBodies(t, tail)

			assert.Contains(t, body, "canceling statement due to statement timeout")
			assert.Contains(t, body, "canceling statement due to lock timeout")
			assert.Contains(t, body, "terminating connection due to idle-in-transaction timeout")

			if server.major >= 19 {
				// From 19 the lock wait is a CONTEXT frame of its own, before the tuple's.
				assert.Contains(t, body, "CONTEXT:  waiting for ShareLock on transaction",
					"the lock timeout's third line")
				assert.Contains(t, body, "\n\twhile updating tuple",
					"and the tuple's frame continues it on a TAB line")
			} else {
				assert.Contains(t, body, "CONTEXT:  while updating tuple",
					"the lock timeout's third line")
			}

			idleLine := matrixEventStartingWith(t, body, "terminating connection due to idle-in-transaction timeout")
			assert.Equal(t, 1, strings.Count(idleLine, "\n"),
				"the idle-in-transaction FATAL is one line and cannot have a STATEMENT: line - "+
					"the timeout fires precisely because the backend is running no statement")
			assert.NotContains(t, idleLine, "STATEMENT:")
		})
	}
}

// The third tail. log_checkpoints decides whether the server writes the line at
// all: on by default from 15, off on 14, and the fixture sets nothing - so 14 is
// the case the metadata row exists for, an empty file read against a metadata row that says
// why.
func TestMatrixLogTailCheckpoints(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			target := matrixTarget(server, matrixMonitor(t))

			logCheckpoints := collectFromMatrix(t, target).LogCheckpoints

			want := "on"
			if server.major < 15 {
				want = "off"
			}

			assert.Equal(t, want, logCheckpoints,
				"log_checkpoints defaults to on from 15; the fixture sets nothing")

			tail := newMatrixTail(t, target, NewCheckpointLog())

			first := tail.sample()
			require.Equal(t, LogAccessDirect, first.fields["log_access"])
			assert.Equal(t, matchedByMessage, first.fields["matched_by"],
				"no SQLSTATE names a checkpoint, so the message decides whatever the format")

			worker := matrixLogConn(t, server, "yc_second")
			require.NoError(t, matrixLogExec(t, worker, "CHECKPOINT"))

			matrixLogMarker(t, server)

			body := matrixDrainBodies(t, tail)

			if logCheckpoints != "on" {
				assert.Empty(t, body,
					"the server was never asked to log checkpoints, and the metadata row is what "+
						"says so about the empty file")

				return
			}

			assert.Contains(t, body, "checkpoint complete:")
			assert.NotContains(t, body, "checkpoint starting:", "the starting line is not the finding")

			event := matrixEventStartingWith(t, body, "checkpoint complete:")
			assert.Equal(t, 1, strings.Count(event, "\n"), "one line, and nothing absorbed after it")
			assert.Contains(t, event, "total=", "the cost the counters cannot give")
		})
	}
}

func matrixDrainBodies(t *testing.T, tail *matrixTail) string {
	t.Helper()

	var body strings.Builder

	for range 6 {
		body.WriteString(tail.sample().body)
		time.Sleep(500 * time.Millisecond)
	}

	for _, block := range tail.drain() {
		body.WriteString(block.body)
	}

	return body.String()
}

func matrixEventStartingWith(t *testing.T, body, message string) string {
	t.Helper()

	at := strings.Index(body, message)
	require.GreaterOrEqual(t, at, 0, "no event carrying %q in:\n%s", message, body)

	start := strings.LastIndexByte(body[:at], '\n') + 1

	rest := body[start:]
	if next := strings.Index(rest[1:], "\n20"); next >= 0 {
		rest = rest[:next+2]
	}

	return rest
}

func TestMatrixLogTailBoundaryUnderLoad(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixDeadlockTable(t, server)

			tail := newMatrixTail(t, matrixTarget(server, matrixMonitor(t)), NewDeadlocks())
			require.Equal(t, LogAccessDirect, tail.sample().fields["log_access"])

			noise := matrixLogConn(t, server, "yc_second")

			stop := make(chan struct{})
			var wg sync.WaitGroup

			wg.Add(1)
			go func() {
				defer wg.Done()

				for {
					select {
					case <-stop:
						return
					default:
						_ = matrixLogExec(t, noise, "SELECT 1/0")
						time.Sleep(20 * time.Millisecond)
					}
				}
			}()

			matrixGenerateDeadlock(t, server)

			close(stop)
			wg.Wait()

			matrixLogMarker(t, server)

			var body strings.Builder
			for range 6 {
				body.WriteString(tail.sample().body)
				time.Sleep(300 * time.Millisecond)
			}

			copied := body.String()

			assert.Equal(t, 1, strings.Count(copied, "deadlock detected"),
				"exactly one event in the copied bytes, whatever else the server was logging")
			assert.NotContains(t, copied, "division by zero",
				"and the unrelated ERRORs around it are not swept in")
		})
	}
}

func TestMatrixLogTailRotation(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixDeadlockTable(t, server)

			tail := newMatrixTail(t, matrixTarget(server, matrixSuperuser(t)), NewDeadlocks())
			require.Equal(t, LogAccessDirect, tail.sample().fields["log_access"])

			matrixGenerateDeadlock(t, server)
			first := matrixTailUntilMatched(t, server, tail)

			matrixDDL(t, server, "postgres", "SELECT pg_rotate_logfile()")
			time.Sleep(time.Second)

			matrixGenerateDeadlock(t, server)
			matrixLogMarker(t, server)

			var (
				rotated bool
				body    strings.Builder
			)

			for range 20 {
				matrixLogMarker(t, server)

				block := tail.sample()
				body.WriteString(block.body)

				if block.fields["rotated"] == "true" {
					rotated = true
				}

				if rotated && strings.Contains(body.String(), "deadlock detected") {
					break
				}

				time.Sleep(500 * time.Millisecond)
			}

			assert.True(t, rotated, "the tail follows the rotation through the route that resolved it")
			assert.Equal(t, 1, strings.Count(body.String(), "deadlock detected"),
				"the second event, once and only once - the old handle is drained before the "+
					"new file is opened, and nothing is read twice")
			assert.Equal(t, 1, strings.Count(first.body, "deadlock detected"))
		})
	}
}

func TestMatrixLogTailStructuredFormats(t *testing.T) {
	for _, format := range []logFormat{logFormatCSV, logFormatJSON} {
		for _, server := range matrixServers {
			requireMatrixLogDir(t, server)

			t.Run(fmt.Sprintf("%s/pg%d", format, server.major), func(t *testing.T) {
				if format == logFormatJSON && server.major < 15 {
					t.Skip(`jsonlog is PostgreSQL 15+: 14 answers "log format \"jsonlog\" is not supported"`)
				}

				matrixDeadlockTable(t, server)

				matrixDDL(t, server, "postgres",
					fmt.Sprintf("ALTER SYSTEM SET log_destination = '%s'", format),
					"SELECT pg_reload_conf()")

				t.Cleanup(func() {
					matrixDDL(t, server, "postgres",
						"ALTER SYSTEM RESET log_destination", "SELECT pg_reload_conf()")
				})

				time.Sleep(2 * time.Second)

				tail := newMatrixTail(t, matrixTarget(server, matrixSuperuser(t)), NewDeadlocks())

				block := tail.sample()
				require.Equal(t, string(format), block.fields["log_format"],
					"the destination the cluster declares, not the one it defaults to")
				require.Equal(t, matchedBySQLState, block.fields["matched_by"],
					"a five-character error code is exact, locale-independent and version-independent")

				matrixGenerateDeadlock(t, server)

				matched := matrixTailUntilMatched(t, server, tail)

				assert.Contains(t, matched.body, "deadlock detected")
				assert.Contains(t, matched.body, "40P01")

				assert.Contains(t, matched.body, "SET v = v + <redacted> WHERE id = <redacted>",
					"the statements' values are replaced inside the record's own fields")
				assert.NotContains(t, matched.body, "SET v = v + 1")
				assert.Equal(t, "6", matched.fields["redacted"],
					"the DETAIL names both processes' statements in this format too")

				size, err := strconv.Atoi(matched.fields["bytes"])
				require.NoError(t, err)
				assert.Equal(t, size, len(matched.body))
			})
		}
	}
}

// The errors tail against real servers in each format it reads: the ERROR and FATAL
// entries a window produced, whole, and none of what the deadlock and timeout tails copy.
func TestMatrixLogTailErrors(t *testing.T) {
	for _, format := range []logFormat{logFormatStderr, logFormatCSV, logFormatJSON} {
		for _, server := range matrixServers {
			requireMatrixLogDir(t, server)

			t.Run(fmt.Sprintf("%s/pg%d", format, server.major), func(t *testing.T) {
				if format == logFormatJSON && server.major < 15 {
					t.Skip(`jsonlog is PostgreSQL 15+: 14 answers "log format \"jsonlog\" is not supported"`)
				}

				matrixDeadlockTable(t, server)

				if format != logFormatStderr {
					matrixDDL(t, server, "postgres",
						fmt.Sprintf("ALTER SYSTEM SET log_destination = '%s'", format),
						"SELECT pg_reload_conf()")

					t.Cleanup(func() {
						matrixDDL(t, server, "postgres",
							"ALTER SYSTEM RESET log_destination", "SELECT pg_reload_conf()")
					})

					time.Sleep(2 * time.Second)
				}

				superuser := matrixSuperuser(t)
				collector := NewErrors()
				tail := newMatrixTail(t, matrixTarget(server, superuser), collector)

				// Opened with it, so the two events it must leave are shown to be in its window.
				deadlocks := newMatrixTail(t, matrixTarget(server, superuser), NewDeadlocks())
				timeouts := newMatrixTail(t, matrixTarget(server, superuser), NewTimeouts())

				tail.sampleText()
				require.Equal(t, format, collector.tail.source.format)
				require.Equal(t, LogAccessDirect, collector.tail.source.logAccess())

				deadlocks.sample()
				timeouts.sample()

				worker := matrixLogConn(t, server, "yc_second")
				require.Error(t, matrixLogExec(t, worker, "SET statement_timeout = '300ms'; SELECT pg_sleep(2)"))
				require.NoError(t, matrixLogExec(t, worker, "RESET statement_timeout"))

				matrixGenerateDeadlock(t, server)
				matrixLogMarker(t, server)

				ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
				defer cancel()

				_, err := Connect(ctx, matrixTargetDB(server, superuser, "yc_no_such_database"))
				require.Error(t, err, "a FATAL at connection")

				require.Error(t, matrixLogExec(t, worker, "SELECT 1/0"))

				// Last, so its arrival says every event before it has been read. In a relation's
				// name, which is kept where a statement is not.
				sentinel := fmt.Sprintf("yc-360 errors tail %d", time.Now().UnixNano())
				require.Error(t, matrixLogExec(t, worker, fmt.Sprintf(`SELECT 1 FROM "%s"`, sentinel)))

				var body strings.Builder

				deadline := time.Now().Add(20 * time.Second)

				for !strings.Contains(body.String(), sentinel) {
					require.False(t, time.Now().After(deadline), "the sentinel never reached the tail: %s", body.String())

					// On stderr an entry's end is proven only by the next one.
					matrixLogMarker(t, server)

					time.Sleep(500 * time.Millisecond)
					body.WriteString(tail.sampleText())
				}

				read := body.String()

				assert.NotContains(t, read, "# engine=", "no header line, only the log's entries")
				assert.Equal(t, 1, strings.Count(read, "division by zero"))
				assert.Equal(t, 2, strings.Count(read, "does not exist"), "the FATAL is taken, and the sentinel")
				assert.Contains(t, read, "SELECT <redacted>/<redacted>",
					"the statement comes with its error, less its values: a STATEMENT line, or the record's own field")
				assert.NotContains(t, read, "SELECT 1", "no statement's values are written")

				assert.NotContains(t, read, "deadlock detected", "pg_deadlocks.txt's")
				assert.NotContains(t, read, "statement timeout", "pg_timeouts.txt's")
				assert.NotContains(t, read, "yc-360 log tail marker", "a WARNING is below the three levels")

				assert.Contains(t, deadlocks.sample().body, "deadlock detected",
					"the deadlock was in the window, and its own tail copied it")
				assert.Contains(t, timeouts.sample().body, "statement timeout",
					"as was the statement timeout")
			})
		}
	}
}

func TestMatrixLogTailUnreadable(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			requireUnprivileged(t)

			tail := newMatrixTail(t, matrixTarget(server, matrixSuperuser(t)), NewDeadlocks())
			require.Equal(t, LogAccessDirect, tail.sample().fields["log_access"])

			matrixDDL(t, server, "postgres", "SELECT pg_rotate_logfile()")
			time.Sleep(2 * time.Second)

			current, err := matrixCurrentLogfile(t, matrixTarget(server, matrixSuperuser(t)))
			require.NoError(t, err)

			matrixMakeUnreadable(t, server, current)

			var unreadable textBlock

			for range 10 {
				block := tail.sample()
				if block.fields["reason"] == reasonUnreadable {
					unreadable = block
					break
				}

				time.Sleep(500 * time.Millisecond)
			}

			require.NotEmpty(t, unreadable.header, "the tail never reported the unreadable file")

			assert.Equal(t, current, unreadable.fields["log_path"], "and it names what it could not open")
			assert.Equal(t, "false", unreadable.fields["log_readable"])
			assert.False(t, unreadable.has("matched"),
				"the outcome of a correct-looking Mode H deployment, and it is never a zero")
		})
	}
}

func matrixMakeUnreadable(t *testing.T, server matrixServer, path string) {
	t.Helper()

	restore := func() {
		_ = os.Chmod(path, 0o644)
		matrixChmodInContainer(t, server, path, "0644", false)
	}

	_ = os.Chmod(path, 0)
	if !isReadable(path) {
		t.Cleanup(restore)
		return
	}

	matrixChmodInContainer(t, server, path, "0000", true)
	if !isReadable(path) {
		t.Cleanup(restore)
		return
	}

	restore()
	t.Skipf("neither this host nor the container can make %s unreadable to the test process; "+
		"this case needs a real installation's log permissions", path)
}

func matrixChmodInContainer(t *testing.T, server matrixServer, path, mode string, strict bool) {
	t.Helper()

	if _, err := exec.LookPath("docker"); err != nil {
		if strict {
			t.Skip("docker is not on PATH, and this case needs to chmod a file owned by the container")
		}

		return
	}

	compose := os.Getenv("YC_PG_COMPOSE")
	if compose == "" {
		compose = filepath.Join("..", "..", "..", "compose.pg.yaml")
	}

	cmd := exec.Command("docker", "compose", "-f", compose, "exec", "-T",
		fmt.Sprintf("pg%d", server.major), "chmod", mode, path)

	out, err := cmd.CombinedOutput()
	if strict {
		require.NoError(t, err, "docker compose exec chmod: %s", out)
	}
}

func TestMatrixLogSettingsAtThePrivilegeFloor(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			target := matrixTarget(server, matrixRestricted(t))
			values := assertArtifactComplete(t, target, collectFromMatrix(t, target))

			assert.Equal(t, "1440", values["log_rotation_age"])
			assert.Equal(t, "10240", values["log_rotation_size"])

			for _, name := range []string{
				"log_timezone",
				"lc_messages",
				"log_min_messages",
				"log_error_verbosity",
				"log_min_error_statement",
				"log_file_mode",
				"log_checkpoints",
			} {
				assert.NotEmpty(t, values[name],
					"%s decides what a matched= count or a reason=unreadable means, and it "+
						"reads at the floor", name)
			}

			assert.NotContains(t, splitSettingList(values["settings_unavailable"]), "log_rotation_age",
				"none of the eight is superuser-only")
		})
	}
}

func TestMatrixLogTailsCountEnglishSetForTheirRoleAsNotEnglish(t *testing.T) {
	const role = "yc_lang"

	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
			defer cancel()

			loginOnly, err := readLogSettings(ctx, matrixConn(t, matrixTarget(server, matrixRestricted(t))))
			require.NoError(t, err)
			assert.Equal(t, "en_US.utf8", loginOnly.lcMessages, "a LOGIN-only role reads the server's language")
			assert.Equal(t, "configuration file", loginOnly.lcMessagesSource, "and where it was set")
			assert.True(t, loginOnly.english())

			matrixDDL(t, server, "postgres",
				"DROP ROLE IF EXISTS "+role,
				"CREATE ROLE "+role+" LOGIN PASSWORD 'yc-lang-pw'",
				"ALTER ROLE "+role+" SET lc_messages = 'C'")

			t.Cleanup(func() { matrixDDL(t, server, "postgres", "DROP ROLE IF EXISTS "+role) })

			own, err := readLogSettings(ctx, matrixConn(t,
				matrixTarget(server, matrixRole{user: role, password: "yc-lang-pw"})))
			require.NoError(t, err)
			assert.Equal(t, "C", own.lcMessages, "a role's own setting is what its session reads")
			assert.Equal(t, "user", own.lcMessagesSource)

			tail := NewErrors().tail
			tail.settings = own

			rules, ok := tail.readRedaction().(*logRedaction)
			require.True(t, ok)
			assert.True(t, rules.translated, "the role's own language says nothing of the other sessions'")
		})
	}
}

// --- pg_explain.txt ----------------------------------------------------------
//
// Everything below is a fact about PostgreSQL a unit test cannot reach: the version split,
// the executor permission check, what the wire protocol leaves in pg_stat_activity, and
// what auto_explain writes.

const matrixExplainTable = "yc_explain"

// matrixExplainFixture builds the table the estimated modes plan against, in yc_second -
// the database with no pg_stat_statements view, which is also the fallback case.
func matrixExplainFixture(t *testing.T, server matrixServer) {
	t.Helper()

	matrixDDL(t, server, matrixSecondDB,
		"DROP TABLE IF EXISTS "+matrixExplainTable,
		"CREATE TABLE "+matrixExplainTable+" (id int primary key, sku text, note text)",
		"INSERT INTO "+matrixExplainTable+
			" SELECT g, 'SKU-' || g, repeat('x', 16) FROM generate_series(1, 400) g",
		"ANALYZE "+matrixExplainTable)

	t.Cleanup(func() {
		matrixDDL(t, server, matrixSecondDB, "DROP TABLE IF EXISTS "+matrixExplainTable)
	})
}

func matrixConn(t *testing.T, target Target) *Conn {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	conn, err := Connect(ctx, target)
	require.NoError(t, err, "connect to %s", target)

	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	})

	return conn
}

// matrixPlan plans one statement with no parameters through the literal tier's own
// path - PREPARE, the forced custom plan, EXPLAIN EXECUTE and the cleanup - so the
// protocol under test is the one production uses.
func matrixPlan(t *testing.T, conn *Conn, statement string) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	plan, truncated, err := submitPreparedPlan(ctx, conn, "yc_explain_matrix", statement,
		forceCustomPlanSQL, nil)

	assert.False(t, truncated, "the fixture's plans are far under MaxPlanBytes")

	return string(plan), err
}

// matrixGenericPlan submits one candidate through the generic tier's own path: PREPARE,
// the forced generic plan, EXPLAIN EXECUTE with NULLs, and the cleanup.
func matrixGenericPlan(t *testing.T, conn *Conn, name, query string) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	plan, truncated, err := submitPreparedPlan(ctx, conn, name, query, forceGenericPlanSQL,
		nullArguments(inferredParameters(query)))

	assert.False(t, truncated, "the fixture's plans are far under MaxPlanBytes")

	return string(plan), err
}

// matrixLiteralPlan submits one bind record through the literal tier's own path, with
// the record's values rendered as the EXECUTE's arguments.
func matrixLiteralPlan(t *testing.T, conn *Conn, name string, record *bindRecord) (string, error) {
	t.Helper()

	arguments := make([]string, len(record.values))
	for i, v := range record.values {
		arguments[i] = renderArgument(v)
	}

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	plan, truncated, err := submitPreparedPlan(ctx, conn, name, record.query,
		forceCustomPlanSQL, arguments)

	assert.False(t, truncated, "the fixture's plans are far under MaxPlanBytes")

	return string(plan), err
}

// The generic tier has no version gate: the same prepared-statement path on 14 through
// 18, and the plan it returns keeps its parameter symbols on every one of them. The
// contrast case is what makes that assertion mean something - the same EXECUTE, the
// same NULLs, under the default plan_cache_mode, is a custom plan, and a custom plan
// folds "column = NULL" into a plan that never runs.
func TestMatrixExplainGenericTierIsParameterizedOnEveryVersion(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixExplainFixture(t, server)

			target := matrixTargetDB(server, matrixSuperuser(t), matrixSecondDB)
			conn := matrixConn(t, target)

			parameterized := "SELECT * FROM " + matrixExplainTable + " WHERE id = $1 AND sku = $2"

			plan, err := matrixGenericPlan(t, conn, "yc_explain_matrix", parameterized)
			require.NoError(t, err)

			assert.Contains(t, plan, matrixExplainTable)
			assert.Contains(t, plan, "= $1",
				"the parameter symbol, not a folded NULL: a generic plan on 14 and 15 as on 16")
			assert.Contains(t, plan, "= $2")
			assert.Contains(t, plan, "plan_cache_mode = 'force_generic_plan'",
				"SETTINGS prints the forced mode, so the block says how its plan was made")
			assert.NotContains(t, plan, "One-Time Filter: false")

			ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
			defer cancel()

			const contrast = "yc_explain_contrast"

			require.NoError(t, execSimple(ctx, conn, prepareStatement(contrast, parameterized)))

			defer func() { _ = execSimple(ctx, conn, deallocateStatement(contrast)) }()

			custom, _, err := conn.ExecSimple(ctx,
				explainStatement(explainOptions(), executeStatement(contrast, nullArguments(2))), MaxPlanBytes)
			require.NoError(t, err)

			assert.Contains(t, strings.Join(custom, "\n"), "One-Time Filter: false",
				"under the default the NULLs select a custom plan, which is what the forced "+
					"setting exists to prevent")

			// And the session is left as it was found: the setting at its default, the
			// agent's statement gone.
			var mode string
			require.NoError(t, conn.QueryRow(ctx, "SHOW plan_cache_mode").Scan(&mode))
			assert.Equal(t, "auto", mode, "RESET on the way out")

			var leftover int
			require.NoError(t, conn.QueryRow(ctx,
				"SELECT count(*) FROM pg_prepared_statements WHERE name = $1", "yc_explain_matrix").
				Scan(&leftover))
			assert.Zero(t, leftover, "DEALLOCATE on the way out")
		})
	}
}

// A PREPARE the server refuses is the candidate's error, and the session is left as it
// was found. Measured on the way: a parameter whose type nothing constrains is not a
// refusal on this path - PREPARE types it as text - where EXPLAIN (GENERIC_PLAN)
// refused it, so the prepared tier plans strictly more shapes than the option did.
func TestMatrixExplainGenericTierRecordsARefusedPrepare(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			target := matrixTargetDB(server, matrixSuperuser(t), matrixSecondDB)
			conn := matrixConn(t, target)

			_, err := matrixGenericPlan(t, conn, "yc_explain_missing",
				"SELECT * FROM yc_no_such_table WHERE id = $1")
			require.Error(t, err)
			assert.Contains(t, err.Error(), `relation "yc_no_such_table" does not exist`,
				"the server's own refusal, at PREPARE, before any setting was touched")

			ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
			defer cancel()

			var mode string
			require.NoError(t, conn.QueryRow(ctx, "SHOW plan_cache_mode").Scan(&mode))
			assert.Equal(t, "auto", mode)

			// The agent's names only: pgx caches its own prepared statements on this
			// connection, under names of its own.
			var leftover int
			require.NoError(t, conn.QueryRow(ctx,
				"SELECT count(*) FROM pg_prepared_statements WHERE name LIKE 'yc\\_explain\\_%'").
				Scan(&leftover))
			assert.Zero(t, leftover, "a PREPARE that failed left nothing to deallocate")

			untyped, err := matrixGenericPlan(t, conn, "yc_explain_untyped", "SELECT $1")
			require.NoError(t, err, "an unconstrained parameter is typed text, not refused")
			assert.Contains(t, untyped, "Output: $1")
		})
	}
}

func TestMatrixExplainPrivilege(t *testing.T) {
	const reader = "yc_explain_reader"

	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixExplainFixture(t, server)

			selectPlan := "SELECT * FROM " + matrixExplainTable + " WHERE id = 1"

			for _, role := range matrixRoles {
				if role.superuser {
					continue
				}

				conn := matrixConn(t, matrixTargetDB(server, role, matrixSecondDB))

				_, err := matrixPlan(t, conn, selectPlan)

				require.Error(t, err, "%s must not be able to plan an application query", role.user)
				assert.Contains(t, err.Error(), "permission denied",
					"%s: pg_monitor is a statistics grant, not a data one", role.user)
			}

			matrixDDL(t, server, matrixSecondDB,
				"DROP ROLE IF EXISTS "+reader,
				"CREATE ROLE "+reader+" LOGIN PASSWORD 'yc-reader-pw'",
				"GRANT pg_read_all_data TO "+reader)

			t.Cleanup(func() {
				matrixDDL(t, server, matrixSecondDB, "DROP ROLE IF EXISTS "+reader)
			})

			target := matrixTargetDB(server, matrixRole{user: reader, password: "yc-reader-pw"},
				matrixSecondDB)
			conn := matrixConn(t, target)

			plan, err := matrixPlan(t, conn, selectPlan)
			require.NoError(t, err, "pg_read_all_data plans a SELECT")
			assert.Contains(t, plan, matrixExplainTable)

			_, writeErr := matrixPlan(t, conn,
				"UPDATE "+matrixExplainTable+" SET note = 'x' WHERE id = 1")

			require.Error(t, writeErr,
				"EXPLAIN runs the executor's permission checks, so a read-only grant "+
					"cannot plan a write - and the answer is not to grant writes to a "+
					"monitoring role")
			assert.Contains(t, writeErr.Error(), "permission denied")
		})
	}
}

func TestMatrixExplainAutoExplainEntries(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixExplainFixture(t, server)

			for _, tc := range []struct {
				name    string
				verbose string
				analyze string
			}{
				{name: "verbose=off analyze=off", verbose: "off", analyze: "off"},
				{name: "verbose=on analyze=off", verbose: "on", analyze: "off"},
				{name: "verbose=on analyze=on", verbose: "on", analyze: "on"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					tail := matrixExplainTailAtEnd(t, server)

					workload := matrixLogConn(t, server, matrixSecondDB)
					for _, sql := range []string{
						"LOAD 'auto_explain'",
						"SET auto_explain.log_min_duration = 0",
						"SET auto_explain.log_verbose = " + tc.verbose,
						"SET auto_explain.log_analyze = " + tc.analyze,
						"SELECT count(*) FROM " + matrixExplainTable,
					} {
						require.NoError(t, matrixLogExec(t, workload, sql),
							"a session-scoped LOAD needs no compose change and no restart")
					}

					event := matrixExplainUntilStored(t, server, tail)

					assert.Contains(t, event, "Query Text:",
						"present on every version and both verbose states")
					assert.Contains(t, event, matrixExplainTable)

					identifier := planQueryIdentifier(event)

					switch {
					case tc.verbose == "on" && server.major >= 16:
						assert.NotEmpty(t, identifier,
							"the join key the LOGGED mode attaches by")

					default:
						assert.Empty(t, identifier,
							"log_verbose=off anywhere, and PostgreSQL 14/15 even with it "+
								"on, emit no identifier - the mode degrades to unattached "+
								"plans rather than guessing by query text")
					}

					if tc.analyze == "on" {
						assert.Contains(t, event, "actual",
							"log_analyze is what buys timings; it is off by default, which "+
								"is why the mode's default value is authenticity")
					} else {
						assert.NotContains(t, event, "actual time",
							"the default is cost-only")
					}
				})
			}
		})
	}
}

// How the server reads '\' in each kind of string under both standard_conforming_strings
// settings; the redaction keeps what follows only when neither reading runs past the quote.
func TestMatrixStringsBackslashReadings(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			conn := matrixLogConn(t, server, "postgres")

			// Keep the provoked errors out of the server log.
			require.NoError(t, matrixLogExec(t, conn, "SET log_min_messages = fatal"))

			for _, tt := range []struct {
				prefix                        string
				escapesWhenOff, escapesWhenOn bool
			}{
				{"", true, false},
				{"N", true, false},
				{"E", true, true},
				{"B", false, false},
				{"X", false, false},
				{"U&", false, false},
			} {
				statement := "SELECT " + tt.prefix + `'\' AS v`

				for setting, escapes := range map[string]bool{"off": tt.escapesWhenOff, "on": tt.escapesWhenOn} {
					if setting == "off" && server.major >= 19 {
						// From 19 the server refuses off, so only the standard reading exists.
						require.ErrorContains(t, matrixLogExec(t, conn, "SET standard_conforming_strings = off"),
							"SQLSTATE 0A000", "19 refuses standard_conforming_strings = off")

						continue
					}

					require.NoError(t, matrixLogExec(t, conn, "SET standard_conforming_strings = "+setting))

					err := matrixLogExec(t, conn, statement)
					unterminated := err != nil && strings.Contains(err.Error(), "unterminated")
					assert.Equal(t, escapes, unterminated,
						"%s with standard_conforming_strings = %s: %v", statement, setting, err)
				}

				redacted, _ := redactLiterals(statement)
				assert.Equal(t, !tt.escapesWhenOff && !tt.escapesWhenOn, strings.HasSuffix(redacted, " AS v"),
					"%s redacts to %s", statement, redacted)
			}
		})
	}
}

// matrixExplainTailAtEnd opens a tail with the artifact's own matcher, positioned past
// everything already in the log.
// Each plan format auto_explain writes, on every version: the constants replaced, and the
// names and the plan's own figures kept.
func TestMatrixExplainLoggedPlansAreRedacted(t *testing.T) {
	for _, server := range matrixServers {
		requireMatrixLogDir(t, server)

		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixExplainFixture(t, server)

			for _, format := range []string{"text", "json", "xml", "yaml"} {
				t.Run(format, func(t *testing.T) {
					tail := matrixExplainTailAtEnd(t, server)

					workload := matrixLogConn(t, server, matrixSecondDB)
					for _, sql := range []string{
						"LOAD 'auto_explain'",
						"SET auto_explain.log_min_duration = 0",
						"SET auto_explain.log_verbose = on",
						"SET auto_explain.log_format = '" + format + "'",
						"SELECT count(*) FROM " + matrixExplainTable + " WHERE id > 7 AND note <> 'yc-360 plan secret'",
					} {
						require.NoError(t, matrixLogExec(t, workload, sql))
					}

					event := matrixExplainUntilStored(t, server, tail)
					require.Contains(t, event, "yc-360 plan secret", "the server logged the constant")

					written, redacted := loggedPlanRedaction.event([]byte(event), tail.source.format)

					assert.NotContains(t, string(written), "yc-360 plan secret")
					assert.Equal(t, 4, redacted, "two constants in the Query Text and the same two in the plan")
					assert.Contains(t, string(written), matrixExplainTable, "names stay")
					assert.Equal(t, planQueryIdentifier(event), planQueryIdentifier(string(written)),
						"and so does the identifier the LOGGED mode joins by")
				})
			}
		})
	}
}

func matrixExplainTailAtEnd(t *testing.T, server matrixServer) *logTail {
	t.Helper()

	conn := matrixConn(t, matrixTarget(server, matrixMonitor(t)))

	built := newLogTail("pg_explain", explainMatch)
	tail := &built

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	require.True(t, tail.openAtEnd(ctx, conn, SampleContext{
		At: time.Now(), Index: 1, Total: 2, Database: "postgres",
		Redact: func(err error) string { return errorText(err, "") },
	}), "reason=%s log_access=%s", tail.source.reason, tail.source.logAccess())

	t.Cleanup(tail.closeFile)

	return tail
}

func matrixExplainUntilStored(t *testing.T, server matrixServer, tail *logTail) string {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for {
		matrixLogMarker(t, server)

		events, _ := tail.readEvents(context.Background(), nil, time.Time{})
		if len(events) > 0 {
			require.Len(t, events, 1, "one statement ran, so one plan was logged")

			return string(events[0])
		}

		if time.Now().After(deadline) {
			t.Fatal("no auto_explain entry reached the log within the deadline")
		}

		time.Sleep(500 * time.Millisecond)
	}
}

func TestMatrixExplainSurvivesAStatementTimeout(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixExplainFixture(t, server)

			conn := matrixConn(t, matrixTargetDB(server, matrixSuperuser(t), matrixSecondDB))

			ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
			defer cancel()

			runUtilityStatement(ctx, conn, "SET statement_timeout TO '150ms'")

			rows, err := conn.Query(ctx, "SELECT pg_sleep(2)")
			if err == nil {
				for rows.Next() { //nolint:revive // draining is the point
				}

				rows.Close()
				err = rows.Err()
			}

			require.Error(t, err, "the statement was expected to be cancelled")

			assert.Contains(t, err.Error(), "57014",
				"query_canceled, raised by the server rather than by a client deadline - "+
					"a client-context expiry would have closed this connection instead")

			runUtilityStatement(ctx, conn, resetExplainTimeoutSQL)

			plan, planErr := matrixPlan(t, conn,
				"SELECT * FROM "+matrixExplainTable+" WHERE id = 1")

			require.NoError(t, planErr, "the next candidate runs on the same connection")
			assert.Contains(t, plan, matrixExplainTable)
		})
	}
}

func TestMatrixExplainReadsItsOwnOIDForAQuotedRoleName(t *testing.T) {
	const quotedRole = "yc_explain@review.test"

	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixDDL(t, server, matrixSecondDB,
				fmt.Sprintf("DROP ROLE IF EXISTS %q", quotedRole),
				fmt.Sprintf("CREATE ROLE %q LOGIN PASSWORD 'yc-review-pw'", quotedRole),
				fmt.Sprintf("GRANT pg_monitor TO %q", quotedRole))

			t.Cleanup(func() {
				matrixDDL(t, server, matrixSecondDB,
					fmt.Sprintf("DROP ROLE IF EXISTS %q", quotedRole))
			})

			target := matrixTargetDB(server,
				matrixRole{user: quotedRole, password: "yc-review-pw"}, matrixSecondDB)

			conn := matrixConn(t, target)

			ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
			defer cancel()

			facts, err := readExplainFacts(ctx, conn)

			require.NoError(t, err,
				"the whole read, facts included, fails on a role name that needs quoting")
			assert.True(t, facts.read)
			assert.NotEmpty(t, facts.selfOID, "self-exclusion needs the capture role's OID")
			assert.True(t, facts.parameterCapRead,
				"log_parameter_max_length is readable by every role, superuser context or not")
			assert.Equal(t, int64(-1), facts.parameterCap,
				"the default, which is why the literal tier is off until the deployment sets it")

			rows, err := conn.Query(ctx, "SELECT (current_user::text)::regrole::oid::text")
			if err == nil {
				rows.Close()
				err = rows.Err()
			}

			require.Error(t, err,
				"current_user::text::regrole is what this role name breaks; if it stopped "+
					"breaking, PostgreSQL changed and explainFactsSQL can be simplified")
		})
	}
}

// A simple-protocol batch is one activity text, and it was the activity path's one way
// of handing the agent several statements as one. The two sources that remain cannot:
// the statements view records each statement of a batch as its own row, and the
// extended protocol refuses a batch at Parse, so no execute record carries one. The
// multiStatement guard stays as the guard behind both.
func TestMatrixStatementsViewRecordsEachStatementOfABatch(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixExplainFixture(t, server)

			workload := matrixLogConn(t, server, matrixSecondDB)
			require.NoError(t, matrixLogExec(t, workload,
				"SET application_name = 'yc_batch'; SELECT count(*) FROM "+matrixExplainTable+
					" WHERE sku = 'yc-batch'"))

			texts := matrixQuery(t, matrixTarget(server, matrixSuperuser(t)),
				`SELECT string_agg(s.query, E'\n' ORDER BY s.query)
				   FROM pg_stat_statements s
				  WHERE s.query LIKE '%`+matrixExplainTable+`%'
				    AND s.dbid = (SELECT oid FROM pg_catalog.pg_database WHERE datname = $1)`,
				matrixSecondDB)

			require.NotNil(t, texts[0], "the batch's SELECT reached the view")
			assert.Contains(t, *texts[0],
				"SELECT count(*) FROM "+matrixExplainTable+" WHERE sku = $1",
				"the SELECT alone, normalized")
			assert.NotContains(t, *texts[0], "SET application_name",
				"no row carries the batch as one text")

			ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
			defer cancel()

			_, err := workload.ExecParams(ctx,
				"SET application_name = 'yc_batch'; SELECT count(*) FROM "+matrixExplainTable,
				nil, nil, nil, nil).Close()

			require.Error(t, err, "and the extended protocol refuses a batch outright")
			assert.Contains(t, err.Error(), "cannot insert multiple commands")
		})
	}
}

// matrixExecParams runs one statement over the extended protocol, which is what puts an
// execute record with parameters in the log.
func matrixExecParams(t *testing.T, conn *pgconn.PgConn, sql string, args ...string) {
	t.Helper()

	values := make([][]byte, len(args))
	for i, arg := range args {
		values[i] = []byte(arg)
	}

	ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
	defer cancel()

	_, err := conn.ExecParams(ctx, sql, values, nil, nil, nil).Close()
	require.NoError(t, err)
}

// matrixBindRecordUntilLogged reads the tail until an execute record with parameters
// arrives, and returns it parsed.
func matrixBindRecordUntilLogged(
	t *testing.T, server matrixServer, tail *logTail, prefix *linePrefix,
) *bindRecord {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for {
		matrixLogMarker(t, server)

		events, _ := tail.readEvents(context.Background(), nil, time.Time{})

		for _, event := range events {
			entry, ok := parseLogEntry(event, tail.source.format, prefix)
			if !ok {
				continue
			}

			if record, ok := executeRecord(entry); ok {
				return record
			}
		}

		if time.Now().After(deadline) {
			t.Fatal("no execute record with parameters reached the log within the deadline")
		}

		time.Sleep(500 * time.Millisecond)
	}
}

// The literal tier end to end against the server's own log, on every format the tail
// reads. Three facts a unit test cannot reach: the execute record's identifier is the
// one pg_stat_statements carries for the same text, its values decode to what the
// client bound, and a forced custom plan through EXPLAIN EXECUTE plans those values
// and carries the same identifier. stderr needs %Q in log_line_prefix, which is the
// deployment's to set; the test sets it the way a deployment would.
func TestMatrixExplainLiteralTierFromTheLog(t *testing.T) {
	const statement = "SELECT sku FROM " + matrixExplainTable + " WHERE id = $1 AND note <> $2"

	for _, format := range []logFormat{logFormatStderr, logFormatCSV, logFormatJSON} {
		for _, server := range matrixServers {
			requireMatrixLogDir(t, server)

			t.Run(fmt.Sprintf("%s/pg%d", format, server.major), func(t *testing.T) {
				if format == logFormatJSON && server.major < 15 {
					t.Skip(`jsonlog is PostgreSQL 15+: 14 answers "log format \"jsonlog\" is not supported"`)
				}

				matrixExplainFixture(t, server)

				settings := []string{fmt.Sprintf("ALTER SYSTEM SET log_destination = '%s'", format)}
				if format == logFormatStderr {
					settings = append(settings,
						"ALTER SYSTEM SET log_line_prefix = '%m [%p] %q%u@%d %a qid=%Q '")
				}

				matrixDDL(t, server, "postgres", append(settings, "SELECT pg_reload_conf()")...)

				t.Cleanup(func() {
					matrixDDL(t, server, "postgres",
						"ALTER SYSTEM RESET log_destination",
						"ALTER SYSTEM RESET log_line_prefix",
						"SELECT pg_reload_conf()")
				})

				time.Sleep(2 * time.Second)

				tail := matrixExplainTailAtEnd(t, server)
				prefix := compileLinePrefix(tail.settings.logLinePrefix)

				workload := matrixLogConn(t, server, matrixSecondDB)
				for _, sql := range []string{
					"SET log_min_duration_statement = 0",
					"SET log_parameter_max_length = 64",
				} {
					require.NoError(t, matrixLogExec(t, workload, sql),
						"the workload session's own settings; the agent sets neither")
				}

				// The fixture's table is recreated per subtest, and a query identifier
				// hashes the table's OID: the statements view would otherwise still hold
				// the same text under an earlier fixture's identifier.
				matrixDDL(t, server, "postgres",
					"SELECT pg_stat_statements_reset(0, "+
						"(SELECT oid FROM pg_catalog.pg_database WHERE datname = '"+matrixSecondDB+"'), 0)")

				matrixExecParams(t, workload, statement, "42", "it's")

				record := matrixBindRecordUntilLogged(t, server, tail, prefix)

				require.Empty(t, record.reason, "a whole record under a finite cap")
				assert.Equal(t, statement, record.query,
					"the log's own text, which is the text the values are positional for")
				assert.Equal(t, []bindValue{{text: "42"}, {text: "it's"}}, record.values,
					"quotes un-doubled, as the client sent them")

				expected := matrixQuery(t, matrixTarget(server, matrixSuperuser(t)),
					`SELECT s.queryid::text FROM pg_stat_statements s
					  WHERE s.query = $1
					    AND s.dbid = (SELECT oid FROM pg_catalog.pg_database WHERE datname = $2)`,
					statement, matrixSecondDB)

				require.NotNil(t, expected[0], "the shape is in the statements view")
				assert.Equal(t, *expected[0], record.queryID,
					"the identifier the %s record carries is the statements view's: the join key", format)

				conn := matrixConn(t, matrixTargetDB(server, matrixSuperuser(t), matrixSecondDB))

				plan, err := matrixLiteralPlan(t, conn, "yc_explain_matrix_literal", record)
				require.NoError(t, err)

				assert.Contains(t, plan, "id = 42", "a custom plan for the value, not a $1")
				assert.Contains(t, plan, "'it''s'::text")
				assert.Contains(t, plan, "plan_cache_mode = 'force_custom_plan'",
					"the block's own proof of how it was made")
				assert.Contains(t, plan, "Query Identifier: "+record.queryID,
					"the log's text under the log's identifier: queryid_match=true by construction")
				assert.NotContains(t, plan, "$1")

				written, redacted := redactPlan(plan)
				assert.Contains(t, written, "id = <redacted>", "and the file gets neither value")
				assert.Contains(t, written, "'<redacted>'::text")
				assert.Contains(t, written, "Query Identifier: "+record.queryID)
				assert.NotContains(t, written, "id = 42")
				assert.NotContains(t, written, "it''s")
				assert.Equal(t, 2, redacted)

				ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
				defer cancel()

				var mode string
				require.NoError(t, conn.QueryRow(ctx, "SHOW plan_cache_mode").Scan(&mode))
				assert.Equal(t, "auto", mode, "the session setting is restored")

				var leftover int64
				require.NoError(t, conn.QueryRow(ctx,
					`SELECT count(*) FROM pg_prepared_statements WHERE name LIKE 'yc\_explain\_%'`).
					Scan(&leftover))
				assert.Zero(t, leftover, "nothing of the agent's outlives the candidate")

				// The server's own clip marker, which the parser must refuse: an 8-byte cap
				// on a 16-byte value.
				require.NoError(t, matrixLogExec(t, workload, "SET log_parameter_max_length = 8"))
				matrixExecParams(t, workload, statement, "42", "abcdefghijklmnop")

				clipped := matrixBindRecordUntilLogged(t, server, tail, prefix)

				assert.Equal(t, reasonBindTruncated, clipped.reason,
					"a value the server cut at the cap is not a complete parameter set")
				assert.Nil(t, clipped.values, "and none of its values are kept")
			})
		}
	}
}

// The literal tier's gate reads the cap the agent's own connection observes, which a role-level
// setting changes without touching the cluster - the deployment's lever, not the
// agent's, which sets nothing.
func TestMatrixExplainLiteralGateReadsTheObservedCap(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			monitor := matrixMonitor(t)

			t.Cleanup(func() {
				matrixDDL(t, server, "postgres",
					"ALTER ROLE "+monitor.user+" RESET log_parameter_max_length")
			})

			for _, tc := range []struct {
				setting string
				cap     int64
				reason  string
			}{
				{setting: "-1", cap: -1, reason: reasonParameterCapUnbounded},
				{setting: "0", cap: 0, reason: reasonParametersNotLogged},
				{setting: "512", cap: 512, reason: ""},
			} {
				matrixDDL(t, server, "postgres",
					"ALTER ROLE "+monitor.user+" SET log_parameter_max_length = "+tc.setting)

				conn := matrixConn(t, matrixTarget(server, monitor))

				ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)

				facts, err := readExplainFacts(ctx, conn)

				cancel()

				require.NoError(t, err)
				assert.True(t, facts.parameterCapRead)
				assert.Equal(t, tc.cap, facts.parameterCap, "setting %s", tc.setting)
				assert.Equal(t, tc.reason, (&Explain{}).literalGate(facts), "setting %s", tc.setting)
			}
		})
	}
}

// --- the same-host case ------------------------------------------------------

// Every other check in this file runs the suite outside the fixture's containers,
// so the agent is never the database's machine and the verdict is always no. These
// run the suite *inside* the container, which is the one deployment that reaches
// agent_on_db_host=yes: the test binary, built for Linux, is copied in and run there.
func sameHostTarget(t *testing.T) Target {
	t.Helper()

	hostPort := os.Getenv("YC_PG_SAME_HOST")
	if hostPort == "" {
		t.Skip("set YC_PG_SAME_HOST=host:port to run the same-host checks, " +
			"from this test binary copied into the database's container")
	}

	host, portText, ok := strings.Cut(hostPort, ":")
	require.True(t, ok, "YC_PG_SAME_HOST is host:port, got %q", hostPort)

	port, err := strconv.Atoi(portText)
	require.NoError(t, err)

	return Target{
		Host:     host,
		Port:     port,
		Database: envOrDefault("YC_PG_SAME_HOST_DATABASE", "postgres"),
		Username: envOrDefault("YC_PG_SAME_HOST_USER", "yc_monitor"),
		Password: envOrDefault("YC_PG_SAME_HOST_PASSWORD", "yc-monitor-pw"),
		TLS:      TLS{Disabled: true},
	}
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}

func TestSameHostSamplerAnswersYesAndSendsHostData(t *testing.T) {
	sampler := NewSampler(sameHostTarget(t),
		SamplerOptions{Interval: time.Minute, YC360Version: "matrix", Runner: "same-host-runner"})
	t.Cleanup(sampler.Monitor.Close)

	var file bytes.Buffer

	result, err := sampler.Sample(context.Background(), time.Now(), 0, &file, nil)
	require.NoError(t, err)

	t.Logf("same host:\n%s", file.String())

	assert.Equal(t, StatusComplete, result.Status)

	rows := matrixAgentRows(t, file.String())

	require.Equal(t, OnDBHostYes, rows["agent_on_db_host"],
		"the agent shares a machine with the database, so the backend PID is visible here")
	assert.Contains(t, []string{confirmedByBackendPID, confirmedByBackendPIDNSpid}, rows["agent_on_db_host_by"])
	assert.Empty(t, rows["agent_on_db_host_reason"], "a yes carries no reason")
	assert.Equal(t, HostArtifactsCaptured, rows["host_artifacts"])
	assert.Equal(t, "true", rows["host_metrics_available"])
	assert.True(t, result.OnDBHost(), "OnDBHost matches the block's answer")

	assert.NotContains(t, rows, "runner_load1", "top describes this machine where host data is sent")
	assert.NotContains(t, rows, "agent_cpu_pct")

	_, blocks := matrixM3Blocks(t, file.String())
	volumes, ok := blocks["host_volumes"]
	require.True(t, ok, "the sample measures the database's volumes on its host")
	require.Len(t, volumes.rows, 2)

	for i, name := range []string{"data_directory", "wal"} {
		row := volumes.rows[i]
		assert.Equal(t, name, volumes.cell(t, row, "directory"))
		assert.Empty(t, volumes.cell(t, row, "error"), "%s: the agent runs as root in the container", name)

		total := matrixInt(t, volumes.cell(t, row, "total_bytes"))
		assert.Positive(t, total, name)
		assert.LessOrEqual(t, matrixInt(t, volumes.cell(t, row, "used_bytes")), total, name)
	}

	assert.Equal(t, volumes.cell(t, volumes.rows[0], "path")+"/pg_wal", volumes.cell(t, volumes.rows[1], "path"))
}

func TestSameHostSamplerAgreesWithTheFullCapture(t *testing.T) {
	target := sameHostTarget(t)

	fullCapture := collectFromMatrix(t, target)

	sampler := NewSampler(target, SamplerOptions{Interval: time.Minute, Runner: "same-host-runner"})
	t.Cleanup(sampler.Monitor.Close)

	result, err := sampler.Sample(context.Background(), time.Now(), 0, io.Discard, nil)
	require.NoError(t, err)

	assert.Equal(t, OnDBHostYes, fullCapture.AgentOnDBHost)
	assert.Equal(t, HostArtifactsCaptured, fullCapture.HostArtifacts,
		"the full capture sends host files exactly where the answer is yes")

	assert.Equal(t, fullCapture.AgentOnDBHost, result.SameHost.OnDBHost)
	assert.Equal(t, fullCapture.AgentOnDBHostBy, result.SameHost.By)
}

// A statement that reaches the server's statement_timeout is that statement's
// error and nothing more: the client-side deadline sits above the server's, so
// the server answers first and the connection is still there for the next tick.
func TestMatrixSlowStatementFailsWithoutLosingTheConnection(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			t.Parallel()

			conn := matrixConn(t, matrixTarget(server, matrixMonitor(t)))

			stmtCtx, cancel := statementContext(context.Background())
			defer cancel()

			started := time.Now()

			rows, err := conn.Query(stmtCtx, "SELECT pg_sleep($1)",
				(StatementTimeout + 2*time.Second).Seconds())
			if err == nil {
				for rows.Next() { //nolint:revive // draining is the point
				}

				rows.Close()
				err = rows.Err()
			}

			elapsed := time.Since(started)

			require.Error(t, err, "the statement was expected to be cancelled")
			assert.True(t, hasSQLState(err, "57014"),
				"query_canceled from the server, not the client's deadline: %v", err)
			assert.Equal(t, statusTimeout, readStatus(err), "the block it ends says status=TIMEOUT")
			assert.False(t, conn.Lost(), "the connection survives a statement the server cancelled")
			assert.Less(t, elapsed, StatementDeadline, "the server answered before the client deadline")

			probeCtx, probeCancel := statementContext(context.Background())
			defer probeCancel()

			var one int
			require.NoError(t, conn.QueryRow(probeCtx, "SELECT 1").Scan(&one),
				"the next statement runs on the same connection")

			t.Logf("pg%d: cancelled by the server after %s: %v",
				server.major, elapsed.Round(time.Millisecond), err)
		})
	}
}

const matrixSampleHeaderWindow = 2 * time.Second

// matrixHeaderBlock is one sample block: its two header lines and its body's lines.
type matrixHeaderBlock struct {
	capture string
	sample  string
	body    []string
}

func matrixSampleHeaderBlocks(t *testing.T, artifact string) []matrixHeaderBlock {
	t.Helper()

	var (
		blocks  []matrixHeaderBlock
		current *matrixHeaderBlock
	)

	lines := strings.Split(strings.TrimSuffix(artifact, "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]

		switch {
		case strings.HasPrefix(line, "# capture_id="):
			require.Less(t, i+1, len(lines), "a capture line is followed by its sample line")
			require.True(t, strings.HasPrefix(lines[i+1], "# sample_id="), "a capture line is followed by its sample line")

			blocks = append(blocks, matrixHeaderBlock{capture: line, sample: lines[i+1]})
			current = &blocks[len(blocks)-1]
			i++

		case strings.HasPrefix(line, "#"):
			current = nil

		case current != nil:
			current.body = append(current.body, line)
		}
	}

	return blocks
}

// matrixListTruncated is the truncated= a sample line must carry: true where any
// <list>_written is below its <list>_total, false on a block without such a pair.
func matrixListTruncated(t *testing.T, fields map[string]string) string {
	t.Helper()

	truncated := false

	for key, written := range fields {
		list, ok := strings.CutSuffix(key, "_written")
		if !ok {
			continue
		}

		total, ok := fields[list+"_total"]
		if !ok {
			continue
		}

		writtenRows, err := strconv.Atoi(written)
		require.NoError(t, err, key)

		totalRows, err := strconv.Atoi(total)
		require.NoError(t, err, list+"_total")

		truncated = truncated || writtenRows < totalRows
	}

	return strconv.FormatBool(truncated)
}

// Every periodic file's sample blocks carry the capture line and the sample line on a real
// server, for every role, and the other files keep their one line.
func TestMatrixSampleHeader(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				target := matrixTarget(server, role)
				target.ID = fmt.Sprintf("matrix-pg%d", server.major)

				ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
				defer cancel()

				conn, err := Connect(ctx, target)
				require.NoError(t, err)

				var versionNum string
				require.NoError(t, conn.QueryRow(ctx, "SELECT current_setting('server_version_num')").Scan(&versionNum))
				require.NoError(t, conn.Close(ctx))

				t.Chdir(t.TempDir())

				slowQueries := NewSlowQueries()
				slowQueries.Interval = time.Second

				window := &Window{
					Duration: matrixSampleHeaderWindow,
					Target:   target,
					Collectors: []Collector{
						NewMetadata(target, "matrix", time.Now(), ""),
						Sessions{Interval: time.Second},
						Health{Interval: time.Second},
						XIDAge{Interval: time.Second},
						Replication{Interval: time.Second},
						Memory{Interval: time.Second},
						Capacity{Interval: time.Second},
						slowQueries,
						NonDefaultSettings{Interval: time.Second},
						Bloat{Interval: time.Second},
						IndexUsage{Interval: time.Second},
						Tablespaces{Interval: time.Second},
					},
				}

				var capture map[string]string

				for _, result := range window.Run(context.Background()) {
					name := result.Artifact.Name
					require.Equal(t, StatusComplete, result.Status, name)

					text := matrixArtifactText(t, result)
					blocks := matrixSampleHeaderBlocks(t, text)

					if !result.Artifact.Periodic() {
						assert.Empty(t, blocks, "%s keeps its one header line", name)
						assert.Contains(t, text, "\ntarget_id,"+target.ID+"\n",
							"%s names the same target in its target block", name)

						continue
					}

					require.NotEmpty(t, blocks, name)

					for i, block := range blocks {
						assert.Equal(t, blocks[0].capture, block.capture, "%s block %d: one capture line in a file", name, i)
						assert.Contains(t, block.capture, fmt.Sprintf(" v=%d ", artifactVersion(result.Artifact)), name)

						run := headerFields(t, block.capture)
						delete(run, "v")

						if capture == nil {
							capture = run
						}

						assert.Equal(t, capture, run, "%s block %d: the run, target and server are every file's", name, i)

						fields := headerFields(t, block.sample)
						assert.Equal(t, statusOK, fields["status"], "%s block %d: %s", name, i, block.sample)
						assert.NotContains(t, fields, "error", "%s block %d", name, i)
						assert.Equal(t, matrixListTruncated(t, fields), fields["truncated"],
							"%s block %d: truncated says whether a list left out rows its total counts", name, i)
						assert.Equal(t, strconv.Itoa(len(block.body)-1), fields["rows"],
							"%s block %d: rows= is the body's data rows", name, i)

						sampleID, err := strconv.Atoi(fields["sample_id"])
						require.NoError(t, err)
						assert.GreaterOrEqual(t, sampleID, 1)
						assert.LessOrEqual(t, sampleID, result.SamplesExpected)

						ts, err := time.Parse(timestampLayout, fields["ts"])
						require.NoError(t, err)
						start, err := time.Parse(timestampLayout, fields["start_ts"])
						require.NoError(t, err, "%s block %d: every block here ran a statement", name, i)
						end, err := time.Parse(timestampLayout, fields["end_ts"])
						require.NoError(t, err)

						assert.False(t, start.Before(ts), "%s block %d: the statement starts after the sample's clock read", name, i)
						assert.False(t, end.Before(start), "%s block %d", name, i)

						duration, err := strconv.ParseInt(fields["duration_ms"], 10, 64)
						require.NoError(t, err)
						assert.InDelta(t, end.Sub(start).Milliseconds(), duration, 1,
							"%s block %d: duration_ms is end_ts less start_ts, to the millisecond", name, i)
						assert.Less(t, time.Duration(duration)*time.Millisecond, StatementDeadline, "%s block %d", name, i)
					}
				}

				fields := capture

				_, err = uuid.Parse(fields["capture_id"])
				require.NoError(t, err, "capture_id is a UUID")
				assert.Equal(t, target.ID, fields["target_id"])
				assert.Equal(t, "postgres", fields["engine"])
				assert.Equal(t, versionNum, fields["engine_version"], "the server's server_version_num")
				assert.Equal(t, target.Database, fields["db"])
				assert.NotEmpty(t, fields["dbid"])
			})
		}
	}
}

// matrixM3Block is one block of an M3 sample: its sample line's keys, and its columns
// and rows, or a text block's body.
type matrixM3Block struct {
	header  map[string]string
	columns []string
	rows    [][]string
	text    string
}

func (b matrixM3Block) cell(t *testing.T, row []string, column string) string {
	t.Helper()

	i := slices.Index(b.columns, column)
	require.GreaterOrEqual(t, i, 0, "no column %s in %v", column, b.columns)

	return row[i]
}

// values reads a key,value block.
func (b matrixM3Block) values(t *testing.T) map[string]string {
	t.Helper()

	require.Equal(t, []string{"key", "value"}, b.columns)

	values := map[string]string{}
	for _, row := range b.rows {
		values[row[0]] = row[1]
	}

	return values
}

// matrixM3Sample runs one cycle of a new sampler for target. It returns the cycle's
// result, its blocks by source in file order, and the file.
func matrixM3Sample(t *testing.T, target Target) (dbcore.SampleResult, []string, map[string]matrixM3Block, string) {
	t.Helper()

	sampler := NewSampler(target, SamplerOptions{Interval: time.Minute, YC360Version: "matrix", Runner: "matrix-runner"})
	defer sampler.Monitor.Close()

	var file bytes.Buffer

	result, err := sampler.Sample(context.Background(), time.Now(), 0, &file, nil)
	require.NoError(t, err)

	sources, blocks := matrixM3Blocks(t, file.String())

	return result, sources, blocks, file.String()
}

// matrixM3Blocks returns a sample's blocks by source, and the sources in file order.
func matrixM3Blocks(t *testing.T, file string) ([]string, map[string]matrixM3Block) {
	t.Helper()

	var sources []string

	blocks := map[string]matrixM3Block{}

	for _, block := range matrixSampleHeaderBlocks(t, file) {
		header := headerFields(t, block.sample)

		if headerFields(t, block.capture)["format"] == "text" {
			sources = append(sources, header["source"])
			blocks[header["source"]] = matrixM3Block{header: header, text: strings.Join(block.body, "\n")}

			continue
		}

		require.NotEmpty(t, block.body, "%s: every block has its column line", header["source"])

		records, err := csv.NewReader(strings.NewReader(strings.Join(block.body, "\n"))).ReadAll()
		require.NoError(t, err, header["source"])

		sources = append(sources, header["source"])
		blocks[header["source"]] = matrixM3Block{header: header, columns: records[0], rows: records[1:]}
	}

	return sources, blocks
}

// matrixM3Sources are the blocks of a connected cycle, in file order. A run's first
// sample has the text block where the statement block listed a statement, and ends
// with host_volumes where the agent block answered yes: on Linux the matrix's host
// sees its containers' backends.
func matrixM3Sources(standby, texts, onDBHost bool) []string {
	sources := []string{
		"pg_metadata_target", "agent", "pg_metadata_server", m3LogSource, "pg_stat_database",
		"pg_stat_activity_counts", "pg_locks_waits", "pg_prepared_xacts", "health_check",
		"pg_stat_activity_by_application", "pg_stat_replication",
	}

	if standby {
		sources = append(sources, "pg_wal_replay", "pg_stat_wal_receiver")
	}

	sources = append(sources, "pg_replication_slots", "pg_ls_waldir", "pg_stat_statements_info", "pg_stat_statements")

	if texts {
		sources = append(sources, "pg_stat_statements_text")
	}

	if onDBHost {
		sources = append(sources, "host_volumes")
	}

	return sources
}

// matrixAnsweredYes reports whether a sample's agent block says the agent shares a
// machine with the database.
func matrixAnsweredYes(t *testing.T, blocks map[string]matrixM3Block) bool {
	t.Helper()

	return blocks["agent"].values(t)["agent_on_db_host"] == OnDBHostYes
}

func matrixRoleOID(t *testing.T, server matrixServer, role string) string {
	t.Helper()

	return *matrixQuery(t, matrixTarget(server, matrixSuperuser(t)),
		`SELECT oid::text FROM pg_catalog.pg_roles WHERE rolname = $1`, role)[0]
}

func TestMatrixSamplerReadsEveryBlock(t *testing.T) {
	for _, server := range matrixServers {
		for _, role := range matrixRoles {
			if role.superuser {
				continue
			}

			t.Run(fmt.Sprintf("pg%d/%s", server.major, role.user), func(t *testing.T) {
				chain := matrixHoldBlockingChain(t, server)
				defer chain.release()

				result, sources, blocks, file := matrixM3Sample(t, matrixTarget(server, role))

				t.Logf("pg%d/%s:\n%s", server.major, role.user, file)

				assert.Equal(t, StatusComplete, result.Status)
				assert.Equal(t, 1, result.SamplesWritten)
				assert.Equal(t, matrixM3Sources(false, role.monitor, matrixAnsweredYes(t, blocks)), sources,
					"a primary's sample has no standby reads, texts only where statements were listed, "+
						"and host volumes only on the database's host")

				for source, block := range blocks {
					assert.Equal(t, statusOK, block.header["status"], "%s: %s", source, block.header["error"])
				}

				facts := blocks["pg_metadata_server"].values(t)
				assert.True(t, strings.HasPrefix(facts["server_version_num"], strconv.Itoa(server.major)))
				assert.Equal(t, "false", facts["is_in_recovery"])
				assert.NotEmpty(t, facts["postmaster_start_time"])
				assert.NotEmpty(t, facts["bgwriter_stats_reset"])
				assert.Equal(t, strconv.FormatBool(role.monitor), facts["has_pg_read_all_stats"])
				assert.Equal(t, "on", facts["track_activities"])

				unavailable := splitSettingList(facts["settings_unavailable"])
				assert.Equal(t, server.major < 16, slices.Contains(unavailable, "reserved_connections"),
					"reserved_connections arrived in 16")
				assert.Equal(t, !role.monitor, slices.Contains(unavailable, "data_directory"),
					"pg_monitor reads every setting")

				for _, name := range unavailable {
					assert.Empty(t, facts[name], "%s is listed as unavailable and written empty", name)
				}

				assertMatrixM3Activity(t, role, blocks)
				assertMatrixM3Statements(t, server, role, blocks)

				health := blocks["health_check"]
				assert.GreaterOrEqual(t, matrixInt(t, health.header["monitoring_user_sessions"]), 1,
					"the held connection is one of the monitoring user's sessions")
				assert.Equal(t, "-1", health.header["monitoring_user_limit"])
				assert.Equal(t, "1", health.header["attempts_made"])
				assert.Equal(t, "0", health.header["attempts_not_made"])
				require.Len(t, health.rows, 1, "the first attempt connected and answered")

				attempt := health.rows[0]
				assert.NotEmpty(t, health.cell(t, attempt, "connect_ms"))
				assert.NotEmpty(t, health.cell(t, attempt, "query_ms"))

				for _, column := range []string{"connect_error", "connect_message", "query_error"} {
					assert.Empty(t, health.cell(t, attempt, column), column)
				}

				waldir := blocks["pg_ls_waldir"]
				if role.monitor {
					require.Len(t, waldir.rows, 1)
					assert.Positive(t, matrixInt(t, waldir.cell(t, waldir.rows[0], "wal_files")))
					assert.Positive(t, matrixInt(t, waldir.cell(t, waldir.rows[0], "wal_bytes")))
				} else {
					assert.Equal(t, reasonPermissionDenied, waldir.header["reason"])
					assert.Empty(t, waldir.rows)
				}

				databases := blocks["pg_stat_database"]
				assert.Equal(t, databases.header["databases_total"], databases.header["databases_written"])
				assert.Equal(t, "false", databases.header["truncated"])
				assert.Equal(t, "0", databases.cell(t, databases.rows[0], "datid"), "the shared objects' row")

				logBlock := blocks[m3LogSource]
				if role.monitor {
					assert.Equal(t, LogAccessDirect, logBlock.header["log_access"])
					assert.Equal(t, "0", logBlock.header["matched"], "the first cycle opens the log at its end")
					assert.True(t, strings.HasPrefix(logBlock.header["log_path"], matrixLogDir(server)))
				} else {
					assert.Equal(t, reasonUnresolved, logBlock.header["reason"], "no setting names the log to this role")
					assert.NotContains(t, logBlock.header, "matched")
				}
			})
		}
	}
}

func matrixInt(t *testing.T, value string) int {
	t.Helper()

	n, err := strconv.Atoi(value)
	require.NoError(t, err)

	return n
}

func matrixSeconds(t *testing.T, value string) float64 {
	t.Helper()

	seconds, err := strconv.ParseFloat(value, 64)
	require.NoError(t, err, "%q is a number of seconds", value)

	return seconds
}

// assertMatrixM3Activity checks the session reads against the blocking chain: a
// blocker idle in its transaction and a waiter on its row lock, both the superuser's.
func assertMatrixM3Activity(t *testing.T, role matrixRole, blocks map[string]matrixM3Block) {
	t.Helper()

	counts := blocks["pg_stat_activity_counts"]
	require.Len(t, counts.rows, 1)

	count := func(column string) int { return matrixInt(t, counts.cell(t, counts.rows[0], column)) }

	locks := blocks["pg_locks_waits"]
	require.Len(t, locks.rows, 1)
	assert.GreaterOrEqual(t, matrixInt(t, locks.cell(t, locks.rows[0], "blocked")), 1,
		"pg_locks needs no privilege, so every role sees the waiter")
	assert.Positive(t, matrixSeconds(t, locks.cell(t, locks.rows[0], "max_block_wait_seconds")))

	byApplication := blocks["pg_stat_activity_by_application"]

	if !role.monitor {
		assert.GreaterOrEqual(t, count("hidden"), 2, "the chain's two sessions are another role's")
		assert.Zero(t, count("total"), "a session whose type is hidden is in no count")
		assert.Empty(t, counts.cell(t, counts.rows[0], "oldest_txn_age_seconds"))
		assert.Empty(t, byApplication.rows, "a LOGIN-only role cannot tell another role's client backends")
		assert.Equal(t, "0", byApplication.header["groups_total"])

		return
	}

	assert.Zero(t, count("hidden"))
	assert.GreaterOrEqual(t, count("total"), 2)
	assert.GreaterOrEqual(t, count("w_lock"), 1, "the waiter")
	assert.GreaterOrEqual(t, count("idle_in_txn"), 1, "the blocker")
	assert.Equal(t, count("active"),
		count("w_cpu")+count("w_lock")+count("w_io")+count("w_latch")+count("w_client")+count("w_other"),
		"the wait split adds up to active")
	assert.Positive(t, matrixSeconds(t, counts.cell(t, counts.rows[0], "oldest_txn_age_seconds")))
	assert.NotEmpty(t, counts.cell(t, counts.rows[0], "oldest_txn_state"))
	assert.Positive(t, matrixSeconds(t, counts.cell(t, counts.rows[0], "longest_query_seconds")))

	var chainRow []string

	for _, row := range byApplication.rows {
		assert.NotEqual(t, role.user, byApplication.cell(t, row, "usename"), "the monitoring user's sessions are left out")

		if byApplication.cell(t, row, "application_name") == matrixChainAppName {
			chainRow = row
		}
	}

	require.NotNil(t, chainRow, "the chain's group")
	assert.Equal(t, "postgres", byApplication.cell(t, chainRow, "usename"))
	assert.Equal(t, "2", byApplication.cell(t, chainRow, "total"))
	assert.Equal(t, byApplication.header["groups_total"], byApplication.header["groups_written"])
}

func assertMatrixM3Statements(t *testing.T, server matrixServer, role matrixRole, blocks map[string]matrixM3Block) {
	t.Helper()

	info := blocks["pg_stat_statements_info"]
	assert.Len(t, info.rows, 1, "the extension is 1.9 or later on every server of the matrix")
	assert.NotContains(t, info.header, "reason")

	statements := blocks["pg_stat_statements"]
	assert.Equal(t, "public", statements.header["extension_schema"])
	assert.Equal(t, "true", statements.header["library_loaded"])

	wantOptional := "toplevel"
	if server.major >= 17 {
		wantOptional = "stats_since,toplevel"
	}

	assert.Equal(t, wantOptional, statements.header["optional_columns"])
	assert.Equal(t, statements.header["statements_written"], strconv.Itoa(len(statements.rows)))

	if !role.monitor {
		assert.Empty(t, statements.rows, "another role's statement has no queryid for this role, and its own are left out")
		assert.Positive(t, matrixInt(t, statements.header["statements_hidden"]))
		assert.NotContains(t, blocks, "pg_stat_statements_text", "no statement is listed, so no text is pending")

		return
	}

	assert.Equal(t, "0", statements.header["statements_hidden"])
	require.NotEmpty(t, statements.rows, "the superuser's statements")

	assertMatrixM3TextsMatchTheStatements(t, statements, blocks["pg_stat_statements_text"])

	own := matrixRoleOID(t, server, role.user)

	for _, row := range statements.rows {
		assert.NotEqual(t, own, statements.cell(t, row, "userid"), "the monitoring user's statements are left out")
		assert.Contains(t, []string{"true", "false"}, statements.cell(t, row, "toplevel"))
		assert.Equal(t, server.major >= 17, statements.cell(t, row, "stats_since") != "")
		assert.NotEmpty(t, statements.cell(t, row, "queryid"))
		assert.NotEmpty(t, statements.cell(t, row, "dbid"))
	}
}

// statementKey returns a statement block's or a text block's row's key.
func (b matrixM3Block) statementKey(t *testing.T, row []string) string {
	t.Helper()

	return strings.Join([]string{
		b.cell(t, row, "queryid"), b.cell(t, row, "userid"), b.cell(t, row, "dbid"), b.cell(t, row, "toplevel"),
	}, "/")
}

// assertMatrixM3TextsMatchTheStatements checks that a run's first sample read the
// text of every listed statement, by its whole key.
func assertMatrixM3TextsMatchTheStatements(t *testing.T, statements, texts matrixM3Block) {
	t.Helper()

	var listed, read []string

	for _, row := range statements.rows {
		listed = append(listed, statements.statementKey(t, row))
	}

	for _, row := range texts.rows {
		read = append(read, texts.statementKey(t, row))
		assert.LessOrEqual(t, utf8.RuneCountInString(texts.cell(t, row, "query")), m3MaxQueryText+len("..."))
	}

	assert.Equal(t, statusOK, texts.header["status"], texts.header["error"])
	assert.ElementsMatch(t, listed, read, "one text for each listed statement, found by its whole key")
	assert.Equal(t, strconv.Itoa(len(texts.rows)), texts.header["rows"])
	assert.Contains(t, texts.header, "redacted")
}

func TestMatrixSamplerSendsEachTextUntilTheServerHasIt(t *testing.T) {
	const value = "yc-m3-literal-value"

	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			matrixDDL(t, server, "postgres",
				"CREATE TABLE yc_m3_text_check (note text DEFAULT '"+value+"')",
				"DROP TABLE yc_m3_text_check")

			sampler := NewSampler(matrixTarget(server, matrixMonitor(t)),
				SamplerOptions{Interval: time.Minute, Runner: "matrix-runner"})
			defer sampler.Monitor.Close()

			var first bytes.Buffer

			result, err := sampler.Sample(context.Background(), time.Now(), 0, &first, nil)
			require.NoError(t, err)
			require.Equal(t, StatusComplete, result.Status)

			assert.NotContains(t, first.String(), value)

			_, blocks := matrixM3Blocks(t, first.String())
			statements, texts := blocks["pg_stat_statements"], blocks["pg_stat_statements_text"]
			assertMatrixM3TextsMatchTheStatements(t, statements, texts)

			sent := map[string]bool{}
			found := false

			for _, row := range texts.rows {
				sent[texts.statementKey(t, row)] = true

				query := texts.cell(t, row, "query")
				if strings.HasPrefix(query, "CREATE TABLE yc_m3_text_check") {
					found = true

					assert.Contains(t, query, "'<redacted>'", "a utility statement keeps its literal, which is replaced")
				}
			}

			if statements.header["truncated"] == "false" {
				assert.True(t, found, "every statement is listed, the CREATE TABLE included")
			}

			sampler.Uploaded(result, true)

			var second bytes.Buffer

			_, err = sampler.Sample(context.Background(), time.Now(), 0, &second, nil)
			require.NoError(t, err)

			_, blocks = matrixM3Blocks(t, second.String())

			later := blocks["pg_stat_statements_text"]
			for _, row := range later.rows {
				assert.False(t, sent[later.statementKey(t, row)], "an acknowledged text is not sent again: %v", row)
			}
		})
	}
}

func TestMatrixSamplerStatementBlocksFollowTheExtension(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			target := matrixTargetDB(server, matrixSuperuser(t), matrixSecondDB)

			defer matrixDDL(t, server, matrixSecondDB,
				"DROP EXTENSION IF EXISTS pg_stat_statements",
				"DROP VIEW IF EXISTS public.pg_stat_statements",
				"ALTER DATABASE "+matrixSecondDB+" RESET search_path",
				"DROP SCHEMA IF EXISTS "+matrixExtSchema)

			_, _, blocks, _ := matrixM3Sample(t, target)
			for _, source := range []string{"pg_stat_statements", "pg_stat_statements_info", "pg_stat_statements_text"} {
				assert.Equal(t, reasonExtensionAbsent, blocks[source].header["reason"], source)
				assert.Equal(t, statusOK, blocks[source].header["status"], source)
			}

			matrixDDL(t, server, matrixSecondDB,
				"CREATE SCHEMA "+matrixExtSchema,
				"CREATE EXTENSION pg_stat_statements SCHEMA "+matrixExtSchema)

			_, _, blocks, _ = matrixM3Sample(t, target)
			for _, source := range []string{"pg_stat_statements", "pg_stat_statements_info", "pg_stat_statements_text"} {
				assert.Equal(t, reasonNotInSearchPath, blocks[source].header["reason"], source)
			}

			assert.Equal(t, matrixExtSchema, blocks["pg_stat_statements"].header["extension_schema"])
			assert.Equal(t, "true", blocks["pg_stat_statements"].header["schema_usage"])

			matrixDDL(t, server, matrixSecondDB,
				"CREATE VIEW public.pg_stat_statements AS SELECT 1::bigint AS queryid",
				"ALTER DATABASE "+matrixSecondDB+" SET search_path = public, "+matrixExtSchema)

			_, _, blocks, _ = matrixM3Sample(t, target)
			for _, source := range []string{"pg_stat_statements", "pg_stat_statements_info"} {
				assert.Equal(t, statusOK, blocks[source].header["status"], source)
				assert.NotContains(t, blocks[source].header, "reason",
					"%s: a view of the same name earlier in the search path is not the extension", source)
			}

			assert.Contains(t, blocks["pg_stat_statements"].header["optional_columns"], "toplevel")

			matrixDDL(t, server, matrixSecondDB,
				"DROP VIEW public.pg_stat_statements",
				"ALTER DATABASE "+matrixSecondDB+" RESET search_path",
				"DROP EXTENSION pg_stat_statements",
				"CREATE EXTENSION pg_stat_statements",
				"REVOKE EXECUTE ON FUNCTION pg_stat_statements(boolean) FROM PUBLIC",
				"REVOKE SELECT ON pg_stat_statements_info FROM PUBLIC")

			_, _, blocks, _ = matrixM3Sample(t, matrixTargetDB(server, matrixMonitor(t), matrixSecondDB))
			for _, source := range []string{"pg_stat_statements", "pg_stat_statements_info", "pg_stat_statements_text"} {
				assert.Equal(t, statusOK, blocks[source].header["status"], "%s: %s", source, blocks[source].header["error"])
				assert.Equal(t, reasonPermissionDenied, blocks[source].header["reason"],
					"%s: asked first, so the server refuses nothing", source)
			}

			matrixDDL(t, server, matrixSecondDB,
				"DROP EXTENSION pg_stat_statements",
				"CREATE EXTENSION pg_stat_statements VERSION '1.8'")

			matrixQuery(t, matrixTargetDB(server, matrixMonitor(t), matrixSecondDB), "SELECT 'yc_360_matrix_m3_1_8'")

			_, _, blocks, file := matrixM3Sample(t, target)
			t.Logf("pg%d at 1.8:\n%s", server.major, file)

			statements := blocks["pg_stat_statements"]
			assert.Equal(t, statusOK, statements.header["status"], statements.header["error"])
			assert.Equal(t, "1.8", statements.header["extension_version"])
			assert.NotContains(t, statements.header, "reason")
			assert.Empty(t, statements.header["optional_columns"], "1.8 has neither toplevel nor stats_since")
			require.NotEmpty(t, statements.rows, "yc_monitor's statement")

			for _, row := range statements.rows {
				assert.Empty(t, statements.cell(t, row, "toplevel"), "the key has three parts at 1.8")
				assert.Empty(t, statements.cell(t, row, "stats_since"))
				assert.NotEmpty(t, statements.cell(t, row, "total_exec_time"))
			}

			assertMatrixM3TextsMatchTheStatements(t, statements, blocks["pg_stat_statements_text"])

			assert.Equal(t, reasonViewAbsent, blocks["pg_stat_statements_info"].header["reason"])
		})
	}
}

var matrixLSN = regexp.MustCompile(`^[0-9A-F]+/[0-9A-F]+$`)

func TestMatrixSamplerOnAStandby(t *testing.T) {
	port := os.Getenv("YC_PG_STANDBY_PORT")
	if port == "" {
		t.Skip("set YC_PG_STANDBY_PORT to the port of pg17's standby (compose profile replica, " +
			"after the replication role and pg_hba line its comment names) to run the standby reads")
	}

	primary := matrixServer{major: 17, port: 15417}
	standby := matrixServer{major: 17, port: matrixInt(t, port)}

	// A standby reports where the primary's WAL ends once the primary has sent some
	// since it connected: write a record, and wait for it to arrive.
	matrixQuery(t, matrixTarget(primary, matrixSuperuser(t)), `SELECT pg_create_restore_point('yc_matrix_standby')::text`)
	require.Eventually(t, func() bool {
		return *matrixQuery(t, matrixTarget(standby, matrixSuperuser(t)),
			`SELECT (latest_end_lsn IS NOT NULL)::text FROM pg_catalog.pg_stat_wal_receiver`)[0] == "true"
	}, ModuleDeadline, 100*time.Millisecond, "the standby never reported where the primary's WAL ends")

	for _, role := range matrixRoles {
		if role.superuser {
			continue
		}

		t.Run("standby/"+role.user, func(t *testing.T) {
			result, sources, blocks, file := matrixM3Sample(t, matrixTarget(standby, role))

			t.Logf("standby/%s:\n%s", role.user, file)

			assert.Equal(t, StatusComplete, result.Status)

			// The texts block follows the statement block: the texts of its rows, or its reason=.
			statements := blocks["pg_stat_statements"]
			assert.Equal(t, matrixM3Sources(true, len(statements.rows) > 0 || statements.header["reason"] != "",
				matrixAnsweredYes(t, blocks)), sources)

			for source, block := range blocks {
				assert.Equal(t, statusOK, block.header["status"], "%s: %s", source, block.header["error"])
			}

			assert.Equal(t, "true", blocks["pg_metadata_server"].values(t)["is_in_recovery"])

			replay := blocks["pg_wal_replay"]
			require.Len(t, replay.rows, 1)
			assert.Regexp(t, matrixLSN, replay.cell(t, replay.rows[0], "receive_lsn"))
			assert.Regexp(t, matrixLSN, replay.cell(t, replay.rows[0], "replay_lsn"))
			assert.GreaterOrEqual(t, matrixSeconds(t, replay.cell(t, replay.rows[0], "replay_delay_seconds")), 0.0)

			receiver := blocks["pg_stat_wal_receiver"]
			require.Len(t, receiver.rows, 1, "the standby streams from pg17")

			if role.monitor {
				assert.Equal(t, "streaming", receiver.cell(t, receiver.rows[0], "status"))
				assert.Equal(t, "5432", receiver.cell(t, receiver.rows[0], "sender_port"))
				assert.Regexp(t, matrixLSN, receiver.cell(t, receiver.rows[0], "latest_end_lsn"))
				assert.GreaterOrEqual(t, matrixSeconds(t, receiver.cell(t, receiver.rows[0], "last_msg_age_seconds")), 0.0)
			} else {
				assert.Equal(t, make([]string, len(receiver.columns)), receiver.rows[0],
					"a role without pg_read_all_stats gets the row with every column empty")
			}
		})
	}

	t.Run("primary/yc_monitor", func(t *testing.T) {
		_, _, blocks, file := matrixM3Sample(t, matrixTarget(primary, matrixMonitor(t)))

		t.Logf("primary:\n%s", file)

		senders := blocks["pg_stat_replication"]
		require.Len(t, senders.rows, 1)
		assert.Equal(t, "streaming", senders.cell(t, senders.rows[0], "state"))
		assert.GreaterOrEqual(t, matrixInt(t, senders.cell(t, senders.rows[0], "lag_bytes")), 0)

		slots := blocks["pg_replication_slots"]
		require.Len(t, slots.rows, 1)
		assert.Equal(t, "yc_replica_slot", slots.cell(t, slots.rows[0], "slot_name"))
		assert.Equal(t, "true", slots.cell(t, slots.rows[0], "active"))
		assert.GreaterOrEqual(t, matrixInt(t, slots.cell(t, slots.rows[0], "retained_bytes")), 0)
	})
}

func TestMatrixSamplerReadsWALSendersAndSlots(t *testing.T) {
	for _, server := range matrixServers {
		t.Run(fmt.Sprintf("pg%d", server.major), func(t *testing.T) {
			defer matrixCreateSlot(t, server, matrixPlainSlot, false)()
			defer matrixCreateSlot(t, server, matrixReservedSlot, true)()
			defer matrixStartWALSender(t, server)()

			for _, role := range matrixRoles {
				if role.superuser {
					continue
				}

				t.Run(role.user, func(t *testing.T) {
					_, _, blocks, _ := matrixM3Sample(t, matrixTarget(server, role))

					senders := blocks["pg_stat_replication"]
					require.Len(t, senders.rows, 1)

					sender := senders.rows[0]
					assert.Positive(t, matrixInt(t, senders.cell(t, sender, "pid")))
					assert.Equal(t, matrixWALSenderName, senders.cell(t, sender, "application_name"))

					if role.monitor {
						assert.Equal(t, "streaming", senders.cell(t, sender, "state"))
						assert.NotEmpty(t, senders.cell(t, sender, "client_addr"))
					} else {
						for _, column := range []string{"client_addr", "state", "replay_lag_seconds", "lag_bytes"} {
							assert.Empty(t, senders.cell(t, sender, column), "%s is masked for a LOGIN-only role", column)
						}
					}

					slots := blocks["pg_replication_slots"]
					require.Len(t, slots.rows, 2)

					for _, slot := range slots.rows {
						assert.Equal(t, "physical", slots.cell(t, slot, "slot_type"))
						assert.Equal(t, "false", slots.cell(t, slot, "active"))

						switch slots.cell(t, slot, "slot_name") {
						case matrixReservedSlot:
							assert.Equal(t, "reserved", slots.cell(t, slot, "wal_status"))
							assert.GreaterOrEqual(t, matrixInt(t, slots.cell(t, slot, "retained_bytes")), 0)

						case matrixPlainSlot:
							assert.Empty(t, slots.cell(t, slot, "wal_status"), "a slot that never reserved WAL")
							assert.Empty(t, slots.cell(t, slot, "retained_bytes"))

						default:
							t.Errorf("unexpected slot %v", slot)
						}
					}
				})
			}
		})
	}
}

func TestMatrixSamplerLogErrorLines(t *testing.T) {
	for _, format := range []logFormat{logFormatStderr, logFormatCSV, logFormatJSON} {
		for _, server := range matrixServers {
			requireMatrixLogDir(t, server)

			t.Run(fmt.Sprintf("%s/pg%d", format, server.major), func(t *testing.T) {
				if format == logFormatJSON && server.major < 15 {
					t.Skip(`jsonlog is PostgreSQL 15+: 14 answers "log format \"jsonlog\" is not supported"`)
				}

				matrixDeadlockTable(t, server)

				if format != logFormatStderr {
					matrixDDL(t, server, "postgres",
						fmt.Sprintf("ALTER SYSTEM SET log_destination = '%s'", format),
						"SELECT pg_reload_conf()")

					t.Cleanup(func() {
						matrixDDL(t, server, "postgres",
							"ALTER SYSTEM RESET log_destination", "SELECT pg_reload_conf()")
					})

					time.Sleep(2 * time.Second)
				}

				monitor := matrixTarget(server, matrixMonitor(t))

				sampler := NewSampler(monitor, SamplerOptions{Interval: time.Minute, Runner: "matrix-runner"})
				defer sampler.Monitor.Close()

				cycle := func() matrixM3Block {
					t.Helper()

					var file bytes.Buffer

					result, err := sampler.Sample(context.Background(), time.Now(), 0, &file, nil)
					require.NoError(t, err)
					sampler.Uploaded(result, true)

					_, blocks := matrixM3Blocks(t, file.String())
					block := blocks[m3LogSource]
					require.Equal(t, statusOK, block.header["status"], block.header["error"])
					require.Equal(t, string(format), block.header["log_format"])
					require.Equal(t, LogAccessDirect, block.header["log_access"])

					return block
				}

				assert.Equal(t, "0", cycle().header["matched"], "the first cycle opens the log at its end")

				worker := matrixLogConn(t, server, matrixSecondDB)
				require.Error(t, matrixLogExec(t, worker, "SELECT 'yc-card-4111'::int"))
				require.Error(t, matrixLogExec(t, worker, "SET statement_timeout = '300ms'; SELECT pg_sleep(2)"))
				require.NoError(t, matrixLogExec(t, worker, "RESET statement_timeout"))

				matrixGenerateDeadlock(t, server)

				own := matrixPgConn(t, matrixTargetDB(server, matrixMonitor(t), matrixSecondDB))
				require.Error(t, matrixLogExec(t, own, "SELECT 'yc-monitor-42'::int"))

				// Last, so its arrival says every entry before it has been read. In a relation's
				// name, which is kept where a value is not.
				sentinel := fmt.Sprintf("yc-360 log block %d", time.Now().UnixNano())
				require.Error(t, matrixLogExec(t, worker, fmt.Sprintf(`SELECT 1 FROM "%s"`, sentinel)))

				var (
					lines             []string
					monitoringUser    int
					redacted, matched int
				)

				deadline := time.Now().Add(20 * time.Second)

				for !strings.Contains(strings.Join(lines, "\n"), sentinel) {
					require.False(t, time.Now().After(deadline), "the sentinel never reached the log block:\n%s",
						strings.Join(lines, "\n"))

					block := cycle()

					if block.text != "" {
						lines = append(lines, strings.Split(block.text, "\n")...)
					}

					redacted += matrixInt(t, block.header["redacted"])
					matched += matrixInt(t, block.header["matched"])

					if format != logFormatStderr {
						monitoringUser += matrixInt(t, block.header["monitoring_user_lines"])
					}

					time.Sleep(500 * time.Millisecond)
				}

				written := strings.Join(lines, "\n")
				t.Logf("%s/pg%d:\n%s", format, server.major, written)

				assert.Contains(t, written, "invalid input syntax for type integer")
				assert.Contains(t, written, "canceling statement due to statement timeout")
				assert.Contains(t, written, "deadlock detected", "every entry at ERROR, the deadlock's included")
				assert.NotContains(t, written, "yc-card-4111", "no value the workload quoted is written")
				assert.NotContains(t, written, "pg_sleep", "nor the statement it ran")
				assert.NotContains(t, written, "Process ", "nor the deadlock's report")
				assert.Positive(t, redacted)

				if format == logFormatStderr {
					assert.NotContains(t, written, "STATEMENT:")
					assert.NotContains(t, written, "DETAIL:")
					assert.Equal(t, 2, strings.Count(written, "invalid input syntax for type integer"),
						"a stderr line names no role, so the monitoring role's error is written too")
				} else {
					assert.Equal(t, 1, strings.Count(written, "invalid input syntax for type integer"),
						"the monitoring role's own error is left out")
					assert.Equal(t, 1, monitoringUser)
					assert.Contains(t, written, `"yc_second"`, "the database each record names")
				}

				assert.Len(t, lines, matched, "one line each")
			})
		}
	}
}
