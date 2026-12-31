# Architecture: Current State

Snapshot of `main` at `3f8f633` (2026-11-10). Line references are to that commit.

For the target, see [`architecture_goal.md`](architecture_goal.md). For the migration path, see [`architecture_goal_execution_plan.md`](architecture_goal_execution_plan.md).

The purpose of this document is to make the gap between "how the code works" and "how the architecture goal says it should work" explicit, so every refactoring step can be justified against a concrete starting point.

At this commit, none of the execution plan's phases has started: `capture.go`'s `Result`, `Capture` and `Task` have their pre-refactor shape, there is no `internal/agent/transport/`, and both `os.Chdir` calls are in place. Phases 0 and 1 have landed since, in `c3e010b` and `de1a7be`, and Phase 2 on `db-capture-m3`, but this document still describes the code before them. The execution plan's [Status](architecture_goal_execution_plan.md#status) section tracks progress.

## Layer map (as-is)

```
CLI ──► Agent ──► Capture ──► yCrash server     PostData from 28 capture files
▲ │       │        │  │
│ │       │        │  └──► target process       JVM attach, .NET tool, Node.js hook IPC,
│ │       │        │                            health-check HTTP; plus OS commands
│ │       │        └─── files land in cwd       Agent sets it with os.Chdir
│ │       └──► yCrash server                    meta, agent log, attendance, M3 GC, fin;
│ │                                             partly via capture's post helpers
│ └──► nodejsvalidation ──► capture             Node.js flag validation
└────── self re-exec ◄── Capture                yc -gcCaptureMode, -topMode, … (6 modes);
                                                ondemand and m3 call it too

config ──► capture/runtime                      runtime auto-detect
```

- **CLI and Agent mostly match the goal, with three deviations.** Config auto-detects the runtime by inspecting the process (`config → capture/runtime`). The CLI validates Node.js flags through capture (`cli → nodejsvalidation → capture`). Agent code re-executes the binary for JVM attach.
- **Capture does not match the goal.** It owns server transport, relies on the working directory the Agent sets, and reads the global config.
- **The self re-exec couples Capture back to the CLI at runtime.** Capture starts a child `yc` process that goes through the CLI's sub-mode dispatch.

## Capture layer — how it works today

### Modules write to hardcoded relative filenames

Capture modules create their output files with relative names:

- `internal/capture/dmesg.go:13` — `const dmesgOutputPath = "dmesg.out"`
- `internal/capture/gc.go:34` — `gc.log`
- `internal/capture/access_log.go:10` — `accesslog.out`
- `internal/capture/disk.go:8` — `disk.out`
- …and so on for the other modules.

These names resolve against the process cwd at the moment `Run` executes. None of these modules takes a target directory as a parameter.

Node.js is the exception. Each Node.js task has an `OutDir` field and builds an absolute path with `nodeAbsOutPath` (`nodejs_capture.go:49`), because the hook writes the file from inside the target process, which doesn't share yc's cwd. On-demand mode leaves `OutDir` empty, so it falls back to `.`, the chdir'd capture directory. M3 passes `yc-node-m3/<pid>` (`m3.go:882`), which is relative to M3's own chdir'd directory.

JFR is half-way there. The JVM writes the recording to an absolute temp path (`jfr.go:200`), and capture then stages it into the cwd as `my.jfr` (`jfr.go:155`).

### Each module uploads its own file directly to the server

Capture modules don't return the file they produced to a caller. They upload it themselves inside `Run`:

```go
// internal/capture/dmesg.go:92-99
func (d *DMesg) UploadCapturedFile(file *os.File) Result {
    msg, ok := PostData(d.Endpoint(), "dmesg", file)
    return Result{Msg: msg, Ok: ok}
}
```

28 files in `internal/capture` call an upload helper (`PostData`, `PostDataWithTimeout`, `PostCustomData*`, `PostReaderWithTimeout`, `GetData`). `nodejs_capture.go` alone has seven call sites.

The HTTP code lives in `internal/capture/post.go`, inside the Capture package. It has two request builders: `postCustomReaderWithTimeout` (`post.go:40-96`) for a reader body, and `PostCustomDataWithPositionFuncWithTimeout` (`post.go:226-297`) for a file. Both append the params to the endpoint (`endpoint&dt=…`), take their client from `NewServerClient` (a transport shared per TLS setting) and add the API key:

```go
// internal/capture/post.go:70-76
req, err := http.NewRequest("POST", url, body)
// ...
req.Header.Set("Content-Type", "text")
req.Header.Set("ApiKey", config.GlobalConfig.ApiKey)
```

Uploads happen one file at a time, as each capture finishes. The body is the raw file, not multipart. Several upload variants are decided at the call site:

- **Heap dumps are compressed while uploading.** `heap.go:237-287` pipes the dump through a zstd encoder into `PostReaderWithTimeout(t.Endpoint(), "hd&Content-Encoding=zst", pr, 0)`. A dump the JVM already compressed goes up as it is, with its encoding (`heap.go:181`, `heap.go:225-233`).
- **Extra params ride inside the `dt` string** (`"hd&Content-Encoding=zst"`) or a raw params string (`"dt=applog&logName=…"`, `nodejs_capture.go:610`).
- **Some uploads send only the last 5000 lines**, through `PositionLast5000Lines`: boomi (`boomi.go:665`) and the M3 GC log (`m3.go:430`).
- **Timeouts differ.** Heap uploads pass 0 (no timeout); everything else uses `HttpClientTimeout`.
- **`-onlyCapture` is checked inside `post.go`** (and again in `heap.go:238`). Captures run unchanged, and the upload call returns early.

### The `Task` interface exposes endpoint knobs

```go
// internal/capture/capture.go:100-109
type Task interface {
    SetEndpoint(endpoint string)
    SetEndpointParam(name, value string)
    RemoveEndpointParam(name string)
    Run() (result Result, err error)
    Kill() error
    InitWaitGroup()
    DoneWaitGroup()
    WaitWaitGroup()
}
```

The very shape of `Task` says Capture knows what an endpoint is. The embedded `Capture` struct stores `endpoint` and `mapEndpointParams` (`capture.go:17-22`), and `WrapRun` calls `task.SetEndpoint(endpoint)` before `Run` (`capture.go:124`).

### The `Result` type carries no artifact information

```go
// internal/capture/capture.go:12-15
type Result struct {
    Msg string
    Ok  bool
}
```

That is the complete return value of every capture. No path, no data type, no metadata, no list of produced files. A caller that receives a `Result` learns only whether it worked.

### Runtime-specific captures

`FullCapture` picks a branch per target runtime (`config.GetAppRuntime`, `config.go:698`):

- **Java.** GC log, thread dumps and HDSub (`ondemand.go:436-457`), the heap dump (run synchronously later, `ondemand.go:894-900`) and, with `-jfrEnabled`, a JFR recording. JFR starts first and its result is read last, so the recording window overlaps the rest of the capture (`ondemand.go:423-432`, `:957-960`). Before these, the Agent warns if the JVM disables attach (`warnIfAttachDisabled`, `ondemand.go:414`; `attach_check.go`).
- **.NET (Windows).** `DotnetGC`, `DotnetHeap` and `DotnetThread` delegate to the external `yc-dot-net-x86.exe` / `yc-dot-net-x64.exe` (`ondemand.go:321-346`). M3 keeps an async GC session (`dotnet_gc_async.go`).
- **Node.js.** Ten captures talk to the yCrash hook in the target over a Unix socket or named pipe (`nodejs_ipc*.go`, `nodejs_protocol.go`, `nodejs_rpc.go`); they are registered at `ondemand.go:348-405`. Without the hook, `-nodejsCaptureMode signal` falls back to signals. The hook session is `capture.NodeCaptureContext` (`nodejs_discovery.go:19`), stored on each task in a field named `Ctx`.

Host-level captures (netstat, top, vmstat, ps, dmesg, disk, ping, kernel, app logs, extended data) run for every runtime.

### Capture sub-modes (self re-exec)

Capture code re-executes the `yc` binary in a sub-mode for JVM attach and for the bundled `top` / `vmstat`:

| Sub-mode | Called from |
| --- | --- |
| `-gcCaptureMode` | `gc.go:62` (and `:78`, the temp-copy retry) |
| `-tdCaptureMode` | `jstack.go:70`, `:82`, `:243` |
| `-hdCaptureMode` | `heap.go:315`, `:333` |
| `-jCmdCaptureMode` | `jfr.go:520`, `:536`; `hdsub.go:143`, `:160` |
| `-topMode` | `executils/const_linux.go:11`, `:17`, `:20` |
| `-vmstatMode` | `vmstat.go:158` |

