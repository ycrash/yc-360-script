package ondemand

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"yc-agent/internal/agent/common"
	"yc-agent/internal/capture"
	"yc-agent/internal/capture/executils"
	"yc-agent/internal/capture/java"
	"yc-agent/internal/capture/mysql"
	"yc-agent/internal/capture/postgres"
	runtimedetect "yc-agent/internal/capture/runtime"
	"yc-agent/internal/config"
	"yc-agent/internal/logger"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/gentlemanautomaton/cmdline"
	"github.com/pterm/pterm"
	ps "github.com/shirou/gopsutil/v3/process"
)

// Wg counts captures in flight, upload and cleanup included.
var Wg sync.WaitGroup

// stopping ends on Stop: a database window in flight closes early (status=cancelled)
// and is still uploaded; no capture starts after it.
var stopping, stop = context.WithCancel(context.Background())

// startMu orders Stop against a capture's start, so none escapes Wg.
var startMu sync.Mutex

// Stop asks the captures in flight to end early, and keeps any more from starting.
func Stop() {
	startMu.Lock()
	defer startMu.Unlock()

	stop()
}

// start counts a capture in Wg, unless the run is stopping.
func start() bool {
	startMu.Lock()
	defer startMu.Unlock()

	if stopping.Err() != nil {
		return false
	}

	Wg.Add(1)

	return true
}

// CaptureOptions carries optional context from callers (e.g. M3) that have
// additional information to pass into FullCapture.
type CaptureOptions struct {
	DotnetAsyncGCPaths map[int]string // pid → absolute path to accumulated async GC log
	// Dir is the absolute path of the directory the capture writes into. Empty
	// means a yc-<timestamp> directory FullCapture creates, or under -m3 a
	// yc-api-<timestamp> one.
	Dir string

	// CreateDir has FullCapture create Dir and, with -d, remove it once the
	// capture has ended.
	CreateDir bool

	// SkipPostgres and SkipMySQL suppress the database capture for this call.
	SkipPostgres bool
	SkipMySQL    bool

	// PostgresLastKnown and MySQLLastKnown are what the M3 cycles that start the capture
	// last read of the database, used where the capture cannot read it itself.
	PostgresLastKnown postgres.LastKnown
	MySQLLastKnown    mysql.LastKnown

	// Incident is when the server dated the incident a capture-db asked about, which
	// the database capture's log history ends 15 minutes after; zero writes none.
	Incident time.Time
}

// withSkipDatabase merges both flags into opts rather than replacing it, so M3's
// DotnetAsyncGCPaths survives.
func withSkipDatabase(opts []CaptureOptions) []CaptureOptions {
	merged := CaptureOptions{}
	if len(opts) > 0 {
		merged = opts[0]
	}
	merged.SkipPostgres = true
	merged.SkipMySQL = true

	return []CaptureOptions{merged}
}

func ProcessPids(pids []int, pid2Name map[int]string, hd bool, tags string, timestamps []string, opts ...CaptureOptions) (rUrls []string, err error) {
	if len(pids) == 0 {
		logger.Log("Empty pids, no action needed.")
		return
	}

	pids = removeDuplicate(pids)

	// API and M3 mode keep running, so a PID that doesn't match -appRuntime
	// is skipped rather than stopping the script. The reasons are returned so
	// the API caller gets an error response instead of an empty success.
	var skipped []error
	defer func() {
		if err == nil && len(skipped) > 0 {
			err = errors.Join(skipped...)
		}
	}()

	for i, pid := range pids {
		if mismatch := config.CheckAppRuntimeMatches(pid); mismatch != nil {
			logger.Error().Msgf("Skipping PID %d: %s", pid, mismatch)
			skipped = append(skipped, mismatch)
			continue
		}

		name := config.GlobalConfig.AppName
		if len(pid2Name) > 0 {
			if n, ok := pid2Name[pid]; ok {
				name = n
			}
		}

		if len(config.GlobalConfig.CaptureCmd) > 0 {
			// It runs in the directory the caller gives, an M3 cycle's, else in the agent's.
			var dir string
			if len(opts) > 0 {
				dir = opts[0].Dir
			}

			_, err := executils.RunCaptureCmd(pid, config.GlobalConfig.CaptureCmd, dir)
			if err != nil {
				logger.Log("WARNING: runCaptureCmd failed %s", err)
				continue
			}
		} else {
			var timestamp string
			// In case pids has more elements than timetamps,
			// the extra elements will use "" timestamp
			// which will be defaulted to now in fullProcess().
			if i > len(timestamps)-1 {
				timestamp = ""
			} else {
				timestamp = timestamps[i]
			}

			// One database capture per run, on the first pid only.
			captureOpts := opts
			if i > 0 {
				captureOpts = withSkipDatabase(opts)
			}

			reportURL := FullCapture(pid, name, hd, tags, timestamp, captureOpts...)
			if len(reportURL) > 0 {
				rUrls = append(rUrls, reportURL)
			}
		}
	}

	return
}

// ProcessDatabase runs the configured database's capture, PID 0 as a one-shot run takes,
// with incident as its ts= and the time its log history is read back from.
func ProcessDatabase(incident time.Time, hd bool, tags string, opts ...CaptureOptions) (rUrl string) {
	if !config.GlobalConfig.DBTargetConfigured() {
		logger.Log("No db: block is configured, no action needed.")

		return
	}

	opt := CaptureOptions{}
	if len(opts) > 0 {
		opt = opts[0]
	}

	opt.Incident = incident

	return FullCapture(0, config.GlobalConfig.AppName, hd, tags, common.FormatAgentTimestamp(incident), opt)
}

