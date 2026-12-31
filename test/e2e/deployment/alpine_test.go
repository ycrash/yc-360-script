//go:build e2e

package deployment

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestDeploymentAlpineWithBusyboxPs(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	jvm := startJava(t, dir, javaOptions{image: jdk17Alpine})

	// One run at a time against the one JVM.
	t.Run("by token", func(t *testing.T) {
		srv, url := harness.StartServerForContainers(t, runDir(t, dir, "token-server"), fakeserver.Options{})
		res := runAgent(t, jvm.Name, runDir(t, dir, "token"), "", append(agentArgs(jvm.token, url, srv.APIKey()), "-j", javaHome)...)

		// Busybox ps refuses the options the token search runs it with.
		require.Equal(t, 0, res.ExitCode, "yc's exit code")
		assert.Contains(t, res.Console, "unexpected error while resolving PIDs exit status 1", "yc's console")

		for _, r := range srv.Requests() {
			assert.Equal(t, string(fakeserver.Attendance), r.Path, "request %d's path", r.Seq)
		}

		harness.RequireNoViolations(t, srv)
	})

	t.Run("by pid", func(t *testing.T) {
		srv, url := harness.StartServerForContainers(t, runDir(t, dir, "pid-server"), fakeserver.Options{})
		res := runAgent(t, jvm.Name, runDir(t, dir, "pid"), "", append(agentArgs(strconv.Itoa(jvm.pid), url, srv.APIKey()), "-j", javaHome)...)
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// Busybox has a ping, and its sysctl fails the kernel capture.
		assert.Equal(t, uploads(append(without(ubuntuJDK, "kernel"), "ping")...), harness.Uploads(srv, fakeserver.Receiver),
			"uploads to /ycrash-receiver by dt")
		assert.Contains(t, res.Console, "kernel capture command failed: exit status 1", "yc's console")
		requireContents(t, srv, jvm, jvm.gcLog)
		harness.RequireNoViolations(t, srv)
	})
}
