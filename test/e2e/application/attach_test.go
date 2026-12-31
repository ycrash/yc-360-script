//go:build e2e

package application

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestAttachDisabledJVMWarnsAndSendsWhatItCan(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	jvmDir := filepath.Join(dir, "jvm")
	app := startJavaWith(t, dir, javaOptions{dir: jvmDir, flags: []string{"-XX:+DisableAttachMechanism"}})
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: onDemandArgs(app, srv.URL(), srv.APIKey())})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	assert.Contains(t, res.Console, fmt.Sprintf("PID %d was started with -XX:+DisableAttachMechanism, so the yc-360 script can't attach to it: "+
		"thread dumps, JFR, class histogram and system properties will fail. GC data and host data are still captured.", app.pid), "yc's console")
	assert.Contains(t, res.Console, "Trying to capture thread dump using jstack -F", "yc's console")

	// Everything but the recording is sent, the attaching captures holding their errors.
	want := javaUploads()
	delete(want, "jfr")
	assert.Equal(t, want, harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

	td := string(harness.Body(t, srv, fakeserver.Receiver, "td"))
	assert.NotRegexp(t, `Full thread dump \S`, td, "a thread dump in the td upload")
	// macOS's top has no per-thread view: the agent sends top -l 1 -pid instead of top -H.
	if runtime.GOOS == "darwin" {
		assert.Contains(t, td, "\nProcesses: ", "top -pid in the td upload")
	} else {
		assert.Contains(t, td, "\ntop - ", "top -H in the td upload")
	}

	hdsub := string(harness.Body(t, srv, fakeserver.Receiver, "hdsub"))
	assert.Contains(t, hdsub, "AttachNotSupportedException", "the hdsub upload")
	assert.NotContains(t, hdsub, "java.home=", "system properties in the hdsub upload")

	// Each jattach attempt's SIGQUIT makes the JVM print a thread dump into its own output,
	// which is the application's log.
	out, err := os.ReadFile(filepath.Join(jvmDir, "java.out"))
	require.NoError(t, err)
	assert.Positive(t, strings.Count(string(out), "Full thread dump "), "thread dumps in the JVM's output")

	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}