func FullCapture(pid int, appName string, hd bool, tags string, tsParam string, opts ...CaptureOptions) (rUrl string) {
	if !start() {
		logger.Log("Stopping: the capture for pid %d is not started.", pid)

		return
	}
	defer Wg.Done()

	var opt CaptureOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	var err error
	defer func() {
		if err != nil {
			logger.Error().Err(err).Msg("unexpected error")
		}
	}()

	// -------------------------------------------------------------------
	// A. Init
	// -------------------------------------------------------------------
	var endpoint string
	var parameters string
	var cctx capture.CaptureContext

	{
		var timestamp string

		// A.1 Define yc-server endpoint and parameters
		{
			now, timezone := common.GetAgentCurrentTime()
			timestamp = now.Format(common.TimestampLayout)

			if tsParam == "" {
				tsParam = timestamp
			}
			// parameters = fmt.Sprintf("de=%s&ts=%s", getOutboundIP().String(), tsParam)
			timezoneBase64 := base64.StdEncoding.EncodeToString([]byte(timezone))
			parameters = fmt.Sprintf("de=%s&ts=%s&timezoneId=%s", getOutboundIP().String(), tsParam, timezoneBase64)

			// Every request of a database capture names its target, as its files do.
			if id := config.GlobalConfig.DBTargetID(); id != "" {
				parameters += "&target_id=" + url.QueryEscape(id)
			}

			endpoint = fmt.Sprintf("%s/ycrash-receiver?%s", config.GlobalConfig.Server, parameters)
		}

		// A.2 Setup capture directory: yc-$timestamp, or the caller's. Only a directory
		// created here is removed, and only the capture's own yc-$timestamp is packed.
		// Relative paths a user names resolve against the agent's working directory,
		// which the capture never changes.
		// TODO: This has a similar functionality with m3. It might be good to extract this to a common reusable function.
		{
			captureDir := "yc-" + timestamp
			if len(config.GlobalConfig.StoragePath) > 0 {
				captureDir = filepath.Join(config.GlobalConfig.StoragePath, captureDir)
			}

			var createDir, packDir bool

			switch {
			case opt.Dir != "":
				cctx.Dir = opt.Dir
				createDir = opt.CreateDir
			case !config.GlobalConfig.M3:
				cctx.Dir, err = filepath.Abs(captureDir)
				createDir = true
				packDir = config.GlobalConfig.OnlyCapture
			default:
				// Under -m3 without a Dir, an /action capture running next to M3's
				// cycles: a directory of its own, which no cycle writes into or removes.
				cctx.Dir, err = filepath.Abs(filepath.Join(config.GlobalConfig.StoragePath, "yc-api-"+timestamp))
				createDir = true
			}

			if err != nil {
				return
			}

			if createDir {
				err = os.Mkdir(cctx.Dir, 0777)
				if err != nil {
					return
				}
				// Cleanup capture dir
				if config.GlobalConfig.DeferDelete {
					defer func() {
						err := RemoveDirWithRetry(cctx.Dir)
						if err != nil {
							logger.Log("WARNING: Can not remove the current directory: %s", err)
							return
						}
					}()
				}
			}

			// Registered after the removal, so the directory is packed before it is removed.
			if packDir {
				defer func() {
					name, err := CompressFolder(captureDir)
					if err != nil {
						logger.Log("WARNING: Can not compress the folder into a zst file: %s", err)
						return
					}
					logger.StdLog("All dumps can be found in %s", name)
					if logger.Log2File {
						logger.Log("All dumps can be found in %s", name)
					}
				}()
			}
		}
	}

	// A.3 Agent log file
	var agentLogFile *os.File
	if !config.GlobalConfig.M3 {
		// Renaming the log file name to yc360Logs from agentlog
		agentLogFile, err = logger.StartWritingToFile(filepath.Join(cctx.Dir, "yc360Logs.out"))
		if err != nil {
			logger.Info().Err(err).Msg("Failed to start writing to file")
		}

		logger.Log("yc-360 script version: %s", executils.SCRIPT_VERSION)
		logger.Log("%s", config.EffectiveConfigMessage())

		defer func() {
			if agentLogFile == nil {
				return
			}
			err := logger.StopWritingToFile()
			if err != nil {
				logger.Info().Err(err).Msg("Failed to stop writing to file")
			}
		}()
	}

	// A.4 MetaInfo
	{
		msg, ok, err := writeMetaInfo(cctx.Dir, pid, appName, endpoint, tags)
		logger.Log(
			`META INFO DATA
Is transmission completed: %t
Resp: %s
Ignored errors: %v

--------------------------------
`, ok, msg, err)
	}

	if pid > 0 && !capture.IsProcessExists(pid) {
		defer func() {
			logger.Log("WARNING: Process %d doesn't exist.", pid)
			logger.Log("WARNING: You have entered non-existent processId. Please enter valid process id")
		}()
	}

	// -------------------------------------------------------------------
	// B. Capture and Transmit
	// -------------------------------------------------------------------

	startTime := time.Now()
	gcPath := config.GlobalConfig.GCPath
	tdPath := config.GlobalConfig.ThreadDumpPath
	hdPath := config.GlobalConfig.HeapDumpPath

	// A database-only run reaches FullCapture with no target process; pid-dependent work below is gated on this.
	pidPassed := pid > 0

	if pidPassed {
		// Ungated, this would run the customer's gc/td/hdCaptureCmd against pid 0.
		UpdatePaths(pid, cctx.Dir, &gcPath, &tdPath, &hdPath)
	}

	var dockerID string
	if pidPassed {
		// find gc log path in from command line arguments of ps result
		if len(gcPath) == 0 {
			output, err := GetGCLogFile(pid)
			if err == nil && len(output) > 0 {
				gcPath = output
			}
		}

		dockerID, _ = capture.GetDockerID(pid)
	}

	// B.1 Log capture configs
	{
		logger.Log("PID is %d", pid)
		logger.Log("YC_SERVER is %s", config.GlobalConfig.Server)
		// the following line has been commented as customer reported a security issue
		// on 06-03-2026
		// logger.Log("API_KEY is %s", config.GlobalConfig.ApiKey)
		logger.Log("APP_NAME is %s", appName)
		if len(dockerID) > 0 {
			logger.Log("DOCKER_ID is %s", dockerID)
		}

		// Display the PIDs which have been input to the script
		logger.Log("PROBLEMATIC_PID is: %d", pid)

		// Display the being used in this script
		logger.Log("SCRIPT_SPAN = %d", executils.SCRIPT_SPAN)
		logger.Log("JAVACORE_INTERVAL = %d", executils.JAVACORE_INTERVAL)
		logger.Log("TOP_INTERVAL = %d", executils.TOP_INTERVAL)
		logger.Log("TOP_DASH_H_INTERVAL = %d", executils.TOP_DASH_H_INTERVAL)
		logger.Log("VMSTAT_INTERVAL = %d", executils.VMSTAT_INTERVAL)
	}

	{
		////// capture boomi details
		boomi := config.GlobalConfig.Boomi
		if boomi {
			now, _ := common.GetAgentCurrentTime()
			timestamp := now.Format(common.TimestampLayout)
			logger.Log("CAPTURING BOOMI DETAILS..%s->", config.GlobalConfig.BoomiUrl)
			capture.CaptureBoomiDetails(cctx, endpoint, timestamp, pid)
		}
	}

	// Runtime-specific captures
	var gc chan capture.Result
	var threadDump chan capture.Result
	var hdsubLog chan capture.Result
	var jfr chan capture.Result
	var nodeCPUProfile chan capture.Result
	// nodeExtraCaptures collects the Node.js artifacts that don't map onto the
	// shared gc/threadDump/hdsub/cpuprofile channels.
	type nodeNamedCapture struct {
		label string
		ch    chan capture.Result
	}
	var nodeExtraCaptures []nodeNamedCapture

	appRuntime := config.GetAppRuntime(pid)

	// GetAppRuntime(0) defaults to "java"; without this guard a database-only run would spawn Java captures.
	// appRuntime is declared above pidPassed since the heap-dump block below also reads it.
	if pidPassed {
		switch appRuntime {
		case "dotnet":
			// ------------------------------------------------------------------------------
			//   				.NET runtime captures
			// ------------------------------------------------------------------------------
			logger.Log("Executing .NET runtime captures for PID %d...", pid)

			// Capture .NET GC events: reuse async log if available, otherwise fresh capture.
			dotnetGC := &capture.DotnetGC{
				Pid:      pid,
				Duration: 30,
			}
			if len(opts) > 0 && opts[0].DotnetAsyncGCPaths != nil {
				if asyncPath, ok := opts[0].DotnetAsyncGCPaths[pid]; ok {
					dotnetGC.AsyncLogPath = asyncPath
				}
			}
			gc = goCapture(endpoint, capture.WrapRun(cctx, dotnetGC))

			// Capture .NET heap statistics
			hdsubLog = goCapture(endpoint, capture.WrapRun(cctx, &capture.DotnetHeap{
				Pid: pid,
			}))

			// Capture .NET thread dump
			threadDump = goCapture(endpoint, capture.WrapRun(cctx, &capture.DotnetThread{
				Pid: pid,
			}))
		case "nodejs":
			// ------------------------------------------------------------------------------
			//   				Node.js runtime captures
			// ------------------------------------------------------------------------------
			logger.Log("Executing Node.js runtime captures for PID %d...", pid)

			nodeSession := capture.ResolveNodeCapture(pid)

			if capture.NodeHasTraceGCFlag(pid) {
				if stdoutPath, err := capture.ResolveNodeGCStdoutPath(pid); err == nil && stdoutPath != "" {
					gcPath = stdoutPath
				}
			}

			// GC log (continuous split, or on-demand dumpGC fallback).
			gc = goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeGC{
				Pid:     pid,
				Session: nodeSession,
			}))

			// Process overview.
			nodeExtraCaptures = append(nodeExtraCaptures, nodeNamedCapture{"PROCESS OVERVIEW", goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeProcessOverview{
				Pid:     pid,
				Session: nodeSession,
			}))})

			// Heap summary (heap substitute).
			hdsubLog = goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeHeapSummary{
				Pid:     pid,
				Session: nodeSession,
			}))

			// CPU profile (hook-only). On by default. -nodejsCPUProfile=false or
			// -minimalTouch skips it.
			if config.NodeCPUProfileEnabled() {
				nodeCPUProfile = goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeCPUProfile{
					Pid:     pid,
					Session: nodeSession,
				}))
			} else if config.GlobalConfig.MinimalTouch {
				logger.Log("CPU Profile skipped for PID %d: -minimalTouch is set", pid)
			} else {
				logger.Log("CPU Profile skipped for PID %d: -nodejsCPUProfile=false", pid)
			}

			// Per-worker CPU profiles: opt-in only (-nodejsWorkerCPUProfile). Off by
			// default in all modes (on-demand, onlyCapture, and M3 incident FullCapture)
			// because concurrent V8 sampling across many worker isolates is a major
			// CPU-spike source. When enabled, caps via -nodejsWorkerProfileCount.
			// -minimalTouch skips them even when the flag is set.
			if config.NodeWorkerCPUProfileEnabled() {
				nodeExtraCaptures = append(nodeExtraCaptures, nodeNamedCapture{"WORKER CPU PROFILES", goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeWorkerCPUProfiles{
					Pid:     pid,
					Session: nodeSession,
				}))})
			} else if config.GlobalConfig.MinimalTouch {
				logger.Log("Worker CPU Profiles skipped for PID %d: -minimalTouch is set", pid)
			} else {
				logger.Log("Worker CPU Profiles skipped for PID %d: -nodejsWorkerCPUProfile argument is not passed to the command", pid)
			}

			// Memory Profile (which functions allocated the memory that is still
			// alive). On by default. -nodejsMemoryProfile=false or -minimalTouch
			// skips it, because V8 runs one full garbage collection on the
			// application's main thread when the sampling window ends, and that
			// pause grows with the live heap. See capture.NodeHeapProfile.
			if config.NodeMemoryProfileEnabled() {
				nodeExtraCaptures = append(nodeExtraCaptures, nodeNamedCapture{"MEMORY PROFILE", goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeHeapProfile{
					Pid:     pid,
					Session: nodeSession,
				}))})
			} else if config.GlobalConfig.MinimalTouch {
				logger.Log("Memory Profile skipped for PID %d: -minimalTouch is set", pid)
			} else {
				logger.Log("Memory Profile skipped for PID %d: -nodejsMemoryProfile=false", pid)
			}

			// Diagnostic Report page artifacts (hook-only).
			nodeExtraCaptures = append(nodeExtraCaptures,
				nodeNamedCapture{"EVENT LOOP LAG", goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeEventLoopLag{Pid: pid, Session: nodeSession}))},
				nodeNamedCapture{"UNHANDLED REJECTIONS", goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeUnhandledRejections{Pid: pid, Session: nodeSession}))},
				nodeNamedCapture{"MODULE INVENTORY", goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeModuleInventory{Pid: pid, Session: nodeSession}))},
				nodeNamedCapture{"HANDLE GROWTH", goCapture(endpoint, capture.WrapRun(cctx, &capture.NodeHandleGrowth{Pid: pid, Session: nodeSession}))},
				nodeNamedCapture{"PENDING PROMISES", goCapture(endpoint, capture.WrapRun(cctx, &capture.NodePendingPromises{Pid: pid, Session: nodeSession}))},
			)
		default:
			// ------------------------------------------------------------------------------
			//   				Java runtime captures (default)
			// ------------------------------------------------------------------------------

			// One clear warning up front if the JVM disabled attach, since every
			// attach-based capture below will then fail.
			warnIfAttachDisabled(pid, attachCaptureOptions{
				tdPath:       tdPath,
				hdPath:       hdPath,
				heapDump:     hd,
				jfr:          config.GlobalConfig.JFREnabled,
				minimalTouch: config.GlobalConfig.MinimalTouch,
			})

			// Capture a JFR (Java Flight Recorder) recording. It's started now with
			// duration=jfrCaptureDuration, so the JVM stops it and writes it out on
			// its own; its result is read last so the recording window overlaps the
			// rest of the capture instead of adding to it.
			if config.GlobalConfig.JFREnabled {
				jfr = goCapture(endpoint, capture.WrapRun(cctx, &capture.JFR{
					Pid:                  pid,
					JavaHome:             config.GlobalConfig.JavaHomePath,
					Duration:             config.GlobalConfig.JFRCaptureDuration.Duration(),
					Settings:             config.GlobalConfig.JFRSettings,
					ExcludeSensitiveData: config.GlobalConfig.ExcludeSensitiveData,
				}))
			}

			// Capture gc
			gc = goCapture(endpoint, capture.WrapRun(cctx, &capture.GC{
				Pid:      pid,
				JavaHome: config.GlobalConfig.JavaHomePath,
				DockerID: dockerID,
				GCPath:   gcPath,
			}))

			// Capture thread dumps
			capThreadDump := &capture.ThreadDump{
				Pid:               pid,
				TdPath:            tdPath,
				JavaHome:          config.GlobalConfig.JavaHomePath,
				TdCaptureDuration: config.GlobalConfig.TDCaptureDuration.Duration(),
			}
			threadDump = goCapture(endpoint, capture.WrapRun(cctx, capThreadDump))

			// Capture hdsub log
			hdsubLog = goCapture(endpoint, capture.WrapRun(cctx, &capture.HDSub{
				Pid:      pid,
				JavaHome: config.GlobalConfig.JavaHomePath,
			}))
		}
	}
	var capNetStat *capture.NetStat
	var netStat chan capture.Result
	var capTop *capture.Top
	var top chan capture.Result
	var capVMStat *capture.VMStat
	var vmstat chan capture.Result
	var dmesg chan capture.Result
	var capPS *capture.PS
	var ps chan capture.Result
	var disk chan capture.Result
	if pidPassed {
		// ------------------------------------------------------------------------------
		//                   Capture netstat x2
		// ------------------------------------------------------------------------------
		//  Collect the first netstat: date at the top, data, and then a blank line
		capNetStat = &capture.NetStat{}
		netStat = goCapture(endpoint, capture.WrapRun(cctx, capNetStat))

		// ------------------------------------------------------------------------------
		//                   Capture top
		// ------------------------------------------------------------------------------
		//  It runs in the background so that other tasks can be completed while this runs.
		logger.Log("Starting collection of top data...")
		capTop = &capture.Top{}
		top = goCapture(endpoint, capture.WrapRun(cctx, capTop))
		logger.Log("Collection of top data started.")

		// ------------------------------------------------------------------------------
		//                   Capture vmstat
		// ------------------------------------------------------------------------------
		//  It runs in the background so that other tasks can be completed while this runs.
		logger.Log("Starting collection of vmstat data...")
		capVMStat = &capture.VMStat{}
		vmstat = goCapture(endpoint, capture.WrapRun(cctx, capVMStat))
		logger.Log("Collection of vmstat data started.")

		logger.Log("Collecting ps snapshot...")
		capPS = capture.NewPS()
		ps = goCapture(endpoint, capture.WrapRun(cctx, capPS))
		logger.Log("Collected ps snapshot.")

		// ------------------------------------------------------------------------------
		//  				Capture dmesg
		// ------------------------------------------------------------------------------
		logger.Log("Collecting other data.  This may take a few moments...")
		dmesg = goCapture(endpoint, capture.WrapRun(cctx, &capture.DMesg{}), capVMStat)
		// ------------------------------------------------------------------------------
		//  				Capture Disk Usage
		// ------------------------------------------------------------------------------
		disk = goCapture(endpoint, capture.WrapRun(cctx, &capture.Disk{}))

		logger.Log("Collected other data.")
	}

	// ------------------------------------------------------------------------------
	//   				Capture ping
	// ------------------------------------------------------------------------------
	ping := goCapture(endpoint, capture.WrapRun(cctx, &capture.Ping{Host: config.GlobalConfig.PingHost}))

	// ------------------------------------------------------------------------------
	//   				Capture kernel params
	// ------------------------------------------------------------------------------
	// sysctl -a describes whichever machine ran the agent, so it is gated like the
	// other host collectors. A database-only run has no pid and the database
	// capture runs kernel itself, once it has established this is the host.
	var kernel chan capture.Result
	if pidPassed {
		kernel = goCapture(endpoint, capture.WrapRun(cctx, &capture.Kernel{}))
	}

	// ------------------------------------------------------------------------------
	//   				Capture PostgreSQL
	// ------------------------------------------------------------------------------
	// No pid relationship, like ping; a db: target with engine: postgres is the switch.
	// Holds its window open for captureDuration, which is why a database-only run takes minutes.
	var pgCapture chan capture.Result
	if pg := config.GlobalConfig.Postgres; pg.IsConfigured() && !opt.SkipPostgres {
		pgCapture = goCapture(endpoint, capture.WrapRun(cctx, &capture.PostgresCapture{
			Target:    pg,
			RunCtx:    stopping,
			LastKnown: opt.PostgresLastKnown,
			Incident:  opt.Incident,
		}))
	}

	// ------------------------------------------------------------------------------
	//   				Capture MySQL
	// ------------------------------------------------------------------------------
	// The same switch for engine: mysql; a db: block names one engine.
	var myCapture chan capture.Result
	if my := config.GlobalConfig.MySQL; my.IsConfigured() && !opt.SkipMySQL {
		myCapture = goCapture(endpoint, capture.WrapRun(cctx, &capture.MySQLCapture{
			Target:    my,
			RunCtx:    stopping,
			LastKnown: opt.MySQLLastKnown,
			Incident:  opt.Incident,
		}))
	}

	useGlobalConfigAppLogs := false
	// ------------------------------------------------------------------------------
	//   				Capture legacy app log
	// ------------------------------------------------------------------------------
	var appLog chan capture.Result
	if len(config.GlobalConfig.AppLog) > 0 && config.GlobalConfig.AppLogLineCount != 0 {
		configAppLogs := config.AppLogs{config.AppLog(config.GlobalConfig.AppLog)}
		appLog = goCapture(endpoint, capture.WrapRun(cctx, &capture.AppLog{Paths: configAppLogs, LineLimit: config.GlobalConfig.AppLogLineCount}))
		useGlobalConfigAppLogs = true
	}

	// ------------------------------------------------------------------------------
	//   				Capture app logs
	// ------------------------------------------------------------------------------
	var appLogs chan capture.Result
	if len(config.GlobalConfig.AppLogs) > 0 && config.GlobalConfig.AppLogLineCount != 0 {
		appLogsContainDollarSign := false
		for _, configAppLog := range config.GlobalConfig.AppLogs {
			if strings.Contains(string(configAppLog), "$") {
				appLogsContainDollarSign = true
				break
			}
		}

		if appLogsContainDollarSign {
			// If appName is empty, we cannot match $<appName> patterns
			if appName == "" {
				logger.Warn().Msgf(`appLogs contain '$<appName>' pattern but appName is not configured. To resolve this, either:
1. Add -a <appName> argument matching the name in your appLog path
2. Remove '$<appName>' from the appLog file path
Falling back to capture all configured appLogs without appName filtering.`)

				// Capture all appLogs by stripping the $<appName> suffix
				allAppLogs := config.AppLogs{}
				for _, configAppLog := range config.GlobalConfig.AppLogs {
					logPath := string(configAppLog)
					// Remove any $<appName> suffix pattern
					if idx := strings.LastIndex(logPath, "$"); idx != -1 {
						logPath = logPath[:idx]
					}
					allAppLogs = append(allAppLogs, config.AppLog(logPath))
				}

				appLogs = goCapture(endpoint, capture.WrapRun(cctx, &capture.AppLog{Paths: allAppLogs, LineLimit: config.GlobalConfig.AppLogLineCount}))
				useGlobalConfigAppLogs = true
			} else {
				// If any of the appLogs contain '$', choose only the matched appName
				appLogsMatchingAppName := config.AppLogs{}

				for _, configAppLog := range config.GlobalConfig.AppLogs {
					searchToken := "$" + appName

					beforeSearchToken, found := strings.CutSuffix(string(configAppLog), searchToken)
					if found {
						appLogsMatchingAppName = append(appLogsMatchingAppName, config.AppLog(beforeSearchToken))
					}
				}

				if len(appLogsMatchingAppName) > 0 {
					appLogs = goCapture(endpoint, capture.WrapRun(cctx, &capture.AppLog{Paths: appLogsMatchingAppName, LineLimit: config.GlobalConfig.AppLogLineCount}))
					useGlobalConfigAppLogs = true
				}
			}
		} else {
			appLogs = goCapture(endpoint, capture.WrapRun(cctx, &capture.AppLog{Paths: config.GlobalConfig.AppLogs, LineLimit: config.GlobalConfig.AppLogLineCount}))
			useGlobalConfigAppLogs = true
		}
	}

	// Auto-discovery probes the pid's open files; skip when there is no pid.
	if pidPassed && !useGlobalConfigAppLogs {
		// Auto discover app logs
		discoveredLogFiles, err := capture.DiscoverOpenedLogFilesByProcess(pid)
		if err != nil {
			logger.Log("Error on auto discovering app logs: %s", err.Error())
		}

		// To exclude GC log files from app logs discovery
		globFiles := []string{}

		// Need to check gcPath not empty. Otherwise, empty pattern will return an unexpected result: [".", "."]
		if gcPath != "" {
			pattern := capture.GetGlobPatternFromGCPath(gcPath, pid)

			var globErr error
			globFiles, globErr = doublestar.FilepathGlob(pattern, doublestar.WithFilesOnly(), doublestar.WithNoFollow())
			if globErr != nil {
				logger.Log("App logs Auto discovery: Error on creating Glob pattern %s", pattern)
			}
		}

		paths := config.AppLogs{}
		for _, f := range discoveredLogFiles {
			logger.Debug().Msgf("OnDemand FullCapture: discovered log file: %s", f)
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
				paths = append(paths, config.AppLog(f))
			}
		}

		appLogs = goCapture(endpoint, capture.WrapRun(cctx, &capture.AppLog{Paths: paths, LineLimit: config.GlobalConfig.AppLogLineCount}))
	}

	// ------------------------------------------------------------------------------
	//   				Capture Extended Data
	// ------------------------------------------------------------------------------
	var extendedData chan capture.Result
	if config.GlobalConfig.EdScript != "" && config.GlobalConfig.EdDataFolder != "" {
		extendedData = goCapture(endpoint, capture.WrapRun(cctx, &capture.ExtendedData{Script: config.GlobalConfig.EdScript, DataFolder: config.GlobalConfig.EdDataFolder}))
	}

	// stop started tasks
	if capTop != nil {
		capTop.Kill()
	}
	if capVMStat != nil {
		capVMStat.Kill()
	}

	// -------------------------------
	//     Transmit Top data
	// -------------------------------
	if top != nil {
		logger.Log("Reading result from top channel")
		result := <-top
		logger.Log(
			`TOP DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit DF data
	// -------------------------------
	if disk != nil {
		logger.Log("Reading result from disk channel")
		result := <-disk
		logger.Log(
			`DISK USAGE DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit netstat data
	// -------------------------------
	if netStat != nil {
		logger.Log("Reading result from netStat channel")
		result := <-netStat
		logger.Log(
			`NETSTAT DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit ps data
	// -------------------------------
	if ps != nil {
		logger.Log("Reading result from ps channel")
		result := <-ps
		logger.Log(
			`PROCESS STATUS DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit VMstat data
	// -------------------------------
	if vmstat != nil {
		logger.Log("Reading result from vmstat channel")
		result := <-vmstat
		logger.Log(
			`VMstat DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit DMesg data
	// -------------------------------
	if dmesg != nil {
		logger.Log("Reading result from dmesg channel")
		result := <-dmesg
		logger.Log(
			`DMesg DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit GC Log
	// -------------------------------
	if gc != nil {
		logger.Log("Reading result from gc channel")
		result := <-gc
		logger.Log(
			`GC LOG DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
		if !result.Ok {
			defer logger.Log("WARNING: no -gcPath is passed and failed to capture gc log")
		}
	}

	// -------------------------------
	//     Transmit ping dump
	// -------------------------------
	if ping != nil {
		logger.Log("Reading result from ping channel")
		result := <-ping
		logger.Log(
			`PING DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit app log
	// -------------------------------
	if appLog != nil {
		logger.Log("Reading result from appLog channel")
		result := <-appLog
		logger.Log(
			`APPLOG DATA
Is transmission completed: %t
Resp:
%s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit app logs
	// -------------------------------
	if appLogs != nil {
		logger.Log("Reading result from appLogs channel")
		result := <-appLogs
		logger.Log(
			`APPLOGS DATA
Ok (at least one transmitted): %t
Resps:
%s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit hdsub log
	// -------------------------------
	if hdsubLog != nil {
		logger.Log("Reading result from hdsubLog channel")
		result := <-hdsubLog
		logger.Log(
			`HDSUB DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit kernel param dump
	// -------------------------------
	if kernel != nil {
		logger.Log("Reading result from kernel channel")
		result := <-kernel
		logger.Log(
			`KERNEL PARAMS DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit PostgreSQL artifacts
	// -------------------------------
	// One record for the whole database capture; this is where the run blocks until the capture window completes.
	if pgCapture != nil {
		logger.Log("Reading result from postgres capture channel")
		result := <-pgCapture
		logger.Log(
			`POSTGRES CAPTURE
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit MySQL artifacts
	// -------------------------------
	if myCapture != nil {
		logger.Log("Reading result from mysql capture channel")
		result := <-myCapture
		logger.Log(
			`MYSQL CAPTURE
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit Thread dump
	// -------------------------------
	absTDPath, err := filepath.Abs(tdPath)
	if err != nil {
		absTDPath = fmt.Sprintf("path %s: %s", tdPath, err.Error())
	}
	if threadDump != nil {
		logger.Log("Reading result from threadDump channel")
		result := <-threadDump
		logger.Log(
			`THREAD DUMP DATA
%s
Is transmission completed: %t
Resp: %s

--------------------------------
`, absTDPath, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit Node.js CPU profile
	// -------------------------------
	if nodeCPUProfile != nil {
		logger.Log("Reading result from node CPU profile channel")
		result := <-nodeCPUProfile
		logger.Log(
			`NODE CPU PROFILE DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit Node.js process overview + Diagnostic Report artifacts
	// -------------------------------
	for _, nc := range nodeExtraCaptures {
		if nc.ch == nil {
			continue
		}
		logger.Log("Reading result from node %s channel", nc.label)
		result := <-nc.ch
		logger.Log(
			`NODE %s DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, nc.label, result.Ok, result.Msg)
	}

	// -------------------------------
	//     Transmit Heap dump result (Java only)
	// -------------------------------
	// pidPassed guard needed: this block is outside the runtime switch, so
	// GetAppRuntime's "java" default would write HEAP DUMP DATA for a database-only run.
	if pidPassed && appRuntime != "dotnet" && appRuntime != "nodejs" {
		ep := fmt.Sprintf("%s/yc-receiver-heap?%s", config.GlobalConfig.Server, parameters)
		effectiveHd := hd && !config.GlobalConfig.MinimalTouch
		if hd && config.GlobalConfig.MinimalTouch {
			logger.Log("MinimalTouch mode: skipping heap dump capture (overriding -hd flag)")
		}
		capHeapDump := capture.NewHeapDump(config.GlobalConfig.JavaHomePath, pid, hdPath, effectiveHd)
		capHeapDump.SetEndpoint(ep)
		hdResult, err := capHeapDump.Run(cctx)
		if err != nil {
			hdResult.Msg = fmt.Sprintf("capture heap dump failed: %s", err.Error())
		}
		logger.Log(
			`HEAP DUMP DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, hdResult.Ok, hdResult.Msg)
	}

	// -------------------------------
	//     Transmit Extended Data
	// -------------------------------
	if extendedData != nil {
		logger.Log("Reading result from extended data channel")
		result := <-extendedData
		logger.Log(
			`EXTENDED DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	// ------------------------------------------------------------------------------
	//  				Execute custom commands
	// ------------------------------------------------------------------------------
	logger.Log("Executing custom commands")
	for i, command := range config.GlobalConfig.Commands {
		customCmd := capture.Custom{
			Index:     i,
			UrlParams: string(command.UrlParams),
			Command:   cmdline.Split(string(command.Cmd)),
		}
		customCmd.SetEndpoint(endpoint)
		result, err := customCmd.Run(cctx)
		if err != nil {
			logger.Log("WARNING: Failed to execute custom command %d:%s, cause: %s", i, command.Cmd, err.Error())
			continue
		}
		logger.Log(
			`CUSTOM CMD %d: %s
Is transmission completed: %t
Resp: %s

--------------------------------
`, i, command.Cmd, result.Ok, result.Msg)
	}
	logger.Log("Executed custom commands")

	// -------------------------------
	//     Transmit JFR recording
	// -------------------------------
	if jfr != nil {
		// Read last to let the JFR window overlap the rest of the capture.
		logger.Log("Reading result from JFR channel")
		result := <-jfr
		logger.Log(
			`JFR RECORDING DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, result.Ok, result.Msg)
	}

	if config.GlobalConfig.OnlyCapture {
		return
	}

	// -------------------------------------------------------------------
	// C. Finishing
	// -------------------------------------------------------------------

	// C.1 /yc-fin
	{
		finEp := fmt.Sprintf("%s/yc-fin?%s", config.GlobalConfig.Server, parameters)
		resp, err := RequestFin(finEp)
		if err != nil {
			logger.Log("post yc-fin err %s", err.Error())
		}

		endTime := time.Now()
		var result string
		rUrl, result = printResult(true, endTime.Sub(startTime).String(), resp)

		// A big customer is relying on this stdout.
		// They probably uses it with their own script / automation.
		logger.StdLog(`
%s
`, resp)

		logger.Log(`
%s
`, resp)
		logger.Log(`
%s
`, pterm.RemoveColorFromString(result))
	}

	// C.2 Transmit agentlog
	if agentLogFile != nil {
		msg, ok := capture.PostData(endpoint, "agentlog", agentLogFile)
		err := logger.StopWritingToFile()
		if err != nil {
			logger.Info().Err(err).Msg("Failed to stop writing to file")
		}
		agentLogFile = nil
		logger.Log(
			`YC-360 SCRIPT LOG DATA
Is transmission completed: %t
Resp: %s

--------------------------------
`, ok, msg)
	}

	return
}

var getOutboundIP = capture.GetOutboundIP
var goCapture = capture.GoCapture

func GetGCLogFile(pid int) (result string, err error) {
	cmdLine, err := processCmdline(pid)
	if err != nil {
		logger.Log("GetGCLogFile: err in getting process cmdline: %s", err.Error())
		return
	}

	logFile := ExtractGCLogPathFromCmdline(string(cmdLine))

	result = strings.TrimSpace(logFile)
	if result != "" && !filepath.IsAbs(result) {
		if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
			p, err := ps.NewProcess(int32(pid))
			if err == nil {
				cwd, err := p.Cwd()
				if err == nil {
					result = filepath.Join(cwd, result)
				}
			}
		} else {
			logger.Warn().Str("gcpath", result).Msg("Please use absolute file path for '-Xloggc' and '-Xlog:gc'")
		}
	}

	return
}

// processCmdline returns the full command line of pid, which GetGCLogFile
// scans for the -Xloggc and -Xlog:gc flags.
func processCmdline(pid int) ([]byte, error) {
	if runtime.GOOS == "windows" {
		cmdLine, err := cmdlineFromGopsutil(pid)
		if err == nil {
			return cmdLine, nil
		}

		logger.Log("GetGCLogFile: gopsutil err in getting process cmdline: %s", err.Error())
		logger.Log("GetGCLogFile: falling back to the CIM query")

		return cmdlineFromCommand(pid)
	}

	cmdLine, err := cmdlineFromCommand(pid)
	if err == nil {
		return cmdLine, nil
	}

	logger.Log("GetGCLogFile: err in getting process cmdline: %s", err.Error())
	logger.Log("GetGCLogFile: falling back to gopsutil")

	return cmdlineFromGopsutil(pid)
}

// cmdlineFromCommand reads the command line by running executils.GC.
func cmdlineFromCommand(pid int) ([]byte, error) {
	var command executils.Command
	var err error

	if runtime.GOOS == "windows" {
		command, err = executils.GC.ExpandDynamicArgs(strconv.Itoa(pid))
	} else {
		command, err = executils.GC.AddDynamicArg(strconv.Itoa(pid))
	}
	if err != nil {
		return nil, err
	}

	cmdLine, err := executils.CommandCombinedOutput(command)
	if err != nil {
		return nil, fmt.Errorf("%w, output: %s", err, cmdLine)
	}

	return cmdLine, nil
}

// cmdlineFromGopsutil reads the command line straight from the OS, with no
// subprocess involved.
func cmdlineFromGopsutil(pid int) ([]byte, error) {
	p, err := ps.NewProcess(int32(pid))
	if err != nil {
		return nil, fmt.Errorf("gopsutil failed to find process %d: %w", pid, err)
	}

	cmdLine, err := p.Cmdline()
	if err != nil {
		return nil, fmt.Errorf("gopsutil failed to read cmdline of process %d: %w", pid, err)
	}
	if cmdLine == "" {
		return nil, fmt.Errorf("gopsutil returned an empty cmdline for process %d", pid)
	}

	return []byte(cmdLine), nil
}

const metaInfoTemplate = `hostName=%s
processId=%d
appName=%s
whoami=%s
timestamp=%s
timezone=%s
timezoneId=%s
cpuCount=%d
javaVersion=%s
osVersion=%s
tags=%s`

// System-generated tags written to meta-info.txt so the server can identify
// the captured application's runtime and, for Node.js, which capture mode
// produced the bundle - without needing to sniff the free-form javaVersion
// string. Kept lowercase/hyphenated to match the existing user-facing
// -tags convention (config.GlobalConfig.Tags).
const (
	tagDotNet     = ".net"
	tagNodeJS     = "nodejs"
	tagHookMode   = "hook-mode"
	tagSignalMode = "signal-mode"
)

// computeSystemTags derives the system-detected runtime/capture-mode tags
// for meta-info.txt from already-known values. It takes nodejsCaptureMode
// and the database target's engine as plain arguments (rather than reading
// config.GlobalConfig directly) so it stays a pure function that's trivial to
// unit test. databaseTag is "postgres", "mysql" or empty: configuration intent,
// not a detected runtime.
func computeSystemTags(appRuntime, nodejsCaptureMode, databaseTag string) string {
	var tags string

	switch appRuntime {
	case "dotnet":
		tags = tagDotNet
	case "nodejs":
		if capture.NormalizeNodeCaptureMode(nodejsCaptureMode) == capture.NodeCaptureModeSignal {
			tags = mergeTags(tagNodeJS, tagSignalMode)
		} else {
			tags = mergeTags(tagNodeJS, tagHookMode)
		}
	}

	// Intent only, not the mode: meta-info.txt is written before capture runs;
	// pg_metadata.txt and my_metadata.txt carry the mode.
	if databaseTag != "" {
		tags = mergeTags(tags, databaseTag)
	}

	return tags
}

// mergeTags appends additional (comma-delimited) tags to an existing
// comma-delimited tag list without dropping or overwriting either side -
// same trim+join approach already used for merging server-supplied tags in
// m3.go, kept local here since meta-info.txt's tags field has its own
// user-supplied-vs-system-computed merge point.
func mergeTags(existing, additional string) string {
	existing = strings.Trim(existing, ",")
	additional = strings.Trim(additional, ",")
	switch {
	case existing == "":
		return additional
	case additional == "":
		return existing
	default:
		return existing + "," + additional
	}
}

// writeMetaInfo writes meta-info.txt in dir and uploads it.
func writeMetaInfo(dir string, processId int, appName, endpoint, tags string) (msg string, ok bool, err error) {
	file, err := os.Create(filepath.Join(dir, "meta-info.txt"))
	if err != nil {
		return
	}
	defer file.Close()
	hostname, e := os.Hostname()
	if e != nil {
		err = fmt.Errorf("hostname err: %v", e)
	}

	// Get runtime version
	var jv string
	appRuntime := config.GetAppRuntime(processId)

	// GetAppRuntime(0) defaults to "java"; without this guard a database-only run
	// would exec java -version and record a spurious javaVersion error.
	if processId > 0 {
		switch appRuntime {
		case "dotnet":
			// Get .NET version using runtime detection
			runtimeInfo, runtimeErr := runtimedetect.DetectRuntime(processId)
			if runtimeErr == nil && runtimeInfo != nil && runtimeInfo.Version != "" {
				jv = ".NET " + runtimeInfo.Version
				logger.Log("Using .NET runtime: version %s", runtimeInfo.Version)
			} else {
				jv = ".NET (version unknown)"
				logger.Log("Using .NET runtime: version detection failed")
			}
		case "nodejs":
			// Get Node.js version by invoking the target's own node executable.
			jv = "Node.js (version unknown)"
			if p, perr := ps.NewProcess(int32(processId)); perr == nil {
				if exe, exeErr := p.Exe(); exeErr == nil && exe != "" {
					if out, nerr := executils.CommandCombinedOutput(executils.Command{exe, "--version"}); nerr == nil {
						v := strings.TrimSpace(strings.ReplaceAll(string(out), "\n", ""))
						if v != "" {
							jv = "Node.js " + v
						}
					}
				}
			}
			logger.Log("Using Node.js runtime: %s", jv)
		default:
			// Get Java version
			javaVersion, jvErr := executils.CommandCombinedOutput(executils.Command{path.Join(config.GlobalConfig.JavaHomePath, "/bin/java"), "-version"})
			if jvErr != nil {
				err = fmt.Errorf("javaVersion err: %v, previous err: %v", jvErr, err)
				logger.Log("Using Java runtime: version detection failed")
			} else {
				jv = strings.ReplaceAll(string(javaVersion), "\r\n", ", ")
				jv = strings.ReplaceAll(jv, "\n", ", ")
				logger.Log("Using Java runtime: version %s", jv)
			}
		}
	}

	var ov string
	var osVersion bytes.Buffer
	// Uses the timeout-bounded writer variant (CmdTimeout, default 60s):
	// on Windows this shells out to `systeminfo`, which is known to hang
	// or run very slowly on some machines, and would otherwise block the
	// whole capture indefinitely.
	e = executils.CommandCombinedOutputToWriter(&osVersion, executils.OSVersion)
	if e != nil {
		err = fmt.Errorf("osVersion err: %v, previous err: %v", e, err)
	} else {
		ov = strings.ReplaceAll(osVersion.String(), "\r\n", ", ")
		ov = strings.ReplaceAll(ov, "\n", ", ")
	}
	var un string
	current, e := user.Current()
	if e != nil {
		err = fmt.Errorf("username err: %v, previous err: %v", e, err)
	} else {
		un = current.Username
	}

	now, timezoneIANA := common.GetAgentCurrentTime()
	timestamp := now.Format(common.TimestampLayout)
	timezone, _ := now.Zone()
	cpuCount := runtime.NumCPU()
	allTags := mergeTags(tags, computeSystemTags(appRuntime, config.GlobalConfig.NodejsCaptureMode,
		config.GlobalConfig.DBEngine()))
	_, e = fmt.Fprintf(file, metaInfoTemplate, hostname, processId, appName, un, timestamp, timezone, timezoneIANA, cpuCount, jv, ov, allTags)
	if e != nil {
		err = fmt.Errorf("write result err: %v, previous err: %v", e, err)
		return
	}
	msg, ok = capture.PostData(endpoint, "meta", file)
	return
}

// RunGCCaptureCmd runs -gcCaptureCmd in dir and returns the path it printed, joined to dir
// when relative.
func RunGCCaptureCmd(pid int, dir string) (path []byte, err error) {
	return runPathCommand(pid, config.GlobalConfig.GCCaptureCmd, dir)
}

// RunTDCaptureCmd runs -tdCaptureCmd as RunGCCaptureCmd runs -gcCaptureCmd.
func RunTDCaptureCmd(pid int, dir string) (path []byte, err error) {
	return runPathCommand(pid, config.GlobalConfig.TDCaptureCmd, dir)
}

// RunHDCaptureCmd runs -hdCaptureCmd as RunGCCaptureCmd runs -gcCaptureCmd.
func RunHDCaptureCmd(pid int, dir string) (path []byte, err error) {
	return runPathCommand(pid, config.GlobalConfig.HDCaptureCmd, dir)
}

// runPathCommand runs cmd, a command that prints the path of a file it found or wrote,
// in dir. A relative path names a file in dir. A failed command's output is returned
// as it is, with the error.
func runPathCommand(pid int, cmd, dir string) (path []byte, err error) {
	if len(cmd) < 1 {
		return
	}
	path, err = executils.RunCaptureCmd(pid, cmd, dir)
	if err != nil {
		return
	}
	path = bytes.TrimSpace(path)
	// TODO: check on Windows: a path rooted without a drive (\dumps\gc.log) or with a drive
	// and no root (D:gc.log) is not IsAbs, so it is joined to dir; absJavaHome (internal/cli) keeps both.
	if len(path) > 0 && dir != "" && !filepath.IsAbs(string(path)) {
		path = []byte(filepath.Join(dir, string(path)))
	}
	return
}

// UpdatePaths fills each path still empty from its capture command, run in dir.
func UpdatePaths(pid int, dir string, gcPath, tdPath, hdPath *string) {
	var path []byte
	if len(*gcPath) == 0 {
		path, _ = RunGCCaptureCmd(pid, dir)
		if len(path) > 0 {
			*gcPath = string(path)
		}
	}
	if len(*tdPath) == 0 {
		// Thread dump: Attempt 4: tdCaptureCmd argument (real step is 2 ), adjusting tdPath argument
		path, _ = RunTDCaptureCmd(pid, dir)
		if len(path) > 0 {
			*tdPath = string(path)
		}
	}
	if len(*hdPath) == 0 {
		path, _ = RunHDCaptureCmd(pid, dir)
		if len(path) > 0 {
			*hdPath = string(path)
		}
	}
}

func RequestFin(endpoint string) (resp []byte, err error) {
	if config.GlobalConfig.OnlyCapture {
		err = errors.New("in only capture mode")
		return
	}
	httpClient, err := capture.NewServerClient(config.GlobalConfig.HttpClientTimeout.Duration())
	if err != nil {
		return
	}
	req, err := http.NewRequest("POST", endpoint, nil)
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "text")
	req.Header.Set("ApiKey", config.GlobalConfig.ApiKey)
	post, err := httpClient.Do(req)
	if err == nil {
		defer post.Body.Close()
		resp, err = io.ReadAll(post.Body)
		if err == nil {
			logger.Log(
				`yc-fin endpoint: %s
Resp: %s

--------------------------------
`, endpoint, resp)
		}
	}
	return
}

// RemoveDirWithRetry removes dir, backing off between attempts (1s, 2s, 4s,
// 8s, 8s - about 23s in total) before giving up.
//
// On Windows a directory can't be removed while another process holds it open.
func RemoveDirWithRetry(dir string) (err error) {
	const attempts = 6
	const maxDelay = 8 * time.Second
	delay := 1 * time.Second

	for i := 0; i < attempts; i++ {
		err = os.RemoveAll(dir)
		if err == nil {
			return nil
		}
		if i < attempts-1 {
			time.Sleep(delay)
			if delay < maxDelay {
				delay *= 2
			}
		}
	}

	// Say whether anything is still in there.
	if entries, readErr := os.ReadDir(dir); readErr == nil {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if len(names) == 0 {
			logger.Log("%s is empty; the directory itself is held open by another process", dir)
		} else {
			logger.Log("%s still contains %d entries: %s", dir, len(names), strings.Join(names, ", "))
		}
	}

	return err
}

func removeDuplicate[T comparable](sliceList []T) []T {
	allKeys := make(map[T]bool)
	list := []T{}
	for _, item := range sliceList {
		if _, value := allKeys[item]; !value {
			allKeys[item] = true
			list = append(list, item)
		}
	}
	return list
}

func ExtractGCLogPathFromCmdline(cmdline string) string {
	var logFile string
	cmdlineBytes := []byte(cmdline)

	if logFile == "" {
		// Garbage collection log: Attempt 1: -Xloggc:<file-path>
		re := regexp.MustCompile(`-Xloggc:(\S+)`)
		matches := re.FindSubmatch(cmdlineBytes)
		if len(matches) == 2 {
			logFile = string(matches[1])
		}
	}

	if logFile == "" {
		// Garbage collection log: Attempt 2: -Xlog:gc*:file=<file-path>
		// -Xlog[:option]
		//	option         :=  [<what>][:[<output>][:[<decorators>][:<output-options>]]]
		// https://openjdk.org/jeps/158
		re := regexp.MustCompile(`-Xlog:gc\S*:file=(\S+)`)
		matches := re.FindSubmatch(cmdlineBytes)
		if len(matches) == 2 {
			logFile = string(matches[1])

			if strings.Contains(logFile, ":") {
				logFile = java.GetFileFromJEP158(logFile)
			}
		}
	}

	if logFile == "" {
		// Garbage collection log: Attempt 3: -Xlog:gc:<file-path>
		re := regexp.MustCompile(`-Xlog:gc:(\S+)`)
		matches := re.FindSubmatch(cmdlineBytes)
		if len(matches) == 2 {
			logFile = string(matches[1])

			if strings.Contains(logFile, ":") {
				logFile = java.GetFileFromJEP158(logFile)
			}
		}
	}

	if logFile == "" {
		// Garbage collection log: Attempt 4: -Xverbosegclog:/tmp/buggy-app-gc-log.%pid.log,20,10
		re := regexp.MustCompile(`-Xverbosegclog:(\S+)`)
		matches := re.FindSubmatch(cmdlineBytes)
		if len(matches) == 2 {
			logFile = string(matches[1])

			if strings.Contains(logFile, ",") {
				splitByComma := strings.Split(logFile, ",")
				// Check if it's in the form of filename,x,y
				// Take only filename
				if len(splitByComma) == 3 {
					logFile = splitByComma[0]
				}
			}
		}
	}
	return logFile
}
