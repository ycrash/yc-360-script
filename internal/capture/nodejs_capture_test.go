//go:build !windows

package capture

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yc-agent/internal/config"
)

type recordedUpload struct {
	dt      string
	rawURL  string
	bodyLen int
}

type fakeReceiver struct {
	*httptest.Server
	mu      sync.Mutex
	uploads []recordedUpload
}

func newFakeReceiver(t *testing.T) *fakeReceiver {
	t.Helper()
	fr := &fakeReceiver{}
	fr.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fr.mu.Lock()
		fr.uploads = append(fr.uploads, recordedUpload{
			dt:      r.URL.Query().Get("dt"),
			rawURL:  r.URL.String(),
			bodyLen: len(body),
		})
		fr.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "OK")
	}))
	t.Cleanup(fr.Close)
	return fr
}

func (fr *fakeReceiver) endpoint() string { return fr.URL + "?de=test" }

func (fr *fakeReceiver) dtCodes() []string {
	fr.mu.Lock()
	defer fr.mu.Unlock()
	out := make([]string, len(fr.uploads))
	for i, u := range fr.uploads {
		out[i] = u.dt
	}
	return out
}

func newHookCaptureContext(t *testing.T, fh *fakeHook) *NodeCaptureContext {
	t.Helper()
	client, err := NewNodeHookClient(fh.dir, fh.pid)
	if err != nil {
		t.Fatalf("NewNodeHookClient: %v", err)
	}
	return &NodeCaptureContext{PID: fh.pid, RuntimeDir: fh.dir, Mode: NodeCaptureModeHook, Client: client}
}

func deadPid(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn helper process for a dead PID: %v", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Wait()
	if IsProcessExists(pid) {
		t.Skipf("reaped helper PID %d still reported alive; cannot obtain a dead PID deterministically", pid)
	}
	return pid
}

