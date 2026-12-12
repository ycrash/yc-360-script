package m3

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"yc-agent/internal/agent/common"
	"yc-agent/internal/agent/ondemand"
	"yc-agent/internal/capture"
	"yc-agent/internal/capture/executils"
	"yc-agent/internal/config"
	"yc-agent/internal/logger"

	"github.com/bmatcuk/doublestar/v4"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type M3App struct {
	runLock              sync.Mutex
	appLogM3             *capture.AppLogM3
	accessLogM3          *capture.AccessLogM3
	AsyncDotNetGCCapture *capture.DotnetGCAsync
	dotnetGCReadySeen    map[int]bool
	nodeGCTracker        *capture.NodeGCTracker
	// runtimeMismatchLogged holds the PIDs already reported as not matching
	// -appRuntime, so the error is logged once per PID rather than every cycle.
	runtimeMismatchLogged map[int]bool

	// database is the database this installation monitors; nil for an application's.
	database *database
}

func NewM3App() *M3App {
	appLogM3 := capture.NewAppLogM3()
	accessLogM3 := capture.NewAccessLogM3()

	dotNetGCBaseDir := ""
	if len(config.GlobalConfig.StoragePath) > 0 {
		dotNetGCBaseDir = config.GlobalConfig.StoragePath
	}

	app := &M3App{
		appLogM3:             appLogM3,
		accessLogM3:          accessLogM3,
		AsyncDotNetGCCapture: capture.NewDotnetGCAsync(dotNetGCBaseDir),
		dotnetGCReadySeen:    make(map[int]bool),
		nodeGCTracker:        capture.NewNodeGCTracker(),
	}

	switch interval := config.GlobalConfig.M3Frequency.Duration(); config.GlobalConfig.DBEngine() {
	case config.EnginePostgres:
		app.database = newPostgresDatabase(config.GlobalConfig.Postgres, interval)

	case config.EngineMySQL:
		app.database = newMySQLDatabase(config.GlobalConfig.MySQL, interval)
	}

	return app
}

// Shutdown stops monitoring. A database cycle in flight starts no further read and
// sends its sample as it stands; Shutdown waits for that cycle at most its deadline
// margin.
func (m3 *M3App) Shutdown() {
	if m3.database != nil {
		m3.database.shutdown()
	}

	if m3.AsyncDotNetGCCapture != nil {
		m3.AsyncDotNetGCCapture.StopAll("m3 shutdown")
	}
}

// RunLoop runs a cycle every m3Frequency. An application installation waits
// m3Frequency after each cycle ends; a database installation starts its cycles on a
// fixed clock, so that m3Frequency is the period between its samples, and returns at
// the first scheduled start after Shutdown has stopped it.
func (m3 *M3App) RunLoop() {
	if m3.database == nil {
		for {
			m3.RunSingle()
			time.Sleep(config.GlobalConfig.M3Frequency.Duration())
		}
	}

	cycles := newSchedule(config.GlobalConfig.M3Frequency.Duration())
	for {
		at, skipped := cycles.next()
		if m3.database.stopped() {
			return
		}

		m3.runCycle(at, skipped)
	}
}

// RunSingle runs one cycle, now.
func (m3 *M3App) RunSingle() error {
	return m3.runCycle(time.Now().Truncate(time.Second), 0)
}

