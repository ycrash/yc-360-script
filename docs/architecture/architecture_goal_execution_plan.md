# Architecture Goal — Execution Plan

This document describes the phased migration from the state in [`architecture_current_state.md`](architecture_current_state.md) to the state in [`architecture_goal.md`](architecture_goal.md). Each phase is independently shippable: after every phase the binary builds, tests pass, and on-the-wire behavior is unchanged unless explicitly noted.

Line references are to `main` at `3f8f633`, the snapshot the current-state document describes.

The guiding constraint is stability, as the goal's Vision puts it: *"phase by phase, while keeping the binary stable"*. No phase should require a big-bang edit across the whole repo.

## Status

| Phase | Status |
| --- | --- |
| 0 — Add the guardrail ratchet | Landed in `c3e010b` |
| 1 — Introduce `Artifact` + richer `Result` | Landed in `de1a7be` |
| 2 — Introduce `CaptureContext`, remove the `os.Chdir` hack | Landed: `CaptureContext` reaches `Task.Run` through `WrapRun`, every module and the Agent's own files write under `cctx.Dir`, and no non-test code calls `os.Chdir` (`5832aee`, `922a124`; chdir budget 0). Capture scripts run in the capture directory explicitly (`f9a73c5`), an `/action` under `-m3` writes into `yc-api-<ts>/` (`68858eb`), and `NodeCaptureContext` is `NodeHookSession` (`a0bbbcc`). Not yet done: `CaptureContext.Logger` exists, but the Agent never sets it, so every task logs through the global logger and only `WrapRun` reads it. See the behavior changes noted under Phase 2 |
| 3 — Move transport out of Capture | Not started |
| 4 — Unify `-onlyCapture` and upload paths | Not started |
| 5 — Add `context.Context` to `Task.Run` (follow-up) | Not started |
| 6 — Decompose `FullCapture` into a struct | Not started |

## Phase 0 — Add the guardrail ratchet (D12)

**Goal:** Stop the drift before moving anything, by having CI enforce the countable parts of D6. Between June and November 2026, new features added 16 `config.GlobalConfig` reads to capture.

**Changes:**
- Add `internal/capture/architecture_test.go`. It counts, over non-test Go files:
  - non-comment lines reading `config.GlobalConfig` in `internal/capture/*.go` (budget: 46; a grep count gives 47 because `boomi.go:103` mentions it in a trailing comment);
  - files in `internal/capture/` that call an upload helper (`Post*`, `GetData`), excluding `post.go`, which defines them (budget: 28);
  - `os.Chdir` calls in `internal/` and `cmd/` (budget: 4).
- It fails when a count rises above its budget and prints the offending lines.
- It resolves paths from its own source location (`runtime.Caller`), not from the cwd: `heap_test.go`'s `init()` chdirs the whole capture test binary into `testdata/`.
- Each later phase lowers the budgets it reduces, in the same change.

**Does not change:** Any production code.

**Verification:** The test passes at the current budgets, and fails when one more `config.GlobalConfig` read is added to a capture file.

**Blast radius:** One test file.

---

## Phase 1 — Introduce `Artifact` + richer `Result` (additive)

**Goal:** Give the Capture layer a way to *describe* what it produced and how it must be sent, without changing any behavior yet.

**Changes:**
- In `internal/capture/capture.go`, add `Artifact` and `UploadPolicy` as specified in the goal document (D7), and extend `Result` with `Artifacts []Artifact`. Keep the existing `Msg` and `Ok` fields.
- In every module that uploads (28 files; see "Files that will change"), populate `result.Artifacts` alongside the existing upload. The module still uploads; it also reports what it wrote and how it is sent:
  - `DataType` holds the bare `dt` value, and extra params move to `Params`. For example, `"dt=applog&logName=…"` becomes `DataType: "applog"`, `Params: {"logName": …}`.
  - Heap dump compressed while uploading (`heap.go:237-287`): `DataType: "hd"`, `Upload: {Compress: "zst", NoTimeout: true}`.
  - Heap dump the JVM already compressed (`heap.go:181`): `DataType: "hd"`, `Params: {"Content-Encoding": <enc>}`, `Upload: {NoTimeout: true}`.
  - boomi (`boomi.go:665`): `Upload: {TailLines: 5000}`.
  - `nodejs_capture.go` has seven upload call sites, including the app-log split upload (`:610`).
  - A module that uploads several files returns one `Artifact` per file.

