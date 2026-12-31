package capture

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"yc-agent/internal/config"
	"yc-agent/internal/logger"
)

// sensitiveEnvNamePattern must be kept identical to the hook's own
// SENSITIVE_ENV_NAME_PATTERN in yc360-node-hook.js, so hook mode and signal
// mode redact environment variables the same way.
var sensitiveEnvNamePattern = regexp.MustCompile(`(?i)(PASSWORD|PASSWD|PWD|PASS|SECRET|TOKEN|CREDENTIAL|PRIVATE|_KEY|^KEY$|APIKEY|AUTH|CERT)`)

// maskSensitiveEnvVars mirrors the hook's maskSensitiveEnvVars/maskSensitiveValue:
// any variable whose name matches sensitiveEnvNamePattern has its value fully
// replaced with '*' (same length, no portion left visible); everything else is
// passed through unchanged.
func maskSensitiveEnvVars(envVars map[string]any) map[string]any {
	masked := make(map[string]any, len(envVars))
	for name, value := range envVars {
		if s, ok := value.(string); ok && sensitiveEnvNamePattern.MatchString(name) {
			masked[name] = strings.Repeat("*", len(s))
			continue
		}
		masked[name] = value
	}
	return masked
}

const (
	nodeDTProcessOverview     = "nodepo"
	nodeDTEventLoopLag        = "nodeell"
	nodeDTUnhandledRejections = "nodeur"
	nodeDTModuleInventory     = "nodemi"
	nodeDTHandleGrowth        = "nodehg"
	nodeDTPendingPromises     = "nodepp"
	nodeDTGCStats             = "nodegcs"
	nodeDTWorkerCPUProfiles   = "nodewcpu"
	nodeDTHeapProfile         = "nodehp"
)

// nodeAbsOutPath returns the absolute path of name in outDir (cctx.Dir), the
// form the hook needs because it writes the file from inside the target process.
// An empty outDir means the working directory.
func nodeAbsOutPath(outDir, name string) (string, error) {
	if outDir == "" {
		outDir = "."
	}
	return filepath.Abs(filepath.Join(outDir, name))
}

// NodeProcessOverview captures the Diagnostic Report page's Process Overview
// artifact to processoverview.out, uploaded under dt=nodepo.
type NodeProcessOverview struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodeProcessOverview) Run(cctx CaptureContext) (Result, error) {
	if !IsProcessExists(t.Pid) {
		return Result{Msg: fmt.Sprintf("process %d does not exist", t.Pid), Ok: false}, nil
	}
	outPath, err := nodeAbsOutPath(cctx.Dir, NodeProcessOverviewFileName)
	if err != nil {
		return Result{Msg: err.Error(), Ok: false}, err
	}

	if t.Session != nil && t.Session.Mode == NodeCaptureModeSignal {
		return t.runSignal(outPath)
	}
	return t.runHook(outPath)
}

func (t *NodeProcessOverview) runHook(outPath string) (Result, error) {
	if t.Session == nil || !t.Session.HookAvailable() {
		return Result{Msg: nodeHookNotAvailableMsg("Process Overview", t.Pid), Ok: false}, nil
	}
	if err := prepareNodeHookOutPath(outPath); err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}

	const maxAttempts = 2
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err := t.Session.Client.DumpProcessOverview(outPath)
		if err != nil {
			// The RPC itself failed. If the process died, surface that distinctly.
			if !IsProcessExists(t.Pid) {
				return Result{Msg: fmt.Sprintf("node process %d died during process overview capture", t.Pid), Ok: false}, nil
			}
			if attempt < maxAttempts {
				logger.Log("node dumpProcessOverview pid=%d attempt %d failed (%s); retrying", t.Pid, attempt, err)
				time.Sleep(750 * time.Millisecond)
				continue
			}
			return Result{Msg: err.Error(), Ok: false}, nil
		}

		if NodeReportValid(outPath) {
			return t.upload(outPath), nil
		}

		// Output is present but not well-formed JSON — the classic crash signature.
		if !IsProcessExists(t.Pid) {
			return Result{Msg: fmt.Sprintf("node process %d died during process overview capture (truncated/invalid report)", t.Pid), Ok: false}, nil
		}
		if attempt < maxAttempts {
			logger.Log("node dumpProcessOverview pid=%d produced invalid JSON on attempt %d; retrying after short delay", t.Pid, attempt)
			time.Sleep(750 * time.Millisecond)
			continue
		}
		return Result{Msg: fmt.Sprintf("node process overview for pid %d is not well-formed JSON after %d attempts", t.Pid, maxAttempts), Ok: false}, nil
	}

	return Result{Msg: "unreachable", Ok: false}, nil
}

