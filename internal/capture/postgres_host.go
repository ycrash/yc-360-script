package capture

import (
	"context"
	"strings"
	"time"

	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/logger"
)

// hostCloseMargin keeps the last reading inside the window: the collectors start
// a moment after it opens, so a full-window gap would land after the database
// artifacts have closed.
const hostCloseMargin = 5 * time.Second

// hostCollector pairs a collector with the channel its result arrives on.
type hostCollector struct {
	name string
	done chan Result
}

// hostSpan is the gap netstat and ps leave between readings.
func hostSpan(window time.Duration) time.Duration {
	span := window - hostCloseMargin
	if span < time.Second {
		return time.Second
	}

	return span
}

// startHostCapture runs the host collectors when the run established this machine
// is the database's, and records the skip otherwise: host files describe whichever
// machine ran the agent. The caller must drain what it returns.
// nothingListening says every connection was refused because nothing accepts them.
func (p *PostgresCapture) startHostCapture(ctx context.Context, cctx CaptureContext, m postgres.Metadata, window time.Duration,
	nothingListening bool,
) []hostCollector {
	answer := dbcore.SameHostAnswer{
		OnDBHost: m.AgentOnDBHost, By: m.AgentOnDBHostBy, Reason: m.AgentOnDBHostReason,
	}
	logHostDecision(answer, m.DeclarationContradicted, nothingListening, window, postgres.HostReasonWords)

	if m.HostArtifacts != postgres.HostArtifactsCaptured {
		return nil
	}

	return startHostCollectors(ctx, cctx, p.Endpoint(), window)
}

// startHostCollectors starts a database capture's host collectors; replaced in tests.
var startHostCollectors = runHostCollectors

// runHostCollectors starts the host collectors over the window. The caller must
// drain what it returns.
func runHostCollectors(ctx context.Context, cctx CaptureContext, endpoint string, window time.Duration) []hostCollector {
	span := hostSpan(window)
	stop := ctx.Done()

	// Only netstat and ps stretch to the window: both already take several labelled
	// readings, so widening the gap changes timing and nothing else. ps spreads its
	// three evenly, hence span/2. The rest are untouched - these files carry one dt
	// whichever capture wrote them, and their shape is not this feature's to change.
	vmstat := &VMStat{}

	return []hostCollector{
		{"netstat", GoCapture(endpoint, WrapRun(cctx, &NetStat{sleepBetweenCaptures: span, stop: stop}))},
		{"ps", GoCapture(endpoint, WrapRun(cctx, &PS{sleepBetweenCaptures: span / 2, stop: stop}))},
		{"top", GoCapture(endpoint, WrapRun(cctx, &Top{}))},
		{"vmstat", GoCapture(endpoint, WrapRun(cctx, vmstat))},
		{"df", GoCapture(endpoint, WrapRun(cctx, &Disk{}))},

		// dmesg waits for vmstat as an application capture has it: no schedule of
		// its own to keep.
		{"dmesg", GoCapture(endpoint, WrapRun(cctx, &DMesg{}), vmstat)},
		{"kernel", GoCapture(endpoint, WrapRun(cctx, &Kernel{}))},
	}
}

// logHostDecision logs what the run decided about host data, in one line where it
// has something to say.
func logHostDecision(answer dbcore.SameHostAnswer, contradicted, nothingListening bool, window time.Duration,
	reasons func(string) dbcore.HostReason,
) {
	wording := dbcore.HostWording{
		Data:          "host data",
		Sent:          "captured over the " + dbcore.ShortDuration(window) + " window",
		NotSent:       "not captured",
		CouldNotCheck: "The agent could not check during this capture which machine runs the database.",
		LastFound:     "The monitoring cycles last found",
	}

	line, warn, ok := wording.HostLine(answer, contradicted, nothingListening, reasons)
	switch {
	case !ok:
	case warn:
		logger.Warn().Msg(line)
	default:
		logger.Log("%s", line)
	}
}

// waitForHostCapture drains every collector, on every path: the channels are
// unbuffered, so an unreceived result blocks its goroutine forever.
func waitForHostCapture(collectors []hostCollector) (messages []string, ok bool) {
	ok = true

	for _, collector := range collectors {
		result := <-collector.done

		if !result.Ok {
			ok = false
		}

		messages = append(messages, collector.name+": "+result.Msg)
	}

	return messages, ok
}

// withHostCapture folds the collectors' messages into the capture's result.
func withHostCapture(result Result, messages []string, ok bool) Result {
	if len(messages) == 0 {
		return result
	}

	result.Msg = strings.Join(append([]string{result.Msg}, messages...), " | ")
	result.Ok = result.Ok && ok

	return result
}