func TestNodeProcessOverviewRetryLoop(t *testing.T) {
	t.Run("retry then succeed", func(t *testing.T) {
		fh := startFakeHook(t, 41001, "tok")
		fh.overviewInvalidUntil.Store(1) // invalid on attempt 1, valid on attempt 2+
		fr := newFakeReceiver(t)

		dir := t.TempDir()
		task := &NodeProcessOverview{Pid: os.Getpid(), Ctx: newHookCaptureContext(t, fh)}
		task.SetEndpoint(fr.endpoint())

		res, err := task.Run(CaptureContext{Dir: dir})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !res.Ok {
			t.Errorf("expected Ok after retry-then-succeed, got Ok=false msg=%q", res.Msg)
		}
		if got := fh.poCallCount.Load(); got != 2 {
			t.Errorf("dumpProcessOverview call count = %d, want 2 (one retry)", got)
		}
		if dts := fr.dtCodes(); len(dts) != 1 || dts[0] != nodeDTProcessOverview {
			t.Errorf("uploaded dt codes = %v, want exactly [%q]", dts, nodeDTProcessOverview)
		}
		if !NodeReportValid(filepath.Join(dir, NodeProcessOverviewFileName)) {
			t.Errorf("final process-overview file should be valid JSON")
		}
		a := requireArtifact(t, res, nodeDTProcessOverview, nil, UploadPolicy{})
		if a.Path != filepath.Join(dir, NodeProcessOverviewFileName) {
			t.Errorf("artifact Path = %q, want the process-overview file", a.Path)
		}
	})

	t.Run("invalid exhausted", func(t *testing.T) {
		fh := startFakeHook(t, 41002, "tok")
		fh.overviewInvalidUntil.Store(99) // invalid on every attempt

		dir := t.TempDir()
		task := &NodeProcessOverview{Pid: os.Getpid(), Ctx: newHookCaptureContext(t, fh)}

		res, _ := task.Run(CaptureContext{Dir: dir})
		if res.Ok {
			t.Errorf("expected failure after exhausting retries")
		}
		wantMsg := fmt.Sprintf("node process overview for pid %d is not well-formed JSON after 2 attempts", os.Getpid())
		if res.Msg != wantMsg {
			t.Errorf("Msg = %q, want %q", res.Msg, wantMsg)
		}
		if got := fh.poCallCount.Load(); got != 2 {
			t.Errorf("call count = %d, want 2", got)
		}
	})

	t.Run("invalid and process dead skips retry", func(t *testing.T) {
		fh := startFakeHook(t, 41003, "tok")
		fh.overviewInvalidUntil.Store(99)
		dead := deadPid(t)

		dir := t.TempDir()
		task := &NodeProcessOverview{Pid: dead, Ctx: newHookCaptureContext(t, fh)}

		// Run()'s top guard rejects an already-dead PID before the loop, so to
		// exercise the loop's mid-capture death branch we call runHook directly
		// with the same PID (which IsProcessExists reports as dead).
		outPath := filepath.Join(dir, NodeProcessOverviewFileName)
		res, _ := task.runHook(outPath)
		if res.Ok {
			t.Errorf("expected failure when the process died mid-capture")
		}
		if !strings.Contains(res.Msg, "died during process overview capture (truncated/invalid report)") {
			t.Errorf("Msg = %q, want the truncated-death variant", res.Msg)
		}
		if got := fh.poCallCount.Load(); got != 1 {
			t.Errorf("call count = %d, want 1 (no retry after death)", got)
		}
	})

	t.Run("rpc error then succeed", func(t *testing.T) {
		fh := startFakeHook(t, 41005, "tok")
		fh.overviewRPCErrorUntil.Store(1) // RPC fails on attempt 1, ok on attempt 2 (process alive)
		fr := newFakeReceiver(t)

		dir := t.TempDir()
		task := &NodeProcessOverview{Pid: os.Getpid(), Ctx: newHookCaptureContext(t, fh)}
		task.SetEndpoint(fr.endpoint())

		res, err := task.Run(CaptureContext{Dir: dir})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !res.Ok {
			t.Errorf("expected Ok after RPC-error-then-succeed, got Ok=false msg=%q", res.Msg)
		}
		if got := fh.poCallCount.Load(); got != 2 {
			t.Errorf("call count = %d, want 2 (retried after the RPC error)", got)
		}
		if dts := fr.dtCodes(); len(dts) != 1 || dts[0] != nodeDTProcessOverview {
			t.Errorf("uploaded dt codes = %v, want exactly [%q]", dts, nodeDTProcessOverview)
		}
	})

	t.Run("rpc error exhausted while alive", func(t *testing.T) {
		fh := startFakeHook(t, 41006, "tok")
		fh.overviewRPCErrorUntil.Store(99) // RPC fails on every attempt, process stays alive

		dir := t.TempDir()
		task := &NodeProcessOverview{Pid: os.Getpid(), Ctx: newHookCaptureContext(t, fh)}

		res, _ := task.Run(CaptureContext{Dir: dir})
		if res.Ok {
			t.Errorf("expected failure after exhausting retries on a persistent RPC error")
		}
		// The final failure surfaces the RPC error itself (not a death/JSON message).
		if !strings.Contains(res.Msg, "dumpProcessOverview failed") {
			t.Errorf("Msg = %q, want the underlying RPC error", res.Msg)
		}
		if got := fh.poCallCount.Load(); got != 2 {
			t.Errorf("call count = %d, want 2 (one retry)", got)
		}
	})

	t.Run("rpc error and process dead", func(t *testing.T) {
		fh := startFakeHook(t, 41004, "tok")
		fh.overviewRPCErrorUntil.Store(99)
		dead := deadPid(t)

		dir := t.TempDir()
		task := &NodeProcessOverview{Pid: dead, Ctx: newHookCaptureContext(t, fh)}

		outPath := filepath.Join(dir, NodeProcessOverviewFileName)
		res, _ := task.runHook(outPath)
		if res.Ok {
			t.Errorf("expected failure on RPC error + dead process")
		}
		if !strings.Contains(res.Msg, "died during process overview capture") {
			t.Errorf("Msg = %q, want the death message", res.Msg)
		}
		if strings.Contains(res.Msg, "truncated/invalid report") {
			t.Errorf("Msg = %q should be the non-truncated death variant (RPC error, not invalid JSON)", res.Msg)
		}
		if got := fh.poCallCount.Load(); got != 1 {
			t.Errorf("call count = %d, want 1", got)
		}
	})
}

