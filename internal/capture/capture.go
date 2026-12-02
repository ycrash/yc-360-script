package capture

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"yc-agent/internal/capture/executils"
	"yc-agent/internal/logger"
)

type Result struct {
	Msg string
	Ok  bool
	// Artifacts lists the files the task produced and how each one is sent
	// to the server.
	Artifacts []Artifact
}

// Artifact describes one file a task produced.
type Artifact struct {
	Path     string            // absolute path of the file
	DataType string            // the server "dt" value only, e.g. "dmesg", "gc", "hd"
	Params   map[string]string // other query params the capture knows, e.g. {"logName": "app.log"}; values are sent as-is
	Upload   UploadPolicy      // zero value: whole file, sent raw, default timeout
	Bytes    int64             // optional, for logging/progress
	Meta     map[string]string // optional tags for logs/progress (pid, container id, …); never sent
}

// UploadPolicy says how an artifact's file is sent.
type UploadPolicy struct {
	Compress  string // "zst": compressed while uploading, sent with Content-Encoding=zst
	TailLines uint   // 0: whole file; N: only the last N lines
	NoTimeout bool   // no client timeout (heap dumps)
}

// newArtifact describes file, which is sent with the raw query string query
// ("dt=<type>&k=v&..."). It returns nil when file is nil, so the result can be
// assigned to Result.Artifacts directly.
func newArtifact(file *os.File, query string, policy UploadPolicy) []Artifact {
	if file == nil {
		return nil
	}
	return []Artifact{newArtifactAt(file.Name(), query, policy)}
}

// newArtifactAt describes the file at path; see newArtifact.
func newArtifactAt(path, query string, policy UploadPolicy) Artifact {
	a := Artifact{Path: path, Upload: policy}
	if abs, err := filepath.Abs(path); err == nil {
		a.Path = abs
	}
	if fi, err := os.Stat(a.Path); err == nil {
		a.Bytes = fi.Size()
	}
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		key, value, _ := strings.Cut(pair, "=")
		if key == "dt" {
			a.DataType = value
			continue
		}
		if a.Params == nil {
			a.Params = make(map[string]string)
		}
		a.Params[key] = value
	}
	return a
}

type Capture struct {
	Cmd               executils.CmdManager
	endpoint          string
	wg                sync.WaitGroup
	mapEndpointParams map[string]string
}

func (cap *Capture) DoneWaitGroup() {
	cap.wg.Done()
}

func (cap *Capture) InitWaitGroup() {
	cap.wg.Add(1)
}

func (cap *Capture) WaitWaitGroup() {
	if cap.Cmd == nil {
		return
	}
	cap.wg.Wait()
}

func (cap *Capture) Interrupt() error {
	if cap.Cmd == nil {
		return nil
	}
	return cap.Cmd.Interrupt()
}

func (cap *Capture) Kill() error {
	if cap.Cmd == nil {
		return nil
	}
	return cap.Cmd.Kill()
}

func (cap *Capture) Endpoint() string {
	if len(cap.mapEndpointParams) == 0 {
		return cap.endpoint
	}

	return cap.getEndpointWithParams()
}

func (cap *Capture) getEndpointWithParams() string {
	pairs := make([]string, len(cap.mapEndpointParams))
	i := 0
	for key, value := range cap.mapEndpointParams {
		pairs[i] = key + "=" + value
		i++
	}

	endpointParams := strings.Join(pairs, "&")

	endpointDelimiter := ""
	if !strings.HasSuffix(cap.endpoint, "?") && !strings.HasSuffix(cap.endpoint, "&") {
		endpointDelimiter = "?"
		if strings.Contains(cap.endpoint, "?") {
			endpointDelimiter = "&"
		}
	}

	return fmt.Sprintf("%s%s%s", cap.endpoint, endpointDelimiter, endpointParams)
}

func (cap *Capture) SetEndpoint(endpoint string) {
	cap.endpoint = endpoint
}

func (cap *Capture) SetEndpointParam(name, value string) {
	if cap.mapEndpointParams == nil {
		cap.mapEndpointParams = make(map[string]string)
	}
	cap.mapEndpointParams[name] = value
}

func (cap *Capture) RemoveEndpointParam(name string) {
	if cap.mapEndpointParams == nil {
		return
	}
	delete(cap.mapEndpointParams, name)
}

// CaptureContext is what the Agent hands a task for one capture run.
type CaptureContext struct {
	// Dir is the absolute path of the capture directory. Tasks write their
	// artifacts under it, and give a process that writes a file for them (the
	// JVM, the .NET tool, the Node.js hook) an absolute path in it. Commands
	// whose output depends on their working directory run in it. Empty means
	// the working directory, which tests rely on.
	Dir string
	// Logger is the task's logger. The zero value logs through the global
	// logger.
	Logger logger.Logger
}

type Task interface {
	SetEndpoint(endpoint string)
	SetEndpointParam(name, value string)
	RemoveEndpointParam(name string)
	Run(cctx CaptureContext) (result Result, err error)
	Kill() error
	InitWaitGroup()
	DoneWaitGroup()
	WaitWaitGroup()
}

// WrapRun returns a function for GoCapture that runs task with cctx and
// sends its result on the channel.
func WrapRun(cctx CaptureContext, task Task) func(endpoint string, c chan Result) {
	return func(endpoint string, c chan Result) {
		var err error
		var result Result
		defer func() {
			if err != nil {
				cctx.Logger.Log("capture %#v failed: %+v", task, err)
				result.Msg = fmt.Sprintf("capture failed: %s", err.Error())
			}
			c <- result
			close(c)
			task.DoneWaitGroup()
		}()
		task.SetEndpoint(endpoint)
		task.InitWaitGroup()
		result, err = task.Run(cctx)
	}
}

func (cap *Capture) Run(CaptureContext) (result Result, err error) {
	return
}

// snapshotGapElapsed waits out the gap between readings and reports whether it
// elapsed. Zero elapses at once - the back-to-back shape every application capture
// has. False means stop closed first: the run is going away.
func snapshotGapElapsed(gap time.Duration, stop <-chan struct{}) bool {
	if gap <= 0 {
		return true
	}

	select {
	case <-time.After(gap):
		return true

	case <-stop:
		return false
	}
}

func GoCapture(endpoint string, fn func(endpoint string, c chan Result), wait ...Task) (c chan Result) {
	c = make(chan Result)
	go func() {
		for _, task := range wait {
			task.WaitWaitGroup()
		}
		fn(endpoint, c)
	}()
	return
}