func (t *NodeProcessOverview) runSignal(outPath string) (Result, error) {
	timeout := nodeSignalCaptureTimeout()
	reportPath, err := NodeSignalReportCapture(t.Pid, config.GlobalConfig.NodejsReportSignal, timeout)
	if err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}
	if err := nodeMoveFile(reportPath, outPath); err != nil {
		return Result{Msg: fmt.Sprintf("failed moving report %s to %s: %s", reportPath, outPath, err), Ok: false}, nil
	}
	if !NodeReportValid(outPath) {
		return Result{Msg: fmt.Sprintf("node signal-mode report for pid %d is not well-formed JSON", t.Pid), Ok: false}, nil
	}
	if err := reshapeNodeReportToProcessOverview(outPath); err != nil {
		return Result{Msg: fmt.Sprintf("failed reshaping signal-mode report for pid %d: %s", t.Pid, err), Ok: false}, nil
	}
	return t.upload(outPath), nil
}

func (t *NodeProcessOverview) upload(outPath string) Result {
	file, err := os.Open(outPath)
	if err != nil {
		return Result{Msg: fmt.Sprintf("failed opening %s: %s", outPath, err), Ok: false}
	}
	defer file.Close()
	msg, ok := PostData(t.Endpoint(), nodeDTProcessOverview, file)
	return Result{Msg: msg, Ok: ok, Artifacts: newArtifact(file, "dt="+nodeDTProcessOverview, UploadPolicy{})}
}

// ---------------------------------------------------------------------------
// Heap summary (heap substitute)
// ---------------------------------------------------------------------------

// NodeHeapSummary captures a lightweight heap overview + per-space histogram to
// hdsub.out. Hook-only: signal mode has no heap-summary equivalent.
type NodeHeapSummary struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodeHeapSummary) Run(cctx CaptureContext) (Result, error) {
	if t.Session != nil && t.Session.Mode == NodeCaptureModeSignal {
		return Result{Msg: "Heap Summary is unavailable in Signal Mode (requires Hook Mode; no native-flag equivalent).", Ok: false}, nil
	}
	if t.Session == nil || !t.Session.HookAvailable() {
		return Result{Msg: nodeHookNotAvailableMsg("Heap Summary", t.Pid), Ok: false}, nil
	}
	if !IsProcessExists(t.Pid) {
		return Result{Msg: fmt.Sprintf("process %d does not exist", t.Pid), Ok: false}, nil
	}

	outPath, err := nodeAbsOutPath(cctx.Dir, NodeHeapSummaryName)
	if err != nil {
		return Result{Msg: err.Error(), Ok: false}, err
	}
	if err := prepareNodeHookOutPath(outPath); err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}
	if err := t.Session.Client.DumpHeapSummary(outPath); err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}

	file, err := os.Open(outPath)
	if err != nil {
		return Result{Msg: fmt.Sprintf("failed opening %s: %s", outPath, err), Ok: false}, nil
	}
	defer file.Close()
	msg, ok := PostData(t.Endpoint(), "hdsub", file)
	return Result{Msg: msg, Ok: ok, Artifacts: newArtifact(file, "dt="+"hdsub", UploadPolicy{})}, nil
}

// ---------------------------------------------------------------------------
// CPU profile
// ---------------------------------------------------------------------------

// NodeCPUProfile captures a V8 CPU profile to cpuprofile.out. Hook-only and
// asynchronous over its window.
type NodeCPUProfile struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodeCPUProfile) Run(cctx CaptureContext) (Result, error) {
	if t.Session == nil || !t.Session.HookAvailable() {
		return Result{Msg: nodeHookNotAvailableMsg("CPU Profile", t.Pid), Ok: false}, nil
	}
	if !IsProcessExists(t.Pid) {
		return Result{Msg: fmt.Sprintf("process %d does not exist", t.Pid), Ok: false}, nil
	}

	outPath, err := nodeAbsOutPath(cctx.Dir, NodeCPUProfileFileName)
	if err != nil {
		return Result{Msg: err.Error(), Ok: false}, err
	}
	if err := prepareNodeHookOutPath(outPath); err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}

	windowSeconds := nodeCPUProfileWindowSeconds()
	if _, err := t.Session.Client.DumpCPUProfile(outPath, windowSeconds); err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}

	file, err := os.Open(outPath)
	if err != nil {
		return Result{Msg: fmt.Sprintf("failed opening %s: %s", outPath, err), Ok: false}, nil
	}
	defer file.Close()
	msg, ok := PostData(t.Endpoint(), "cpuprofile", file)
	return Result{Msg: msg, Ok: ok, Artifacts: newArtifact(file, "dt="+"cpuprofile", UploadPolicy{})}, nil
}

