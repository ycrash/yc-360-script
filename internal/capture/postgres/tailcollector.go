package postgres

import (
	"context"
	"io"
)

// tailCollector is what the full capture's log files share: a tail read each sample and
// once more at the close, and, given what the M3 cycles last read, also without a connection.
type tailCollector struct {
	tail logTail
}

func (c *tailCollector) Sample(ctx context.Context, q RowQuerier, w io.Writer, s SampleContext) error {
	return c.tail.sample(ctx, q, w, s)
}

func (c *tailCollector) WriteClosing(w io.Writer, s SampleContext) error {
	return c.tail.writeClosing(w, s)
}

// SetLastKnown gives the tail the log settings and the file the M3 cycles last read.
func (c *tailCollector) SetLastKnown(k LastKnown) { c.tail.setLastKnown(k) }

// openAt has the tail's first open of the history's file begin where the history ended.
func (c *tailCollector) openAt(start *logStart) { c.tail.openAt(start) }

// SamplesWithoutConnection implements dbcore.ConnectionOptional: a tail given the log's
// settings reads the log where its connection could not be opened.
func (c *tailCollector) SamplesWithoutConnection() bool { return c.tail.readsWithoutConnection() }