// runCycle runs the cycle scheduled for at, with skipped cycles since the one before.
// at is the cycle's ts= on every request.
func (m3 *M3App) runCycle(at time.Time, skipped int) error {
	logger.Debug().Msgf("M3App.runCycle: running M3 capture")

	m3.runLock.Lock()
	defer m3.runLock.Unlock()

	// Deferred first so that it runs last: a stop that came before the sample was sent
	// waits until the cycle has also removed its directory.
	if m3.database != nil {
		if !m3.database.startCycle() {
			return nil
		}
		defer m3.database.endCycle()
	}

	at, timezone := common.InAgentTimeZone(at)
	timestamp := at.Format(common.TimestampLayout)

	// A database installation has no application target, so it lists no processes.
	var (
		pids map[int]string
		err  error
	)

	if m3.database == nil {
		pids, err = capture.GetProcessIds(config.GlobalConfig.ProcessTokens, config.GlobalConfig.ExcludeProcessTokens)
		logger.Debug().Msgf("M3App.runCycle: got process IDs: %v", pids)

		if err != nil {
			logger.Warn().Msgf("Couldn't list the running processes to match processTokens: %v. Checking again in %s.",
				err, config.GlobalConfig.M3Frequency.Duration())
		} else if len(pids) == 0 {
			logger.Warn().Msg(noMatchingProcessMessage(config.GlobalConfig.ProcessTokens,
				config.GlobalConfig.ExcludeProcessTokens, config.GlobalConfig.M3Frequency.Duration()))
		}
	}

	// Init directory
	// TODO: This has a similar functionality with ondemand. It might be good to extract this to a common reusable function.
	var (
		cctx capture.CaptureContext

		// keepDir leaves the directory in place for host data still writing into it.
		keepDir bool
	)
	{
		captureDir := "yc-" + timestamp
		if m3.database != nil {
			// The target's id makes the name differ from another installation's that
			// shares storagePath.
			captureDir += "-" + m3.database.targetID
		}

		cctx.Dir, err = filepath.Abs(filepath.Join(config.GlobalConfig.StoragePath, captureDir))
		if err != nil {
			return err
		}

		logger.Debug().Msgf("M3App.runCycle: about to create directory %s", cctx.Dir)

		{
			err = os.Mkdir(cctx.Dir, 0777)
			if err != nil {
				return err
			}

			// Cleanup directory
			if config.GlobalConfig.DeferDelete {
				defer func() {
					if keepDir {
						return
					}

					err := ondemand.RemoveDirWithRetry(cctx.Dir)
					if err != nil {
						logger.Log("WARNING: Can not remove the current directory: %s", err)
						return
					}
				}()
			}
		}

		// An application cycle changes into its directory, against which relative input
		// paths (-gcPath, app logs) resolve. A database cycle and the full capture running
		// concurrently with it write only under their own directories.
		if m3.database == nil {
			dir, err := os.Getwd()
			if err != nil {
				return err
			}

			// @Andy: This prevents concurrent uses
			// Could be eliminated to prevent issues
			err = os.Chdir(cctx.Dir)
			if err != nil {
				return err
			}

			// Reset Chdir
			defer os.Chdir(dir)

			logger.Debug().Msgf("M3App.runCycle: successfully changed directory to %s", cctx.Dir)
		}
	}

	// Capture
	{
		logger.Debug().Msgf("M3App.runCycle: about to call captureAndTransmit")

		endpoint := GetM3ReceiverEndpoint(timestamp, timezone)

		logger.Log("yc-360 script version: %s", executils.SCRIPT_VERSION)
		logger.Log("yc-360 script starting in m3 mode...")

		if m3.database != nil {
			// The sample's same-host answer decides whether host data is sent, which then
			// runs concurrently with the rest of the sample. The opening line's ts= is the
			// instant the cycle's ts= names.
			var host hostCaptures

			m3.database.sample(cctx.Dir, endpoint, at, skipped, func() { host = startHostCaptures(cctx, endpoint) })

			// A stopped cycle sends its sample as it stands, and nothing after it. Host data
			// started with the sample is not waited for, and the directory it writes into is kept.
			if m3.database.stopped() {
				if host.started() {
					keepDir = true

					go host.wait()
				}

				return nil
			}

			if !host.started() {
				logger.Log("Skipping collection of top and disk data: this machine is not confirmed to run the database.")
			}

			host.wait()
		} else {
			m3.captureAndTransmit(cctx, pids, endpoint)
		}
	}

	// Finish
	{
		logger.Debug().Msgf("M3App.runCycle: about to call fin endpoint")

		var targetID string
		if m3.database != nil {
			targetID = m3.database.targetID
		}

		finEndpoint := GetM3FinEndpoint(timestamp, timezone, pids, targetID)
		resp, err := ondemand.RequestFin(finEndpoint)

		if err != nil {
			logger.Log("WARNING: Request M3 Fin failed, %s", err)
			return err
		}

		if len(resp) == 0 {
			logger.Log("WARNING: skip empty resp")
			return err
		}

		err = m3.processM3FinResponse(cctx.Dir, resp, pids)

		if err != nil {
			logger.Log("WARNING: processResp failed, %s", err)
			return err
		}
	}

	return nil
}

func GetM3ReceiverEndpoint(timestamp string, timezone string) string {
	return fmt.Sprintf("%s/m3-receiver?%s", config.GlobalConfig.Server, GetM3CommonEndpointParameters(timestamp, timezone))
}

// GetM3FinEndpoint is the cycle's m3-fin URL. targetID is the id of the database the
// installation monitors, empty for an application's.
func GetM3FinEndpoint(timestamp string, timezone string, pids map[int]string, targetID string) string {
	parameters := GetM3CommonEndpointParameters(timestamp, timezone)

	if len(pids) > 0 {
		var ps, ns strings.Builder
		i := 0
		for pid, name := range pids {
			ps.WriteString(strconv.Itoa(pid))
			ns.WriteString(name)
			i++
			if i == len(pids) {
				break
			}
			ps.WriteString("($)")
			ns.WriteString("($)")
		}
		parameters += "&pids=" + ps.String() + "&m3apptoken=" + ns.String()
	}

	parameters += "&cpuCount=" + strconv.Itoa(runtime.NumCPU())

	// The database's id is what tells the server the cycle is a database's, and
	// which one.
	if targetID != "" {
		parameters += "&target_id=" + url.QueryEscape(targetID)
	}

	/// append pod name and namespace in Kubernetes
	if config.GlobalConfig.Kubernetes {
		podName := getPodName()
		// parameters += "&pod=" + podName
		ns := getMatchingNamespace(podName)
		if ns != "" {
			//	parameters += "&ns=" + ns
			parameters += "&pod=" + ns + "_" + podName
			logger.Log("Namespace -> %s", ns)
			logger.Log("Podname -> %s", podName)
			logger.Log("OS -> %s", runtime.GOOS)
			logger.Log("Architecture -> %s", runtime.GOARCH)
			logger.Log("CPUs -> %d", runtime.NumCPU())
		}
	}
	///
	return fmt.Sprintf("%s/m3-fin?%s", config.GlobalConfig.Server, parameters)
}