`internal/cli/custom_mode.go` dispatches them: the raw modes (`-vmstatMode`, `-topMode`) at `:16`, before flag parsing, and the jattach modes at `:32`. The child runs as the target's user through `SudoHooker` / `EnvHooker`. If that fails, capture retries from a temporary copy of the binary (`executils.Copy2TempPath`, `shell.go:410`).

Agent code re-executes the binary too: `ondemand.RunGCCaptureCmd`, `RunTDCaptureCmd` and `RunHDCaptureCmd` (`ondemand.go:1269-1306`, used by `UpdatePaths` and by `m3.go:361`), and M3's GC path (`m3.go:460`).

This path has been busy: five fixes on 2026-11-04 changed it (`3107016`, `df7a930`, `53b2ef6`, `d838ea8`, `3503a08`). The flags and the child's stdout are an unwritten contract between `internal/capture` and `internal/cli`.

## Agent layer — how it works today

`agent.Run` picks the mode. On-demand mode first checks every PID against `-appRuntime` and stops when none matches (`agent.go:153-165`), then calls `ondemand.FullCapture` once per matching PID (`agent.go:168`). M3 and API mode go through `ondemand.ProcessPids` (`m3.go:742`, `action_api.go:351`), which skips the PIDs whose runtime doesn't match (`ondemand.go:64`) and calls `FullCapture` for the rest.

### It creates a capture directory and `chdir`s into it

On-demand mode:

```go
// internal/agent/ondemand/ondemand.go:138-196 (paraphrased)
captureDir := "yc-" + timestamp // under -storagePath when set
if !config.GlobalConfig.M3 {
    os.Mkdir(captureDir, 0777)
}
if config.GlobalConfig.DeferDelete {
    defer RemoveDirWithRetry(captureDir)
}
if !config.GlobalConfig.M3 {
    os.Chdir(captureDir)
}
defer func() {
    os.Chdir(dir) // the original cwd
    if config.GlobalConfig.OnlyCapture {
        CompressFolder(captureDir) // writes yc-<ts>.zst
    }
}()
```

M3 mode (`m3.RunSingle`, `m3.go:96-135`) creates its own `yc-<ts>`, chdirs into it (`m3.go:129`), and restores the cwd on return (`m3.go:135`). When M3 escalates to a full capture, `FullCapture` runs under `-m3`. It then skips its own mkdir and chdir (`ondemand.go:144`, `:172`) and writes into M3's directory.

The entire data-flow contract between Agent and Capture is: *"I will set cwd to a directory I control, then each capture module will write files into cwd with names I have memorized."* Nothing in code enforces it.

### It wires endpoints into every capture task

```go
// internal/agent/ondemand/ondemand.go:132 and :436 (paraphrased)
endpoint = fmt.Sprintf("%s/ycrash-receiver?%s", config.GlobalConfig.Server, parameters)
gc = goCapture(endpoint, capture.WrapRun(&capture.GC{...})) // WrapRun calls task.SetEndpoint(endpoint)
```

M3 adds per-task params with `SetEndpointParam`: `pid` (six call sites) and `cpuCount` (one), all in `m3.go`. The heap dump runs synchronously with its own endpoint (`capHeapDump.SetEndpoint(ep)`, `ondemand.go:899`).

The flow is:

```
Agent sets endpoint on Task  →  Task runs  →  Task uploads directly to server
```

The Agent never sees an upload happen and never sees the files that were uploaded.

### It also talks to the server itself, three different ways

| Request | Where | How |
| --- | --- | --- |
| Meta info | `ondemand.go:1265` (`writeMetaInfo`) | `capture.PostData(endpoint, "meta", …)` |
| Agent log (`yc360Logs.out`) | `ondemand.go:1006` | `capture.PostData(endpoint, "agentlog", …)` |
| `/yc-fin` | `ondemand.go` (`RequestFin`, also called from `m3.go`) | `capture.NewServerClient` |
| Attendance | `agent/common/attendance.go:55` | `capture.GetData` |
| M3 GC log | `m3.go:430` | `capture.PostCustomDataWithPositionFunc` + `PositionLast5000Lines` |
| `ycrash-forward` proxy (API mode) | `api/action_api.go` (`handleYcrashForward`) | `capture.NewServerClient` |
| Outbound IP | `attendance.go:28`, `:49`; `m3.go`; `ondemand.go:1024` | `capture.GetOutboundIP` |

