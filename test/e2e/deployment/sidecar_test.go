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

func TestDeploymentSidecar(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)

	// The JVM's /tmp is a volume, which the docs mount into the sidecar for the JVM's
	// attach files.
	startJVM := func(t *testing.T) *javaContainer {
		t.Helper()

		return startJava(t, dir, javaOptions{image: jdk17, docker: []string{"-v", "/tmp"}})
	}

	// startSidecar starts the agent's container, of another JDK major, with options.
	startSidecar := func(t *testing.T, options ...string) *harness.Container {
		t.Helper()

		return harness.StartContainer(t, dir, jdk21, append([]string{"--memory", "512m"}, options...), "tail", "-f", "/dev/null")
	}

	// capture runs the agent in sidecar against target, and checks what every form sends.
	capture := func(t *testing.T, jvm *javaContainer, sidecar *harness.Container, target string) harness.Result {
		t.Helper()

		srv, url := harness.StartServerForContainers(t, runDir(t, dir, sidecar.Name+"-server"), fakeserver.Options{})
		res := runAgent(t, sidecar.Name, runDir(t, dir, sidecar.Name), "", append(agentArgs(target, url, srv.APIKey()), "-j", javaHome)...)
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		assert.Equal(t, uploads(ubuntuJDK...), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
		requireContents(t, srv, jvm, jvm.gcLog)
		// meta names the sidecar's JDK, not the JVM's.
		assert.Contains(t, metaValue(harness.Body(t, srv, fakeserver.Receiver, "meta"), "javaVersion"), `version "21.`, "meta's javaVersion")
		harness.RequireNoViolations(t, srv)

		return res
	}

	t.Run("sharing the JVM's processes and network", func(t *testing.T) {
		jvm := startJVM(t)
		// The sidecar takes the JVM's container's hosts file, and so its host.docker.internal.
		sidecar := startSidecar(t, "--pid=container:"+jvm.Name, "--network=container:"+jvm.Name, "--volumes-from", jvm.Name)
		capture(t, jvm, sidecar, jvm.token)
	})

	t.Run("sharing the host's processes", func(t *testing.T) {
		jvm := startJVM(t)
		sidecar := startSidecar(t, "--pid=host", harness.ContainerHostOption, "--volumes-from", jvm.Name)
		// By pid: a token would also match the docker exec on this machine that starts
		// the agent, which the sidecar sees.
		capture(t, jvm, sidecar, strconv.Itoa(pidOf(t, sidecar, jvm.token)))
	})

	t.Run("without the JVM's /tmp", func(t *testing.T) {
		jvm := startJVM(t)
		sidecar := startSidecar(t, "--pid=container:"+jvm.Name, "--network=container:"+jvm.Name)
		capture(t, jvm, sidecar, jvm.token)
	})
}
