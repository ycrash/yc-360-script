//go:build e2e

package deployment

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// hostJDK is a JDK on this machine: JAVA_HOME, or the one the java on PATH belongs to.
// It fails the test without one.
func hostJDK(t *testing.T) string {
	t.Helper()

	home := os.Getenv("JAVA_HOME")
	if home == "" {
		if java, err := exec.LookPath("java"); err == nil {
			if real, err := filepath.EvalSymlinks(java); err == nil {
				home = filepath.Dir(filepath.Dir(real))
			}
		}
	}

	_, err := os.Stat(filepath.Join(home, "bin", "jcmd"))
	require.NoError(t, err, "this test needs a JDK on this machine, in JAVA_HOME or on PATH")

	return home
}

// hostPid is the pid on this machine of the one process whose command line holds token.
func hostPid(t *testing.T, token string) int {
	t.Helper()

	cmdlines, err := filepath.Glob("/proc/[0-9]*/cmdline")
	require.NoError(t, err)

	var pids []int

	for _, path := range cmdlines {
		cmdline, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(cmdline), token) {
			continue
		}

		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(path)))
		require.NoError(t, err)

		pids = append(pids, pid)
	}

	require.Len(t, pids, 1, "processes on this machine holding %s", token)

	return pids[0]
}

func TestDeploymentJVMInAContainerAgentOnTheHost(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("Docker runs containers in a VM whose processes this machine cannot see")
	}

	jdk := hostJDK(t)
	dir := harness.TestDir(t)

	// The JVM runs as this machine's user: as root, the agent would run its tools through
	// sudo wherever sudo is installed, which prompts for a password here and not on CI.
	jvm := startJava(t, dir, javaOptions{image: jdk17, user: strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())})
	pid := hostPid(t, jvm.token)

	// The agent names the JFR recording in its own temp directory, which the JVM writes
	// in its container: /tmp is in both, a TMPDIR set for the tests may not be.
	srv := harness.StartServer(t, dir, fakeserver.Options{})
	res := harness.Run(t, harness.Command{Bin: yc, Dir: runDir(t, dir, "agent"), Env: []string{"TMPDIR=/tmp"},
		Args: append(agentArgs(strconv.Itoa(pid), srv.URL(), srv.APIKey()), "-j", jdk)})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	assert.Contains(t, res.Console, "DOCKER_ID is ", "yc's console")
	assert.Equal(t, uploads(append(ubuntuJDK, "ping")...), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	requireContents(t, srv, jvm, jvm.gcLog)

	// meta names the JDK the agent ran, not the JVM's.
	release, err := os.ReadFile(filepath.Join(jdk, "release"))
	require.NoError(t, err)

	hostVersion := regexp.MustCompile(`JAVA_VERSION="([^"]+)"`).FindStringSubmatch(string(release))
	require.NotNil(t, hostVersion, "JAVA_VERSION in %s/release", jdk)
	assert.Contains(t, metaValue(harness.Body(t, srv, fakeserver.Receiver, "meta"), "javaVersion"), `"`+hostVersion[1]+`"`, "meta's javaVersion")
	assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "td")), "Server VM (17.", "the td upload's JVM")
	harness.RequireNoViolations(t, srv)
}
