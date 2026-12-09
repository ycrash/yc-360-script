//go:build e2e

package application

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// givenThreadDump stands for a thread dump a user saved; the agent sends it as it is.
const givenThreadDump = "2026-01-02 03:04:05\nFull thread dump given by a test:\n"

// dumpStamp matches the time line the agent writes before each thread dump.
var dumpStamp = regexp.MustCompile(`(?m)^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})\nFull thread dump `)

// threadDumpTimes are the times of a td upload's thread dumps, which all come before its
// first top -H block.
func threadDumpTimes(t *testing.T, td []byte) []time.Time {
	t.Helper()

	dumps, _, _ := strings.Cut(string(td), "\ntop - ")

	var times []time.Time

	for _, m := range dumpStamp.FindAllStringSubmatch(dumps, -1) {
		at, err := time.Parse(time.DateTime, m[1])
		require.NoError(t, err)

		times = append(times, at)
	}

	return times
}

func TestThreadDumpCountFollowsTdCaptureDuration(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	// One run at a time against the one JVM; a dump every 10s.
	for _, tc := range []struct {
		duration string
		dumps    int
	}{{"20s", 2}, {"40s", 4}} {
		t.Run(tc.duration, func(t *testing.T) {
			run := subDir(t, dir, tc.duration)
			srv := harness.StartServer(t, run, fakeserver.Options{})
			res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
				"-tdCaptureDuration", tc.duration)})
			require.Equal(t, 0, res.ExitCode, "yc's exit code")

			times := threadDumpTimes(t, harness.Body(t, srv, fakeserver.Receiver, "td"))
			assert.Len(t, times, tc.dumps, "thread dumps in the td upload")

			for i := 1; i < len(times); i++ {
				assert.GreaterOrEqual(t, times[i].Sub(times[i-1]), 10*time.Second, "the time from dump %d to dump %d", i, i+1)
			}

			harness.RequireNoViolations(t, srv)
		})
	}
}

func TestThreadDumpGivenByPathOrCommand(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	given := filepath.Join(dir, "given-td.txt")
	require.NoError(t, os.WriteFile(given, []byte(givenThreadDump), 0o600))

	// One run at a time against the one JVM.
	t.Run("an absolute -tdPath", func(t *testing.T) {
		run := subDir(t, dir, "path")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-tdPath", given)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		assert.Equal(t, givenThreadDump, string(harness.Body(t, srv, fakeserver.Receiver, "td")), "the td upload")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("-tdCaptureCmd", func(t *testing.T) {
		run := subDir(t, dir, "command")
		marker := filepath.Join(run, "script-ran")
		script := writeScript(t, run, "find-td.sh", fmt.Sprintf("echo \"$pid $(pwd)\" > %s\necho %s\n", marker, given))

		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-tdCaptureCmd", script)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		ran, err := os.ReadFile(marker)
		require.NoError(t, err, "the script's marker")

		fields := strings.Fields(string(ran))
		require.Len(t, fields, 2, "the script's pid and working directory, %q", ran)
		assert.Equal(t, strconv.Itoa(app.pid), fields[0], "the pid the script was given")
		assert.Regexp(t, `^yc-\d{4}-`, filepath.Base(fields[1]), "the script's working directory")

		assert.Equal(t, givenThreadDump, string(harness.Body(t, srv, fakeserver.Receiver, "td")), "the td upload")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("a relative -tdPath", func(t *testing.T) {
		run := subDir(t, dir, "relative")
		require.NoError(t, os.WriteFile(filepath.Join(run, "given-td.txt"), []byte(givenThreadDump), 0o600))

		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-tdPath", "given-td.txt")})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// The path is read from the capture's directory, where the file is not, and a
		// live capture is sent in its place.
		assert.Contains(t, res.Console, `failed to copy thread dump from "given-td.txt"`, "yc's console")
		assert.Len(t, threadDumpTimes(t, harness.Body(t, srv, fakeserver.Receiver, "td")), 3, "thread dumps in the td upload")
		harness.RequireNoViolations(t, srv)
	})
}