// NodeWorkerCPUProfiles captures per-worker V8 CPU profiles to
// workercpuprofiles.out (hottest workers first, capped by the hook).
// Hook-only and asynchronous over its window; non-yielding workers may
// appear only in unresponsiveCount.
//
// Customer-process overhead (dt=nodewcpu): NOT continuous and NOT part of the
// M3 steady cycle. Opt-in via -nodejsWorkerCPUProfile (default false) for
// on-demand/onlyCapture and M3 incident FullCapture. When enabled, during the
// profile window (same default as dumpCPUProfile, typically ~30s) the hook
// runs V8's sampling Profiler in up to -nodejsWorkerProfileCount (default 10,
// max 100) worker isolates in parallel — roughly the cost of one main-thread
// dumpCPUProfile per profiled worker. Sampling (not instrumenting);
// non-yielding busy loops never start the profiler so they add no sampling
// overhead.
type NodeWorkerCPUProfiles struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodeWorkerCPUProfiles) Run(cctx CaptureContext) (Result, error) {
	if t.Session == nil || !t.Session.HookAvailable() {
		return Result{Msg: nodeHookNotAvailableMsg("Worker CPU Profiles", t.Pid), Ok: false}, nil
	}
	if !IsProcessExists(t.Pid) {
		return Result{Msg: fmt.Sprintf("process %d does not exist", t.Pid), Ok: false}, nil
	}

	outPath, err := nodeAbsOutPath(cctx.Dir, NodeWorkerCPUProfilesFileName)
	if err != nil {
		return Result{Msg: err.Error(), Ok: false}, err
	}
	if err := prepareNodeHookOutPath(outPath); err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}

	windowSeconds := nodeCPUProfileWindowSeconds()
	maxWorkers := nodeWorkerProfileCount()
	if _, err := t.Session.Client.DumpWorkerCPUProfiles(outPath, windowSeconds, maxWorkers); err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}

	file, err := os.Open(outPath)
	if err != nil {
		return Result{Msg: fmt.Sprintf("failed opening %s: %s", outPath, err), Ok: false}, nil
	}
	defer file.Close()
	msg, ok := PostData(t.Endpoint(), nodeDTWorkerCPUProfiles, file)
	return Result{Msg: msg, Ok: ok, Artifacts: newArtifact(file, "dt="+nodeDTWorkerCPUProfiles, UploadPolicy{})}, nil
}

