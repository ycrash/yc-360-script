package postgres

import (
	"os"
	"slices"

	"yc-agent/internal/capture/dbcore"
)

// resolvedByM3 is log_resolved_by= on a log file a full capture took from the M3 cycles.
const resolvedByM3 = "m3"

// LastKnown is what the M3 cycles last read of their database, for a full capture they
// start to use where it cannot read the database itself. The zero value means nothing is known.
type LastKnown struct {
	// SameHost is the last yes or no a cycle measured; its OnDBHost is empty where none was.
	SameHost dbcore.SameHostAnswer

	// logSettings are the tail's last log settings, log_timezone included, with the
	// server block's lc_messages.
	logSettings logSettings

	// logFile is the file the tail has open, resolved by m3; its path is empty where none is.
	logFile logSource
}

// SetLastKnown gives what the M3 cycles last read to each collector that uses it:
// pg_metadata and the log tails.
func SetLastKnown(collectors []Collector, k LastKnown) {
	for _, collector := range collectors {
		if setter, ok := collector.(interface{ SetLastKnown(k LastKnown) }); ok {
			setter.SetLastKnown(k)
		}
	}
}

// LogReadable reports whether the cycles had a log file open that this machine can still
// open, so that a full capture's log tails read it where its connections are refused.
func (k LastKnown) LogReadable() bool {
	if !k.logSettings.read || k.logFile.path == "" {
		return false
	}

	file, err := os.Open(k.logFile.path)
	if err != nil {
		return false
	}

	return file.Close() == nil
}

// LastKnown returns what the cycles last read of the database. Call it between cycles.
func (s *Sampler) LastKnown() LastKnown {
	tail := &s.log.tail

	k := LastKnown{
		SameHost:    s.sameHost.LastMeasured(),
		logSettings: tail.settings,
	}

	if s.language.read {
		k.logSettings.lcMessages, k.logSettings.lcMessagesSource = s.language.lcMessages, s.language.source
	}

	if tail.file != nil {
		k.logFile = logSource{
			path:       tail.source.path,
			raw:        tail.source.raw,
			format:     tail.source.format,
			resolvedBy: resolvedByM3,
			route:      tail.source.rotationRoute(),
			available:  slices.Clone(tail.source.available),
		}
	}

	return k
}
