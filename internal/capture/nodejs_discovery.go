package capture

import (
	"fmt"
	"strings"

	"yc-agent/internal/config"
	"yc-agent/internal/logger"
)

// Node capture modes.
const (
	NodeCaptureModeHook   = "hook"
	NodeCaptureModeSignal = "signal"
)

// NodeHookSession is the result of resolving how a specific Node.js PID can
// be captured.
type NodeHookSession struct {
	PID        int
	RuntimeDir string
	Mode       string
	Client     *NodeHookClient
	Hook       *NodePingResult
	HookErr    error
}

// HookAvailable reports whether a responsive hook client is ready to use.
func (s *NodeHookSession) HookAvailable() bool {
	return s != nil && s.Client != nil
}

// ResolveNodeCapture determines the capture mode and, in hook mode, whether the
// hook is present and responsive for pid.
func ResolveNodeCapture(pid int) *NodeHookSession {
	mode := NormalizeNodeCaptureMode(config.GlobalConfig.NodejsCaptureMode)
	runtimeDir := NodeRuntimeDir()

	session := &NodeHookSession{PID: pid, RuntimeDir: runtimeDir, Mode: mode}

	// Windows has no usable signal delivery
	if mode == NodeCaptureModeSignal {
		if IsWindows() {
			session.HookErr = fmt.Errorf("signal mode is not supported on Windows")
			logger.Warn().Msgf("Node signal mode requested for pid %d but is unsupported on Windows", pid)
		}
		return session
	}

	// Hook mode
	client, err := NewNodeHookClient(runtimeDir, pid)
	if err != nil {
		session.HookErr = err
		logNodeHookUnavailable(pid, runtimeDir, err)
		return session
	}

	// Registration present — confirm the socket/pipe is actually responsive
	ping, err := client.Ping()
	if err != nil {
		// Stale registration from a crashed/killed process, or PID reuse.
		session.HookErr = fmt.Errorf("hook registration present but not responsive: %w", err)
		logger.Warn().Msgf("Node hook registration for pid %d exists but the socket is unresponsive (treating as no hook): %s", pid, err)
		return session
	}

	session.Client = client
	session.Hook = ping
	logger.Log("node hook responsive for pid %d: hookVersion=%s nodeVersion=%s platform=%s", pid, ping.HookVersion, ping.NodeVersion, ping.Platform)
	return session
}

// NormalizeNodeCaptureMode lowercases/trims the configured capture mode and
// defaults an empty value to hook mode.
func NormalizeNodeCaptureMode(value string) string {
	m := strings.ToLower(strings.TrimSpace(value))
	if m == "" {
		return NodeCaptureModeHook
	}
	return m
}

func logNodeHookUnavailable(pid int, runtimeDir string, err error) {
	hookPath := strings.TrimSpace(config.GlobalConfig.NodejsHookPath)
	if hookPath == "" {
		hookPath = "/path/to/yc360-node-hook.js"
	}
	logger.Warn().Msgf("No responsive yc-360 Node.js hook found for pid %d in %s (%s). Node.js-specific data will be skipped; host data is still captured.", pid, runtimeDir, err)
	logger.Log(`To enable Node.js diagnostics capture for pid %d, choose ONE:
  1. Hook mode (recommended, all platforms): start the process with
       NODE_OPTIONS="--require=%s"
     and restart it, then re-run yc-360.
  2. Signal mode (POSIX only, no hook): start the process with the native
     Node flags (--report-on-signal[=SIGUSR2] and/or --trace-gc), then re-run
     yc-360 with -nodejsCaptureMode=signal.`, pid, hookPath)
}
