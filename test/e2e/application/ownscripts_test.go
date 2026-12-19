//go:build e2e

package application

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// edFiles are the fileName= of srv's ed uploads.
func edFiles(srv *fakeserver.Server) []string {
	var names []string

	for _, r := range harness.RequestsTo(srv, fakeserver.Receiver) {
		if r.DT == "ed" {
			names = append(names, r.Query.Get("fileName"))
		}
	}

	return names
}

func TestOwnScriptsExtendedData(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	// One run at a time against the one JVM.
	t.Run("a script writing into the folder", func(t *testing.T) {
		run := subDir(t, dir, "folder")
		data := subDir(t, run, "eddata")
		require.NoError(t, os.WriteFile(filepath.Join(data, "stale.txt"), []byte("left from before\n"), 0o600))
		script := writeScript(t, run, "ed.sh", fmt.Sprintf("echo first > %[1]s/first.txt\necho second > %[1]s/second.txt\n", data))

		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-edScript", script, "-edDataFolder", data)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// Every file in the folder is sent, the one from before the run too. The script's
		// own log, empty here, is not.
		assert.ElementsMatch(t, []string{"ed-first.txt", "ed-second.txt", "ed-stale.txt"}, edFiles(srv), "ed uploads by fileName")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("the docs' sample, which reads its folder from $1", func(t *testing.T) {
		run := subDir(t, dir, "sample")
		data := subDir(t, run, "eddata")
		marker := filepath.Join(run, "script-ran")
		// With no argument the sample writes at the root, so the file's name is unique
		// and it is removed after the test.
		output := "yc-e2e-ed-" + filepath.Base(dir) + ".txt"
		t.Cleanup(func() { _ = os.Remove(filepath.Join("/", output)) })
		script := writeScript(t, run, "ed.sh", fmt.Sprintf("OUTPUT_DIR=$1\necho \"ed args: $#\" > %s\necho data > \"$OUTPUT_DIR/%s\"\n", marker, output))

		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-edScript", script, "-edDataFolder", data)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		ran, err := os.ReadFile(marker)
		require.NoError(t, err, "the script's marker")
		assert.Equal(t, "ed args: 0\n", string(ran), "the arguments the script was given")
		assert.NotContains(t, edFiles(srv), "ed-"+output, "ed uploads by fileName")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("a script that fails", func(t *testing.T) {
		run := subDir(t, dir, "fails")
		data := subDir(t, run, "eddata")
		script := writeScript(t, run, "ed.sh", fmt.Sprintf("echo first > %s/first.txt\nexit 1\n", data))

		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-edScript", script, "-edDataFolder", data)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// What the script wrote before it failed is not sent.
		assert.Contains(t, res.Console, "ExtendedData: error while executing custom script", "yc's console")
		assert.Empty(t, edFiles(srv), "ed uploads by fileName")
		harness.RequireNoViolations(t, srv)
	})
}

func TestOwnScriptsCaptureCmd(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	pid := strconv.Itoa(app.pid)

	// script writes into run's marker the pid it was given in its environment, then its
	// arguments, and its working directory into run/script.wd.
	script := func(t *testing.T, run string) (path, marker string) {
		t.Helper()

		marker = filepath.Join(run, "script-ran")

		return writeScript(t, run, "capture.sh", fmt.Sprintf("echo \"$pid $*\" >> %s\npwd > %s/script.wd\n", marker, run)), marker
	}

	// One agent at a time against the one JVM.
	t.Run("on demand", func(t *testing.T) {
		run := subDir(t, dir, "ondemand")
		path, marker := script(t, run)
		srv := harness.StartServer(t, run, fakeserver.Options{})

		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append([]string{
			"-p", app.token, "-captureCmd", path, "-j", javaHome, "-jfrCaptureDuration", "10s", "-k", srv.APIKey(), "-s", srv.URL(),
		}, pingThisMachine...)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// On demand never reads captureCmd: the full capture runs instead.
		assert.NoFileExists(t, marker, "the script's marker")
		requireJavaCapture(t, srv)
	})

	t.Run("API", func(t *testing.T) {
		run := subDir(t, dir, "api")
		path, marker := script(t, run)
		srv := harness.StartServer(t, run, fakeserver.Options{})
		agent, url := startAPI(t, run, srv, "-captureCmd", path)

		reply := action(t, url, map[string]any{"key": srv.APIKey(), "actions": []string{"capture " + pid}, "waitFor": true}, nil)
		agent.Stop(t, syscall.SIGTERM)

		assert.Equal(t, float64(0), reply.Body["Code"], "the reply's Code, with Msg %q", reply.Body["Msg"])

		ran, err := os.ReadFile(marker)
		require.NoError(t, err, "the script's marker")
		assert.Equal(t, pid+" \n", string(ran), "the pid the script was given")

		// The script runs in the agent's directory: no capture directory exists yet.
		wd, err := os.ReadFile(filepath.Join(run, "script.wd"))
		require.NoError(t, err)
		realRun, err := filepath.EvalSymlinks(run)
		require.NoError(t, err)
		assert.Equal(t, realRun, strings.TrimSpace(string(wd)), "the script's working directory")

		// The script replaces the capture.
		assert.Empty(t, harness.RequestsTo(srv, fakeserver.Receiver), "requests to /ycrash-receiver")
		assert.Empty(t, harness.RequestsTo(srv, fakeserver.Fin), "requests to /yc-fin")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("M3", func(t *testing.T) {
		run := subDir(t, dir, "m3")
		path, marker := script(t, run)
		finReply := fmt.Sprintf(`{"actions":["capture %s"]}`, pid)
		srv := harness.StartServer(t, run, fakeserver.Options{Replies: map[fakeserver.Endpoint][]fakeserver.Reply{
			fakeserver.M3Fin: {{Body: &finReply}, {}},
		}})

		// The micrometrics FAQ's form: the pid as the script's argument.
		agent := startM3(t, run, app, srv, "-captureCmd", path+" $pid")
		harness.WaitUntil(t, m3Timeout, "the script's marker", func() bool {
			_, err := os.Stat(marker)
			return err == nil
		})
		waitForFins(t, srv, 2)
		agent.Stop(t, syscall.SIGTERM)

		ran, err := os.ReadFile(marker)
		require.NoError(t, err)
		assert.Equal(t, pid+" "+pid+"\n", string(ran), "the pid the script was given, in its environment and as its argument")
		requireRanInCaptureDir(t, run, filepath.Join(run, "script.wd"))

		assert.Empty(t, harness.RequestsTo(srv, fakeserver.Receiver), "requests to /ycrash-receiver")
		assert.Empty(t, harness.RequestsTo(srv, fakeserver.Fin), "requests to /yc-fin")
		harness.RequireNoViolations(t, srv)
	})
}

func TestOwnScriptsCmdTimeoutDoesNotStopACaptureScript(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	given := filepath.Join(dir, "given-td.txt")
	require.NoError(t, os.WriteFile(given, []byte(givenThreadDump), 0o600))

	// The script runs past -cmdTimeout before it prints the path.
	script := writeScript(t, dir, "slow-td.sh", "sleep 12\necho "+given+"\n")

	start := time.Now()
	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
		"-tdCaptureCmd", script, "-cmdTimeout", "5s")})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	// The script ran in full: the path it prints last was sent.
	assert.GreaterOrEqual(t, time.Since(start), 12*time.Second, "how long the run took")
	assert.Equal(t, givenThreadDump, string(harness.Body(t, srv, fakeserver.Receiver, "td")), "the td upload")
	assert.NotContains(t, res.Console, "slow-td.sh was stopped", "yc's console")
	harness.RequireNoViolations(t, srv)
}

func TestOwnScriptsCmdTimeoutStopsAHangingJDKTool(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	// A JDK whose jcmd hangs. exec, so that the timeout's kill reaches the sleep.
	jdk := subDir(t, dir, "hanging-jdk")
	bin := subDir(t, jdk, "bin")
	writeScript(t, bin, "jcmd", "exec sleep 300\n")
	require.NoError(t, os.Symlink(filepath.Join(javaHome, "bin", "java"), filepath.Join(bin, "java")))

	args := onDemandArgs(app, srv.URL(), srv.APIKey())
	for i, a := range args {
		if a == "-j" {
			args[i+1] = jdk
		}
	}

	start := time.Now()
	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: append(args, "-cmdTimeout", "10s")})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	assert.Less(t, time.Since(start), 2*time.Minute, "how long the run took")
	assert.Contains(t, res.Console, "jcmd was stopped because it ran longer than -cmdTimeout (10s), so its data was not captured. "+
		"Increase -cmdTimeout to give it more time.", "yc's console")
	// The system properties come through jattach instead.
	assert.Contains(t, harness.Uploads(srv, fakeserver.Receiver), "hdsub", "uploads to /ycrash-receiver by dt")
	assert.NotContains(t, res.Console, "panic:", "yc's console")
	harness.RequireNoViolations(t, srv)
}

// requireRanInCaptureDir fails the test unless the working directory a script wrote into
// file is a capture directory, yc-<ts>/, in run.
func requireRanInCaptureDir(t *testing.T, run, file string) {
	t.Helper()

	data, err := os.ReadFile(file)
	require.NoError(t, err, "the working directory the script wrote")

	realRun, err := filepath.EvalSymlinks(run)
	require.NoError(t, err)

	wd := strings.TrimSpace(string(data))
	assert.Equal(t, realRun, filepath.Dir(wd), "the script's working directory's parent")
	assert.Regexp(t, `^yc-\d{4}-`, filepath.Base(wd), "the script's working directory")
}

func TestOwnScriptsRelativePaths(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	// runAgent runs the agent once from run against the JVM, without JFR, with args added.
	runAgent := func(t *testing.T, run string, args ...string) (*fakeserver.Server, harness.Result) {
		t.Helper()

		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(append(onDemandArgs(app, srv.URL(), srv.APIKey()),
			"-jfrEnabled=false"), args...)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")
		harness.RequireNoViolations(t, srv)

		return srv, res
	}

	// One run at a time against the one JVM.
	t.Run("capture commands printing a relative path", func(t *testing.T) {
		run := subDir(t, dir, "commands")
		sources := map[string][]byte{"gc": []byte(givenGCLog), "td": []byte(givenThreadDump), "hd": smallHeapDump}

		// Each command copies its file into its working directory and prints the copy's name.
		var args []string

		for kind, data := range sources {
			source := filepath.Join(run, kind+".source")
			require.NoError(t, os.WriteFile(source, data, 0o600))

			script := writeScript(t, run, kind+".sh", fmt.Sprintf("pwd > %[1]s/%[2]s.wd\ncp %[3]s given.%[2]s\necho given.%[2]s\n",
				run, kind, source))
			args = append(args, "-"+kind+"CaptureCmd", script)
		}

		srv, _ := runAgent(t, run, args...)

		for kind := range sources {
			requireRanInCaptureDir(t, run, filepath.Join(run, kind+".wd"))
		}

		// The printed names are read from the commands' working directory.
		assert.Equal(t, givenGCLog, string(harness.Body(t, srv, fakeserver.Receiver, "gc")), "the gc upload")
		assert.Equal(t, givenThreadDump, string(harness.Body(t, srv, fakeserver.Receiver, "td")), "the td upload")

		heap := harness.RequestsTo(srv, fakeserver.HeapReceiver)
		require.Len(t, heap, 1, "requests to /yc-receiver-heap")
		body, err := heap[0].Body()
		require.NoError(t, err)

		r, err := zstd.NewReader(nil)
		require.NoError(t, err)
		defer r.Close()

		unpacked, err := r.DecodeAll(body, nil)
		require.NoError(t, err, "unpacking the heap dump")
		assert.Equal(t, smallHeapDump, unpacked, "the heap dump, unpacked")
	})

	t.Run("an extended-data folder named relative to the script", func(t *testing.T) {
		run := subDir(t, dir, "script-folder")
		script := writeScript(t, run, "ed.sh", fmt.Sprintf("pwd > %s/ed.wd\nmkdir -p out\necho data > out/data.txt\n", run))

		srv, _ := runAgent(t, run, "-edScript", script, "-edDataFolder", "out")

		requireRanInCaptureDir(t, run, filepath.Join(run, "ed.wd"))
		assert.Equal(t, []string{"ed-data.txt"}, edFiles(srv), "ed uploads by fileName")
	})

	t.Run("an extended-data folder named relative to the launch directory", func(t *testing.T) {
		run := subDir(t, dir, "launch-folder")
		data := subDir(t, run, "eddata")
		require.NoError(t, os.WriteFile(filepath.Join(data, "before.txt"), []byte("left from before\n"), 0o600))
		script := writeScript(t, run, "ed.sh", fmt.Sprintf("echo new > %s/new.txt\n", data))

		srv, _ := runAgent(t, run, "-edScript", script, "-edDataFolder", "eddata")

		// The folder is read in the capture's directory, where the agent creates one of that name.
		assert.FileExists(t, filepath.Join(data, "new.txt"), "the file the script wrote")
		assert.Empty(t, edFiles(srv), "ed uploads by fileName")
	})

	t.Run("an extended-data script named relative to the launch directory", func(t *testing.T) {
		run := subDir(t, dir, "relative-script")
		data := subDir(t, run, "eddata")
		writeScript(t, run, "ed.sh", fmt.Sprintf("echo data > %s/data.txt\n", data))

		srv, res := runAgent(t, run, "-edScript", "./ed.sh", "-edDataFolder", data)

		// The script is looked for in the directory the agent starts in.
		assert.Regexp(t, `Extended data script path "\./ed\.sh" adjusted to ".*/relative-script/ed\.sh"`, res.Console, "yc's console")
		assert.Equal(t, []string{"ed-data.txt"}, edFiles(srv), "ed uploads by fileName")
	})

	t.Run("a capture command named relative to the launch directory", func(t *testing.T) {
		run := subDir(t, dir, "relative-command")
		marker := filepath.Join(run, "script-ran")
		writeScript(t, run, "gc.sh", fmt.Sprintf("echo ran > %s\n", marker))

		_, res := runAgent(t, run, "-gcCaptureCmd", "./gc.sh")

		// The shell runs it in the capture's directory, where it is not.
		assert.Contains(t, res.Console, "run capture cmd: ./gc.sh", "yc's console")
		assert.NoFileExists(t, marker, "the script's marker")
	})
}
