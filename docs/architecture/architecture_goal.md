# Architecture Goal

This document describes the target architecture for the yc-360 script (Go module `yc-agent`). It is the destination. [`architecture_current_state.md`](architecture_current_state.md) describes where the code is today, and [`architecture_goal_execution_plan.md`](architecture_goal_execution_plan.md) describes how we get from one to the other.

Design decisions are cited as D1–D12. The execution plan's [Decisions (locked)](architecture_goal_execution_plan.md#decisions-locked) section lists them with their rationale.

## Vision

The codebase is organized into components, each with a well-defined responsibility. Because the parts don't overlap, each piece of functionality lives in the component you'd expect: easy to find, simple to change, and free of the tangled code that is hard to manage. We are refactoring toward this goal phase by phase, while keeping the binary stable.

There are three layers with a strict one-way dependency: **CLI → Agent → Capture**. Each layer owns one concern. When a reader knows which concern a piece of code belongs to, they know which package to open, and when they make a change they know which boundary it should respect.

```
┌──────────────────────────────────────────────────────────────────┐
│  CLI  (cmd/yc, internal/cli)                                     │
│  - Parses argv + YAML, validates, populates the global config    │
│  - Instantiates and runs the Agent                               │
│  - Dispatches capture sub-modes (-gcCaptureMode, -topMode, …)    │
│    straight to capture packages, never to the Agent              │
└────────────────────────────────┬─────────────────────────────────┘
                                 │ (config)
                                 ▼
┌──────────────────────────────────────────────────────────────────┐
│  Agent  (internal/agent)                                         │
│  - Takes the populated config; runs a mode: on-demand / m3 / api │
│  - Decides each target's runtime and which captures to run       │
│  - Owns the capture directory: create, clean up, bundle          │
│  - Owns all yCrash I/O, through internal/agent/transport:        │
│      • attendance, meta info, fin, agent log                     │
│      • endpoints and the request/response JSON shape             │
│      • uploading artifacts, following each one's upload policy   │
│  - Owns cancellation: passes a context.Context into every task   │
│  - Delegates all low-level artifact capture to Capture           │
└────────────────────────────────┬─────────────────────────────────┘
                                 │ (ctx, CaptureContext)  →  Result{Artifacts}
                                 ▼
┌──────────────────────────────────────────────────────────────────┐
│  Capture  (internal/capture)                                     │
│  - Captures host, Docker and target-runtime data                 │
│    (thread dumps, GC logs, heap dumps, JFR, netstat, …)          │
│  - Talks to the target: JVM attach (via capture sub-modes),      │
│    the .NET tool, the Node.js hook (IPC), the app's health URL   │
│  - Writes every artifact under the Dir the Agent hands it        │
│  - Returns a list of Artifact descriptors                        │
│  - Never talks to the yCrash server; never reads global config   │
└──────────────────────────────────────────────────────────────────┘
```

## Layer responsibilities

### CLI — `cmd/yc`, `internal/cli`

- Reads command-line params and the YAML file. `internal/config` defines the options, and flags are registered from its struct tags.
- Parses, validates, and populates the global configuration struct.
- Instantiates the Agent and runs it.
- Dispatches the capture sub-modes (see "Capture sub-modes" below). They are Capture's entry points in a child process; the CLI only routes to them.
- Config records what the user asked for, such as `-appRuntime`. It does not inspect processes (D11).
- After the handoff, CLI concerns are gone from the runtime path.

### Agent — `internal/agent`

- Accepts the populated config; does not re-parse raw argv.
- Selects and runs one of the execution modes (`ondemand`, `m3`, `api`) based on the config.
- Decides each target's runtime (`-appRuntime`, else auto-detection) and which captures to run (D11).
- Owns the capture working directory. It creates a timestamped `yc-<ts>` dir, passes its absolute path to every task as `CaptureContext.Dir`, cleans it up on shutdown (subject to `DeferDelete`), and in `-onlyCapture` mode bundles it as `yc-<ts>.zst` (tar + zstd).
- Owns the server protocol: endpoint URLs, attendance, request/response JSON shape, auth header, retry policy.
- Owns transport. After a capture returns, the Agent iterates the returned `Artifact` list and uploads each file through `internal/agent/transport/`, following the artifact's `UploadPolicy`. Requests the Agent makes itself (attendance, meta info, the agent log, `/yc-fin`, the API mode's `ycrash-forward` proxy) use the same package.
- Owns cancellation. It passes a `context.Context`, derived from the mode's lifetime, into every `Task.Run` (execution plan, Phase 5).
- Delegates all data collection to Capture. Never reaches into Capture internals; only calls `Task.Run`.

### Capture — `internal/capture`