**Does not change:**
- The `Task` interface.
- The `os.Chdir` behavior in the Agent.
- The upload call sites.
- Agent code, which ignores the new field for now.

**Verification:**
- `go build ./...`, `go test ./...`.
- Smoke-test on-demand mode end to end. On-the-wire behavior should be bit-identical.
- Add cheap assertions on `result.Artifacts` (`Path`, `DataType`, `Params`, `Upload`) to the module tests that already exist.

**Blast radius:** Additive only. Safe to roll back.

---

## Phase 2 — Introduce `CaptureContext`, remove the `os.Chdir` hack

**Goal:** Replace the implicit cwd handoff with an explicit parameter. Capture modules start resolving their output paths from `cctx.Dir` instead of trusting the working directory.

**Changes:**
- In `internal/capture/capture.go`, add:
  ```go
  type CaptureContext struct {
      Dir    string
      Logger logger.Logger
  }
  ```
  `Logger` is included because capture modules log through the package-global `logger` functions, which share an `atomic.Value` (`internal/logger/logger.go:21`). That is the same kind of hidden shared state as `os.Chdir`: it blocks parallel tests and makes log output uncontrollable in tests. Injecting the logger lets tests supply a test-scoped one, and lets the Agent tag each task's logger (e.g. `task=dmesg`) without modules doing it themselves. Design principle: if a capture module needs a dependency, it comes through `CaptureContext` or a task field, not a new global.
- Change `Task.Run` to `Run(cctx CaptureContext) (Result, error)`. `SetEndpoint` / `SetEndpointParam` / `RemoveEndpointParam` stay until Phase 3; `ctx` arrives in Phase 5.
- In each capture module, build output paths with `filepath.Join(cctx.Dir, "dmesg.out")` and so on. `Artifact.Path` becomes an absolute path, so consumers (the Agent now, transport in Phase 3) can find the file without depending on the cwd.
- Node.js (D9):
  - Replace each task's `OutDir` with `cctx.Dir`.
  - Rename `NodeCaptureContext` to `NodeHookSession`, and the tasks' `Ctx` field to `Session`.
  - M3's Node.js directory becomes `filepath.Join(cctx.Dir, "yc-node-m3", strconv.Itoa(pid))`.
- Files written by another process get absolute paths under `cctx.Dir`:
  - the heap dump requested through `-hdCaptureMode -hdPath` (`heap.go:315`);
  - JFR's staged copy (`jfr.go:155`); the JVM's own temp path (`jfr.go:200`) is already absolute;
  - the Node.js hook's outputs, which are already absolute.
- Agent:
  - In `ondemand.FullCapture` and `m3.RunSingle`, stop calling `os.Chdir`. Build `CaptureContext{Dir: <absolute captureDir>, Logger: …}` and pass it into `Task.Run` through `WrapRun`.
  - Add `Dir` to `ondemand.CaptureOptions` (`ondemand.go:41`). Today, when M3 escalates to a full capture through `ProcessPids` (`m3.go:742`), `FullCapture` skips its mkdir and chdir (`ondemand.go:144`, `:172`) and relies on the cwd it inherits. With `Dir`, it writes into M3's directory explicitly.
  - Leave capture-directory creation and cleanup where they are (`ondemand.go:138-162`, `m3.go:96-118`). That part already matches the goal.
- Lower the Phase 0 `os.Chdir` budget to 0.

**Does not change:**
- The upload helpers still live in `internal/capture`, and modules still upload their own files.
- `SetEndpoint` / `SetEndpointParam` / `Endpoint()` still exist on `Task` and `Capture`.
- No `context.Context` yet (Phase 5).

**Behavior changes, as landed:**
- A relative path the user names (`-gcPath`, `-tdPath`, `-hdPath`, app logs, `-edScript`) resolves against the directory `yc` was started in, not `yc-<ts>/`. Before, the chdir made such a path miss the file. An `-edScript` with no path separator is looked up in `PATH`, as before.
- A relative `-logFilePath` rotates in the directory `yc` was started in once it passes `-logFileMaxSize`. Before, the agent looked for the file again from the capture directory it had moved into, so the file grew past its size until the capture ended.
- The user's scripts (`-gcCaptureCmd`, `-tdCaptureCmd`, `-hdCaptureCmd`, `-edScript`, and `-captureCmd` in an M3 cycle) still run in the capture directory, now through `DirHooker`; a relative path a capture command prints and a relative `-edDataFolder` resolve there.
- Under `-m3`, an `/action` capture writes into `yc-api-<ts>/` under `-storagePath`, created and, with `-d`, removed by `FullCapture`. Before, it wrote into the working directory: the agent's between cycles, where its files stayed, or a cycle's, which the cycle could remove while the capture still ran. Its `-captureCmd` now runs in the agent's directory; before, it ran in whichever of those was current.

