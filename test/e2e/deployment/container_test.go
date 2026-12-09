//go:build e2e

package deployment

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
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

const (
	jdk8        = "eclipse-temurin:8-jdk"
	jdk17       = "eclipse-temurin:17-jdk"
	jdk21       = "eclipse-temurin:21-jdk"
	jre17       = "eclipse-temurin:17-jre"
	jdk17Alpine = "eclipse-temurin:17-jdk-alpine"

	// javaHome is where the eclipse-temurin images keep their JDK or JRE.
	javaHome = "/opt/java/openjdk"
)

// ubuntuJDK are the data types a capture of a JVM in an Ubuntu-based eclipse-temurin
// image sends: every type but ping, since the image has no ping.
var ubuntuJDK = []string{"meta", "gc", "td", "jfr", "top", "ps", "vmstat", "ns", "df", "dmesg", "hdsub", "kernel"}

// uploads is dts, each once, with the agent's own log.
func uploads(dts ...string) map[string]int {
	want := map[string]int{"agentlog": 1}
	for _, dt := range dts {
		want[dt] = 1
	}

	return want
}

// without is dts less the ones named.
func without(dts []string, drop ...string) []string {
	var out []string

	for _, dt := range dts {
		if !strings.Contains(" "+strings.Join(drop, " ")+" ", " "+dt+" ") {
			out = append(out, dt)
		}
	}

	return out
}

// javaOptions say how startJava starts YcBusy in a container.
type javaOptions struct {
	image string
	// user runs the JVM: root when empty, an account created for it, or a uid:gid.
	user string
	// gcFlags replace the GC log flag, -Xlog:gc*:file=<the JVM's directory>/gc.log; an
	// empty, non-nil list starts the JVM with no GC logging.
	gcFlags []string
	// flags are more JVM flags.
	flags []string
	// docker are more docker run options.
	docker []string
}

// javaContainer is a container running YcBusy.
type javaContainer struct {
	*harness.Container
	// pid is the JVM's pid in its container.
	pid int
	// dir is the JVM's working directory in its container: /app, or the user's home.
	dir string
	// gcLog is the GC log startJava named, or empty when the test set its own flags.
	gcLog string
	// token is on the JVM's command line alone.
	token string
}

// startJava starts YcBusy in a container of opts.image, with 256 MB of heap in a 512 MB
// container, and waits for its ready line. As root, or as this machine's uid:gid, the JVM
// is the container's own process, as in a deployment, which is how the agent on the
// host finds its container. A named user is created first, in a container that idles,
// and the JVM started there with docker exec.
func startJava(t *testing.T, dir string, opts javaOptions) *javaContainer {
	t.Helper()

	jvm := &javaContainer{dir: "/app"}
	docker := append([]string{"--memory", "512m", harness.ContainerHostOption, "-v", classes + ":/yc-e2e:ro"}, opts.docker...)
	named := opts.user != "" && !strings.Contains(opts.user, ":")

	if named {
		jvm.dir = "/home/" + opts.user
	}

	if strings.Contains(opts.user, ":") {
		// A directory this machine's user owns, for the JVM's files.
		host := filepath.Join(dir, "jvm")
		require.NoError(t, os.MkdirAll(host, 0o755))

		docker = append(docker, "--user", opts.user, "-v", host+":"+jvm.dir)
	}

	gcFlags := opts.gcFlags
	if gcFlags == nil {
		jvm.gcLog = jvm.dir + "/gc.log"
		gcFlags = []string{"-Xlog:gc*:file=" + jvm.gcLog}
	}

	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	jvm.token = "yc.e2e.id=" + filepath.Base(dir) + "-" + hex.EncodeToString(suffix)

	java := append([]string{"java", "-Xmx256m", "-D" + jvm.token}, gcFlags...)
	java = append(append(java, opts.flags...), "-cp", "/yc-e2e", "YcBusy")
	// exec, so that the JVM's is the only command line in the container with the token.
	script := []string{"-c", `exec "$@" > java.out 2>&1`, "sh"}

	if named {
		jvm.Container = harness.StartContainer(t, dir, opts.image, docker, "tail", "-f", "/dev/null")
		addUser(t, jvm.Container, opts.user)

		args := append([]string{"exec", "-d", "-u", opts.user, "-w", jvm.dir, jvm.Name, "sh"}, append(script, java...)...)
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("starting YcBusy in %s: %v\n%s", jvm.Name, err, out)
		}
	} else {
		jvm.Container = harness.StartContainer(t, dir, opts.image, append(docker, "-w", jvm.dir, "--entrypoint", "sh"),
			append(script, java...)...)
	}

	harness.WaitUntil(t, time.Minute, "YcBusy's ready line", func() bool {
		out, _ := jvm.TryExec("cat", jvm.dir+"/java.out")
		return strings.Contains(out, "YcBusy ready")
	})

	jvm.pid = pidOf(t, jvm.Container, jvm.token)

	return jvm
}