So server I/O is split three ways: inside capture modules, in the Agent through capture's helpers, and in the Agent's own HTTP clients.

### It bundles the capture directory in `-onlyCapture` mode

The only place the Agent touches the produced files is the `-onlyCapture` branch in `FullCapture`'s deferred function (`ondemand.go:186-195`). `CompressFolder` (`compress.go:14`) walks the directory and writes tar + zstd to `yc-<ts>.zst`; this replaced the zip bundle in `6127d7d` (2026-06-07). `ZipFolder` (`zip.go:12`) is now used only by `zip_test.go`.

The bundler finds the files by walking `captureDir`, a path relative to the original cwd, after the deferred chdir back. In upload mode the Agent consumes `chan Result` only: no path list, no file handles, no way to inspect what was produced.

### It owns the capture directory lifecycle

- Create: `ondemand.go:145`, `m3.go:104`
- Cleanup, gated on `DeferDelete`: `ondemand.go:151-162`, `m3.go:110-118`, via `RemoveDirWithRetry` (`ondemand.go:1381`)

This part already matches the goal.

## Cross-layer coupling

### Import graph (internal packages, non-test files)

| Package | Imports (internal) |
| --- | --- |
| `cmd/yc` | `cli` |
| `cli` | `agent`, `config`, `logger`, `nodejsvalidation`, `capture/executils`, `capture/procps`, `capture/ycattach` |
| `config` | `capture/runtime` |
| `nodejsvalidation` | `capture`, `config` |
| `agent` | `agent/api`, `agent/common`, `agent/m3`, `agent/ondemand`, `capture`, `capture/executils`, `config`, `logger` |
| `agent/ondemand` | `agent/common`, `capture`, `capture/executils`, `capture/java`, `capture/runtime`, `config`, `logger` |
| `agent/m3` | `agent/common`, `agent/ondemand`, `capture`, `capture/executils`, `config`, `logger` |
| `agent/api` | `agent/common`, `agent/ondemand`, `capture`, `config`, `logger` |
| `agent/common` | `capture`, `config`, `logger` |
| `capture` | `capture/executils`, `config`, `logger` |
| `capture/executils` | `config`, `logger` |

- **Capture does not import Agent.** On paper, the dependency arrow points the right way.
- **Capture and `executils` import `config`.** These are the global config reads listed under the testability blockers.
- **`config` imports `capture/runtime`.** Runtime auto-detection (`config.GetAppRuntime`, `config.CheckAppRuntimeMatches`) inspects the target process from inside config. Node.js detection is in `runtime/detect_node.go`, and the `-appRuntime` check in `config/runtime_check.go`.
- **`cli` imports capture-layer packages.** It needs `executils`, `procps` and `ycattach` for the sub-modes, which is expected. It also imports `nodejsvalidation`, which calls `capture.ValidateNodeSignalName` (`nodejsvalidation.go:65`).

### The real coupling is not in the import graph

1. **Capture owns the server protocol** (`post.go`: the API key header, the `dt=` param, endpoint composition, TLS settings), and the Agent borrows it.
2. **The Agent owns process-global cwd** as the handoff mechanism.
3. **Capture modules and the Agent share an unwritten filename convention.** What appears under `yc-<ts>/` (`dmesg.out`, `gc.log`, …) is known only by reading each module; the Agent hands over the cwd without knowing what will land in it.
4. **Upload behaviour is decided at each call site**: compression, last-N-lines, timeouts and extra params.
5. **Capture re-executes the binary through the CLI's sub-mode dispatch.** The flags and the child's stdout are a contract between `internal/capture` and `internal/cli` that no type expresses.

A reader cannot discover any of this from the type signatures. They have to read every capture module to learn what files exist after `Run` returns.

## The gap at a glance

