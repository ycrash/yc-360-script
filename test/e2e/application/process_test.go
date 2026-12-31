//go:build e2e

package application

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// tokenArgs captures by token rather than by pid, with the rest of onDemandArgs.
func tokenArgs(token, server, key string) []string {
	return append([]string{
		"-p", token, "-j", javaHome, "-jfrCaptureDuration", "10s", "-k", key, "-s", server,
	}, pingThisMachine...)
}

func TestProcessByTokenCapturesTheMatchingJVM(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	// harness.Run starts yc itself, so no shell's command line holds the token.
	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: append(
		tokenArgs(app.token, srv.URL(), srv.APIKey()), "-processTokens", app.token)})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	requireJavaCapture(t, srv)
	assert.Equal(t, strconv.Itoa(app.pid), meta(harness.Body(t, srv, fakeserver.Receiver, "meta"))["processId"], "meta's processId")
	// processTokens is read only under -m3.
	assert.Contains(t, res.Console, "ProcessTokens is passed without M3 mode.", "the console")
}

func TestProcessByTokenMatchingTwoJVMsCapturesBoth(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	token := "yc.e2e.id=" + filepath.Base(dir) + "-shared"
	first := startJavaWith(t, dir, javaOptions{token: token})
	second := startJavaWith(t, dir, javaOptions{token: token})
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: tokenArgs(token, srv.URL(), srv.APIKey())})

	assert.Equal(t, 0, res.ExitCode, "exit code")

	// Every process the token matches is captured, one after the other, in no fixed order.
	got := captures(srv)
	require.Len(t, got, 2, "captures, by ts")

	var pids []string

	for _, c := range got {
		assert.Equal(t, javaUploads(), c.uploads(), "the uploads of the capture ts=%s", c.ts)
		c.find(t, fakeserver.Fin, "")
		pids = append(pids, meta(c.body(t, "meta"))["processId"])
	}

	assert.ElementsMatch(t, []string{strconv.Itoa(first.pid), strconv.Itoa(second.pid)}, pids, "the captured pids")
	assert.Less(t, got[0].find(t, fakeserver.Fin, "").Seq, got[1].find(t, fakeserver.Receiver, "meta").Seq,
		"the first capture's /yc-fin before the second's meta")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestProcessByTokenMatchingNothingCapturesNothing(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	suffix := make([]byte, 8)
	_, _ = rand.Read(suffix)
	token := "yc-e2e-no-such-token-" + hex.EncodeToString(suffix)

	start := time.Now()
	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: tokenArgs(token, srv.URL(), srv.APIKey())})
	took := time.Since(start)

	// A token that matches nothing is not an error: the agent says so and exits 0.
	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Less(t, took, 10*time.Second, "the run's time")
	assert.Contains(t, res.Console, "failed to find the target process by unique token: "+token, "the console")
	requireStartupAttendanceFirst(t, srv, false)
	assert.Len(t, srv.Requests(), 1, "requests to the server")
	requireNoCaptureDir(t, dir)
	harness.RequireNoViolations(t, srv)
}

func TestProcessThatIsNotRunning(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	app.stop()
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})

	// A pid that names no process is captured anyway: everything but what needs the JVM
	// arrives, and the warning comes only at the end, after the agent's log was sent.
	assert.Equal(t, 0, res.ExitCode, "exit code")

	want := javaUploads()
	for _, dt := range []string{"gc", "td", "jfr"} {
		delete(want, dt)
	}

	assert.Equal(t, want, harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	harness.RequireFinLast(t, srv)

	// hdsub holds the errors instead: jcmd's, which differ between JDKs, and jattach's.
	if _, ok := want["hdsub"]; ok {
		assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "hdsub")),
			fmt.Sprintf("Process %d not found", app.pid), "hdsub")
	}

	assert.Contains(t, res.Console, fmt.Sprintf("Process %d doesn't exist.", app.pid), "the console")
	assert.Contains(t, res.Console, "You have entered non-existent processId", "the console")
	assert.NotContains(t, string(harness.Body(t, srv, fakeserver.Receiver, "agentlog")), "You have entered non-existent processId",
		"the warning in agentlog")
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

func TestProcessByTokenAlsoMatchesTheShellThatStartedTheAgent(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	// A wrapper script's shell, whose command line holds the token too. It records its
	// own pid, and yc's, so that the test can end yc once the shell is gone.
	script := `echo $$ > shell.pid; "$0" "$@" & echo $! > yc.pid; wait`
	shell := harness.Start(t, harness.Command{Bin: "/bin/sh", Dir: dir, Args: append([]string{"-c", script, yc},
		tokenArgs(app.token, srv.URL(), srv.APIKey())...)})

	t.Cleanup(func() {
		if pid := readPid(filepath.Join(dir, "yc.pid")); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	// jattach sends the shell SIGQUIT, which ends dash and macOS's sh but not Linux's bash
	// or busybox's sh, so the shell's end says nothing about the run: the test waits for
	// the second capture's last upload, then for the shell.
	harness.WaitUntil(t, harness.RunTimeout, "two captures, each to its agentlog", func() bool {
		return harness.Uploads(srv, fakeserver.Receiver)["agentlog"] >= 2
	})
	shellEnd := shell.Wait(t, time.Minute)

	got := captures(srv)
	require.Len(t, got, 2, "captures, by ts")

	byPid := map[string]captureRequests{}
	for _, c := range got {
		byPid[meta(c.body(t, "meta"))["processId"]] = c
	}

	jvm, ok := byPid[strconv.Itoa(app.pid)]
	if assert.True(t, ok, "a capture of the JVM, pid %d", app.pid) {
		assert.Equal(t, javaUploads(), jvm.uploads(), "the JVM capture's uploads")
	}

	delete(byPid, strconv.Itoa(app.pid))

	for pid, c := range byPid {
		assert.Equal(t, strconv.Itoa(readPid(filepath.Join(dir, "shell.pid"))), pid, "the other capture's processId, the shell's")
		// The shell's open files are found as its application logs: yc's console among them.
		// A shell the SIGQUIT ended can be gone before its capture looks for them.
		if shellEnd.ExitCode != -1 {
			assert.Positive(t, c.uploads()["applog"], "applog uploads of the shell's capture")
		}
	}

	harness.RequireNoViolations(t, srv)
}

// readPid reads a pid a script wrote to path, or 0.
func readPid(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}

	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))

	return pid
}
