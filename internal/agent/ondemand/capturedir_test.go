package ondemand

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/agent/common"
	"yc-agent/internal/capture"
	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/capture/executils"
	"yc-agent/internal/capture/mysql"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/config"
	"yc-agent/internal/fakeserver"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// chdirTo makes dir the working directory until the test ends.
func chdirTo(t *testing.T, dir string) {
	t.Helper()

	previous, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { os.Chdir(previous) })
}

// stubCaptures replaces every task FullCapture starts with one that calls run with
// the task's endpoint and returns at once.
func stubCaptures(t *testing.T, run func(endpoint string)) {
	t.Helper()

	previous := goCapture
	t.Cleanup(func() { goCapture = previous })

	goCapture = func(endpoint string, _ func(string, chan capture.Result), _ ...capture.Task) chan capture.Result {
		run(endpoint)

		c := make(chan capture.Result, 1)
		c <- capture.Result{}

		return c
	}
}

// sameDir reports whether a and b name the same directory, whichever symbolic links
// lead to them.
func sameDir(t *testing.T, a, b string) bool {
	t.Helper()

	resolvedA, err := filepath.EvalSymlinks(a)
	require.NoError(t, err)

	resolvedB, err := filepath.EvalSymlinks(b)
	require.NoError(t, err)

	return resolvedA == resolvedB
}

func TestFullCaptureUnderM3RemovesOnlyADirectoryItCreated(t *testing.T) {
	for _, tt := range []struct {
		name         string
		createDir    bool
		deleteDirs   bool
		wantDirAfter bool
	}{
		{"created, with -d", true, true, false},
		{"created, without -d", true, false, true},
		{"the caller's, with -d", false, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := fakeserver.Start(t, fakeserver.Options{})
			useFakeServer(t, srv)
			config.GlobalConfig.M3 = true
			config.GlobalConfig.DeferDelete = tt.deleteDirs
			config.GlobalConfig.Postgres, config.GlobalConfig.MySQL = nil, nil

			startDir, otherDir := t.TempDir(), t.TempDir()
			chdirTo(t, startDir)

			// Directories named as FullCapture's own would be, which under -m3 it does not
			// create, in both working directories.
			now := time.Now()
			var timestampDirs []string

			for _, parent := range []string{startDir, otherDir} {
				for i := range 3 {
					name := filepath.Join(parent, "yc-"+common.FormatAgentTimestamp(now.Add(time.Duration(i)*time.Second)))
					require.NoError(t, os.Mkdir(name, 0o777))
					timestampDirs = append(timestampDirs, name)
				}
			}

			var endpoints []string

			stubCaptures(t, func(endpoint string) {
				endpoints = append(endpoints, endpoint)
				require.NoError(t, os.Chdir(otherDir), "another part of the agent changes the working directory")
			})

			dir := filepath.Join(t.TempDir(), "yc-db-capture")
			if !tt.createDir {
				require.NoError(t, os.Mkdir(dir, 0o777))
			}

			FullCapture(0, "", false, "", "", CaptureOptions{Dir: dir, CreateDir: tt.createDir})

			if tt.wantDirAfter {
				assert.FileExists(t, filepath.Join(dir, "meta-info.txt"), "the capture writes into the directory it is given")
			} else {
				assert.NoDirExists(t, dir, "removed once the capture has ended")
			}

			for _, name := range timestampDirs {
				assert.DirExists(t, name)
			}

			cwd, err := os.Getwd()
			require.NoError(t, err)
			assert.True(t, sameDir(t, otherDir, cwd), "the capture does not change the working directory back: %s", cwd)

			assert.Equal(t, map[string]int{"meta": 1}, receiverUploads(srv))
			assert.NotEmpty(t, endpoints)

			for _, endpoint := range endpoints {
				assert.NotContains(t, endpoint, "target_id", "an application capture names no database")
			}

			assert.Empty(t, srv.Violations())
		})
	}
}

