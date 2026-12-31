package postgres

import "yc-agent/internal/capture/dbcore"

// Monitor is what M3 keeps of one PostgreSQL target between cycles: the held
// connection and its run (see dbcore.Monitor).
type Monitor = dbcore.Monitor[RowQuerier, Facts]

// MonitorCycle is what one cycle gets from the monitor: the connection, and what every
// block of the cycle says about its run.
type MonitorCycle = dbcore.Cycle[RowQuerier, Facts]

// NewMonitor returns a Monitor for t. A run's connection is opened by Connect with the
// full capture's session settings, and every cycle reads db=, dbid= and engine_version=
// again, as a window's connection does once.
func NewMonitor(t Target) *Monitor {
	return newMonitor(t, nil)
}

// newMonitor is NewMonitor with connect in place of Connect, for tests.
func newMonitor(t Target, connect connectFunc) *Monitor {
	return &Monitor{
		Engine:   newEngine(t, connect),
		TargetID: t.id(),
		Database: t.Database,

		ConnectMessage:         func(err error) string { return ConnectMessageText(err, t) },
		DescribeConnectFailure: func(err error) dbcore.ConnectFailure { return DescribeConnectFailure(err, t) },
	}
}
