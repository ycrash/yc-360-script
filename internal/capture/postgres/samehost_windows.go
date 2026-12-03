//go:build windows

package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"yc-agent/internal/capture/executils"
)

// windowsInspector has no title to read - the backend does not rewrite its command
// line here - so everything runs through the start-time test. Not hypothetical:
// this repository's 2026-08-19 run log is a Windows host.
type windowsInspector struct {
	updateProcessTitle string
}

func newProcessInspector(updateProcessTitle string) processInspector {
	return windowsInspector{updateProcessTitle: updateProcessTitle}
}

func (windowsInspector) titlesReadable() bool { return false }

func (windowsInspector) title(context.Context, int) (string, bool) { return "", false }

// canSeeForeignProcesses is false: no title path means no absence to interpret,
// and claiming visibility would invite a no this platform cannot justify.
func (windowsInspector) canSeeForeignProcesses(context.Context) bool { return false }

func (windowsInspector) inContainer() bool { return false }

func (windowsInspector) titleByNamespacedPID(context.Context, int) (string, bool) { return "", false }

// parentStartTime asks CIM, not the deprecated WMIC, in one PowerShell run with no
// profile. Never exercised against a real Windows database host.
func (windowsInspector) parentStartTime(ctx context.Context, pid int) (time.Time, bool) {
	out, err := executils.CommandCombinedOutputContext(ctx, executils.Command{
		executils.WaitCommand, "PowerShell.exe", "-NoProfile", "-NonInteractive", "-Command",
		fmt.Sprintf("$p = Get-CimInstance Win32_Process -Filter \"ProcessId=%d\"; "+
			"if ($p -and $p.ParentProcessId -gt 0) { "+
			"(Get-CimInstance Win32_Process -Filter \"ProcessId=$($p.ParentProcessId)\")"+
			".CreationDate.ToUniversalTime().ToString('o') }", pid),
	})
	if err != nil {
		return time.Time{}, false
	}

	// The output holds stderr too, so a warning beside the answer is skipped.
	for line := range strings.Lines(string(out)) {
		if started, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(line)); err == nil {
			return started.UTC(), true
		}
	}

	return time.Time{}, false
}