func TestAnActionUnderM3WritesInADirectoryOfItsOwn(t *testing.T) {
	for _, tt := range []struct {
		name         string
		deleteDirs   bool
		wantDirAfter bool
	}{
		{"with -d", true, false},
		{"without -d", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := fakeserver.Start(t, fakeserver.Options{})
			useFakeServer(t, srv)
			config.GlobalConfig.M3 = true
			config.GlobalConfig.DeferDelete = tt.deleteDirs
			config.GlobalConfig.StoragePath = t.TempDir()
			config.GlobalConfig.Postgres, config.GlobalConfig.MySQL = nil, nil

			start := t.TempDir()
			chdirTo(t, start)
			stubCaptures(t, func(string) {})

			FullCapture(0, "", false, "", "")

			dirs, err := filepath.Glob(filepath.Join(config.GlobalConfig.StoragePath, "yc-api-*"))
			require.NoError(t, err)

			if tt.wantDirAfter {
				require.Len(t, dirs, 1, "the capture's directory under storagePath")
				assert.FileExists(t, filepath.Join(dirs[0], "meta-info.txt"), "the capture writes into its directory")
			} else {
				assert.Empty(t, dirs, "removed once the capture has ended")
			}

			entries, err := os.ReadDir(start)
			require.NoError(t, err)
			assert.Empty(t, entries, "files in the agent's working directory")

			assert.Equal(t, map[string]int{"meta": 1}, receiverUploads(srv))
			assert.Empty(t, srv.Violations())
		})
	}
}

// captureUnreachableDatabase configures a one-second capture of a postgres target whose
// port nothing listens on, uploading to the fake server it returns.
func captureUnreachableDatabase(t *testing.T, password string) *fakeserver.Server {
	t.Helper()

	srv, target := unreachableTarget(t, password)
	config.GlobalConfig.MySQL = nil
	config.GlobalConfig.Postgres = &config.Postgres{DBTarget: target}

	return srv
}

func captureUnreachableMySQL(t *testing.T, password string) *fakeserver.Server {
	t.Helper()

	srv, target := unreachableTarget(t, password)
	config.GlobalConfig.Postgres = nil
	config.GlobalConfig.MySQL = &config.MySQL{DBTarget: target}

	return srv
}

// unreachableTarget starts the fake server for a one-shot database capture and returns a
// target with a one-second window on a port nothing listens on.
func unreachableTarget(t *testing.T, password string) (*fakeserver.Server, config.DBTarget) {
	t.Helper()

	srv := fakeserver.Start(t, fakeserver.Options{TargetID: "orders-primary", Secrets: []string{password}})
	useFakeServer(t, srv)
	config.GlobalConfig.M3 = false
	config.GlobalConfig.DeferDelete = true
	config.GlobalConfig.StoragePath = ""

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	window := config.Duration(time.Second)

	previousPing := executils.Ping
	executils.Ping = nil
	t.Cleanup(func() { executils.Ping = previousPing })

	return srv, config.DBTarget{
		ID: "orders-primary", Host: "127.0.0.1", Port: port, Database: "orders_db",
		Username: "ycrash_monitor", Password: password, CaptureDuration: &window,
	}
}

func TestADatabaseCaptureStartedByHandNamesItsTargetOnEveryRequest(t *testing.T) {
	srv := captureUnreachableDatabase(t, "s3cr3t-do-not-log")

	start := t.TempDir()
	chdirTo(t, start)

	FullCapture(0, "", false, "", "")

	uploads := receiverUploads(srv)
	for _, dt := range []string{"meta", "pgMeta", "pgSessions", "agentlog"} {
		assert.Equal(t, 1, uploads[dt], "the capture uploads %s once", dt)
	}

	assert.Zero(t, uploads["pgErrors"], "pg_errors.txt holds only log entries, and with no connection none was read")
	assert.Zero(t, uploads["pgLogHistory"], "a capture with no incident time writes no log history")

	var fins int

	for _, r := range srv.Requests() {
		assert.Equal(t, []string{"orders-primary"}, r.Query["target_id"], "%s %s names the target", r.Path, r.DT)

		if r.Path == string(fakeserver.Fin) {
			fins++
		}
	}

	assert.Equal(t, 1, fins)
	assert.Empty(t, srv.Violations())

	cwd, err := os.Getwd()
	require.NoError(t, err)
	assert.True(t, sameDir(t, start, cwd), "the capture leaves the working directory alone: %s", cwd)

	entries, err := os.ReadDir(start)
	require.NoError(t, err)
	assert.Empty(t, entries, "the capture's directory is removed with -d")
}