**Verification:**
- Full test suite.
- `grep -rn 'os.Chdir' --include='*.go' internal cmd | grep -v _test.go` returns nothing. Test files may still chdir (20 do today); moving them to `t.TempDir()` belongs to the coverage follow-up.
- End-to-end smoke against a test server. Behavior should still be bit-identical, except as noted above.
- M3: an incident capture lands in M3's directory, and the Node.js M3 files land under it.

**Blast radius:** Touches every capture module's signature and both mode runners, but all changes are mechanical. The upload path is unchanged.

---

## Phase 3 — Move transport out of Capture

**Goal:** Earn the architecture goal: Capture stops knowing about the server.

**Changes:**
- Create `internal/agent/transport/`. Move into it everything in `internal/capture/post.go` (`PostData*`, `PostCustomData*`, `PostReaderWithTimeout`, `GetData`, `GetOutboundIP`, the `Position*` helpers) and the zstd encoder from `zstd.go`. The package owns the HTTP client configuration (TLS, the CA certificate, the `ApiKey` header) and implements `UploadPolicy`: zstd compression while streaming, last-N-lines uploads, `NoTimeout`.
- In the Agent (`ondemand`, `m3`, `api` as applicable), after `task.Run(cctx)` returns, iterate `result.Artifacts` and upload each one with `transport.Upload(artifact, endpoint, agentParams)`. The URL is built from the endpoint, the Agent's params (`pid`, `cpuCount`, …), `dt` and `Artifact.Params`.
- Move the Agent's own server I/O onto transport:
  - meta info (`ondemand.go:1265`) and the agent log (`ondemand.go:1006`);
  - `RequestFin` (`ondemand.go:1331`, its own client at `:1351`), used by on-demand and M3 (`m3.go:153`);
  - attendance (`attendance.go:55`) and the M3 GC upload (`m3.go:430`);
  - the API mode's `ycrash-forward` proxy (`action_api.go:164-200`, its own client at `:178`);
  - the four `GetOutboundIP` callers.
- In every capture module, delete the upload call inside `Run` (28 files). `Run` now only captures to files and returns descriptors.
- Delete `SetEndpoint`, `SetEndpointParam`, `RemoveEndpointParam` and `Endpoint()` from `Task` and the embedded `Capture`, and remove the `endpoint` and `mapEndpointParams` fields. `WrapRun` stops calling `SetEndpoint` (`capture.go:124`).
- Endpoint composition moves next to `transport.Upload`:
  - M3's seven `SetEndpointParam` calls become Agent params passed to transport.
  - The heap dump's separate endpoint (`ondemand.go:899`) moves next to its upload.
- Remove the `-onlyCapture` checks from capture code (`post.go`, `heap.go:238`). The Agent simply doesn't call transport in that mode.
- `healthcheck.go` keeps its `net/http` import, because it probes the app's own endpoint (D8). Only its yCrash upload moves.
- Lower the Phase 0 upload budget to 0.

**Does not change:**
- `-onlyCapture` still has its own branch; collapsing it is Phase 4.
- Capture-directory creation and cleanup remain in the Agent.

**Verification:**
- Full test suite.
- `grep -rnE '\b(Post[A-Za-z]*|GetData)\(' internal/capture --include='*.go' | grep -v _test.go` returns nothing.
- `go list -deps ./internal/capture | grep yc-agent/internal/agent` returns nothing.
- There is deliberately no check that `internal/capture` avoids `net/http`: `healthcheck.go` imports it by design (D8).
- End-to-end smoke. On-the-wire behavior should remain bit-identical: the same URLs, `dt` values, params and payloads, and heap dumps arrive as the same zstd stream. Record the requests on a staging server and diff them against a pre-Phase-3 baseline.