| Concern | Goal | Current state |
| --- | --- | --- |
| Who calls `PostData`? | The Agent, via `internal/agent/transport/` | 28 capture files, inside `Run`; the Agent through capture's helpers |
| Where does Capture put files? | `filepath.Join(cctx.Dir, …)` via `CaptureContext` | cwd, via hardcoded relative filenames (Node.js: `OutDir`, empty in on-demand) |
| How does the Agent learn what was produced? | `Result.Artifacts []Artifact` | It does not; it only sees `{Msg, Ok}` |
| Who knows the endpoint URL? | The Agent | Capture (via `Task.SetEndpoint`, `Capture.endpoint`) |
| Does Capture talk to the yCrash server? | No | Yes: `post.go` lives in `internal/capture` |
| How are upload variants expressed? | `Artifact.Params` + `Artifact.Upload` | `dt` strings with `&…`, position functions, per-call timeouts |
| Where do other processes write their files? | An absolute path under `cctx.Dir` | Node.js `OutDir` (the cwd in on-demand); JFR via a temp path |
| How does `-onlyCapture` find files? | Walks `cctx.Dir`, keeping sidecar files | Walks `captureDir` after the deferred chdir back |
| How does `Task.Run` receive its workspace? | `CaptureContext` parameter | Process cwd (implicit) |
| How does the Agent reach the server? | `internal/agent/transport/` | Capture's `PostData` / `GetData`, plus two `http.Client`s of its own |
| Who re-executes `yc` for JVM attach? | Capture only | Capture and the Agent (`ondemand.Run*CaptureCmd`, `m3.go:460`) |
| Where is the runtime decided? | The Agent | `config`, auto-detecting through `capture/runtime` |

Every row in the "Current state" column is something the execution plan must move. The last row is a follow-up rather than a phase.

## Test coverage and testability today

The low coverage of the orchestration layer is not a discipline problem. It follows directly from the coupling described above. This section documents what exists and what blocks more from being written.

### Current test footprint

Counts are of test files and top-level `func Test…` functions; subtests are not counted.

| Package | Test files | Test functions |
| --- | --- | --- |
| `internal/capture/` (incl. subpackages) | 44 | 156 |
| `internal/agent/` (root) | 2 | 3 |
| `internal/agent/ondemand/` | 6 | 20 |
| `internal/agent/m3/` | 2 | 6 |
| `internal/agent/api/` | 2 | 9 |
| `internal/agent/common/` | 1 | 2 |
| `internal/cli/` | 3 | 9 |
| `internal/config/` | 6 | 13 |
| `internal/nodejsvalidation/` | 1 | 5 |

Repo-wide: 67 test files and 223 test functions.

Coverage is concentrated in `internal/capture/`: 156 test functions there against 40 in `internal/agent/`. The agent tests cover helpers and edge cases, such as GC log path discovery, the runtime and attach checks, result printing and the Node.js paths in M3 and API mode. No test stubs the captures to exercise `FullCapture`'s orchestration.

### What's actually tested in `internal/capture/`

- **Parsing and output tests against fixtures.** Capture tests chdir into `internal/capture/testdata/` for the whole test binary (`heap_test.go:30`, in `init()`). `internal/agent/testdata/` holds the fixtures for `ondemand_test.go`.
- **Integration-style tests** that run the capture subprocess and/or stand up `httptest.NewServer` to receive the upload: `nodejs_capture_test.go`, `healthcheck_test.go`, `extended_data_test.go`, `heap_streaming_test.go` (and `ondemand_test.go` on the agent side). They work, but they are slow, platform-sensitive, and effectively need the network stack.
- **Characterization tests for the wmic replacement**: byte-exact recorded tables in `testdata/wmic/`, plus a Windows-only differential test.
- **Node.js IPC and protocol tests** (`nodejs_ipc_test.go`, `nodejs_protocol_test.go`).

Ten capture modules have **no test of their own**: `accesslogm3` (only touched by `logpath_errors_test.go`), `boomi`, `custom`, `docker`, `dotnet_gc`, `dotnet_gc_async`, `dotnet_heap`, `dotnet_thread`, `lpm3` and `netstat_native`. `nodejs_rpc.go` and `zstd.go` have no test file of their own but are exercised by `nodejs_ipc_test.go` and `heap_streaming_test.go`.

### Testability blockers — capture layer