// NodeHeapProfile captures the Memory Profile page's allocation profile to
// heapprofile.out, uploaded under dt=nodehp: which functions allocated the
// memory that is still alive, without taking a heap snapshot. Hook-only, main
// thread only, and asynchronous over its window (-nodejsDiagnosticWindow,
// default 30s).
//
// Customer-process overhead: NOT continuous and NOT part of the M3 steady
// cycle. On by default for on-demand, onlyCapture and M3 incident FullCapture.
// Turn it off with -nodejsMemoryProfile=false, or with -minimalTouch. The
// reason is what happens at the end of the window rather than during it:
//   - During the window V8 samples one allocation per 512 KiB allocated. In our
//     measurements that cost was not distinguishable from run-to-run noise.
//   - At the end of the window V8 runs one full garbage collection, on the
//     application's main thread, so that only live memory is reported. It
//     cannot be switched off. The pause grows with the number of live objects:
//     roughly 0.1 s at 50-80 MB, 0.2-0.4 s at 250 MB and 0.6-1.6 s at 1 GB of
//     small objects in our measurements, with outliers up to 16 s at 1 GB.
//
// The hook records the pause it actually caused (stopPauseMs) in the artifact,
// and this task logs it.
type NodeHeapProfile struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodeHeapProfile) Run(cctx CaptureContext) (Result, error) {
	const label = "Memory Profile"
	window := nodeDiagnosticWindowSeconds()

	// A hook file older than 0.9.0 does not know dumpHeapProfile. That is a
	// deployment state to report, not a capture failure to retry, so it gets
	// its own message telling the customer what to update.
	hookTooOld := false
	res, err := nodeDiagnosticCapture(t.Endpoint(), t.Pid, t.Session, cctx.Dir, NodeHeapProfileFileName, label, nodeDTHeapProfile, func(outPath string) error {
		profile, rpcErr := t.Session.Client.DumpHeapProfile(outPath, window)
		if rpcErr != nil {
			hookTooOld = nodeHookMethodUnsupported(rpcErr, "dumpHeapProfile")
			return rpcErr
		}
		logger.Log("node memory profile pid=%d: %d bytes of live allocations sampled over %ds in %d call-tree nodes; stopping the sampler paused the process for %.0f ms",
			t.Pid, profile.SampledBytes, window, profile.NodeCount, profile.StopPauseMs)
		return nil
	})
	if hookTooOld {
		return Result{Msg: nodeHeapProfileHookTooOldMsg(t.Pid, t.Session), Ok: false}, nil
	}
	return res, err
}

func nodeHeapProfileHookTooOldMsg(pid int, session *NodeHookSession) string {
	loaded := "an older version"
	if session != nil && session.Hook != nil && session.Hook.HookVersion != "" {
		loaded = "version " + session.Hook.HookVersion
	}
	return fmt.Sprintf("Memory Profile skipped for PID %d: the yCrash Node.js hook loaded in this process (%s) does not support memory profiling. "+
		"Replace the hook file with the one shipped with this yc-360 release (0.9.0 or later) and restart the application.", pid, loaded)
}

func nodeDiagnosticCapture(endpoint string, pid int, session *NodeHookSession, outDir, fileName, label, dt string, doRPC func(outPath string) error) (Result, error) {
	if session != nil && session.Mode == NodeCaptureModeSignal {
		return Result{Msg: fmt.Sprintf("%s is unavailable in Signal Mode (requires Hook Mode).", label), Ok: false}, nil
	}
	if session == nil || !session.HookAvailable() {
		return Result{Msg: nodeHookNotAvailableMsg(label, pid), Ok: false}, nil
	}
	if !IsProcessExists(pid) {
		return Result{Msg: fmt.Sprintf("process %d does not exist", pid), Ok: false}, nil
	}

	outPath, err := nodeAbsOutPath(outDir, fileName)
	if err != nil {
		return Result{Msg: err.Error(), Ok: false}, err
	}
	if err := prepareNodeHookOutPath(outPath); err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}
	if err := doRPC(outPath); err != nil {
		return Result{Msg: err.Error(), Ok: false}, nil
	}

	file, err := os.Open(outPath)
	if err != nil {
		return Result{Msg: fmt.Sprintf("failed opening %s: %s", outPath, err), Ok: false}, nil
	}
	defer file.Close()
	msg, ok := PostData(endpoint, dt, file)
	return Result{Msg: msg, Ok: ok, Artifacts: newArtifact(file, "dt="+dt, UploadPolicy{})}, nil
}

// NodeEventLoopLag captures event-loop lag and utilization to eventlooplag.out.
// The hook writes one eventLoopMetrics/v1 object. Both signals are in each sample.
// WindowSeconds 0 keeps the on-demand diagnostic window. M3 sets a short window.
type NodeEventLoopLag struct {
	Capture
	Pid     int
	Session *NodeHookSession
	// WindowSeconds overrides the capture window when > 0.
	// M3 passes NodeM3EventLoopWindowSeconds. On-demand leaves this 0.
	WindowSeconds int
}

func (t *NodeEventLoopLag) eventLoopLagWindowSeconds() int {
	if t.WindowSeconds > 0 {
		return t.WindowSeconds
	}
	return nodeDiagnosticWindowSeconds()
}

func (t *NodeEventLoopLag) Run(cctx CaptureContext) (Result, error) {
	window := t.eventLoopLagWindowSeconds()
	return nodeDiagnosticCapture(t.Endpoint(), t.Pid, t.Session, cctx.Dir, NodeEventLoopLagFileName, "Event Loop Lag", nodeDTEventLoopLag, func(outPath string) error {
		_, err := t.Session.Client.DumpEventLoopLag(outPath, window)
		return err
	})
}

