//go:build e2e

package harness

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// RunTimeout bounds a run of yc that is meant to end by itself.
const RunTimeout = 5 * time.Minute

// stopTimeout is how long Stop waits after its signal before it kills yc.
const stopTimeout = 60 * time.Second

// Command is one run of yc: the binary, the directory it runs in, the environment it
// adds, and its arguments.
type Command struct {
	Bin  string
	Dir  string
	Env  []string
	Args []string
	// User is the account yc runs as in a container (StartInContainer), which is given
	// the run's directory; root when empty. A run on this machine ignores it.
	User string
}

// Result is how a run of yc ended and what it printed.
type Result struct {
	// ExitCode is -1 when a signal ended the process.
	ExitCode int
	Console  string
}

// Agent is a yc a test started.
type Agent struct {
	cmd     *exec.Cmd
	console string
	done    chan struct{}

	// container is where yc runs, or empty when it runs on this machine.
	container string
	// copyBack copies the run's directory out of the container once yc has exited.
	copyBack func()
}

// ansiEscape matches the colour codes the agent's console always carries.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// Run runs yc until it exits, with its console in console.log in the run's directory,
// and fails the test if it runs past RunTimeout.
func Run(t *testing.T, c Command) Result {
	t.Helper()

	return Start(t, c).Wait(t, RunTimeout)
}