**Blast radius:** This is the largest phase. It is the one that actually achieves the goal, so it is worth the care. Land it on a dedicated branch with deliberate manual validation against a real server.

---

## Phase 4 — Unify `-onlyCapture` and upload paths

**Goal:** Remove the special-case branch now that both modes operate on the same capture results.

**Changes:**
- In `internal/agent/ondemand/ondemand.go`, `FullCapture`'s deferred function has an `if config.GlobalConfig.OnlyCapture { CompressFolder(captureDir) }` branch (`:186-195`). Replace it with one post-capture step that either:
  - bundles the capture directory (`-onlyCapture` mode), or
  - uploads the artifacts through transport (normal mode).
- **`CompressFolder` keeps its directory-walk strategy.** It keeps taking a folder path and walking the whole directory, rather than switching to an `[]Artifact` input.
  - **Why:** capture modules and their subprocesses can write sidecar files that aren't registered as `Artifact`s, such as a profiler's index file, a custom command's extra output, or the `ed-*` copies extended data makes. Walking the directory keeps them in the bundle, preserving current behavior exactly.
  - **Upload mode still uses `result.Artifacts`**, because it needs the `DataType`, `Params` and `UploadPolicy` that only the descriptor carries.
  - **The bundle format doesn't change:** tar + zstd, `yc-<ts>.zst`.
- Delete `ZipFolder` and `zip.go`. They have been unused since `6127d7d`, except by `zip_test.go`, which goes with them.
- Delete any remaining code that assumed cwd = capture directory.

**Does not change:**
- External behavior. The `-onlyCapture` bundle contains the same files as before (guaranteed by keeping the directory walk).

**Verification:**
- Run `yc` in `-onlyCapture` mode and compare `zstd -dc yc-<ts>.zst | tar -t` against a pre-Phase-4 baseline. Identical file set expected.
- Run `yc` in normal upload mode; confirm the same artifacts are uploaded.
- M3 regression: run for a few cycles, and confirm the capture directory is created and cleaned on the same schedule.

**Blast radius:** Small. Mostly a consolidation after Phase 3 has done the hard part.

---

## Phase 5 — Follow-up: add `context.Context` to `Task.Run`

**Goal:** Thread cancellation and deadlines through the Capture layer. Intentionally deferred out of the main refactor so Phases 1–4 stay focused on layering.

**Today:** On SIGINT or SIGTERM, `runToCompletionOrSigterm` stops waiting (`cli.go:63-84`). `agent.Shutdown` (`agent.go:77-87`) then stops M3, waits for the capture-directory cleanup and removes the temp copy of `yc`. Captures in flight are not cancelled; they end when the process exits.

**Changes:**
- Change the signature to `Run(ctx context.Context, cctx CaptureContext) (Result, error)` (D9). `ctx` is a parameter, not a `CaptureContext` field.
- The Agent derives `ctx` from the mode runner's lifetime, and the CLI cancels it on SIGINT/SIGTERM.
- Modules honor cancellation where it is cheap: kill the subprocess on `ctx.Done()`, bound transport calls. `healthcheck.go` already threads a `ctx` internally (`runHTTPHealthCheck`, `:159`) and is the first module to wire up. Do not chase a fully cancellable world in one pass: land the seam first, then retrofit modules opportunistically.

**Verification:**
- Targeted tests: start a long-running capture, cancel the context, and confirm the subprocesses exit and no files are left half-written beyond what the Agent's cleanup handles.

**Blast radius:** A signature change across capture modules, but after Phase 2 it is mechanical and localized to `Run`.

---

## Phase 6 — Decompose `FullCapture` into a struct

**Goal:** Replace the ~920-line `FullCapture` function (`ondemand.go:104-1022`) with a `FullCapture` struct whose methods match the sections already implicit in the code. The function becomes a short orchestration sequence, and each section becomes independently readable and testable.

**Scope:**
- On-demand mode only. M3 has a fundamentally different orchestration shape (a multi-PID loop per cycle vs. a single-PID parallel fan-out) and does not benefit from the same struct.
- Shared extractions that would benefit both modes (app-log discovery, GC path resolution) are a separate follow-up.
- One exception crosses packages: the sub-mode helpers move into capture (D10).

**Changes:**

