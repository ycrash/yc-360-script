package postgres

// Deadlocks copies every deadlock report the server logged during the window, with the
// values in its statements replaced: the processes, locks, transactions and SQL are kept.
type Deadlocks struct {
	tailCollector
}

// NewDeadlocks constructs the collector.
func NewDeadlocks() *Deadlocks {
	tail := newLogTail("pg_deadlocks", deadlockMatch)
	tail.redaction = &logRedaction{deadlockReport: true}

	return &Deadlocks{tailCollector{tail: tail}}
}

func (*Deadlocks) Artifact() Artifact {
	return Artifact{
		Name:     "pg_deadlocks",
		FileName: "pg_deadlocks.txt",
		Scope:    "cluster",
		Schedule: Every(DefaultLogTailInterval),
		Format:   formatText,

		// A tail delayed behind a slow read loses nothing: it reads on from its offset.
		Connection: ConnectionNormal,

		// Unused by Every-scheduled collectors; kept so the deadline is explicit here too.
		SampleBudget: LogDrainBudget,
	}
}

// 40P01 (deadlock_detected) is unique, so csvlog/jsonlog match locale-independently on SQLSTATE.
// On stderr only the message is available, and lc_messages can translate it (matched_by=message).
var deadlockMatch = eventMatch{
	sqlstate: []string{"40P01"},
	message:  []string{"deadlock detected"},
}