func GetM3CommonEndpointParameters(timestamp string, timezone string) string {
	// Get the server's local time zone
	parameters := fmt.Sprintf("de=%s&ts=%s", capture.GetOutboundIP().String(), timestamp)

	// Encode the server's time zone as base64
	timezoneBase64 := base64.StdEncoding.EncodeToString([]byte(timezone))
	parameters += "&timezoneID=" + timezoneBase64

	return parameters
}

//nolint:unparam // error return kept for future error handling
func (m3 *M3App) captureAndTransmit(cctx capture.CaptureContext, pids map[int]string, endpoint string) {
	logger.Log("Starting collection of top data...")
	top := capture.GoCapture(endpoint, capture.WrapRun(cctx, &capture.Top4M3{}))
	logger.Log("Collection of top data started.")

	// lp is a process listing keyed by PID, so a run with no application target has
	// nothing to list. LPM3 already declines an empty map before it uploads, which is
	// why skipping it changes nothing on the wire - only the goroutine and the log.
	var lpM3Chan chan capture.Result

	if len(pids) > 0 {
		logger.Log("Starting collection of lp data...")
		capLPM3 := capture.NewLPM3(pids)
		lpM3Chan = capture.GoCapture(endpoint, capture.WrapRun(cctx, capLPM3))
		logger.Log("Collection of lp data started.")
	}

	logger.Log("Starting collection of disk data...")
	diskChan := capture.GoCapture(endpoint, capture.WrapRun(cctx, &capture.Disk{}))
	logger.Log("Collection of disk data started.")

	if len(pids) > 0 {
		dotnetPIDs := make(map[int]string)
		runtimeByPid := make(map[int]string)
		// Classify each discovered PID by runtime once, and build a .NET-only PID subset.
		// `runtimeByPid` is reused later to avoid calling runtime detection repeatedly.
		// Rebuilt every cycle, so a PID that exits (or starts matching) is
		// forgotten and reported again if it mismatches later.
		mismatchLogged := make(map[int]bool)
		for pid, appName := range pids {
			// A PID that doesn't match -appRuntime is skipped; M3 keeps running.
			if mismatch := config.CheckAppRuntimeMatches(pid); mismatch != nil {
				if !m3.runtimeMismatchLogged[pid] {
					logger.Error().Msgf("Skipping PID %d: %s", pid, mismatch)
				}
				mismatchLogged[pid] = true
				continue
			}
			appRuntime := config.GetAppRuntime(pid)
			runtimeByPid[pid] = appRuntime
			if appRuntime == "dotnet" {
				dotnetPIDs[pid] = appName
			}
		}
		m3.runtimeMismatchLogged = mismatchLogged

		if m3.AsyncDotNetGCCapture != nil {
			// Reconcile creates/updates async GC capture sessions for current .NET PIDs.
			// In the per-PID loop below, uploadDotnetGCM3 reads and uploads artifacts from
			// those reconciled sessions in this same capture cycle.
			m3.AsyncDotNetGCCapture.Reconcile(dotnetPIDs)
		}

		for pid, appName := range pids {
			var gcPath string
			appRuntime, ok := runtimeByPid[pid]
			if !ok {
				continue // skipped above: doesn't match -appRuntime
			}

			switch appRuntime {
			case "dotnet":
				// High-level flow for .NET GC in M3 mode:
				// 1) Reconcile() starts/keeps one long-running async Dotnet GC collector per active .NET PID.
				// 2) In the same RunSingle cycle, uploadDotnetGCM3() reads collector output from session log path.
				// 3) uploadDotnetGCM3() uploads that artifact to m3-receiver as dt=gc&pid=<pid>.
				// This keeps M3 loop non-blocking while still shipping periodic GC artifacts.
				logger.Log("Using .NET runtime for pid %d", pid)
				gcPath = m3.uploadDotnetGCM3(cctx, endpoint, pid)

				logger.Log("uploading dotnet thread dump for pid %d", pid)
				uploadDotnetThreadM3(cctx, endpoint, pid)

				logger.Log("uploading dotnet heap stats for pid %d", pid)
				uploadDotnetHeapM3(cctx, endpoint, pid)
			case "nodejs":
				logger.Log("Using Node.js runtime for pid %d", pid)
				gcPath = m3.captureNodeM3(cctx, endpoint, pid)
			default:
				logger.Log("Using Java runtime for pid %d", pid)
				logger.Log("uploading gc log for pid %d", pid)
				gcPath = uploadGCLogM3(cctx, endpoint, pid)

				logger.Log("uploading thread dump for pid %d", pid)
				uploadThreadDumpM3(cctx, endpoint, pid, true)
			}

			logger.Log("Starting collection of app logs data...")
			m3.uploadAppLogM3(cctx, endpoint, pid, appName, gcPath)

			logger.Log("Starting collection of access logs data...")
			m3.uploadAccessLogM3(cctx, endpoint, pid, appName)

			if healthCheckCfg, ok := config.GlobalConfig.HealthChecks[appName]; ok {
				uploadHealthCheck(cctx, endpoint, appName, healthCheckCfg)
			}
		}

		// Cleanup stale readiness state:
		// `dotnetGCReadySeen` tracks whether we already observed and uploaded a "ready" artifact
		// for a PID in previous cycles. If a PID is no longer a .NET target in this cycle,
		// remove it so state does not leak across process restarts/PID reuse.
		for pid := range m3.dotnetGCReadySeen {
			if _, ok := dotnetPIDs[pid]; !ok {
				delete(m3.dotnetGCReadySeen, pid)
			}
		}

		// Drop Node.js GC offset state for PIDs no longer monitored, so it does
		// not leak across process restarts / PID reuse.
		if m3.nodeGCTracker != nil {
			m3.nodeGCTracker.RetainOnly(pids)
		}
	}

	topResult := <-top
	logTransmission("TOP DATA", topResult.Ok, topResult.Msg)

	if lpM3Chan != nil {
		lpM3Result := <-lpM3Chan
		logger.Log(
			`LP DATA
Ok: %t
Resp: %s

--------------------------------
`, lpM3Result.Ok, lpM3Result.Msg)
	}

	diskResult := <-diskChan
	logTransmission("DISK USAGE DATA", diskResult.Ok, diskResult.Msg)
}

