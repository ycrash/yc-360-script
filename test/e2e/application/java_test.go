//go:build e2e

package application

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// javaApp is a running YcBusy JVM.
type javaApp struct {
	pid   int
	gcLog string
	// token is a string only this JVM's command line holds, for processTokens: tests
	// run in parallel, each with a JVM of its own.
	token string
}

// startJava starts a JVM running YcBusy in dir that writes a GC log, waits until the log
// has been written, since the agent cannot attach before then, and kills the JVM at
// cleanup.
func startJava(t *testing.T, dir string) javaApp {
	t.Helper()

	app := javaApp{
		gcLog: filepath.Join(dir, "gc.log"),
		token: "yc.e2e.id=" + filepath.Base(dir),
	}

	out, err := os.Create(filepath.Join(dir, "java.out"))
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(filepath.Join(javaHome, "bin", "java"),
		"-D"+app.token, "-Xlog:gc*:file="+app.gcLog, "-cp", classes, "YcBusy")
	cmd.Dir = dir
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

	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})

	app.pid = cmd.Process.Pid

	deadline := time.Now().Add(10 * time.Second)
	for {
		if info, err := os.Stat(app.gcLog); err == nil && info.Size() > 0 {
			return app
		}

		select {
		case <-exited:
			t.Fatalf("the JVM exited before writing its GC log; see %s", out.Name())
		default:
		}

		if time.Now().After(deadline) {
			t.Fatalf("the JVM wrote no GC log within 10s; see %s", out.Name())
		}

		time.Sleep(100 * time.Millisecond)
	}
}