// NodeUnhandledRejections captures unhandled promise rejections to rejections.out.
type NodeUnhandledRejections struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodeUnhandledRejections) Run(cctx CaptureContext) (Result, error) {
	window := nodeDiagnosticWindowSeconds()
	return nodeDiagnosticCapture(t.Endpoint(), t.Pid, t.Session, cctx.Dir, NodeUnhandledRejectionsFileName, "Unhandled Rejections", nodeDTUnhandledRejections, func(outPath string) error {
		res, err := t.Session.Client.DumpUnhandledRejections(outPath, window)
		if err == nil && res != nil && res.Truncated {
			logger.Log("node unhandled rejections pid=%d: captured %d of %d events (truncated at hook cap)", t.Pid, res.EventCount, res.TotalCount)
		}
		return err
	})
}

// NodeModuleInventory captures the loaded-package inventory to modules.out.
// Synchronous — no capture window.
type NodeModuleInventory struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodeModuleInventory) Run(cctx CaptureContext) (Result, error) {
	return nodeDiagnosticCapture(t.Endpoint(), t.Pid, t.Session, cctx.Dir, NodeModuleInventoryFileName, "Module Inventory", nodeDTModuleInventory, func(outPath string) error {
		_, err := t.Session.Client.DumpModuleInventory(outPath)
		return err
	})
}

// NodeHandleGrowth captures active handle/request growth samples to
// handlegrowth.out.
type NodeHandleGrowth struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodeHandleGrowth) Run(cctx CaptureContext) (Result, error) {
	window := nodeDiagnosticWindowSeconds()
	interval := nodeHandleGrowthIntervalSeconds(window)
	return nodeDiagnosticCapture(t.Endpoint(), t.Pid, t.Session, cctx.Dir, NodeHandleGrowthFileName, "Handle Growth", nodeDTHandleGrowth, func(outPath string) error {
		_, err := t.Session.Client.DumpHandleGrowth(outPath, window, interval)
		return err
	})
}

// NodePendingPromises captures pending Promise count samples to
// pendingpromises.out (window-only async_hooks PROMISE tracking).
type NodePendingPromises struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodePendingPromises) Run(cctx CaptureContext) (Result, error) {
	window := nodeDiagnosticWindowSeconds()
	interval := nodeHandleGrowthIntervalSeconds(window)
	return nodeDiagnosticCapture(t.Endpoint(), t.Pid, t.Session, cctx.Dir, NodePendingPromisesFileName, "Pending Promises", nodeDTPendingPromises, func(outPath string) error {
		_, err := t.Session.Client.DumpPendingPromises(outPath, window, interval, config.NodePromiseStacksEnabled())
		return err
	})
}

// NodeGCStats captures structured perf_hooks GC events to gcstats.out. Provided
// for completeness but not yet wired into the on-demand/M3 flow.
type NodeGCStats struct {
	Capture
	Pid     int
	Session *NodeHookSession
}

func (t *NodeGCStats) Run(cctx CaptureContext) (Result, error) {
	window := nodeDiagnosticWindowSeconds()
	return nodeDiagnosticCapture(t.Endpoint(), t.Pid, t.Session, cctx.Dir, NodeGCStatsFileName, "GC Stats", nodeDTGCStats, func(outPath string) error {
		_, err := t.Session.Client.DumpGCStats(outPath, window)
		return err
	})
}

// ---------------------------------------------------------------------------
// GC log (continuous split, or on-demand dumpGC fallback)
// ---------------------------------------------------------------------------

// NodeGC captures the GC log.
type NodeGC struct {
	Capture
	Pid     int
	Session *NodeHookSession
	Tracker *NodeGCTracker // non-nil ⇒ M3 incremental delta reads
	M3      bool           // M3 mode: continuous only, no dumpGC fallback
}