// uploadGCLogM3 uploads the last 5000 lines of the GC log, captured to
// gc.<pid>.log in cctx.Dir, and returns the GC log path it used.
func uploadGCLogM3(cctx capture.CaptureContext, endpoint string, pid int) string {
	var gcPath string
	bs, err := ondemand.RunGCCaptureCmd(pid)
	dockerID, _ := capture.GetDockerID(pid)
	if err == nil && len(bs) > 0 {
		gcPath = string(bs)
	} else {
		output, err := ondemand.GetGCLogFile(pid)
		if err == nil && len(output) > 0 {
			gcPath = output
		}
	}
	var gc *os.File
	fn := filepath.Join(cctx.Dir, fmt.Sprintf("gc.%d.log", pid))
	gc, err = capture.ProcessGCLogFile(gcPath, fn, dockerID, pid)
	if err != nil {
		logger.Log("process log file failed %s, err: %s", gcPath, err.Error())
	}
	var jstat executils.CmdManager
	var triedJAttachGC bool
	if gc == nil || err != nil {
		// Skip jstat and jattach in MinimalTouch mode (both are CPU-intensive)
		if config.GlobalConfig.MinimalTouch {
			logger.Log("MinimalTouch mode: skipping jstat and jattach GC capture for pid %d (CPU-intensive operations)", pid)
			triedJAttachGC = true
			defer logger.Log("WARNING: no -gcPath is passed and MinimalTouch mode skipped jstat/jattach capture")
		} else {
			gc, jstat, err = executils.CommandStartInBackgroundToFile(fn,
				executils.Command{path.Join(config.GlobalConfig.JavaHomePath, "/bin/jstat"), "-gc", "-t", strconv.Itoa(pid), "2000", "30"}, executils.SudoHooker{PID: pid})
			if err == nil {
				gcPath = fn
				logger.Log("gc log set to %s", gcPath)
			} else {
				triedJAttachGC = true
				logger.Log("jstat failed cause %s, Trying to capture gc log using jattach...", err.Error())
				gc, jstat, err = captureGC(pid, gc, fn)
				if err == nil {
					gcPath = fn
					logger.Log("jattach gc log set to %s", gcPath)
				} else {
					defer logger.Log("WARNING: no -gcPath is passed and failed to capture gc log: %s", err.Error())
				}
			}
		}
	}
	defer func() {
		if gc != nil {
			gc.Close()
		}
	}()
	if jstat != nil {
		err := jstat.Wait()
		if err != nil && !triedJAttachGC {
			logger.Log("jstat failed cause %s, Trying to capture gc log using jattach...", err.Error())
			gc, jstat, err = captureGC(pid, gc, fn)
			if err == nil {
				gcPath = fn
				logger.Log("jattach gc log set to %s", gcPath)
			} else {
				defer logger.Log("WARNING: no -gcPath is passed and failed to capture gc log: %s", err.Error())
			}
			err = jstat.Wait()
			if err != nil {
				logger.Log("jattach gc log failed cause %s", err.Error())
			}
		}
	}

	// -------------------------------
	//     Transmit GC Log
	// -------------------------------
	msg, ok := capture.PostCustomDataWithPositionFunc(endpoint, fmt.Sprintf("dt=gc&pid=%d", pid), gc, capture.PositionLast5000Lines)
	absGCPath, err := filepath.Abs(gcPath)
	if err != nil {
		absGCPath = fmt.Sprintf("path %s: %s", gcPath, err.Error())
	}
	logger.Log(
		`GC LOG DATA
%s
Is transmission completed: %t
Resp: %s

--------------------------------
`, absGCPath, ok, msg)

	return gcPath
}

