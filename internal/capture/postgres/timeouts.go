package postgres

import (
	"context"
	"io"
)

// Timeouts copies every logged statement timeout, lock timeout and idle-in-transaction
// termination, its values replaced as in Errors.
type Timeouts struct {
	tail logTail
}

// NewTimeouts constructs the collector.
func NewTimeouts() *Timeouts {
	tail := newLogTail("pg_timeouts", timeoutMatch)
	tail.redaction = &logRedaction{}

	return &Timeouts{tail: tail}
}

func (*Timeouts) Artifact() Artifact {
	return Artifact{
		Name:     "pg_timeouts",
		FileName: "pg_timeouts.txt",
		Scope:    "cluster",
		Schedule: Every(DefaultLogTailInterval),
		Format:   formatText,

		// A tail delayed behind a slow read loses nothing: it reads on from its offset.
		Connection: ConnectionNormal,

		SampleBudget: LogDrainBudget,
	}
}

func (t *Timeouts) Sample(ctx context.Context, q RowQuerier, w io.Writer, s SampleContext) error {
	return t.tail.sample(ctx, q, w, s)
}

func (t *Timeouts) WriteClosing(w io.Writer, s SampleContext) error {
	return t.tail.writeClosing(w, s)
}

// 57014 and 55P03 are shared with other events (cancellation, NOWAIT), so both are paired with
// their message. 25P03 stands alone and is always one line: it fires with no active statement.
var timeoutMatch = eventMatch{
	sqlstate: []string{"57014", "55P03", "25P03"},
	message: []string{
		"canceling statement due to statement timeout",
		"canceling statement due to lock timeout",
		"terminating connection due to idle-in-transaction timeout",
	},
	paired: []string{"57014", "55P03"},
}
