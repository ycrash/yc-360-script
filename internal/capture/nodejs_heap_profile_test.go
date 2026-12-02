package capture

import (
	"encoding/json"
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

// Tests for the Memory Profile capture (NodeHeapProfile / dumpHeapProfile) that
// run on every operating system, Windows included. The fake-hook tests for the
// same capture live in nodejs_capture_test.go and nodejs_ipc_test.go, which are
// POSIX-only because the fake hook listens on a Unix socket.

// heapProfileUploads records what a NodeHeapProfile task uploaded.
type heapProfileUploads struct {
	*httptest.Server
	mu     sync.Mutex
	dts    []string
	bodies [][]byte
}

func newHeapProfileUploads(t *testing.T) *heapProfileUploads {
	t.Helper()
	u := &heapProfileUploads{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.dts = append(u.dts, r.URL.Query().Get("dt"))
		u.bodies = append(u.bodies, body)
		u.mu.Unlock()
		_, _ = io.WriteString(w, "OK")
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *heapProfileUploads) snapshot() ([]string, [][]byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.dts...), append([][]byte(nil), u.bodies...)
}

// exitedPid returns the PID of a process that has already exited. It re-runs
// this test binary with a filter that matches no test, which works the same
// way on every operating system.
func exitedPid(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn a helper process: %v", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Wait()
	// Windows can keep an exited process's entry around for a moment.
	for deadline := time.Now().Add(3 * time.Second); IsProcessExists(pid); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Skipf("exited helper PID %d is still reported alive; cannot obtain a dead PID", pid)
		}
	}
	return pid
}

// Steps:
//  1. Run the NodeHeapProfile task with a Signal Mode capture context.
//
// Expected output:
//   - The task reports (Ok=false) that Memory Profile is unavailable in Signal
//     Mode, without an error and without uploading anything.
func TestNodeHeapProfileUnavailableInSignalMode(t *testing.T) {
	uploads := newHeapProfileUploads(t)
	task := &NodeHeapProfile{Pid: os.Getpid(), Ctx: &NodeCaptureContext{Mode: NodeCaptureModeSignal}}
	task.SetEndpoint(uploads.URL + "?de=test")

	res, err := task.Run(CaptureContext{Dir: t.TempDir()})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Ok {
		t.Errorf("expected Ok=false in Signal Mode")
	}
	if want := "Memory Profile is unavailable in Signal Mode (requires Hook Mode)."; res.Msg != want {
		t.Errorf("Msg = %q, want %q", res.Msg, want)
	}
	if dts, _ := uploads.snapshot(); len(dts) != 0 {
		t.Errorf("uploads = %v, want none", dts)
	}
}

// Steps (once per case):
//  1. Run the NodeHeapProfile task with no capture context at all, and with a
//     Hook Mode context whose hook was not found.
//
// Expected output:
//   - The task reports (Ok=false) that the hook is not loaded in the process
//     and how to load it. No error, no panic, nothing uploaded, no file
//     written.
func TestNodeHeapProfileSkippedWhenHookIsNotLoaded(t *testing.T) {
	cases := map[string]*NodeCaptureContext{
		"no capture context":             nil,
		"hook mode, hook not responding": {Mode: NodeCaptureModeHook},
	}
	for name, ctx := range cases {
		t.Run(name, func(t *testing.T) {
			uploads := newHeapProfileUploads(t)
			outDir := t.TempDir()
			task := &NodeHeapProfile{Pid: os.Getpid(), Ctx: ctx}
			task.SetEndpoint(uploads.URL + "?de=test")

			res, err := task.Run(CaptureContext{Dir: outDir})

			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Ok {
				t.Errorf("expected Ok=false without a hook")
			}
			if !strings.HasPrefix(res.Msg, "Memory Profile skipped for PID ") || !strings.Contains(res.Msg, "hook is not loaded") {
				t.Errorf("Msg = %q, want the hook-not-loaded skip message", res.Msg)
			}
			if dts, _ := uploads.snapshot(); len(dts) != 0 {
				t.Errorf("uploads = %v, want none", dts)
			}
			if _, statErr := os.Stat(filepath.Join(outDir, NodeHeapProfileFileName)); !os.IsNotExist(statErr) {
				t.Errorf("expected no %s (stat err = %v)", NodeHeapProfileFileName, statErr)
			}
		})
	}
}

// Steps:
//  1. Obtain the PID of a process that has already exited.
//  2. Run the NodeHeapProfile task for that PID with a hook client present.
//
// Expected output:
//   - The task reports (Ok=false) that the process does not exist, before
//     making any RPC (the client has no registration, so an RPC would panic).
func TestNodeHeapProfileProcessGone(t *testing.T) {
	pid := exitedPid(t)
	ctx := &NodeCaptureContext{PID: pid, Mode: NodeCaptureModeHook, Client: &NodeHookClient{PID: pid}}
	task := &NodeHeapProfile{Pid: pid, Ctx: ctx}

	res, err := task.Run(CaptureContext{Dir: t.TempDir()})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Ok {
		t.Errorf("expected Ok=false for a process that no longer exists")
	}
	if !strings.Contains(res.Msg, "does not exist") {
		t.Errorf("Msg = %q, want the process-does-not-exist message", res.Msg)
	}
}