func captureGC(pid int, gc *os.File, fn string) (file *os.File, jstat executils.CmdManager, err error) {
	if gc != nil {
		err = gc.Close()
		if err != nil {
			return
		}
		err = os.Remove(fn)
		if err != nil {
			return
		}
	}
	// file deepcode ignore CommandInjection: security vulnerability
	file, jstat, err = executils.CommandStartInBackgroundToFile(fn,
		executils.Command{executils.Executable(), "-p", strconv.Itoa(pid), "-gcCaptureMode"}, executils.EnvHooker{"pid": strconv.Itoa(pid)}, executils.SudoHooker{PID: pid})
	return
}

func uploadThreadDumpM3(cctx capture.CaptureContext, endpoint string, pid int, sendPidParam bool) {
	var threadDump chan capture.Result
	gcPath := config.GlobalConfig.GCPath
	tdPath := config.GlobalConfig.ThreadDumpPath
	hdPath := config.GlobalConfig.HeapDumpPath
	ondemand.UpdatePaths(pid, &gcPath, &tdPath, &hdPath)

	// endpoint, pid, tdPath
	// ------------------------------------------------------------------------------
	//   				Capture thread dumps
	// ------------------------------------------------------------------------------
	capThreadDump := &capture.ThreadDump{
		Pid:      pid,
		TdPath:   tdPath,
		JavaHome: config.GlobalConfig.JavaHomePath,
	}
	if sendPidParam {
		capThreadDump.SetEndpointParam("pid", strconv.Itoa(pid))
	}
	capThreadDump.SetEndpointParam("cpuCount", strconv.Itoa(runtime.NumCPU()))

	threadDump = capture.GoCapture(endpoint, capture.WrapRun(cctx, capThreadDump))
	// -------------------------------
	//     Log Thread dump
	// -------------------------------
	absTDPath, err := filepath.Abs(tdPath)
	if err != nil {
		absTDPath = fmt.Sprintf("path %s: %s", tdPath, err.Error())
	}
	if threadDump != nil {
		result := <-threadDump
		logger.Log(
			`THREAD DUMP DATA
%s
Is transmission completed: %t
Resp: %s

--------------------------------
`, absTDPath, result.Ok, result.Msg)
	}
}

func (m3 *M3App) uploadAppLogM3(cctx capture.CaptureContext, endpoint string, pid int, appName string, gcPath string) {
	var appLogM3Chan chan capture.Result

	useGlobalConfigAppLogs := false
	if len(config.GlobalConfig.AppLogs) > 0 {
		appLogs := config.AppLogs{}

		appLogsContainDollarSign := false
		for _, configAppLog := range config.GlobalConfig.AppLogs {
			if strings.Contains(string(configAppLog), "$") {
				appLogsContainDollarSign = true
				break
			}
		}

		if appLogsContainDollarSign {
			for _, configAppLog := range config.GlobalConfig.AppLogs {
				searchToken := "$" + appName

				beforeSearchToken, found := strings.CutSuffix(string(configAppLog), searchToken)
				if found {
					appLogs = append(appLogs, config.AppLog(beforeSearchToken))
				}
			}
		} else {
			appLogs = config.GlobalConfig.AppLogs
		}

		if len(appLogs) > 0 {
			paths := make(map[int]config.AppLogs)
			paths[pid] = appLogs

			appLogM3 := m3.appLogM3
			appLogM3.SetPaths(paths)

			useGlobalConfigAppLogs = true
			appLogM3Chan = capture.GoCapture(endpoint, capture.WrapRun(cctx, appLogM3))
		}
	}

	if !useGlobalConfigAppLogs {
		// Auto discover app logs
		discoveredLogFiles, err := capture.DiscoverOpenedLogFilesByProcess(pid)
		if err != nil {
			logger.Log("Error on auto discovering app logs -> %s", err.Error())
		}

		// To exclude GC log files from app logs discovery
		pattern := capture.GetGlobPatternFromGCPath(gcPath, pid)
		globFiles, globErr := doublestar.FilepathGlob(pattern, doublestar.WithFilesOnly(), doublestar.WithNoFollow())
		if globErr != nil {
			logger.Log("App logs Auto discovery: Error on creating Glob pattern %s", pattern)
		}

		appLogs := config.AppLogs{}
		for _, f := range discoveredLogFiles {
			isGCLog := false
			for _, fileName := range globFiles {
				// To exclude discovered gc log such f as /tmp/buggyapp-%p-%t.log
				// also exclude discovered gc log with rotation where such f as /tmp/buggyapp-%p-%t.log.0
				// Where the `pattern` = /tmp/buggyapp-*-*.log
				if strings.Contains(f, filepath.FromSlash(fileName)) {
					isGCLog = true
					logger.Log("App logs Auto discovery: Ignored %s because it is detected as a GC log", f)
					break
				}
			}

			if !isGCLog {
				appLogs = append(appLogs, config.AppLog(f))
			}
		}

		appLogM3 := m3.appLogM3

		paths := make(map[int]config.AppLogs)
		paths[pid] = appLogs

		appLogM3.SetPaths(paths)

		appLogM3Chan = capture.GoCapture(endpoint, capture.WrapRun(cctx, appLogM3))
	}

	logger.Log("Collection of app logs data started.")

	if appLogM3Chan != nil {
		result := <-appLogM3Chan
		logger.Log(
			`APPLOGS DATA
Ok (at least one transmitted): %t
Resps: %s

--------------------------------
`, result.Ok, result.Msg)
	}
}