// pidOf is the pid, as the container sees it, of the one process whose command line
// holds token. The pattern is quoted, so that it does not match the docker exec that
// carries it, which a container sharing the host's processes sees.
func pidOf(t *testing.T, c *harness.Container, token string) int {
	t.Helper()

	out := strings.TrimSpace(c.Exec(t, "pgrep", "-f", regexp.QuoteMeta(token)))

	pid, err := strconv.Atoi(out)
	require.NoError(t, err, "the pid of %s in %s, from pgrep's %q", token, c.Name, out)

	return pid
}

// addUser creates an account with a home directory in an Ubuntu-based container.
func addUser(t *testing.T, c *harness.Container, name string) {
	t.Helper()

	c.Exec(t, "useradd", "-m", "-U", name)
}

// readFile is a file's contents in a container, read as root.
func readFile(t *testing.T, c *harness.Container, path string) []byte {
	t.Helper()

	out, err := exec.Command("docker", "exec", c.Name, "cat", path).Output()
	require.NoError(t, err, "reading %s in %s", path, c.Name)

	return out
}

// runDir is a new directory in dir for one run of the agent.
func runDir(t *testing.T, dir, name string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(path, 0o700))

	return path
}

// agentArgs capture target once, with the JFR recording cut to 10s and pings to the
// machine itself, uploading to server with key.
func agentArgs(target, server, key string) []string {
	return []string{"-p", target, "-jfrCaptureDuration", "10s", "-pingHost", "127.0.0.1", "-k", key, "-s", server}
}

// runAgent runs yc in container as user, root when empty, until it exits.
func runAgent(t *testing.T, container, dir, user string, args ...string) harness.Result {
	t.Helper()

	return harness.StartInContainer(t, container, harness.Command{Bin: yc, Dir: dir, User: user, Args: args}).Wait(t, harness.RunTimeout)
}

// requireContents checks what the arriving uploads hold: a thread dump, a class
// histogram, a JFR recording, and the start of the JVM's GC log at gcLog in jvm.
func requireContents(t *testing.T, srv *fakeserver.Server, jvm *javaContainer, gcLog string) {
	t.Helper()

	sent := harness.Uploads(srv, fakeserver.Receiver)
	body := func(dt string) []byte { return harness.Body(t, srv, fakeserver.Receiver, dt) }

	if sent["td"] > 0 {
		assert.Contains(t, string(body("td")), "Full thread dump", "the td upload")
	}

	if sent["hdsub"] > 0 {
		assert.Contains(t, string(body("hdsub")), "num     #instances", "the hdsub upload")
	}

	if sent["jfr"] > 0 {
		assert.True(t, bytes.HasPrefix(body("jfr"), []byte("FLR\x00")), "the jfr upload starts as a JFR recording")
	}

	if sent["gc"] > 0 {
		gc := body("gc")
		require.NotEmpty(t, gc, "the gc upload")
		assert.True(t, bytes.HasPrefix(readFile(t, jvm.Container, gcLog), gc), "the gc upload is the start of %s", gcLog)
	}
}

// metaValue is a key's value in a meta upload's key=value lines.
func metaValue(meta []byte, key string) string {
	for _, line := range strings.Split(string(meta), "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return v
		}
	}

	return ""
}
