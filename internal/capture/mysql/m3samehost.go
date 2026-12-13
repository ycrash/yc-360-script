package mysql

import (
	"context"

	"yc-agent/internal/capture/dbcore"
)

// m3SameHost runs the full capture's same-host test in an M3 cycle, over the held
// connection, one check at a time across the cycles.
type m3SameHost struct {
	checker *sameHostChecker
}

// check reads the server's start and the paths that support a yes, and looks for the
// server among this machine's processes.
func (h *m3SameHost) check(ctx context.Context, c MonitorCycle) dbcore.SameHostCheck {
	row, err := readSameHostRow(ctx, c.Querier, c.Sample, c.Sample.Engine.Variant)
	if err != nil {
		return dbcore.SameHostCheck{
			Answer: dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostUnknown, Reason: hostReasonUptimeUnread},
			Reads:  row.reads,
			Err:    err,
			Status: readStatus(err),
		}
	}

	return dbcore.SameHostCheck{Answer: h.checker.check(ctx, row.facts()), Reads: row.reads}
}