- Collects system and application data: host metrics, Docker metadata, thread dumps, GC logs, heap dumps, JFR recordings, netstat, dmesg, disk, app and access logs, Node.js diagnostics, etc.
- Talks to the target process when the data lives there: JVM attach through the capture sub-modes, the external .NET tool, the yCrash Node.js hook over IPC, the app's own health endpoint over HTTP.
- Writes each artifact under `cctx.Dir`. Any other process that writes a file for it (the Node.js hook, a JVM heap dump, a sub-mode) gets an absolute path under `cctx.Dir`.
- Returns a `Result` that lists the `Artifact`s produced.
- Never talks to the yCrash server (D8). Does not call `os.Chdir`. Does not read `config.GlobalConfig`: settings arrive as fields on the task struct, set by the Agent.

## The Capture → Agent seam

The seam between Agent and Capture is a set of value types, not a shared filesystem convention.

```go
// internal/capture/capture.go

type Artifact struct {
    Path     string            // absolute path under CaptureContext.Dir
    DataType string            // the server "dt" value only, e.g. "dmesg", "gc", "hd"
    Params   map[string]string // other query params the capture knows, e.g. {"logName": "app.log"}
    Upload   UploadPolicy      // zero value: whole file, sent raw, default timeout
    Bytes    int64             // optional, for logging/progress
    Meta     map[string]string // optional tags for logs/progress (pid, container id, …); never sent
}

type UploadPolicy struct {
    Compress  string // "zst": transport compresses while uploading and adds Content-Encoding=zst
    TailLines uint   // 0: whole file; N: only the last N lines (boomi and the M3 GC log use 5000)
    NoTimeout bool   // no client timeout (heap dumps)
}

type Result struct {
    Ok        bool
    Msg       string
    Artifacts []Artifact
}

type CaptureContext struct {
    Dir    string        // absolute; where artifacts must be written
    Logger logger.Logger // task-scoped logger
}

type Task interface {
    Run(ctx context.Context, cctx CaptureContext) (Result, error)
    Kill() error
    InitWaitGroup()
    DoneWaitGroup()
    WaitWaitGroup()
}
```

`Run` takes `cctx` alone from Phase 2 and gains `ctx` as its first argument in Phase 5.

Why this shape:

- **`Artifact.DataType`** lifts the `dt=` value that Capture currently stamps onto the query string into the return value, so the Agent can route uploads without Capture knowing endpoints exist.
- **`Artifact.Params`** carries the other query params only the capture knows: `logName` for app logs, `Content-Encoding` for a heap dump the JVM wrote already compressed. Params the Agent knows (pid, cpuCount, timestamp, timezone) are added by the Agent.
- **`Artifact.Upload`** says how the file must be sent: compressed while uploading, only its last N lines, or without a client timeout. Today these choices are spread over `dt` strings such as `"hd&Content-Encoding=zst"`, position functions and per-call timeouts.
- **`CaptureContext.Dir`** replaces the implicit cwd dependency. Capture modules resolve paths with `filepath.Join(cctx.Dir, "dmesg.out")`, and there is no `os.Chdir` anywhere. The Node.js tasks' `OutDir` field is the first instance of this pattern and folds into it.
- **Paths, not `io.Reader` handles.** Artifacts are genuinely files on disk (heap dumps, GC logs, tar outputs). Paths survive goroutine boundaries cleanly, let the Agent re-read the files (bundle mode) or skip the upload entirely, and let transport compress a heap dump as it streams without writing a second copy.
- **`ctx` is a parameter, not a field.** That is the Go convention, and it keeps the name `Ctx` from clashing with the Node.js hook session (D9).
- **The endpoint methods are gone.** `SetEndpoint`, `SetEndpointParam`, `RemoveEndpointParam` and `Endpoint` no longer exist on `Task`, because endpoints are not a Capture concept.

## Capture sub-modes (self re-exec)

The `yc` binary is also its own helper. Capture re-executes it in a sub-mode for work that has to run as the target's user or inside bundled C code:

| Sub-mode | Does | Implemented by |
| --- | --- | --- |
| `-gcCaptureMode`, `-tdCaptureMode`, `-hdCaptureMode`, `-jCmdCaptureMode <cmd>` | Attach to the JVM | `internal/capture/ycattach` (vendored jattach) |
| `-topMode`, `-vmstatMode` | Run the bundled procps `top` / `vmstat` (Linux) | `internal/capture/procps/linux` |

Rules (D10):

