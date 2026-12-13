package agent

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"
	"yc-agent/internal/agent/api"
	"yc-agent/internal/agent/common"
	"yc-agent/internal/agent/m3"
	"yc-agent/internal/agent/ondemand"
	"yc-agent/internal/capture"
	"yc-agent/internal/capture/executils"
	"yc-agent/internal/config"
	"yc-agent/internal/logger"
)

var ErrNothingCanBeDone = errors.New("no capture mode selected: pass -p, -m3 or -port, or configure a db: block")
var ErrConflictingMode = errors.New("conflicting mode")
var ErrAppRuntimeMismatch = errors.New("-appRuntime doesn't match the target process")

var m3AppMu sync.Mutex
var runningM3App *m3.M3App

func Run() error {
	startupLogs()

	onDemandMode := len(config.GlobalConfig.Pid) > 0
	m3Mode := config.GlobalConfig.M3
	apiMode := config.GlobalConfig.Port > 0

	// A configured db: block is itself the target switch.
	dbTargetMode := config.GlobalConfig.DBTargetConfigured()
	appTokensMode := len(config.GlobalConfig.ProcessTokens) > 0

	if err := checkRunTargets(onDemandMode, m3Mode, apiMode, dbTargetMode, appTokensMode); err != nil {
		return err
	}

	onDemandRun := capturesOnDemand(onDemandMode, dbTargetMode, m3Mode)

	// An on-demand run logs it per capture.
	if !onDemandRun {
		logger.Log("%s", config.EffectiveConfigMessage())
	}

	// TODO: This is for backward compatibility: API mode can run along with on demand and M3.
	// Nobody of us knows whether there's any customer using this (on demand + API mode)
	// I think we should clean it up eventually.
	// On demand (short lived) run along with API mode feels strange.
	// To clean it up: API mode can run standalone or along with M3, but not with on demand.
	if apiMode {
		go runAPIMode()
	}

	if onDemandRun {
		if err := runOnDemandMode(); err != nil {
			return err
		}
	} else {
		if m3Mode {
			go runM3Mode()
		}

		if m3Mode || apiMode {
			// M3 and API mode keep running until the process is killed with a SIGTERM signal,
			// so they need to block here
			for {
				dailyAttendance()
			}
		}
	}

	return nil
}

// Shutdown stops the run and waits: a database window ends early and uploads what
// it has, as does a database M3 cycle in flight; other captures finish first.
func Shutdown() {
	ondemand.Stop()

	m3AppMu.Lock()
	app := runningM3App
	runningM3App = nil
	m3AppMu.Unlock()

	if app != nil {
		app.Shutdown()
	}

	ondemand.Wg.Wait()
	executils.RemoveFromTempPath()
}

func startupLogs() {
	logger.Log("yc-360 script starting...")

	msg, ok := common.StartupAttend()
	logger.Log(
		`startup attendance task
Is completed: %t
Resp: %s

--------------------------------
`, ok, msg)
}

func runAPIMode() {
	apiServer := api.NewServer(config.GlobalConfig.Address, config.GlobalConfig.Port)
	logger.Log("Running API mode on %s", net.JoinHostPort(config.GlobalConfig.Address, strconv.Itoa(config.GlobalConfig.Port)))

	err := apiServer.Serve()
	if err != nil {
		logger.Warn().Msg(err.Error())
	}
}

// m3ModeLine returns the line M3 mode starts with, where target is the configured
// database, or nil where there is none.
func m3ModeLine(target *config.DBTargetInfo, frequency time.Duration) string {
	if target == nil {
		return "Running M3 mode"
	}

	return fmt.Sprintf("Monitoring the %s database %q (%s) every %s.",
		target.Engine, target.ID, target.Address, config.ShortDuration(frequency))
}

// databaseCaptureLine returns the line a one-shot database capture starts with.
func databaseCaptureLine(target config.DBTargetInfo, onlyCapture bool) string {
	line := fmt.Sprintf("Capturing the %s database %q (%s) for %s.",
		target.Engine, target.ID, target.Address, config.ShortDuration(target.CaptureDuration))
	if onlyCapture {
		line += " Nothing is uploaded: the files are packed into a local .zst archive, named when the capture ends."
	}

	return line
}

func runM3Mode() {
	var target *config.DBTargetInfo
	if info, ok := config.GlobalConfig.DBTarget(); ok {
		target = &info
	}

	logger.Log("%s", m3ModeLine(target, config.GlobalConfig.M3Frequency.Duration()))

	m3App := m3.NewM3App()
	m3AppMu.Lock()
	runningM3App = m3App
	m3AppMu.Unlock()

	defer func() {
		m3AppMu.Lock()
		if runningM3App == m3App {
			runningM3App = nil
		}
		m3AppMu.Unlock()
	}()

	m3App.RunLoop()
}

