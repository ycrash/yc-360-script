//go:build linux

package linux

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runTopEnv makes the test binary run top in place of the tests, as yc -topMode does.
const runTopEnv = "YC_TEST_RUN_TOP"

func TestMain(m *testing.M) {
	if os.Getenv(runTopEnv) == "1" {
		os.Exit(Top("top", "-bc", "-d", "1", "-n", "3"))
	}

	os.Exit(m.Run())
}

func TestTopKeepsRunningThroughTheGoRuntimesPreemptionSignal(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "top.out")
	out, err := os.Create(outPath)
	require.NoError(t, err)

	defer out.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), runTopEnv+"=1")
	cmd.Stdout = out
	cmd.Stderr = out
	require.NoError(t, cmd.Start())

	// top sets its signal handlers before it writes its first frame.
	require.Eventually(t, func() bool {
		written, err := os.ReadFile(outPath)
		return err == nil && strings.Contains(string(written), "top - ")
	}, 10*time.Second, 50*time.Millisecond, "top's first frame")

	require.NoError(t, cmd.Process.Signal(syscall.SIGURG))
	waitErr := cmd.Wait()

	written, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.NoError(t, waitErr, "top's exit; its output:\n%s", written)
	assert.NotContains(t, string(written), "was caught by top", "top's output")
	assert.Equal(t, 3, strings.Count(string(written), "top - "), "frames top wrote")
}
