//go:build !linux && !windows

package postgres

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnixInspectorReadsThisProcessThroughPS(t *testing.T) {
	sys := newProcessInspector("on")
	ctx := context.Background()

	title, ok := sys.title(ctx, os.Getpid())
	require.True(t, ok, "ps sees the test's own process")
	assert.True(t, strings.Contains(title, os.Args[0]), "title %q is the test binary's command line", title)

	assert.True(t, sys.canSeeForeignProcesses(ctx), "PID 1 belongs to another user")

	started, ok := sys.parentStartTime(ctx, os.Getpid())
	require.True(t, ok, "ps reads the parent's start")
	assert.True(t, started.Before(time.Now()), "the parent started %s, before the test", started)
}

func TestUnixInspectorReadsNothingOnAnEndedContext(t *testing.T) {
	sys := newProcessInspector("on")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, ok := sys.title(ctx, os.Getpid())
	assert.False(t, ok)
	assert.False(t, sys.canSeeForeignProcesses(ctx))

	_, ok = sys.parentStartTime(ctx, os.Getpid())
	assert.False(t, ok)
}
