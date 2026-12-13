package mysql

import "yc-agent/internal/capture/dbcore"

// LastKnown is what the M3 cycles last read of their database, for a full capture they
// start to use where it cannot read the database itself. The zero value means nothing is known.
type LastKnown struct {
	// SameHost is the last yes or no a cycle measured; its OnDBHost is empty where none was.
	SameHost dbcore.SameHostAnswer

	// sameHostMatch is the last yes a cycle measured, which the full capture's own check
	// finds again without comparing times.
	sameHostMatch sameHostMatch

	// logSettings are the error log's settings as the cycles last read them. The cycles' log
	// block reads the file they name, or a renamed one until a new file is at the path.
	logSettings errorLogSettings
}

// SetLastKnown gives what the M3 cycles last read to each collector that uses it:
// my_metadata and the deadlock tail.
func SetLastKnown(collectors []Collector, k LastKnown) {
	for _, collector := range collectors {
		if setter, ok := collector.(interface{ SetLastKnown(k LastKnown) }); ok {
			setter.SetLastKnown(k)
		}
	}
}

// LogReadable reports whether the cycles' settings name an error log this machine can
// open, so that a full capture's deadlock tail and history read it where its connections
// are refused.
func (k LastKnown) LogReadable() bool {
	path, _ := resolveErrorLog(k.logSettings.logError, k.logSettings.datadir)

	return k.logSettings.read && path != "" && openable(path) == nil
}

// LastKnown returns what the cycles last read of the database. Call it between cycles.
func (s *Sampler) LastKnown() LastKnown {
	return LastKnown{
		SameHost:      s.sameHost.LastMeasured(),
		sameHostMatch: s.sameHostChecker.lastMatch(),
		logSettings:   *s.logSettings,
	}
}
