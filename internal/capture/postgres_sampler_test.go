package capture

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/capture/executils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewPostgresSamplerSamplesTheConfiguredTarget(t *testing.T) {
	var file bytes.Buffer

	_, err := NewPostgresSampler(unreachablePostgres(t), time.Minute, nil).
		Sample(context.Background(), time.Date(2026, 12, 4, 9, 12, 0, 0, time.UTC), 0, &file, nil)
	require.NoError(t, err)

	hostname, err := os.Hostname()
	require.NoError(t, err)

	sample := file.String()
	assert.True(t, strings.HasPrefix(sample, "# engine=postgres source=pg_m3 v=1 format=csv scope=cluster db=orders_db dbid= status=started schedule=periodic interval=60s samples_expected=1 ts=2026-12-04T09:12:00.000Z\n"), sample)
	assert.Contains(t, sample, " target_id=orders-primary ")
	assert.Contains(t, sample, "\ntarget_host,127.0.0.1\n")
	assert.Contains(t, sample, "\nyc360_version,"+executils.SCRIPT_VERSION+"\n")
	assert.Contains(t, sample, "\nrunner,"+hostname+"\n")
	assert.NotContains(t, sample, pgTestPassword)
}

func TestNewPostgresSamplerTakesAgentOnDbHost(t *testing.T) {
	target := unreachablePostgres(t)
	target.AgentOnDBHost = true

	result, err := NewPostgresSampler(target, time.Minute, nil).
		Sample(context.Background(), time.Date(2026, 12, 4, 9, 12, 0, 0, time.UTC), 0, &bytes.Buffer{}, nil)
	require.NoError(t, err)

	assert.True(t, result.OnDBHost(), "the database could not be reached, so agentOnDbHost answers")
}

func TestNewPostgresSamplerSaysWhenTheFullCaptureStarted(t *testing.T) {
	var file bytes.Buffer

	started := time.Date(2026, 12, 4, 9, 10, 30, 0, time.UTC)

	_, err := NewPostgresSampler(unreachablePostgres(t), time.Minute, func() time.Time { return started }).
		Sample(context.Background(), time.Date(2026, 12, 4, 9, 12, 0, 0, time.UTC), 0, &file, nil)
	require.NoError(t, err)

	assert.Contains(t, file.String(), "\ndeep_capture_running,true\ndeep_capture_started,2026-12-04T09:10:30.000Z\n")
}

func TestRunnerName(t *testing.T) {
	hostname, err := os.Hostname()
	require.NoError(t, err)

	assert.Equal(t, hostname, runnerName())
}
