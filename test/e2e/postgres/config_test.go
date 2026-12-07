//go:build e2e

package postgres

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/test/e2e/harness"
)

func TestAConfigOthersCanReadIsRefused(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, serverOptions())
	config := writeConfig(t, dir, configFile{host: "127.0.0.1", port: harness.FreePort(t)})
	require.NoError(t, os.Chmod(filepath.Join(dir, config), 0o644))

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, srv.URL(), srv.APIKey()),
	})

	assert.NotEqual(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "config file db.yaml is open to group or others (mode 0644)", "the console")
	assert.Contains(t, res.Console, "chmod 600 db.yaml", "the console")
	assert.Empty(t, srv.Requests(), "requests to the server")
}

func TestAnM3FrequencyBelow40sIsRefused(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, serverOptions())
	config := writeConfig(t, dir, configFile{host: "127.0.0.1", port: harness.FreePort(t)}, "m3Frequency: 20s")

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: append(captureArgs(config, srv.URL(), srv.APIKey()), "-m3"),
	})

	assert.NotEqual(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "20s is too short an m3Frequency for database monitoring", "the console")
	assert.Contains(t, res.Console, "set m3Frequency: 1m", "the console")
	assert.Empty(t, srv.Requests(), "requests to the server")
}