- The sub-modes are part of Capture's interface. Their flags and their stdout output are a contract between the capture code that calls them and the sub-mode, and they change together.
- The CLI dispatches them straight to capture-layer packages, never to the Agent.
- Only capture code re-executes the binary. Agent code that does so today (`ondemand.Run*CaptureCmd`, M3's GC path) moves into capture in Phase 6.
- The child runs as the target's user (`SudoHooker` / `EnvHooker`). If that fails, capture retries from a temporary copy of the binary (`executils.Copy2TempPath`). That machinery stays in `executils`.

## Transport

All yCrash I/O lives in a dedicated `internal/agent/transport/` package:

- One home for the upload helpers and the HTTP client: TLS settings, the CA certificate, the `ApiKey` header.
- One place to add retries, backoff, auth rotation, or swap in a fake client for tests.
- It implements `UploadPolicy`: zstd compression while streaming, last-N-lines uploads, per-artifact timeouts.
- It also carries the Agent's own requests: attendance, meta info, the agent log, `/yc-fin`, the API mode's `ycrash-forward` proxy.
- `-onlyCapture` is handled above it: the Agent doesn't call transport in that mode, so no capture code checks the flag.
- Capture does not import this package, and the package does not import Capture.

## Invariants

1. **Capture never talks to the yCrash server.** `internal/capture` doesn't import `internal/agent/transport`, call any `Post*` or `GetData` helper, or build yCrash URLs. I/O aimed at the target process (JVM attach, the Node.js hook's IPC, the health-check probe) is Capture's job and is allowed.
2. No code outside `internal/agent` creates, chdirs into, or cleans up the capture directory.
3. `Task.Run` produces artifacts only under `cctx.Dir`; it never writes to the current working directory. A file written by another process (the Node.js hook, a JVM heap dump, a sub-mode) gets an absolute path under `cctx.Dir`.
4. The `-onlyCapture` mode and the normal upload mode walk the same capture results; they differ only in what they do with them (bundle vs. upload).

A ratchet test, `internal/capture/architecture_test.go` (D12), guards the way there. It fails when the number of `config.GlobalConfig` reads in capture, capture files that upload, or non-test `os.Chdir` calls rises above a budget checked into the repo. Each phase lowers the budgets. The goal is reached when the four invariants hold and those counts are zero.

## Testability as a first-class goal

Testability is not a side effect of this layering; it is part of what the layering is *for*. The three layers exist so that each one can be tested without standing up the other two.

### What each layer should be testable for

**CLI**: argv/YAML parsing, validation, config population. Pure input → output: no network, no filesystem beyond the config file, no Agent. `go test ./internal/cli/...` should run in milliseconds and never open a socket.

**Agent**: mode orchestration (ondemand / m3 / api), capture directory lifecycle, the artifact upload loop, the server protocol shape. Testable with:

- a fake `capture.Task` that returns a canned `Result{Artifacts: [...]}`
- a fake transport `Uploader` that records calls instead of making HTTP requests
- a `t.TempDir()` as the capture directory
- a `context.Context` the test cancels

No real subprocesses, no real HTTP, no global cwd mutation.

**Capture**: for each module, "given these command outputs and files on disk, does `Run` produce the expected `Artifact` list with the expected file contents?". Testable with:

- `executils` commands injected through task fields, not read from package globals
- `cctx.Dir` set to `t.TempDir()`
- no yCrash server, because `Task.Run` no longer knows one exists
- fakes for the target where a module talks to it: a fake hook on a socket for Node.js, an `httptest` server for the health check

### The invariants that enable it

The four invariants above are also the ones that make testing possible. Restated in testing terms:

1. **Capture never talks to the yCrash server** → capture tests can't reach it by accident.
2. **Only the Agent touches the capture directory** → capture tests use `t.TempDir()` freely, and Agent tests can assert on the directory lifecycle without the capture layer fighting them.
3. **No `os.Chdir` in the capture pipeline** → `t.Parallel()` is safe everywhere. Process-global state is the #1 killer of parallel Go tests, and the chdir is the biggest instance of it in this codebase.
4. **One artifact loop** → orchestration logic has exactly one seam to stub, not one per mode.

### Injection points the design provides

- `CaptureContext` carries the per-run dependencies: the output directory and the logger. `ctx` travels beside it as `Run`'s first argument.
- The concrete `Task` struct (e.g. `DMesg`, `GC`, `JFR`) carries the per-task dependencies: the `executils` command to run and the config values the module needs. The Agent constructs the task and passes them in; tests construct it with fakes. `JFR` already takes `JavaHome` and `Duration` this way.
- `internal/agent/transport/` is where the HTTP client is injected. One interface and one fake serve every Agent test that cares about uploads.

### What this explicitly is *not*

This document is the destination. It does not say *when* coverage gets written or to what percentage. The architecture is the floor: once it is in place, writing tests is a normal, local activity rather than a fight with the codebase. The coverage push itself is a separate initiative.