// capturesOnDemand reports whether the run takes the on-demand path: a PID, or a database block without -m3.
func capturesOnDemand(onDemandMode, dbTargetMode, m3Mode bool) bool {
	return (onDemandMode || dbTargetMode) && !m3Mode
}

// checkRunTargets validates which capture targets a run may combine.
func checkRunTargets(onDemandMode, m3Mode, apiMode, dbTargetMode, appTokensMode bool) error {
	// Validation: abort if no mode is specified (M3, OnDemand, API, or a database target).
	if !onDemandMode && !apiMode && !m3Mode && !dbTargetMode {
		logger.Error().Msg(config.WithArgumentsHelpHint(`No target given, so there is nothing to capture. Pass -p <pid or process token> for on-demand mode, -m3 for M3 mode, or -port <n> for API mode, or configure a db: block for a database capture. If you did pass -p, check that every value containing spaces is quoted (for example -a "My App"): yc stops reading options at the second word of an unquoted value, so every option after it is ignored.`))

		return ErrNothingCanBeDone
	}

	// Validation: if ondemand and m3 are both enabled, abort here
	// Because it causes an issue with capture dir in ondemand.go
	if onDemandMode && m3Mode {
		logger.Error().Msg("OnDemand and M3 mode can not run together.")

		return ErrConflictingMode
	}

	// Validation: -m3 with only a database block is database monitoring.
	if dbTargetMode && m3Mode && !onDemandMode && !apiMode && !appTokensMode {
		return nil
	}

	// Validation: database and app targets are separate runs, refused rather than
	// picking a winner, which would silently produce an incomplete bundle.
	if dbTargetMode && (onDemandMode || m3Mode || apiMode) {
		logger.Error().Msg("A db: block and an application target can not run together - " +
			"the database capture is a separate run. Use a configuration file with no database " +
			"block for the application capture, or drop -p/-port and processTokens for the " +
			"database capture.")

		return ErrConflictingMode
	}

	return nil
}

func runOnDemandMode() error {
	pidStr := config.GlobalConfig.Pid

	switch {
	case pidStr == "":
		// Only reachable for a configured database block.
		target, _ := config.GlobalConfig.DBTarget()
		logger.Log("%s", databaseCaptureLine(target, config.GlobalConfig.OnlyCapture))
	case config.GlobalConfig.OnlyCapture:
		// OnlyCapture mode is technically the same code path as on demand,
		// but the artifacts aren't uploaded.
		// This is only for clarity / avoid confusion in the log.
		logger.Log("Running OnlyCapture mode with PID: %s", pidStr)
	default:
		logger.Log("Running OnDemand mode with PID: %s", pidStr)
	}

	pids := resolveCapturePids(pidStr)

	// Check every PID first, so a wrong -appRuntime stops the run before
	// anything is captured or uploaded. Pid 0 is no process, so there is nothing to check.
	matching := make([]int, 0, len(pids))
	for _, pid := range pids {
		if pid > 0 {
			if err := config.CheckAppRuntimeMatches(pid); err != nil {
				logger.Error().Msg(err.Error())
				continue
			}
		}
		matching = append(matching, pid)
	}
	if len(pids) > 0 && len(matching) == 0 {
		return ErrAppRuntimeMismatch
	}

	for i, pid := range matching {
		// One database capture per run, not per pid.
		var opts []ondemand.CaptureOptions
		if i > 0 {
			opts = append(opts, ondemand.CaptureOptions{SkipPostgres: true, SkipMySQL: true})
		}

		ondemand.FullCapture(pid, config.GlobalConfig.AppName, config.GlobalConfig.HeapDump, config.GlobalConfig.Tags, "", opts...)
	}
	return nil
}

// resolveCapturePids turns the -p value into pids to capture.
// An empty string is handled directly rather than falling through to the
// token match, which would otherwise match every process on the host.
func resolveCapturePids(pidStr string) []int {
	if pidStr == "" {
		// Pid 0 signals no target process; FullCapture skips process-dependent captures.
		return []int{0}
	}

	if pid, err := strconv.Atoi(pidStr); err == nil {
		return []int{pid}
	}

	// Not an integer, so it probably contains a process token, i.e: buggyApp
	return resolvePidsFromToken(pidStr)
}

func resolvePidsFromToken(pidToken string) []int {
	pids := []int{}
	resolvedPids, err := capture.GetProcessIds(config.ProcessTokens{config.ProcessToken(pidToken)}, nil)

	if err != nil {
		logger.Log("unexpected error while resolving PIDs %s", err)
		return pids
	}

	if len(resolvedPids) == 0 {
		logger.Log("failed to find the target process by unique token: %s", config.GlobalConfig.Pid)
		return pids
	}

	for resolvedPid := range resolvedPids {
		if resolvedPid < 1 {
			continue
		}

		pids = append(pids, resolvedPid)
	}

	return pids
}

func dailyAttendance() {
	msg, ok := common.Attend()
	logger.Log(
		`daily attendance task
Is completed: %t
Resp: %s

--------------------------------
`, ok, msg)
}