func (m3 *M3App) uploadAccessLogM3(cctx capture.CaptureContext, endpoint string, pid int, appName string) {
	var accessLogM3Chan chan capture.Result
	if len(config.GlobalConfig.AccessLogs) == 0 {
		return
	}

	accessLogEntries := []capture.AccessLogEntry{}

	accessLogPath := ""
	accessLogFormat := ""
	accessLogSource := ""

	searchToken := "$" + appName

	// Find the corresponding access log path
	for _, configAccessLog := range config.GlobalConfig.AccessLogs {
		if !strings.Contains(string(configAccessLog), "$") {
			continue
		}

		beforeSearchToken, found := strings.CutSuffix(string(configAccessLog), searchToken)
		if found {
			accessLogPath = beforeSearchToken
		}
	}

	if accessLogPath == "" {
		logger.Log("Unable to find the access logs at the specified location")
		return
	}

	// Find the corresponding access log format
	for _, configAccessLogFmt := range config.GlobalConfig.AccessLogFormats {
		if !strings.Contains(string(configAccessLogFmt), "$") {
			continue
		}

		beforeSearchToken, found := strings.CutSuffix(string(configAccessLogFmt), searchToken)
		if found {
			accessLogFormat = beforeSearchToken
		}
	}

	if accessLogFormat == "" {
		logger.Log("WARNING: Access log format is not set for path:%s, app:%s, ignoring", accessLogPath, appName)
		return
	}

	// Find the corresponding access log source
	for _, configAccessLogSrc := range config.GlobalConfig.AccessLogSources {
		if !strings.Contains(string(configAccessLogSrc), "$") {
			continue
		}

		beforeSearchToken, found := strings.CutSuffix(string(configAccessLogSrc), searchToken)
		if found {
			accessLogSource = beforeSearchToken
		}
	}

	accessLogEntries = append(accessLogEntries, capture.AccessLogEntry{
		Path:   config.AccessLogPath(accessLogPath),
		Format: config.AccessLogFormat(accessLogFormat),
		Source: config.AccessLogSource(accessLogSource),
	})

	paths := make(map[int][]capture.AccessLogEntry)
	paths[pid] = accessLogEntries

	accessLogM3 := m3.accessLogM3
	accessLogM3.SetPaths(paths)

	// Run the capture asynchronously
	accessLogM3Chan = capture.GoCapture(endpoint, capture.WrapRun(cctx, accessLogM3))
	logger.Log("Collection of access logs data started.")

	// Wait for the result
	if accessLogM3Chan != nil {
		result := <-accessLogM3Chan
		logger.Log(
			`ACCESSLOGS DATA
Ok (at least one transmitted): %t
Resps: %s

--------------------------------
`, result.Ok, result.Msg)
	}
}

