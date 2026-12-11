package mysql

import "yc-agent/internal/capture/dbcore"

// Monitor is what M3 keeps of one MySQL target between cycles: the held connection
// and its run (see dbcore.Monitor).
type Monitor = dbcore.Monitor[Querier, Facts]

// MonitorCycle is what one cycle gets from the monitor: the connection, and what every
// block of the cycle says about its run.
type MonitorCycle = dbcore.Cycle[Querier, Facts]

// NewMonitor returns a Monitor for t. A run's connection is opened by Connect with the
// full capture's session settings, and every cycle reads db= and engine_version= again,
// as a window's connection does once.
func NewMonitor(t Target) *Monitor {
	return newMonitor(t, nil)
}

// newMonitor is NewMonitor with dial in place of Connect, for tests.
func newMonitor(t Target, dial dialFunc) *Monitor {
	return &Monitor{
		Engine:   engine(t, dial),
		TargetID: t.id(),
		Database: t.Database,

		ConnectMessage:         func(err error) string { return ConnectMessageText(err, t) },
		DescribeConnectFailure: func(err error) dbcore.ConnectFailure { return DescribeConnectFailure(err, t) },
	}
}
