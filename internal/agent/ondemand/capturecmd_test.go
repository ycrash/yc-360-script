package ondemand

import (
	"path/filepath"
	"runtime"
	"testing"

	"yc-agent/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdatePathsReadsWhatTheCommandsPrintInTheirDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the commands are POSIX shell")
	}

	previous := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = previous })

	t.Chdir(t.TempDir())
	dir := t.TempDir()

	config.GlobalConfig.GCCaptureCmd = "echo gc.log"
	config.GlobalConfig.TDCaptureCmd = "echo /var/dumps/td.txt"
	config.GlobalConfig.HDCaptureCmd = "pwd"

	var gcPath, tdPath, hdPath string
	UpdatePaths(1234, dir, &gcPath, &tdPath, &hdPath)

	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	assert.Equal(t, filepath.Join(dir, "gc.log"), gcPath, "a relative path names a file in the directory")
	assert.Equal(t, "/var/dumps/td.txt", tdPath, "an absolute path is kept")
	assert.Equal(t, resolved, hdPath, "the commands run in the directory")
}

func TestUpdatePathsKeepsPathsAlreadyGiven(t *testing.T) {
	previous := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = previous })

	config.GlobalConfig.GCCaptureCmd = "echo other.log"

	gcPath, tdPath, hdPath := "given.log", "", ""
	UpdatePaths(1234, t.TempDir(), &gcPath, &tdPath, &hdPath)

	assert.Equal(t, "given.log", gcPath)
	assert.Empty(t, tdPath, "no -tdCaptureCmd")
	assert.Empty(t, hdPath, "no -hdCaptureCmd")
}

func TestRunGCCaptureCmdReturnsAFailedCommandsOutputAsItIs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the command is POSIX shell")
	}

	previous := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = previous })

	config.GlobalConfig.GCCaptureCmd = "echo failed; exit 3"

	path, err := RunGCCaptureCmd(1234, t.TempDir())

	require.Error(t, err)
	assert.Equal(t, "failed\n", string(path), "the output, not joined to the directory")
}