- Introduce the struct in `internal/agent/ondemand/`:
  ```go
  type FullCapture struct {
      pid      int
      appName  string
      endpoint string
      params   string
      dir      string
      captures []namedCapture // registered tasks + their result channels, in drain order
      killable []capture.Task // long-running tasks (top, vmstat) that need an explicit Kill()
      // ... other fields that are locals today (agentLogFile, startTime, nodeCtx, …)
  }

  type namedCapture struct {
      name string
      ch   chan capture.Result
  }
  ```

- Break the current function into methods. The table anchors them to the section comments already in the code (`// A. Init` at `:113`, `// B. Capture and Transmit` at `:246`, `// C. Finishing` at `:975`), not to line ranges, because line ranges go stale as the code changes:

  | Method | Code today | What it does |
  | --- | --- | --- |
  | `NewFullCapture(...)` | A.1–A.4 | Build the endpoint and params, set up the capture directory, start the agent log file, send meta info |
  | `RegisterRuntimeCaptures()` | B: the .NET block, the Node.js block (NodeGC plus nine hook/signal captures), the Java block (attach warning, JFR, GC, thread dump, HDSub) | Stays explicit, because the runtime branching *is* the value |
  | `RegisterSystemCaptures()` | B: netstat, top, vmstat, ps, dmesg (waits for vmstat), disk, ping, kernel | A loop over a slice; these all follow the same `goCapture(endpoint, capture.WrapRun(&Type{}))` pattern |
  | `RegisterAppLogCaptures()` | B: configured app logs and app-log discovery | Stays a method, because the conditional logic is complex |
  | `RegisterExtendedData()` | B: extended data | Registers the user's extended-data script |
  | `KillLongRunning()` | B: "stop started tasks" | Kill top and vmstat before collection |
  | `Collect()` | B: the drain sequence, from top through the Node.js extras | A loop over `fc.captures` that replaces the copy-pasted drain blocks |
  | `RunHeapDump()` | B: the synchronous heap dump | Its own endpoint and the `-minimalTouch` override; stays explicit |
  | `CollectExtendedData()` | B: the extended-data drain | Runs after the heap dump today; keep that order |
  | `RunCustomCommands()` | B: custom commands | Run sequentially; loops over user config |
  | `CollectJFR()` | B: JFR, read last | Keeps the recording window overlapping the rest of the capture |
  | `Finish()` | C.1–C.2 | Call `/yc-fin`, print the result, transmit the agent log |

- The top-level exported function becomes a thin orchestrator (~30 lines):
  ```go
  func RunFullCapture(pid int, appName string, hd bool, tags string, tsParam string, opts ...CaptureOptions) string {
      fc := NewFullCapture(pid, appName, hd, tags, tsParam, opts...)
      defer fc.Cleanup()

      fc.RegisterRuntimeCaptures()
      fc.RegisterSystemCaptures()
      fc.RegisterAppLogCaptures()
      fc.RegisterExtendedData()

      fc.KillLongRunning()
      fc.Collect()
      fc.RunHeapDump()
      fc.CollectExtendedData()
      fc.RunCustomCommands()
      fc.CollectJFR()

      return fc.Finish()
  }
  ```

- Move path discovery (`GetGCLogFile`, `ExtractGCLogPathFromCmdline`, `UpdatePaths`, `processCmdline`, `cmdlineFromCommand`, `cmdlineFromGopsutil`) into a `discover.go` file within `internal/agent/ondemand/`. These are path-discovery utilities, not orchestration.
- Move `RunGCCaptureCmd`, `RunTDCaptureCmd` and `RunHDCaptureCmd` (`ondemand.go:1269-1306`) into `internal/capture` (D10), because they re-execute `yc` in capture sub-modes. Their callers (`UpdatePaths`, `m3.go:361`) and M3's direct `-gcCaptureMode` call (`m3.go:460`) switch to the capture functions.
- Move `writeMetaInfo`, `computeSystemTags` / `mergeTags` and `RequestFin` into their own files (`meta.go`, `fin.go`) within `ondemand`. These are self-contained helpers that don't belong in the orchestration flow.

**Does not change:**
- M3's `captureAndTransmit`, apart from the sub-mode call.
- `ProcessPids` and its runtime-mismatch skip (`ondemand.go:64`); it calls `RunFullCapture` in its loop, as before.
- External behavior: the same captures, uploads and order.
- `goCapture` / `capture.GoCapture` / `capture.WrapRun`: registration uses the same underlying mechanism.