func TestNodeUnhandledRejectionsPopulated(t *testing.T) {
	fh := startFakeHook(t, 42001, "tok")
	fr := newFakeReceiver(t)
	outDir := t.TempDir()

	task := &NodeUnhandledRejections{Pid: os.Getpid(), Ctx: newHookCaptureContext(t, fh)}
	task.SetEndpoint(fr.endpoint())

	res, err := task.Run(CaptureContext{Dir: outDir})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Ok {
		t.Fatalf("expected Ok, got Ok=false msg=%q", res.Msg)
	}
	// Uploaded under dt=nodeur — never dt=td, never a placeholder collision.
	if dts := fr.dtCodes(); len(dts) != 1 || dts[0] != nodeDTUnhandledRejections {
		t.Errorf("uploaded dt codes = %v, want exactly [%q]", dts, nodeDTUnhandledRejections)
	}

	// The wired task persisted a populated array (not the empty [] the darwin run
	// saw); the field shape itself is produced by the hook.
	data, err := os.ReadFile(filepath.Join(outDir, NodeUnhandledRejectionsFileName))
	if err != nil {
		t.Fatalf("read rejections file: %v", err)
	}
	var events []map[string]any
	if err := json.Unmarshal(data, &events); err != nil {
		t.Fatalf("rejections file not a valid JSON array: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("event count = %d, want 1", len(events))
	}
	if events[0]["reason"] != "x" {
		t.Errorf("reason = %v, want \"x\"", events[0]["reason"])
	}
	if _, ok := events[0]["epochMs"]; !ok {
		t.Errorf("event missing epochMs field: %v", events[0])
	}
	if _, ok := events[0]["stackTrace"]; !ok {
		t.Errorf("event missing stackTrace field: %v", events[0])
	}
}

// Steps:
//  1. Set -nodejsDiagnosticWindow to 7s.
//  2. Run the NodeHeapProfile task against the fake hook, with a fake yCrash
//     receiver as the upload endpoint.
//
// Expected output:
//   - The task succeeds.
//   - The hook was called exactly once, with windowSeconds = 7.
//   - Exactly one upload is made, under dt=nodehp.
//   - heapprofile.out in the output directory is the heapProfile/v1 artifact
//     the hook wrote.
func TestNodeHeapProfileUploadsProfile(t *testing.T) {
	fh := startFakeHook(t, 44001, "tok")
	fr := newFakeReceiver(t)
	outDir := t.TempDir()
	saved := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = saved })
	config.GlobalConfig.NodejsDiagnosticWindow = config.Duration(7 * time.Second)

	task := &NodeHeapProfile{Pid: os.Getpid(), Ctx: newHookCaptureContext(t, fh)}
	task.SetEndpoint(fr.endpoint())

	res, err := task.Run(CaptureContext{Dir: outDir})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Ok {
		t.Fatalf("expected Ok, got Ok=false msg=%q", res.Msg)
	}
	if got := fh.heapProfileCallCount.Load(); got != 1 {
		t.Errorf("dumpHeapProfile call count = %d, want 1", got)
	}
	if got := fh.heapProfileWindowSeconds.Load(); got != 7 {
		t.Errorf("hook saw windowSeconds = %d, want 7 (the configured diagnostic window)", got)
	}
	if dts := fr.dtCodes(); len(dts) != 1 || dts[0] != nodeDTHeapProfile {
		t.Errorf("uploaded dt codes = %v, want exactly [%q]", dts, nodeDTHeapProfile)
	}
	data, err := os.ReadFile(filepath.Join(outDir, NodeHeapProfileFileName))
	if err != nil {
		t.Fatalf("read heap profile file: %v", err)
	}
	var artifact map[string]any
	if err := json.Unmarshal(data, &artifact); err != nil {
		t.Fatalf("heap profile file is not valid JSON: %v", err)
	}
	if artifact["schema"] != "heapProfile/v1" {
		t.Errorf("schema = %v, want heapProfile/v1", artifact["schema"])
	}
}

