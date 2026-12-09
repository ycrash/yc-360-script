//go:build e2e

package application

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// javaApp is a running YcBusy JVM.
type javaApp struct {
	pid int
	// gcLog is the GC log startJava named, or empty when the test set its own flags.
	gcLog string
	// token is a string only this JVM's command line holds, for processTokens: tests
	// run in parallel, each with a JVM of its own.
	token string

	process *os.Process
	exited  <-chan struct{}
}

// stop kills the JVM and waits until it has been reaped, so that its pid names no
// process, not even a zombie, which an agent would still find running.
func (a javaApp) stop() {
	_ = a.process.Kill()
	<-a.exited
}

// javaOptions changes how startJavaWith starts a JVM.
type javaOptions struct {
	// token replaces the JVM's own token, for JVMs that share one.
	token string
	// gcFlags replace the GC log flag, -Xlog:gc*:file=<its directory>/gc.log; an empty,
	// non-nil list starts the JVM with no GC logging. startJavaWith then waits only for
	// YcBusy's ready line.
	gcFlags []string
	// flags are more JVM flags.
	flags []string
	// env is added to the JVM's environment, and so to no command line.
	env []string
	// args are YcBusy's arguments, such as log=<path>.
	args []string
	// dir is the JVM's working directory, created if missing, instead of a new one.
	dir string
}

// javaReady is the line YcBusy prints once its threads run.
const javaReady = "YcBusy ready"

// javaStartTimeout bounds a JVM's start: about a second on an idle machine.
const javaStartTimeout = 30 * time.Second

// startJava starts a JVM running YcBusy in a directory of its own under dir, with its
// heap capped so that parallel tests don't exhaust the machine's memory. It waits until
// YcBusy says it runs and its GC log has been written, since the agent uploads that log,
// and kills the JVM at cleanup.
func startJava(t *testing.T, dir string) javaApp {
	t.Helper()

	return startJavaWith(t, dir, javaOptions{})
}

// startJavaWith is startJava with opts.
func startJavaWith(t *testing.T, dir string, opts javaOptions) javaApp {
	t.Helper()

	jvmDir := opts.dir
	if jvmDir == "" {
		var err error
		if jvmDir, err = os.MkdirTemp(dir, "java-"); err != nil {
			t.Fatal(err)
		}
	} else if err := os.MkdirAll(jvmDir, 0o700); err != nil {
		t.Fatal(err)
	}

	app := javaApp{
		gcLog: filepath.Join(jvmDir, "gc.log"),
		token: "yc.e2e.id=" + filepath.Base(dir) + "-" + filepath.Base(jvmDir),
	}
	if opts.token != "" {
		app.token = opts.token
	}

	gcFlags := []string{"-Xlog:gc*:file=" + app.gcLog}
	if opts.gcFlags != nil {
		gcFlags = opts.gcFlags
		app.gcLog = ""
	}

	outPath := filepath.Join(jvmDir, "java.out")

	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}

	args := append([]string{"-D" + app.token, "-Xmx256m"}, gcFlags...)
	args = append(append(args, opts.flags...), "-cp", classes, "YcBusy")

	cmd := exec.Command(filepath.Join(javaHome, "bin", "java"), append(args, opts.args...)...)
	cmd.Dir = jvmDir
	cmd.Env = append(os.Environ(), opts.env...)
	cmd.Stdout = out
	cmd.Stderr = out

	if err := cmd.Start(); err != nil {
		out.Close()
		t.Fatalf("starting the JVM: %v", err)
	}

	exited := make(chan struct{})

	go func() {
		_ = cmd.Wait()
		out.Close()
		close(exited)
	}()

	app.pid = cmd.Process.Pid
	app.process = cmd.Process
	app.exited = exited

	t.Cleanup(app.stop)

	deadline := time.Now().Add(javaStartTimeout)
	for {
		if javaIsReady(outPath, app.gcLog) {
			return app
		}

		select {
		case <-exited:
			t.Fatalf("the JVM exited before it was ready; see %s", outPath)
		default:
		}

		if time.Now().After(deadline) {
			t.Fatalf("the JVM was not ready within %s; see %s", javaStartTimeout, outPath)
		}

		time.Sleep(100 * time.Millisecond)
	}
}

// javaIsReady reports whether YcBusy printed its ready line and its GC log, if it has
// one, is not empty.
func javaIsReady(outPath, gcLog string) bool {
	out, err := os.ReadFile(outPath)
	if err != nil || !strings.Contains(string(out), javaReady) {
		return false
	}

	if gcLog == "" {
		return true
	}

	info, err := os.Stat(gcLog)

	return err == nil && info.Size() > 0
}