func uploadHealthCheck(cctx capture.CaptureContext, endpoint, appName string, healthCheckCfg config.HealthCheck) {
	capHealthCheck := &capture.HealthCheck{
		AppName: appName,
		Cfg:     healthCheckCfg,
	}
	chanHealthCheck := capture.GoCapture(endpoint, capture.WrapRun(cctx, capHealthCheck))

	if chanHealthCheck != nil {
		result := <-chanHealthCheck
		logger.Log(
			`HEALTH CHECK DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}
}

func (m3 *M3App) processM3FinResponse(captureDir string, resp []byte, pid2Name map[int]string) (err error) {
	if m3.database != nil {
		return m3.database.processFinResponse(resp, time.Now())
	}

	pids, tags, timestamps, err := ParseM3FinResponse(resp)
	if err != nil {
		logger.Log("WARNING: Get PID from ParseJsonResp failed, %s", err)
		return
	}

	allTags := withConfiguredTags(tags)

	// The incident capture writes into this cycle's directory.
	opts := ondemand.CaptureOptions{Dir: captureDir}

	// Collect async GC log paths for .NET PIDs so incident capture
	// uploads the accumulated log instead of spawning a fresh capture.
	if m3.AsyncDotNetGCCapture != nil {
		asyncPaths := make(map[int]string)
		for _, pid := range pids {
			if logPath, ok := m3.AsyncDotNetGCCapture.LogPath(pid); ok {
				asyncPaths[pid] = logPath
			}
		}
		if len(asyncPaths) > 0 {
			opts.DotnetAsyncGCPaths = asyncPaths
		}
	}

	_, err = ondemand.ProcessPids(pids, pid2Name, config.GlobalConfig.HeapDump, allTags, timestamps, opts)
	return
}

// withConfiguredTags joins the tags of an m3-fin reply to the configured ones.
func withConfiguredTags(tags []string) string {
	joined := strings.Join(tags, ",")

	configured := config.GlobalConfig.Tags
	if len(configured) == 0 {
		return strings.Trim(joined, ",")
	}

	return strings.Trim(strings.Trim(configured, ",")+","+joined, ",")
}

type M3FinResponse struct {
	Actions    []string
	Tags       []string
	Timestamp  string
	Timestamps []string
}

// readM3FinResponse decodes an m3-fin reply. Its Timestamps hold the legacy
// "timestamp" alone where the reply has no "timestamps".
func readM3FinResponse(resp []byte) (*M3FinResponse, error) {
	r := &M3FinResponse{}
	if err := json.Unmarshal(resp, r); err != nil {
		return nil, err
	}

	if len(r.Timestamps) == 0 && r.Timestamp != "" {
		r.Timestamps = []string{r.Timestamp}
	}

	return r, nil
}

func ParseM3FinResponse(resp []byte) (pids []int, tags []string, timestamps []string, err error) {
	// Init empty slice instead of []int(nil)
	pids = []int{}
	tags = []string{}
	timestamps = []string{}

	r, err := readM3FinResponse(resp)
	if err != nil {
		return
	}

	tags = r.Tags
	if len(r.Timestamps) > 0 {
		timestamps = r.Timestamps
	}

	for _, s := range r.Actions {
		if pid, ok := parsePIDCapture(s); ok {
			pids = append(pids, pid)
		}
	}
	return
}

// /
// / When YC Agent is deployed as a side car, then the hostname is podname
func getPodName() string {
	var podName = ""
	if config.GlobalConfig.Kubernetes {
		hostname, e := os.Hostname()
		if e != nil {
			logger.Log("Error while getting hostname -> %s", e.Error())
		}
		podName = hostname
		// logger.Log("Podname: %s", podName)
	}
	return podName
}

// // get the matching namespace based on the pod name passed
// // implemented for Trinet in Dec,2024
func getMatchingNamespace(podName string) string {
	config, err := rest.InClusterConfig()
	if err != nil {
		logger.Log("Error while configuring cluster -> %s", err.Error())
		return ""
	}

	// Create the clientset
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		logger.Log("Error while creating new config for cluster -> %s", err.Error())
		return ""
	}

	// get all the namespaces
	namespaces, err := clientset.CoreV1().Namespaces().List(context.TODO(), metav1.ListOptions{})
	if err != nil {
		logger.Log("Error listing namespaces -> %v", err)
	}

	// iterate through all the namespaces
	for _, ns := range namespaces.Items {
		// logger.Log("namespaces -> %s", ns)
		// pass the podname to get a proper match, if error nil means the passed podname
		// exists in the collection of pods for that namepace
		// then, return that namespace
		_, err := clientset.CoreV1().Pods(ns.Name).Get(context.TODO(), podName, metav1.GetOptions{})
		if err == nil {
			// fmt.Printf("Pod '%s' found in namespace: %s\n", podName, ns.Name)
			return ns.Name
		}
	}
	return ""
}

// uploadDotnetGCM3 uploads .NET async GC capture artifact (if available) for a PID.
// Relationship with DotnetGCAsync and RunSingle:
// - DotnetGCAsync session is started/maintained earlier in captureAndTransmit via Reconcile().
// - This method does NOT start a new collector; it only reads current session artifact and uploads it.
// - Uploaded destination is M3 receiver endpoint (dt=gc&pid=<pid>), once payload is ready.
// It also tracks first "ready" observation per PID to control startup warning noise,
// and returns resolved GC log path used for logging/app-log filtering.
func (m3 *M3App) uploadDotnetGCM3(cctx capture.CaptureContext, endpoint string, pid int) string {
	if m3.AsyncDotNetGCCapture == nil {
		return ""
	}

	gcPath, ok := m3.AsyncDotNetGCCapture.LogPath(pid)
	if !ok {
		return ""
	}

	logger.Log("uploading dotnet gc artifact for pid %d from %s", pid, gcPath)

	wasReady := m3.dotnetGCReadySeen[pid]
	result, uploaded := m3.AsyncDotNetGCCapture.UploadFromSession(cctx, endpoint, pid, !wasReady)
	if uploaded {
		m3.dotnetGCReadySeen[pid] = true
	}

	logger.Log(
		`.NET GC LOG DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)

	return gcPath
}

func (m3 *M3App) captureNodeM3(cctx capture.CaptureContext, endpoint string, pid int) string {
	nodeCtx := capture.ResolveNodeCapture(pid)

	// Each PID's Node.js files go in their own subdirectory of the cycle's.
	nodeCctx := cctx
	nodeCctx.Dir = filepath.Join(cctx.Dir, "yc-node-m3", strconv.Itoa(pid))
	if err := os.MkdirAll(nodeCctx.Dir, 0o755); err != nil {
		logger.Log("WARNING: failed creating node m3 dir %s: %s", nodeCctx.Dir, err)
		return ""
	}

	stdoutPath := ""
	if capture.NodeHasTraceGCFlag(pid) {
		// ResolveNodeGCStdoutPath (not the raw platform resolver) so a
		// configured -nodejsGCLogPath is honored here too - this path is used
		// below to tell uploadAppLogM3 which file to exclude from generic
		// app-log auto-discovery, not just by NodeGC.Run()'s own capture.
		if p, err := capture.ResolveNodeGCStdoutPath(pid); err == nil {
			stdoutPath = p
		}
	}

	pidParam := strconv.Itoa(pid)

	// GC log (continuous delta; no dumpGC fallback under M3).
	nodeGC := &capture.NodeGC{
		Pid:     pid,
		Ctx:     nodeCtx,
		Tracker: m3.nodeGCTracker,
		M3:      true,
	}
	nodeGC.SetEndpointParam("pid", pidParam)
	runNodeM3Capture(nodeCctx, endpoint, "GC LOG", nodeGC)

	// Process overview for M3 samples (dt=nodepo): yCrash EE runs
	// detectM3ProcessOverviewProblems (heap, activeResources stockpile, workers).
	nodePO := &capture.NodeProcessOverview{Pid: pid, Ctx: nodeCtx}
	nodePO.SetEndpointParam("pid", pidParam)
	runNodeM3Capture(nodeCctx, endpoint, "PROCESS OVERVIEW", nodePO)

	// Event loop lag and utilization travel in one file (dt=nodeell).
	// The 8s window fits between m3-fin cycles. On-demand capture leaves
	// WindowSeconds unset and keeps the normal 30s diagnostic window.
	// yCrash stores the two peaks and returns "Event loop blocked" and/or
	// "Event loop saturated" when a peak crosses its line.
	nodeELL := &capture.NodeEventLoopLag{
		Pid:           pid,
		Ctx:           nodeCtx,
		WindowSeconds: capture.NodeM3EventLoopWindowSeconds(),
	}
	nodeELL.SetEndpointParam("pid", pidParam)
	runNodeM3Capture(nodeCctx, endpoint, "EVENT LOOP LAG", nodeELL)

	// Heap summary (safe every cycle).
	nodeHS := &capture.NodeHeapSummary{Pid: pid, Ctx: nodeCtx}
	nodeHS.SetEndpointParam("pid", pidParam)
	runNodeM3Capture(nodeCctx, endpoint, "HDSUB", nodeHS)

	return stdoutPath
}

func runNodeM3Capture(cctx capture.CaptureContext, endpoint, label string, task capture.Task) {
	ch := capture.GoCapture(endpoint, capture.WrapRun(cctx, task))
	if ch == nil {
		return
	}
	result := <-ch
	logger.Log(
		`NODE %s DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, label, result.Ok, result.Msg)
}

func uploadDotnetThreadM3(cctx capture.CaptureContext, endpoint string, pid int) {
	dotnetTDCapture := &capture.DotnetThread{
		Pid: pid,
	}
	dotnetTDCapture.SetEndpointParam("pid", fmt.Sprintf("%d", pid))

	chanDotnetTDCapture := capture.GoCapture(endpoint, capture.WrapRun(cctx, dotnetTDCapture))

	result := <-chanDotnetTDCapture
	logger.Log(
		`.NET THREAD DUMP DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
}

func uploadDotnetHeapM3(cctx capture.CaptureContext, endpoint string, pid int) {
	dotnetHeapCapture := &capture.DotnetHeap{
		Pid: pid,
	}
	dotnetHeapCapture.SetEndpointParam("pid", fmt.Sprintf("%d", pid))

	chanDotnetHeapCapture := capture.GoCapture(endpoint, capture.WrapRun(cctx, dotnetHeapCapture))

	result := <-chanDotnetHeapCapture
	logger.Log(
		`.NET HDSUB DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
}

// noMatchingProcessMessage explains an M3 cycle that found no process to
// monitor. The application may not have started yet, so M3 keeps checking.
func noMatchingProcessMessage(tokens, excludes config.ProcessTokens, every time.Duration) string {
	// %q keeps a token that contains spaces readable, e.g. ["my app.jar" "java"].
	msg := fmt.Sprintf("No running process matches processTokens %q", tokens)
	if len(excludes) > 0 {
		msg += fmt.Sprintf(" (excluding excludeTokens %q)", excludes)
	}
	return msg + fmt.Sprintf(". Checking again in %s.", every)
}