// Steps:
//  1. Make the fake hook answer dumpHeapProfile with "unknown method", as a
//     hook file older than 0.9.0 does.
//  2. Run the NodeHeapProfile task.
//
// Expected output:
//   - The task reports a skip (Ok=false) whose message names the loaded hook
//     version and tells the customer to replace the hook file - not the raw
//     "unknown method" RPC error.
//   - The hook is called once (no retry) and nothing is uploaded.
func TestNodeHeapProfileOldHookIsReportedAsSkip(t *testing.T) {
	fh := startFakeHook(t, 44002, "tok")
	fh.heapProfileUnsupported.Store(true)
	fr := newFakeReceiver(t)
	ctx := newHookCaptureContext(t, fh)
	ctx.Hook = &NodePingResult{HookVersion: "0.8.0"}

	task := &NodeHeapProfile{Pid: os.Getpid(), Ctx: ctx}
	task.SetEndpoint(fr.endpoint())

	res, err := task.Run(CaptureContext{Dir: t.TempDir()})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Ok {
		t.Errorf("expected Ok=false when the hook does not support memory profiling")
	}
	for _, want := range []string{"Memory Profile skipped", "version 0.8.0", "does not support memory profiling", "0.9.0 or later"} {
		if !strings.Contains(res.Msg, want) {
			t.Errorf("Msg = %q, want it to contain %q", res.Msg, want)
		}
	}
	if strings.Contains(res.Msg, "unknown method") {
		t.Errorf("Msg = %q leaks the raw RPC error", res.Msg)
	}
	if got := fh.heapProfileCallCount.Load(); got != 1 {
		t.Errorf("dumpHeapProfile call count = %d, want 1 (no retry)", got)
	}
	if dts := fr.dtCodes(); len(dts) != 0 {
		t.Errorf("uploaded dt codes = %v, want none", dts)
	}
}

// Steps:
//  1. Make the fake hook refuse dumpHeapProfile the way the real hook does
//     when an APM agent's heap profiler is already running.
//  2. Run the NodeHeapProfile task.
//
// Expected output:
//   - The task fails (Ok=false) and its message carries the hook's reason
//     verbatim, so the customer can see why there is no Memory Profile.
//   - The hook is called once: a refused capture is never retried, because
//     every attempt that does run ends with a full garbage collection in the
//     customer's process.
//   - Nothing is uploaded and no artifact file is left behind.
func TestNodeHeapProfileHookRefusalIsNotRetried(t *testing.T) {
	const refusal = "another sampling heap profiler is already running in this process"
	fh := startFakeHook(t, 44003, "tok")
	fh.heapProfileError.Store(refusal)
	fr := newFakeReceiver(t)
	outDir := t.TempDir()

	task := &NodeHeapProfile{Pid: os.Getpid(), Ctx: newHookCaptureContext(t, fh)}
	task.SetEndpoint(fr.endpoint())

	res, err := task.Run(CaptureContext{Dir: outDir})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Ok {
		t.Errorf("expected Ok=false when the hook refuses the capture")
	}
	if !strings.Contains(res.Msg, refusal) {
		t.Errorf("Msg = %q, want it to contain the hook's reason %q", res.Msg, refusal)
	}
	if got := fh.heapProfileCallCount.Load(); got != 1 {
		t.Errorf("dumpHeapProfile call count = %d, want 1 (no retry)", got)
	}
	if dts := fr.dtCodes(); len(dts) != 0 {
		t.Errorf("uploaded dt codes = %v, want none", dts)
	}
	if _, statErr := os.Stat(filepath.Join(outDir, NodeHeapProfileFileName)); !os.IsNotExist(statErr) {
		t.Errorf("expected no %s after a refused capture (stat err = %v)", NodeHeapProfileFileName, statErr)
	}
}

func TestNodeGCDumpGCDurationClamp(t *testing.T) {
	fh := startFakeHook(t, 43001, "tok")
	fh.gcNoSleep.Store(true)
	ctx := newHookCaptureContext(t, fh)

	saved := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = saved })
	config.GlobalConfig.OnlyCapture = true // avoid any HTTP upload; we only assert the sent window

	// An (empty) stdout file so captureViaDumpGC's stat + split succeed.
	stdoutPath := filepath.Join(t.TempDir(), "stdout.log")
	if err := os.WriteFile(stdoutPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		cfg    time.Duration
		wantMs int64
	}{
		{"over cap clamps to 60s", 120 * time.Second, nodeMaxDumpGCMs},
		{"non-positive defaults to 30s", 0, 30000},
		{"in range passes through", 45 * time.Second, 45000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config.GlobalConfig.NodejsGCCaptureDuration = config.Duration(tc.cfg)
			gcOut := filepath.Join(t.TempDir(), NodeGCLogFileName)
			g := &NodeGC{Pid: os.Getpid(), Ctx: ctx}
			g.captureViaDumpGC(stdoutPath, gcOut)
			if got := fh.gcRecordedDurationMs.Load(); got != tc.wantMs {
				t.Errorf("dumpGC durationMs = %d, want %d", got, tc.wantMs)
			}
		})
	}
}