// Steps:
//  1. Call DumpHeapProfile with windowSeconds 0, -1 and 301 on a client that
//     has no hook to talk to.
//
// Expected output:
//   - Each call fails with the "windowSeconds must be between 1 and 300" error
//     before any connection is attempted (0 is rejected, not turned into a
//     default - the hook treats it the same way).
func TestDumpHeapProfileRejectsOutOfRangeWindow(t *testing.T) {
	client := &NodeHookClient{PID: 1}
	for _, window := range []int{0, -1, 301} {
		_, err := client.DumpHeapProfile(filepath.Join(t.TempDir(), NodeHeapProfileFileName), window)
		if err == nil {
			t.Errorf("DumpHeapProfile(window=%d) should be rejected", window)
			continue
		}
		if !strings.Contains(err.Error(), "dumpHeapProfile windowSeconds must be between 1 and 300") {
			t.Errorf("DumpHeapProfile(window=%d) error = %q, want the window-range error", window, err)
		}
	}
}

// Steps:
//  1. Compute the read deadline DumpHeapProfile would use for the longest
//     allowed window.
//
// Expected output:
//   - The margin on top of the window is larger than the one the other
//     windowed RPCs use, and at least 60 seconds: the hook answers only after
//     V8's stop-time garbage collection, which we measured at up to 16 s.
func TestHeapProfileMarginOutlastsStopPause(t *testing.T) {
	if nodeHeapProfileMargin <= nodeAsyncMargin {
		t.Errorf("nodeHeapProfileMargin = %v, want more than nodeAsyncMargin (%v)", nodeHeapProfileMargin, nodeAsyncMargin)
	}
	if nodeHeapProfileMargin < 60*time.Second {
		t.Errorf("nodeHeapProfileMargin = %v, want at least 60s", nodeHeapProfileMargin)
	}
}

// Steps:
//  1. Build the "hook too old" message with a known hook version, with an
//     unknown one, and with no capture context.
//
// Expected output:
//   - The message always names the PID and the minimum hook version (0.9.0).
//   - It names the loaded version when known and says "an older version"
//     otherwise, without panicking on a nil context.
func TestNodeHeapProfileHookTooOldMessage(t *testing.T) {
	known := nodeHeapProfileHookTooOldMsg(4242, &NodeCaptureContext{Hook: &NodePingResult{HookVersion: "0.8.0"}})
	if !strings.Contains(known, "PID 4242") || !strings.Contains(known, "(version 0.8.0)") || !strings.Contains(known, "0.9.0 or later") {
		t.Errorf("message with a known version = %q", known)
	}
	for name, ctx := range map[string]*NodeCaptureContext{"nil context": nil, "no ping result": {}} {
		msg := nodeHeapProfileHookTooOldMsg(4242, ctx)
		if !strings.Contains(msg, "(an older version)") || !strings.Contains(msg, "0.9.0 or later") {
			t.Errorf("%s: message = %q", name, msg)
		}
	}
}

