package capture

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"yc-agent/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The database captures write where cctx.Dir points, so they keep working once
// nothing changes into the capture directory first.
func TestDatabaseCapturesWriteUnderTheCaptureDir(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		workingDir := chdirToCaptureDir(t)
		dir := t.TempDir()

		_, err := (&PostgresCapture{Target: withWindow(t, time.Minute)}).Run(CaptureContext{Dir: dir})
		require.NoError(t, err)

		for _, name := range postgresArtifactFiles {
			assert.FileExists(t, filepath.Join(dir, name))
		}
		assertNothingWritten(t, workingDir)
	})

	t.Run("postgres m3", func(t *testing.T) {
		workingDir := chdirToCaptureDir(t)
		dir := t.TempDir()

		_, err := (&PostgresM3{Target: unreachablePostgres(t)}).Run(CaptureContext{Dir: dir})
		require.NoError(t, err)

		assert.FileExists(t, filepath.Join(dir, postgresM3OutputPath))
		assertNothingWritten(t, workingDir)
	})

	t.Run("mysql", func(t *testing.T) {
		workingDir := chdirToCaptureDir(t)
		dir := t.TempDir()

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		port := listener.Addr().(*net.TCPAddr).Port
		require.NoError(t, listener.Close())

		window := config.Duration(time.Minute)
		target := &config.MySQL{DBTarget: config.DBTarget{
			ID: "orders", Host: "127.0.0.1", Port: port, Username: "yc_monitor", CaptureDuration: &window,
		}}

		_, err = (&MySQLCapture{Target: target}).Run(CaptureContext{Dir: dir})
		require.NoError(t, err)

		assert.FileExists(t, filepath.Join(dir, MySQLMetadataFileName))
		assertNothingWritten(t, workingDir)
	})
}

func assertNothingWritten(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	assert.Empty(t, names, "the capture wrote into the working directory")
}
