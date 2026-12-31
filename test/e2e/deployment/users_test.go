//go:build e2e

package deployment

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestDeploymentRootReachesAnotherUsersJVM(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	jvm := startJava(t, dir, javaOptions{image: jdk17, user: "app"})
	pid := strconv.Itoa(jvm.pid)

	// One run at a time against the one JVM.
	t.Run("root", func(t *testing.T) {
		srv, url := harness.StartServerForContainers(t, runDir(t, dir, "root-server"), fakeserver.Options{})
		res := runAgent(t, jvm.Name, runDir(t, dir, "root"), "", append(agentArgs(pid, url, srv.APIKey()), "-j", javaHome)...)
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		assert.Equal(t, uploads(ubuntuJDK...), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
		requireContents(t, srv, jvm, jvm.gcLog)
		// Root without CAP_SYS_PTRACE cannot read another user's open files, so app logs
		// are not discovered.
		assert.Contains(t, res.Console, fmt.Sprintf("readlink /proc/%d/fd/0: permission denied", jvm.pid), "yc's console")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("the JVM's user", func(t *testing.T) {
		srv, url := harness.StartServerForContainers(t, runDir(t, dir, "same-server"), fakeserver.Options{})
		res := runAgent(t, jvm.Name, runDir(t, dir, "same"), "app", append(agentArgs(pid, url, srv.APIKey()), "-j", javaHome)...)
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		assert.Equal(t, uploads(ubuntuJDK...), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
		requireContents(t, srv, jvm, jvm.gcLog)
		harness.RequireNoViolations(t, srv)
	})
}

func TestDeploymentAnotherNonRootUser(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	jvm := startJava(t, dir, javaOptions{image: jdk17, user: "app"})
	addUser(t, jvm.Container, "other")

	srv, url := harness.StartServerForContainers(t, dir, fakeserver.Options{})
	res := runAgent(t, jvm.Name, runDir(t, dir, "agent"), "other",
		append(agentArgs(strconv.Itoa(jvm.pid), url, srv.APIKey()), "-j", javaHome)...)

	// The run reports success though it cannot attach, and gives no warning up front.
	require.Equal(t, 0, res.ExitCode, "yc's exit code")
	assert.Regexp(t, `│\s*Status\s*│\s*success`, res.Console, "yc's console")

	const credentials = "Failed to change credentials to match the target process: Operation not permitted"

	assert.Contains(t, res.Console, credentials, "yc's console")

	// The GC log is in the JVM's user's home, which only that user's group can enter, and
	// the empty file that leaves stops the fallbacks.
	assert.Equal(t, uploads("meta", "td", "top", "ps", "vmstat", "ns", "df", "dmesg", "hdsub", "kernel"),
		harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

	td := string(harness.Body(t, srv, fakeserver.Receiver, "td"))
	assert.Contains(t, td, credentials, "the td upload")
	assert.Contains(t, td, "\ntop - ", "top -H in the td upload")
	assert.NotRegexp(t, `Full thread dump \S`, td, "a thread dump in the td upload")

	// jcmd cannot signal the JVM to start its attach listener, and jattach cannot take on
	// its user.
	hdsub := string(harness.Body(t, srv, fakeserver.Receiver, "hdsub"))
	assert.Contains(t, hdsub, "java.io.IOException: Operation not permitted", "the hdsub upload")
	assert.Contains(t, hdsub, credentials, "the hdsub upload")
	assert.NotContains(t, hdsub, "num     #instances", "a class histogram in the hdsub upload")
	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}