func TestADatabaseCaptureWritesTheM3CyclesAnswerWhereItCannotCheck(t *testing.T) {
	srv := captureUnreachableDatabase(t, "s3cr3t-do-not-log")
	chdirTo(t, t.TempDir())

	FullCapture(0, "", false, "", "", CaptureOptions{PostgresLastKnown: postgres.LastKnown{
		SameHost: dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: "title_mismatch"},
	}})

	metadata := uploadedBodies(t, srv, "pgMeta")
	require.Len(t, metadata, 1)
	assert.Contains(t, metadata[0], "agent_on_db_host,no\nagent_on_db_host_by,carried\n")
	assert.Empty(t, srv.Violations())
}

func TestAMySQLCaptureWritesTheM3CyclesAnswerWhereItCannotCheck(t *testing.T) {
	srv := captureUnreachableMySQL(t, "s3cr3t-do-not-log")
	chdirTo(t, t.TempDir())

	FullCapture(0, "", false, "", "", CaptureOptions{MySQLLastKnown: mysql.LastKnown{
		SameHost: dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: "no_server_process"},
	}})

	metadata := uploadedBodies(t, srv, "myMeta")
	require.Len(t, metadata, 1)
	assert.Contains(t, metadata[0], "agent_on_db_host,no\nagent_on_db_host_by,carried\n")
	assert.Empty(t, srv.Violations())
}

// uploadedBodies returns the body of each upload srv received under dataType.
func uploadedBodies(t *testing.T, srv *fakeserver.Server, dataType string) []string {
	t.Helper()

	var bodies []string

	for _, r := range srv.Requests() {
		if r.Path == string(fakeserver.Receiver) && r.DT == dataType {
			body, err := r.Body()
			require.NoError(t, err)

			bodies = append(bodies, string(body))
		}
	}

	return bodies
}

func TestADatabaseCaptureForAnIncidentUploadsTheLogBeforeIt(t *testing.T) {
	srv := captureUnreachableDatabase(t, "s3cr3t-do-not-log")
	chdirTo(t, t.TempDir())

	incident := time.Date(2026, 12, 6, 9, 30, 0, 0, time.Local)
	ProcessDatabase(incident, false, "")

	history := uploadedBodies(t, srv, "pgLogHistory")
	require.Len(t, history, 1)
	assert.Contains(t, history[0], "source=pg_log_history")
	assert.Empty(t, srv.Violations())
}

func TestAMySQLCaptureForAnIncidentUploadsTheLogBeforeIt(t *testing.T) {
	srv := captureUnreachableMySQL(t, "s3cr3t-do-not-log")
	chdirTo(t, t.TempDir())

	FullCapture(0, "", false, "", "")
	assert.Empty(t, uploadedBodies(t, srv, "myLogHistory"), "a capture with no incident time writes no log history")

	ProcessDatabase(time.Date(2026, 12, 6, 9, 30, 0, 0, time.Local), false, "")

	history := uploadedBodies(t, srv, "myLogHistory")
	require.Len(t, history, 1)
	assert.Contains(t, history[0], "source=my_log_history")
	assert.Empty(t, srv.Violations())
}

func TestAnOnlyCaptureWritesInItsOwnDirectoryAndPacksIt(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{})
	useFakeServer(t, srv)
	config.GlobalConfig.M3 = false
	config.GlobalConfig.OnlyCapture = true
	config.GlobalConfig.DeferDelete = true
	config.GlobalConfig.StoragePath = ""
	config.GlobalConfig.Postgres, config.GlobalConfig.MySQL = nil, nil

	start := t.TempDir()
	chdirTo(t, start)

	var during []string

	stubCaptures(t, func(string) {
		cwd, err := os.Getwd()
		require.NoError(t, err)
		during = append(during, cwd)
	})

	FullCapture(0, "", false, "", "")

	entries, err := os.ReadDir(start)
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the packed capture is left")

	packed := entries[0].Name()
	require.True(t, strings.HasPrefix(packed, "yc-") && strings.HasSuffix(packed, ".zst"), packed)

	require.NotEmpty(t, during)

	for _, cwd := range during {
		assert.True(t, sameDir(t, start, cwd), "the tasks run in the agent's working directory: %s", cwd)
	}

	assert.Empty(t, srv.Requests(), "-onlyCapture sends nothing")
}

// receiverUploads counts the uploads to ycrash-receiver by dt.
func receiverUploads(srv *fakeserver.Server) map[string]int {
	uploads := map[string]int{}

	for _, r := range srv.Requests() {
		if r.Path == string(fakeserver.Receiver) {
			uploads[r.DT]++
		}
	}

	return uploads
}