func (t *NodeGC) Run(cctx CaptureContext) (Result, error) {
	gcOutPath, err := nodeAbsOutPath(cctx.Dir, NodeGCLogFileName)
	if err != nil {
		return Result{Msg: err.Error(), Ok: false}, err
	}
	appOutPath, err := nodeAbsOutPath(cctx.Dir, NodeAppLogFileName)
	if err != nil {
		return Result{Msg: err.Error(), Ok: false}, err
	}

	stdoutPath, stdoutErr := ResolveNodeGCStdoutPath(t.Pid)
	hasFlag := NodeHasTraceGCFlag(t.Pid)
	continuous := hasFlag && stdoutErr == nil && stdoutPath != ""

	if continuous {
		// Continuous mode reads the WHOLE stdout file (on-demand) or the delta
		// since last cycle (M3) and splits it into gc.log + NodeAppLogFileName.
		if t.Tracker != nil {
			if fi, statErr := os.Stat(stdoutPath); statErr == nil {
				if t.Tracker.InitIfAbsent(t.Pid, stdoutPath, fi.Size()) {
					return Result{Msg: fmt.Sprintf("node gc: began M3 monitoring for pid %d at offset %d; GC/app delta uploads from the next cycle", t.Pid, fi.Size()), Ok: true}, nil
				}
			}
		}

		startOffset := int64(0)
		if t.Tracker != nil {
			startOffset = t.Tracker.Offset(t.Pid, stdoutPath)
		}
		newOffset, result := t.splitToFiles(stdoutPath, startOffset, gcOutPath, appOutPath, true)
		if t.Tracker != nil {
			t.Tracker.SetOffset(t.Pid, stdoutPath, newOffset)
		}
		return result, nil
	}

	// On-demand hook fallback: toggle --trace_gc for a bounded window, then read
	// the delta from the target's stdout file.
	if !t.M3 && t.Session != nil && t.Session.HookAvailable() {
		if stdoutErr != nil || stdoutPath == "" {
			return Result{Msg: fmt.Sprintf("node gc log unavailable for pid %d: --trace-gc not set and stdout is not a readable file (%v) - "+
				"set -nodejsGCLogPath to the file this process's stdout is redirected to (auto-discovery has no implementation on Windows, "+
				"and isn't always reliable elsewhere), then retry", t.Pid, stdoutErr), Ok: false}, nil
		}
		return t.captureViaDumpGC(stdoutPath, gcOutPath), nil
	}

	reason := "continuous --trace-gc not detected"
	if stdoutErr != nil {
		reason = stdoutErr.Error() + " - set -nodejsGCLogPath to override auto-discovery"
	} else if !hasFlag {
		reason = "process was not started with --trace-gc"
	}
	return Result{Msg: fmt.Sprintf("node gc log not captured for pid %d: %s", t.Pid, reason), Ok: false}, nil
}

// ResolveNodeGCStdoutPath resolves the file V8's --trace-gc output is being
// written to. A customer-configured -nodejsGCLogPath always wins over
// auto-discovery (resolveNodeStdoutFile): that auto-discovery has no
// implementation on Windows at all (see nodejs_gc_stdout_others.go) and relies
// on shelling out (lsof) on macOS, so a known-good, customer-supplied path is
// strictly more reliable wherever the customer already knows it.
func ResolveNodeGCStdoutPath(pid int) (string, error) {
	if configured := strings.TrimSpace(config.GlobalConfig.NodejsGCLogPath); configured != "" {
		info, err := os.Stat(configured)
		if err != nil {
			return "", fmt.Errorf("configured -nodejsGCLogPath %q is not accessible: %w", configured, err)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("configured -nodejsGCLogPath %q is not a regular file", configured)
		}
		return configured, nil
	}
	return resolveNodeStdoutFile(pid)
}

// captureViaDumpGC records the stdout file size, toggles GC tracing for a
// window via the hook, then extracts GC lines from the newly-appended slice.
func (t *NodeGC) captureViaDumpGC(stdoutPath, gcOutPath string) Result {
	var startSize int64
	if fi, err := os.Stat(stdoutPath); err == nil {
		startSize = fi.Size()
	}

	durationMs := int(config.GlobalConfig.NodejsGCCaptureDuration.Duration() / time.Millisecond)
	if durationMs <= 0 {
		durationMs = 30000
	}
	if durationMs > nodeMaxDumpGCMs {
		durationMs = nodeMaxDumpGCMs
	}

	logger.Log("node gc: pid %d not started with --trace-gc; using bounded dumpGC window of %dms", t.Pid, durationMs)
	if _, err := t.Session.Client.DumpGC(durationMs); err != nil {
		return Result{Msg: fmt.Sprintf("node dumpGC failed for pid %d: %s", t.Pid, err), Ok: false}
	}

	_, result := t.splitToFiles(stdoutPath, startSize, gcOutPath, "", false)
	return result
}