**Ordering and dependency handling:**
- Captures that depend on other captures (dmesg waits on vmstat through `goCapture`'s third argument) are expressed at registration time. `namedCapture` can carry the dependency reference.
- `KillLongRunning()` is called explicitly before `Collect()`, matching the current order (`:643-649` before `:651`).
- The heap dump, the extended-data drain, custom commands and JFR follow `Collect()` in that order, matching current behavior.

**Verification:**
- `go build ./...`, `go test ./...`.
- End-to-end smoke in on-demand mode: the same captures produced, the same uploads, the same order.
- `-onlyCapture` mode: the bundle contains the same files.
- Grep: the `RunFullCapture` body is under 50 lines; no struct method is over 100 lines.

**Blast radius:** Mostly internal to `internal/agent/ondemand/`. Two changes reach outside it:
- On-demand mode calls `FullCapture` directly (`agent.go:168`), so renaming it to `RunFullCapture` touches `internal/agent/agent.go`. M3 and API mode go through `ProcessPids` and are unaffected.
- The three sub-mode helpers move into `internal/capture`.

---

## Cross-phase verification checklist

After any phase, the following should hold:

- `go build ./...` succeeds on Linux, Windows and macOS (platform-specific files are `internal/capture/*_{linux,windows,darwin,aix,solaris,others}.go`). The Alpine CI build also passes; `internal/cli` and `cmd/yc` need `ncurses-static` there (see `AGENTS.md`).
- `go test -race ./...` passes, which is what CI runs.
- `golangci-lint run` is clean, and the gitleaks scan passes (fixtures use the placeholder API key).
- The Phase 0 ratchet passes, and no budget went up.
- End-to-end smoke in on-demand mode against a test server produces the same artifacts on the server side as before the phase. Bit-identical payloads are the target until Phase 3 lands, then behavior-identical (the same `dt`, params and files, possibly reordered).
- `-onlyCapture` mode produces a `.zst` bundle with the same file set.
- M3 mode creates and (given `DeferDelete`) cleans up the capture directory on the same schedule.

## Files that will change

| File | Phase(s) | Nature of change |
| --- | --- | --- |
| `internal/capture/architecture_test.go` (new) | 0, then each phase | Ratchet test; its budgets go down as phases land |
| `internal/capture/capture.go` | 1, 2, 3, 5 | Add `Artifact` and `UploadPolicy`; add `CaptureContext`; remove the endpoint from `Task` and `Capture`; add `ctx` |
| `internal/capture/post.go` | 3 | Moves to `internal/agent/transport/` |
| `internal/capture/zstd.go` | 3 | The encoder moves to transport (streaming heap compression) |
| `internal/capture/heap.go` | 1, 2, 3 | `Artifact` with `Upload{Compress: "zst", NoTimeout: true}`; absolute `-hdPath`; drop both upload paths and the `OnlyCapture` check |
| `internal/capture/nodejs_capture.go`, `nodejs_discovery.go` | 1, 2, 3 | Artifacts for seven uploads; `OutDir` → `cctx.Dir`; rename `NodeCaptureContext` |
| `internal/capture/jfr.go` | 1, 2, 3 | `Artifact`; stage the recording under `cctx.Dir`; drop the upload |
| `internal/capture/boomi.go` | 1, 2, 3 | `Upload{TailLines: 5000}`; drop the upload |
| `internal/capture/healthcheck.go` | 1, 2, 3 | `Artifact`; drop the yCrash upload; keeps `net/http` for the app probe |
| `internal/capture/dmesg.go`, `gc.go`, `netstat.go`, `disk.go`, `access_log.go`, … (all 28 uploaders) | 1, 2, 3 | Populate `Artifact`; use `cctx.Dir`; drop the upload call |
| `internal/capture/` (new home of `Run*CaptureCmd`) | 6 | The sub-mode helpers move in from `ondemand` |
| `internal/agent/transport/` (new) | 3 | All yCrash I/O; implements `UploadPolicy` |
| `internal/agent/agent.go` | 6 | Calls `RunFullCapture` instead of `FullCapture` |
| `internal/agent/ondemand/ondemand.go` | 2, 3, 4, 6 | Drop `os.Chdir`; add `CaptureOptions.Dir`; call transport; unify the bundle step; decompose |
| `internal/agent/ondemand/compress.go` | 4 | Called from the unified post-capture step |
| `internal/agent/ondemand/zip.go`, `zip_test.go` | 4 | Deleted (dead since `6127d7d`) |
| `internal/agent/m3/m3.go` | 2, 3, 6 | Drop `os.Chdir`; Node.js dir under `cctx.Dir`; GC upload and params through transport; sub-mode call through capture |
| `internal/agent/api/action_api.go` | 3 | The `ycrash-forward` proxy uses transport's client |
| `internal/agent/common/attendance.go` | 3 | Moves to transport (`GetData`, `GetOutboundIP`) |
| `internal/cli/cli.go` | 5 | Cancels the run's `ctx` on SIGINT/SIGTERM |
| `internal/cli/custom_mode.go` | — | No change; documented as the sub-mode dispatcher (D10) |

## Testing impact by phase

The same coupling this plan removes is what makes unit tests hard to write today (see [`architecture_current_state.md`, "Test coverage and testability today"](architecture_current_state.md#test-coverage-and-testability-today)). Each phase unlocks specific kinds of test that are currently impossible or prohibitively painful.

| Phase | Testing unlock |
| --- | --- |
| **Phase 0** — ratchet | Guardrail violations fail CI instead of slipping in unnoticed. |
| **Phase 1** — `Artifact` in `Result` | Tests can assert on *what* was produced and how it will be sent (`Path`, `DataType`, `Params`, `Upload`), not just ok/msg. |
| **Phase 2** — `CaptureContext.Dir` | `os.Chdir` is gone from non-test code. Tests pass `t.TempDir()` as `cctx.Dir` and use `t.Parallel()` safely. The ten untested modules (`accesslogm3`, `boomi`, `custom`, `docker`, `dotnet_gc`, `dotnet_gc_async`, `dotnet_heap`, `dotnet_thread`, `lpm3`, `netstat_native`) become cheap to cover, because they no longer need cwd choreography. |
| **Phase 3** — transport moves to the Agent | The biggest unlock. `Task.Run` no longer talks to the yCrash server, so capture module tests don't need `httptest` for uploads; only `healthcheck_test.go` keeps a server, for the app probe. `internal/agent/transport/` becomes the *single* fake point for any test that cares about uploads, and upload policies get table tests there. |
| **Phase 4** — unified artifact loop | `ondemand` and `m3` orchestration become unit-testable. A test constructs a fake `Task` that returns a canned `[]Artifact` and asserts the Agent uploads, bundles and reports correctly. No real subprocesses, no real HTTP, no filesystem beyond `t.TempDir()`. |
| **Phase 5** — `context.Context` on `Task.Run` | Cancellation and deadline tests become possible. "Cancel mid-capture → subprocess exits cleanly → no dangling files" becomes a test, not a hope. |
| **Phase 6** — `FullCapture` struct | Each registration and collection step can be tested on its own, and a stubbed capture has a name. |

### Testing guardrails during the refactor

1. **Each phase keeps all existing tests green.** The ~196 test functions across `internal/capture/` and `internal/agent/` (223 repo-wide) are the regression net. Any phase that loses tests has slipped.
2. **Trivially cheap new assertions are welcome; new test *initiatives* are not.** If a phase makes it a two-line addition to assert on `Artifact` fields inside a test that already exists, add it. If it makes a one-line switch from a fixture dir to `t.TempDir()`, do it. Anything bigger waits.
3. **Do not make testability worse.** No new `config.GlobalConfig` reads inside `internal/capture/`, no new package-level `executils` globals, no new `os.Chdir`. Existing instances are left alone until their phase or follow-up removes them, but adding more is a regression. The Phase 0 ratchet enforces the countable ones (D12).
4. **`CaptureContext` is the dependency-injection seam.** If a phase needs to pass something into a capture module (a logger, a clock, an `executils.CmdManager`), it goes on `CaptureContext` or on the task struct, never on a new global. `ctx` is the one thing passed beside it (D9).

### What is explicitly out of scope for this plan

- **Writing the new tests** that the phases unlock. The refactor *enables* them; a separate initiative *delivers* them. Mixing a large layering change with a coverage push is the standard way refactors slip.
- **Covering the ten untested capture modules.** Cheap after Phase 2; schedule as a follow-up.
- **Real orchestration tests for `RunFullCapture` and `m3.RunSingle`.** Cheap after Phase 4; schedule as a follow-up.
- **Migrating `config.GlobalConfig` reads out of capture modules.** The ratchet stops growth; bringing the count down is a follow-up.
- **Migrating `executils` package globals to injected `CmdManager` fields.** Same reasoning.
- **Moving runtime auto-detection out of `config`** (D11), together with `nodejsvalidation`'s dependency on `capture`.
- **Moving test files off `os.Chdir`.** 20 files chdir today, including `heap_test.go`'s `init()`.

The discipline here is: this plan is a surgical change to one seam. Testability comes along as a natural consequence. Do not let the testability story expand the scope of the refactor itself: it would tank the stability commitment the goal document makes.

## Decisions (locked)

1. **D1 — Transport package location:** a dedicated `internal/agent/transport/` package, created in Phase 3. Not folded into `internal/agent/common/`. Rationale: one obvious home for server I/O makes retries, backoff, auth rotation and fakes easier later.
2. **D2 — `context.Context` on `Task.Run`:** not in Phase 2. Scheduled as Phase 5, once the seam is stable. Rationale: limit the blast radius of each phase. D9 sets its shape.
3. **D3 — `Artifact.Meta` shape:** `map[string]string`, not a typed struct. Rationale: flexibility, since different capture modules carry different contextual data. `Meta` holds logging/progress tags only and is never sent (D7).
4. **D4 — Artifacts are file paths, not `io.Reader` handles.** Rationale: the data is genuinely files on disk. Paths avoid lifetime bugs, let the Agent re-read the files for bundle mode without ownership rules, and let transport compress while streaming without a second copy.
5. **D5 — The test-coverage push is a follow-up, not part of this plan.** The phases unlock testability; writing the tests that exploit it is scheduled separately. Exception: trivially cheap additions that cost a couple of lines inside tests that already exist.
6. **D6 — No new `config.GlobalConfig` reads, no new `executils` package globals, no new `os.Chdir` during this refactor.** Existing ones are left alone until their phase or follow-up removes them; adding more is a regression against the testability invariant. The Phase 0 ratchet enforces the countable ones (D12).
7. **D7 — Artifacts carry upload parameters and policy.** `DataType` holds the bare `dt` value, `Params` holds the other query params the capture knows, and `UploadPolicy` says how to send the file (compress while uploading, last N lines, no timeout). Rationale: the zstd heap upload, pre-compressed dumps, `dt` strings with `&…` and tail-only uploads can't be expressed with `DataType` alone. Considered: a per-`DataType` policy table inside transport. Rejected: the module knows facts a table can't, such as whether its file is already compressed.
8. **D8 — Invariant 1 is "Capture never talks to the yCrash server".** Rationale: `healthcheck.go` needs `net/http` to probe the target app, and Node.js captures need IPC with the hook. The check is the absence of upload helpers and of any `internal/agent` import, not the absence of `net/http`.
9. **D9 — One working-directory seam, and `ctx` as a parameter.**
   - Node.js `OutDir` folds into `CaptureContext.Dir` in Phase 2.
   - `NodeCaptureContext` becomes `NodeHookSession`, and its task field becomes `Session`.
   - Phase 5 adds `ctx` as `Run`'s first argument.

   Considered: a `CaptureContext.Ctx` field. Rejected: it goes against Go convention and would sit next to the Node.js tasks' existing `Ctx` field.
10. **D10 — Capture sub-modes are part of Capture's interface.** The CLI dispatches them straight to capture-layer packages, only capture code re-executes the binary, and their flags and stdout change together. `ondemand.Run*CaptureCmd` moves into capture in Phase 6. Considered: keeping them in `ondemand` as a documented exception. Rejected: they are attach mechanics, and M3 already reaches into `ondemand` to use them.
11. **D11 — Choosing the runtime is the Agent's decision.** Config records `-appRuntime`. Detection that inspects the process moves out of `config` in a follow-up, not a phase.
12. **D12 — Guardrails are enforced by a ratchet test** in `internal/capture`. It counts config reads, uploading files and non-test `os.Chdir` calls against budgets checked into the repo. Rationale: without a check the counts drift upward (config reads in capture went from 31 to 47 between June and November 2026). The test runs under the `go test` that CI already does, and it drives the existing counts down phase by phase. Considered: golangci-lint's `forbidigo` with `new-from-rev`. Rejected: it only blocks new violations and can't drive the existing ones down.
