//go:build e2e

package harness

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Container is a Docker container a test started. It is removed at cleanup, its log
// kept in the test's directory.
type Container struct {
	Name string
}

// DockerArch is the architecture Docker runs containers on, such as amd64 or arm64, or
// an error when Docker does not answer.
func DockerArch() (string, error) {
	out, err := exec.Command("docker", "version", "--format", "{{.Server.Arch}}").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker version: %w\n%s", err, out)
	}

	return strings.TrimSpace(string(out)), nil
}

// StartContainer runs image as a container named after the test, with the given
// docker run options and command. At cleanup its log goes to dir.
func StartContainer(t *testing.T, dir, image string, options []string, command ...string) *Container {
	t.Helper()

	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)

	name := strings.ToLower(unsafeInName.ReplaceAllString(t.Name(), "-"))
	if len(name) > 40 {
		name = name[:40]
	}

	c := &Container{Name: "yc-e2e-" + name + "-" + hex.EncodeToString(suffix)}

	args := append([]string{"run", "-d", "--name", c.Name}, options...)
	args = append(append(args, image), command...)

	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	t.Cleanup(func() {
		logs, _ := exec.Command("docker", "logs", c.Name).CombinedOutput()
		_ = os.WriteFile(filepath.Join(dir, c.Name+".log"), logs, 0o600)
		_ = exec.Command("docker", "rm", "-f", "-v", c.Name).Run()
	})

	return c
}

// Stop stops the container and keeps it, so that it can be started again.
func (c *Container) Stop(t *testing.T) {
	t.Helper()

	c.docker(t, "stop", "-t", "10", c.Name)
}

// Start starts a stopped container again.
func (c *Container) Start(t *testing.T) {
	t.Helper()

	c.docker(t, "start", c.Name)
}

// Pause freezes every process in the container, as a hung disk or a stalled virtual
// machine does: the network still accepts connections to it, and nothing answers. The
// test's end thaws it first, so that it can be removed.
func (c *Container) Pause(t *testing.T) {
	t.Helper()

	c.docker(t, "pause", c.Name)
	t.Cleanup(func() { _ = exec.Command("docker", "unpause", c.Name).Run() })
}

// Unpause lets a paused container's processes run again.
func (c *Container) Unpause(t *testing.T) {
	t.Helper()

	c.docker(t, "unpause", c.Name)
}

// Exec runs a command inside the container and returns its output, and fails the test
// if it fails.
func (c *Container) Exec(t *testing.T, command ...string) string {
	t.Helper()

	return c.docker(t, append([]string{"exec", c.Name}, command...)...)
}

// ExecAs runs a command inside the container as user, a name or a uid, and returns its
// output, and fails the test if it fails.
func (c *Container) ExecAs(t *testing.T, user string, command ...string) string {
	t.Helper()

	return c.docker(t, append([]string{"exec", "-u", user, c.Name}, command...)...)
}

// TryExec runs a command inside the container and returns its output and error.
func (c *Container) TryExec(command ...string) (string, error) {
	out, err := exec.Command("docker", append([]string{"exec", c.Name}, command...)...).CombinedOutput()

	return string(out), err
}

// CopyTo copies a file of this machine into the container, at path.
func (c *Container) CopyTo(t *testing.T, file, path string) {
	t.Helper()

	c.docker(t, "cp", file, c.Name+":"+path)
}

// CreateNetwork creates a Docker network for the test's containers, which reach each
// other on it by their names. It is removed at cleanup, after the containers started
// once it was created.
func CreateNetwork(t *testing.T) string {
	t.Helper()

	return createNamed(t, "network")
}

// CreateVolume creates a Docker volume for the test's containers to share. It is removed
// at cleanup, after the containers started once it was created.
func CreateVolume(t *testing.T) string {
	t.Helper()

	return createNamed(t, "volume")
}

func createNamed(t *testing.T, kind string) string {
	t.Helper()

	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	name := "yc-e2e-" + kind + "-" + hex.EncodeToString(suffix)

	if out, err := exec.Command("docker", kind, "create", name).CombinedOutput(); err != nil {
		t.Fatalf("docker %s create %s: %v\n%s", kind, name, err, out)
	}

	t.Cleanup(func() { _ = exec.Command("docker", kind, "rm", name).Run() })

	return name
}

func (c *Container) docker(t *testing.T, args ...string) string {
	t.Helper()

	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return string(out)
}

// FreePort is a TCP port on this machine's loopback that nothing listened on a moment
// ago, for a port a test publishes, or one it needs nothing to listen on.
func FreePort(t *testing.T) int {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	return ln.Addr().(*net.TCPAddr).Port
}

// HostAddress is the address on this machine that a container started with
// ContainerHostOption reaches as host.docker.internal: the loopback, which Docker
// Desktop forwards to, or on Linux the gateway of Docker's default bridge. A server for
// containers listens there, and a container's port is published there.
func HostAddress(t *testing.T) string {
	t.Helper()

	if runtime.GOOS == "darwin" {
		return "127.0.0.1"
	}

	out, err := exec.Command("docker", "network", "inspect", "bridge",
		"--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").CombinedOutput()
	if err != nil {
		t.Fatalf("docker network inspect bridge: %v\n%s", err, out)
	}

	for _, field := range strings.Fields(string(out)) {
		if ip := net.ParseIP(field); ip != nil && ip.To4() != nil {
			return field
		}
	}

	t.Fatalf("Docker's default bridge has no IPv4 gateway: %q", out)

	return ""
}