func (t *NodeGC) splitToFiles(stdoutPath string, startOffset int64, gcOutPath, appOutPath string, writeAppLog bool) (int64, Result) {
	gcFile, err := os.Create(gcOutPath)
	if err != nil {
		return startOffset, Result{Msg: fmt.Sprintf("failed creating %s: %s", gcOutPath, err), Ok: false}
	}

	var otherOut io.Writer
	var appFile *os.File
	if writeAppLog {
		appFile, err = os.Create(appOutPath)
		if err != nil {
			gcFile.Close()
			return startOffset, Result{Msg: fmt.Sprintf("failed creating %s: %s", appOutPath, err), Ok: false}
		}
		otherOut = appFile
	} else {
		otherOut = io.Discard
	}

	newOffset, _, otherLines, splitErr := SplitNodeGCFrom(stdoutPath, startOffset, gcFile, otherOut)

	_ = gcFile.Sync()
	closeErr := gcFile.Close()
	if appFile != nil {
		_ = appFile.Sync()
		if e := appFile.Close(); closeErr == nil {
			closeErr = e
		}
	}
	if splitErr != nil {
		return startOffset, Result{Msg: fmt.Sprintf("failed reading node gc log %s: %s", stdoutPath, splitErr), Ok: false}
	}
	if closeErr != nil {
		return newOffset, Result{Msg: fmt.Sprintf("failed writing node gc artifacts: %s", closeErr), Ok: false}
	}

	result := t.uploadGCFile(gcOutPath)

	if writeAppLog {
		if otherLines > 0 {
			result.Artifacts = append(result.Artifacts, t.uploadAppFile(appOutPath)...)
		} else {
			// Nothing but GC lines; don't leave an empty file in the zip.
			_ = os.Remove(appOutPath)
		}
	}
	return newOffset, result
}

func (t *NodeGC) uploadGCFile(gcOutPath string) Result {
	gcFile, err := os.Open(gcOutPath)
	if err != nil {
		return Result{Msg: fmt.Sprintf("failed opening %s: %s", gcOutPath, err), Ok: false}
	}
	defer gcFile.Close()

	if fi, statErr := gcFile.Stat(); statErr == nil && fi.Size() == 0 {
		return Result{Msg: fmt.Sprintf("no GC lines captured for pid %d (no GC activity in this window — expected, not a failure)", t.Pid), Ok: true}
	}

	msg, ok := PostData(t.Endpoint(), "gc", gcFile)
	return Result{Msg: msg, Ok: ok, Artifacts: newArtifact(gcFile, "dt=gc", UploadPolicy{})}
}