// End to end, agent to hook: the real NodeHeapProfile task against a real
// Node.js process that has the real yc-360-nodejs-hook.js loaded, over the
// real control channel (named pipe on Windows, Unix socket elsewhere).
//
// Skipped unless YC_NODE_HOOK_PATH points at yc-360-nodejs-hook.js, because
// the hook file is not part of this repository. YC_NODE_BINARY selects the
// Node.js binary (default: "node" from PATH).
//
// Steps:
//  1. Start `node --require <hook>` running a script that keeps ~8 KB arrays
//     alive in a function named retainRow, with a private runtime directory.
//  2. Resolve the capture context the way on-demand capture does
//     (ResolveNodeCapture: registration file, token, ping).
//  3. Run NodeHeapProfile with a 2-second window and a fake yCrash receiver.
//
// Expected output:
//   - The hook is found and the task succeeds.
//   - Exactly one upload is made, under dt=nodehp.
//   - The uploaded body is the heapProfile/v1 artifact for that process: it
//     carries the stop pause and a call tree in which retainRow (or the timer
//     callback V8 inlined it into, keepAllocating) holds sampled bytes.
//   - heapprofile.out exists in the output directory with the same content.
func TestNodeHeapProfileAgainstRealHook(t *testing.T) {
	hookPath := strings.TrimSpace(os.Getenv("YC_NODE_HOOK_PATH"))
	if hookPath == "" {
		t.Skip("YC_NODE_HOOK_PATH is not set; skipping the real-hook test")
	}
	if _, err := os.Stat(hookPath); err != nil {
		t.Fatalf("YC_NODE_HOOK_PATH %q is not readable: %v", hookPath, err)
	}
	nodeBinary := strings.TrimSpace(os.Getenv("YC_NODE_BINARY"))
	if nodeBinary == "" {
		found, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node is not on PATH and YC_NODE_BINARY is not set; skipping the real-hook test")
		}
		nodeBinary = found
	}

	runtimeDir := t.TempDir()
	script := filepath.Join(t.TempDir(), "leaky-app.js")
	const source = `'use strict';
const kept = [];
function retainRow(seq) { kept.push(new Array(1024).fill(seq)); }
function keepAllocating() { for (let i = 0; i < 100; i++) retainRow(kept.length); }
setInterval(keepAllocating, 20);
`
	if err := os.WriteFile(script, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(nodeBinary, "--require", hookPath, script)
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		// The child must load exactly one hook, into the private runtime dir.
		if strings.HasPrefix(strings.ToUpper(kv), "NODE_OPTIONS=") || strings.HasPrefix(kv, nodeRuntimeDirEnv+"=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, nodeRuntimeDirEnv+"="+runtimeDir)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		t.Fatalf("start node: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid

	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := ReadNodeRegistration(runtimeDir, pid); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("hook did not register in %s within 20s", runtimeDir)
		}
		time.Sleep(100 * time.Millisecond)
	}

	withNodeConfig(t, NodeCaptureModeHook, runtimeDir)
	savedWindow := config.GlobalConfig.NodejsDiagnosticWindow
	t.Cleanup(func() { config.GlobalConfig.NodejsDiagnosticWindow = savedWindow })
	config.GlobalConfig.NodejsDiagnosticWindow = config.Duration(2 * time.Second)
	InvalidateNodeToken()
	t.Cleanup(InvalidateNodeToken)

	ctx := ResolveNodeCapture(pid)
	if !ctx.HookAvailable() {
		t.Fatalf("hook not available for pid %d: %v", pid, ctx.HookErr)
	}

	uploads := newHeapProfileUploads(t)
	outDir := t.TempDir()
	task := &NodeHeapProfile{Pid: pid, Ctx: ctx}
	task.SetEndpoint(uploads.URL + "?de=test")

	res, err := task.Run(CaptureContext{Dir: outDir})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Ok {
		t.Fatalf("expected Ok, got Ok=false msg=%q", res.Msg)
	}
	dts, bodies := uploads.snapshot()
	if len(dts) != 1 || dts[0] != nodeDTHeapProfile {
		t.Fatalf("uploaded dt codes = %v, want exactly [%q]", dts, nodeDTHeapProfile)
	}

	type profileNode struct {
		ID           int    `json:"id"`
		ParentID     int    `json:"parentId"`
		FunctionName string `json:"functionName"`
		SelfSize     int64  `json:"selfSize"`
	}
	var artifact struct {
		Schema        string        `json:"schema"`
		Pid           int           `json:"pid"`
		WindowSeconds float64       `json:"windowSeconds"`
		StopPauseMs   *float64      `json:"stopPauseMs"`
		NodeCount     int           `json:"nodeCount"`
		SampledBytes  int64         `json:"sampledBytes"`
		Nodes         []profileNode `json:"nodes"`
	}
	if err := json.Unmarshal(bodies[0], &artifact); err != nil {
		t.Fatalf("uploaded body is not valid JSON: %v", err)
	}
	if artifact.Schema != "heapProfile/v1" || artifact.Pid != pid || artifact.WindowSeconds != 2 {
		t.Errorf("artifact schema=%q pid=%d windowSeconds=%v, want heapProfile/v1, %d, 2", artifact.Schema, artifact.Pid, artifact.WindowSeconds, pid)
	}
	if artifact.StopPauseMs == nil {
		t.Errorf("artifact has no stopPauseMs")
	}
	if len(artifact.Nodes) == 0 || len(artifact.Nodes) != artifact.NodeCount {
		t.Fatalf("artifact has %d nodes and nodeCount=%d, want the same non-zero number", len(artifact.Nodes), artifact.NodeCount)
	}
	var appBytes int64
	for i, n := range artifact.Nodes {
		// The server relies on this shape: ids are list positions, the first
		// node is the only root, and a parent always precedes its children.
		if n.ID != i {
			t.Fatalf("nodes[%d].id = %d, want %d", i, n.ID, i)
		}
		if i == 0 && n.ParentID != -1 {
			t.Fatalf("nodes[0].parentId = %d, want -1 (the root)", n.ParentID)
		}
		if i > 0 && (n.ParentID < 0 || n.ParentID >= i) {
			t.Fatalf("nodes[%d].parentId = %d, want an earlier node", i, n.ParentID)
		}
		if n.FunctionName == "retainRow" || n.FunctionName == "keepAllocating" {
			appBytes += n.SelfSize
		}
	}
	if appBytes == 0 {
		t.Errorf("no sampled bytes attributed to retainRow/keepAllocating (sampledBytes=%d)", artifact.SampledBytes)
	}
	if appBytes*2 < artifact.SampledBytes {
		t.Errorf("retainRow/keepAllocating hold %d of %d sampled bytes, want the majority", appBytes, artifact.SampledBytes)
	}

	onDisk, err := os.ReadFile(filepath.Join(outDir, NodeHeapProfileFileName))
	if err != nil {
		t.Fatalf("read %s: %v", NodeHeapProfileFileName, err)
	}
	if string(onDisk) != string(bodies[0]) {
		t.Errorf("uploaded body differs from %s on disk", NodeHeapProfileFileName)
	}
}