1. **Modules hit the network inside `Run()`.** 28 files upload directly from `Run` (`dmesg.go:93`, `netstat.go:102`, `gc.go:101`, and so on). There is no seam. A test of `Run` either makes a real HTTP request, toggles `config.GlobalConfig.OnlyCapture` as a workaround, or points the endpoint at an `httptest` server.
2. **Hardcoded relative filenames + `os.Chdir`.** Output names resolve against the process cwd, which the Agent sets (`ondemand.go:173`, `m3.go:129`). Any test that calls these modules must manage the cwd, so `t.Parallel()` is unsafe anywhere in the capture pipeline. 20 test files chdir today.
3. **`config.GlobalConfig` is read on 47 non-comment lines in `internal/capture/*.go`.** Examples: `gc.go:44` (`MinimalTouch`), `gc.go:51` (`JavaHomePath`), `nodejs_discovery.go:36` (`NodejsCaptureMode`). Tests that vary these flags mutate package-level state, which defeats parallel tests and makes failures non-local.
4. **`executils` commands are package-level globals** (`executils.DMesg`, `executils.NetState`, …), not injected. The `executils.CmdManager` (`executils/cmd.go:10`) and `executils.Hooker` (`executils/hooker.go:7`) interfaces exist and are mockable, but nothing passes them in.
5. **The logger is a package global.** `logger.Log` and friends are backed by an `atomic.Value` (`logger.go:21`), so a test can't capture or silence one task's logs.

### Testability blockers — agent layer

1. **`FullCapture` has no usable seam to stub captures.** `goCapture` and `getOutboundIP` are package variables (`ondemand.go:1024-1025`), but no test replaces them. A stub would receive only the opaque closure `WrapRun` returns, so it couldn't tell which capture it replaced. Tasks are built inline from `config.GlobalConfig`. The one stubbed variable today is `readAttachCmdline` (`attach_check.go`).
2. **`m3.RunSingle` calls `os.Chdir` directly** (`m3.go:129`). M3 orchestration tests are serialized by default, and parallel ones are unsafe.
3. **Direct network calls from the Agent.** `RequestFin` sends its own request, on capture's `NewServerClient`; meta info, the agent log and attendance go through capture's helpers. Orchestration tests either hit a real endpoint or run `httptest.NewServer` and rewrite URLs.
4. **Goroutine + channel plumbing with no test hook.** Section B of `FullCapture` (`ondemand.go:246-974`) starts every task through `goCapture`, kills `top` and `vmstat` (`:643-649`), then drains each result channel in a fixed order (`:651-974`). A test can't observe intermediate state without racing the goroutines.
5. **No cancellation.** On SIGINT or SIGTERM, `runToCompletionOrSigterm` stops waiting (`cli.go:63-84`), and `agent.Shutdown` (`agent.go:77-87`) stops M3, waits for the directory cleanup and removes the temp copy of `yc`. Captures in flight are not cancelled, so there is nothing for a cancellation test to assert.

### What already works for testing (worth preserving)

- **`executils.CmdManager` / `executils.Hooker`** are real, mockable interfaces. The refactor should *use* them through task-field injection, not replace them.
- **Function-typed package variables as seams.** `readAttachCmdline` is stubbed by tests; `goCapture` and `getOutboundIP` are ready but unused.
- **Struct fields with defaults.** netstat sleeps 3 seconds between its two captures, but the delay is the `sleepBetweenCaptures` field with a default (`netstat.go:15`), so tests in the package can shorten it.
- **Fixtures** in `internal/capture/testdata/` (including the byte-exact wmic tables) and `internal/agent/testdata/`.
- **`testify/assert` and `testify/require`** are used consistently. No need to introduce a second assertion library.
- **`httptest.NewServer`** is used in five test files. Once transport moves to `internal/agent/transport/`, the ones that receive uploads collapse into one fake `Uploader`. `healthcheck_test.go` keeps its server, because it tests a probe of the target app.
- **Java-dependent tests skip cleanly** without a JDK (`skipIfNoJava`).

### Summary

Every capture test today works around the same three obstacles: the network call inside `Run`, the cwd dependency, and the config globals. Every orchestration test works around two: no way to stub captures, and no way to stub uploads. Node.js, JFR and the zstd heap upload were built on the same seam: they added call sites, not new obstacles. The execution plan's phases target exactly these obstacles: unlocking the architecture and unlocking testability are the same work.