// uploadAppFile uploads the split-off non-GC output and returns its artifact.
func (t *NodeGC) uploadAppFile(appOutPath string) []Artifact {
	appFile, err := os.Open(appOutPath)
	if err != nil {
		return nil
	}
	defer appFile.Close()
	query := "dt=applog&logName=" + NodeAppLogDisplayName
	msg, ok := PostCustomData(t.Endpoint(), query, appFile)
	logger.Log("node gc: uploaded split-off non-GC output as %s (ok=%t): %s", NodeAppLogDisplayName, ok, msg)
	return newArtifact(appFile, query, UploadPolicy{})
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// nodeHookNotAvailableMsg is the user-facing skip reason when Hook Mode
// capture is attempted against a PID that has no responsive yc-360 Node.js
// hook. Keep this wording actionable: customers often hit this by picking an
// npm wrapper PID (npm run …) instead of the app process, or by forgetting
// NODE_OPTIONS=--require.
func nodeHookNotAvailableMsg(feature string, pid int) string {
	return fmt.Sprintf("%s skipped for PID %d: the yCrash Node.js hook is not loaded in this process. "+
		"Start the app with NODE_OPTIONS=--require=<path-to-yc360-node-hook.js>, then re-run yc-360. "+
		"If several node.exe / node processes are running, confirm you passed the application PID (not an npm wrapper).",
		feature, pid)
}

func nodeSignalCaptureTimeout() time.Duration {
	if d := config.GlobalConfig.CmdTimeout.Duration(); d > 0 {
		return d
	}
	return 60 * time.Second
}

func nodeCPUProfileWindowSeconds() int {
	seconds := int(config.GlobalConfig.NodejsCPUProfileDuration.Duration().Seconds())
	if seconds < nodeMinCPUProfileSeconds {
		seconds = 30
	}
	if seconds > nodeMaxCPUProfileSeconds {
		seconds = nodeMaxCPUProfileSeconds
	}
	return seconds
}

// nodeWorkerProfileCount returns how many worker isolates to CPU-profile.
// Honors -nodejsWorkerProfileCount; clamps to [1, 100] and falls back to 10
// when unset or out of range (same pattern as nodeCPUProfileWindowSeconds).
func nodeWorkerProfileCount() int {
	n := config.GlobalConfig.NodejsWorkerProfileCount
	if n < nodeMinWorkerProfileCount {
		return nodeDefaultWorkerProfileCount
	}
	if n > nodeMaxWorkerProfileCount {
		return nodeMaxWorkerProfileCount
	}
	return n
}

func nodeDiagnosticWindowSeconds() int {
	seconds := int(config.GlobalConfig.NodejsDiagnosticWindow.Duration().Seconds())
	if seconds < nodeMinWindowSeconds {
		seconds = 30
	}
	if seconds > nodeMaxWindowSeconds {
		seconds = nodeMaxWindowSeconds
	}
	return seconds
}

// nodeM3EventLoopWindowSeconds is the steady-M3 sample window for dumpEventLoopLag.
// 8 seconds leaves room for the rest of the cycle. The hook samples once a
// second, so the window still produces intervals long enough for utilization
// (intervals under 100 ms are discarded). 3 seconds is the shortest window
// that still yields more than one sample. 15 seconds is the longest M3 may use.
const (
	nodeM3EventLoopWindowDefault = 8
	nodeM3EventLoopWindowMin     = 3
	nodeM3EventLoopWindowMax     = 15
)

// NodeM3EventLoopWindowSeconds returns the steady-M3 event-loop sampling window.
// On-demand capture does not call this. It leaves WindowSeconds at 0 and uses
// the longer diagnostic window.
func NodeM3EventLoopWindowSeconds() int {
	seconds := nodeM3EventLoopWindowDefault
	if seconds < nodeM3EventLoopWindowMin {
		seconds = nodeM3EventLoopWindowMin
	}
	if seconds > nodeM3EventLoopWindowMax {
		seconds = nodeM3EventLoopWindowMax
	}
	return seconds
}

func nodeHandleGrowthIntervalSeconds(window int) int {
	interval := 5
	if interval >= window {
		interval = max(window/2, 1)
	}
	return interval
}

func reshapeNodeReportToProcessOverview(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var report map[string]any
	if err := json.Unmarshal(data, &report); err != nil {
		return err
	}

	// callStack: the flat frame-string array from javascriptStack.stack, or null
	// if the report shape is unexpected.
	var callStack any
	if js, ok := report["javascriptStack"].(map[string]any); ok {
		if stack, ok := js["stack"].([]any); ok {
			callStack = stack
		}
	}
	report["callStack"] = callStack

	delete(report, "javascriptStack")
	delete(report, "nativeStack")
	delete(report, "sharedObjects")
	delete(report, "workers")

	// Node's --report-on-signal writes environmentVariables unmasked (unlike
	// hook mode, which masks before the report ever touches disk - see the
	// hook's own maskSensitiveEnvVars). Mask sensitive-looking values here,
	// in place, rather than dropping the block outright, so signal-mode
	// reports get the same Environment Variables visibility as hook mode.
	if envVars, ok := report["environmentVariables"].(map[string]any); ok {
		report["environmentVariables"] = maskSensitiveEnvVars(envVars)
	}

	out, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644)
}

func nodeMoveFile(src, dst string) error {
	if src == dst {
		return nil
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return err
	}
	_ = os.Remove(src)
	return nil
}

func prepareNodeHookOutPath(outPath string) error {
	dir := filepath.Dir(outPath)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return fmt.Errorf("failed creating node hook output directory %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		logger.Log("WARNING: failed setting node hook output directory %s to 0777: %s; hook writes may fail if the target process runs as another user", dir, err)
	}
	if err := os.Remove(outPath); err != nil && !os.IsNotExist(err) {
		logger.Log("WARNING: failed removing stale node hook artifact %s: %s; hook overwrite may fail if file ownership differs", outPath, err)
	}
	return nil
}