// Start starts yc and returns at once. Cleanup kills it if the test did not stop it.
func Start(t *testing.T, c Command) *Agent {
	t.Helper()

	writeCommandFile(t, c.Dir, c.Env, append([]string{c.Bin}, c.Args...))

	cmd := exec.Command(c.Bin, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = append(os.Environ(), c.Env...)

	return start(t, cmd, c.Dir, "")
}

// ContainerRunDir is where yc runs inside a container (StartInContainer), with the
// files of Command.Dir copied into it; the binary is beside it, in containerBin.
const (
	ContainerRunDir = "/tmp/yc-run"
	containerBin    = "/tmp/yc"
)

// StartInContainer starts the Linux build of yc inside a running container, as the
// account the container runs as unless c.User names another, as an agent on the
// database's host runs. The files in c.Dir are copied into the run's directory there
// first, so c.Args can name them; once yc has exited, the run's directory is copied back
// into c.Dir. The console streams to c.Dir/console.log.
func StartInContainer(t *testing.T, container string, c Command) *Agent {
	t.Helper()

	owner := c.User
	if owner == "" {
		out, err := exec.Command("docker", "exec", container, "sh", "-c", "echo $(id -u):$(id -g)").CombinedOutput()
		if err != nil {
			t.Fatalf("reading %s's account: %v\n%s", container, err, out)
		}

		owner = strings.TrimSpace(string(out))
	}

	// docker cp writes its files as root, and a container's own account may be another, so
	// the files are prepared as root and given to the account yc runs as.
	steps := [][]string{
		{"docker", "exec", "-u", "0", container, "rm", "-rf", ContainerRunDir},
		{"docker", "cp", c.Bin, container + ":" + containerBin},
		{"docker", "cp", c.Dir + "/.", container + ":" + ContainerRunDir},
		{"docker", "exec", "-u", "0", container, "chmod", "755", containerBin},
		{"docker", "exec", "-u", "0", container, "chown", "-R", owner, ContainerRunDir},
	}

	for _, step := range steps {
		if out, err := exec.Command(step[0], step[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", strings.Join(step, " "), err, out)
		}
	}

	// The shell records its pid and becomes yc, so a signal can be sent to yc in the
	// container: killing the docker exec client would leave yc running.
	args := []string{"exec", "-w", ContainerRunDir}
	if c.User != "" {
		args = append(args, "-u", c.User)
	}

	for _, env := range c.Env {
		args = append(args, "-e", env)
	}

	args = append(args, container, "sh", "-c", `echo $$ > yc.pid && exec "$@"`, "sh", containerBin)
	args = append(args, c.Args...)

	writeCommandFile(t, c.Dir, nil, append([]string{"docker"}, args...))

	a := start(t, exec.Command("docker", args...), c.Dir, container)
	a.copyBack = func() {
		out, err := exec.Command("docker", "cp", container+":"+ContainerRunDir+"/.", c.Dir).CombinedOutput()
		if err != nil {
			t.Logf("copying the run's directory out of %s: %v\n%s", container, err, out)
		}
	}

	return a
}

func start(t *testing.T, cmd *exec.Cmd, dir, container string) *Agent {
	t.Helper()

	console, err := os.Create(filepath.Join(dir, "console.log"))
	if err != nil {
		t.Fatal(err)
	}

	cmd.Stdout = console
	cmd.Stderr = console

	if err := cmd.Start(); err != nil {
		console.Close()
		t.Fatalf("starting %s: %v", cmd.Path, err)
	}

	a := &Agent{cmd: cmd, console: console.Name(), done: make(chan struct{}), container: container}

	go func() {
		_ = cmd.Wait()
		console.Close()
		close(a.done)
	}()

	t.Cleanup(func() {
		if !a.exited() {
			a.kill()
			<-a.done
		}

		if t.Failed() {
			t.Logf("the agent's console: %s", a.console)
		}
	})

	return a
}

// Wait waits for yc to exit by itself, and fails the test if it runs past timeout.
func (a *Agent) Wait(t *testing.T, timeout time.Duration) Result {
	t.Helper()

	select {
	case <-a.done:
	case <-time.After(timeout):
		a.kill()
		<-a.done
		t.Fatalf("yc did not exit within %s; its console: %s", timeout, a.console)
	}

	return a.result()
}

// Stop sends sig once and waits for yc to exit. A second signal makes yc exit at once,
// so Stop sends one, and kills yc if it has not exited within a minute.
func (a *Agent) Stop(t *testing.T, sig syscall.Signal) Result {
	t.Helper()

	if !a.exited() {
		if err := a.signal(sig); err != nil {
			t.Errorf("sending %s to yc: %v", sig, err)
		}
	}

	select {
	case <-a.done:
	case <-time.After(stopTimeout):
		a.kill()
		<-a.done
		t.Errorf("yc did not exit within %s of %s", stopTimeout, sig)
	}

	return a.result()
}

// Exited reports whether yc has exited.
func (a *Agent) exited() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

// Console is what yc has printed so far, without its colour codes.
func (a *Agent) Console() string {
	data, _ := os.ReadFile(a.console)

	return ansiEscape.ReplaceAllString(string(data), "")
}

// WaitForConsole waits until the console contains text, and fails the test after
// timeout, or at once if yc exits without printing it.
func (a *Agent) WaitForConsole(t *testing.T, text string, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		if strings.Contains(a.Console(), text) {
			return
		}

		if a.exited() {
			t.Fatalf("yc exited without printing %q; its console: %s", text, a.console)
		}

		if time.Now().After(deadline) {
			t.Fatalf("yc did not print %q within %s; its console: %s", text, timeout, a.console)
		}

		time.Sleep(250 * time.Millisecond)
	}
}

func (a *Agent) result() Result {
	if a.copyBack != nil {
		a.copyBack()
		a.copyBack = nil
	}

	return Result{ExitCode: a.cmd.ProcessState.ExitCode(), Console: a.Console()}
}

func (a *Agent) signal(sig syscall.Signal) error {
	if a.container == "" {
		return a.cmd.Process.Signal(sig)
	}

	out, err := exec.Command("docker", "exec", "-u", "0", a.container, "sh", "-c",
		fmt.Sprintf("kill -%d $(cat %s/yc.pid)", int(sig), ContainerRunDir)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}

	return nil
}

func (a *Agent) kill() {
	if a.container != "" {
		_ = a.signal(syscall.SIGKILL)
	}

	_ = a.cmd.Process.Kill()
}

// writeCommandFile records the command in dir/command.txt, so that it can be run again
// by hand.
func writeCommandFile(t *testing.T, dir string, env, argv []string) {
	t.Helper()

	var b strings.Builder

	fmt.Fprintf(&b, "cd %s\n", shellQuote(dir))

	for _, e := range env {
		b.WriteString(shellQuote(e) + " ")
	}

	for i, arg := range argv {
		if i > 0 {
			b.WriteString(" ")
		}

		b.WriteString(shellQuote(arg))
	}

	b.WriteString("\n")

	if err := os.WriteFile(filepath.Join(dir, "command.txt"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`!*?[]{}()<>|&;#~") {
		return s
	}

	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
