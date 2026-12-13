package postgres

import (
	"fmt"
	"strings"

	"yc-agent/internal/capture/dbcore"
)

// TailSummary is what a log tail did across the window: what its block headers say,
// added up for a file that has none.
type TailSummary struct {
	// Read is whether the log file was read at least once.
	Read bool

	// Entries is how many log entries were copied.
	Entries int

	// UnreadSamples counts the samples in which the log file could not be read.
	// NotRead is the reason the last of them gave and NotReadPath the file it names;
	// SettingsHidden reports that the role could not see where the log is.
	UnreadSamples  int
	NotRead        string
	NotReadPath    string
	SettingsHidden bool

	// unread says why the last of them could not read the log, for the console.
	unread dbcore.LogState

	// LimitReached is whether the file reached MaxArtifactBytes, after which no
	// entry was copied.
	LimitReached bool

	// SkippedBytes were skipped unread: more than MaxScanBytes arrived between two reads.
	SkippedBytes int64

	// Truncations counts the times the log file was truncated in place while read.
	Truncations int

	// EntriesCut counts the entries cut at MaxEventBytes.
	EntriesCut int

	// LinesDropped counts the unfinished lines dropped at a gap or at the window's end.
	LinesDropped int
}

func (t *logTail) summarize() TailSummary {
	summary := t.summary
	summary.LimitReached = t.full

	return summary
}

// String is the summary as the run's console line gives it, empty for a tail that
// never sampled.
func (s TailSummary) String() string {
	var parts []string

	if s.Read {
		parts = append(parts, countOf(s.Entries, "log entry", "log entries")+" copied")
	}

	if s.UnreadSamples > 0 {
		why := notReadText(s.NotRead, s.NotReadPath, s.SettingsHidden)
		if s.Read {
			parts = append(parts, fmt.Sprintf("log file not read in %s (%s)",
				countOf(s.UnreadSamples, "sample", "samples"), why))
		} else {
			parts = append(parts, fmt.Sprintf("log file not read (%s)", why))
		}
	}

	if s.LimitReached {
		parts = append(parts, fmt.Sprintf("size limit of %s reached, later entries not copied",
			byteSize(MaxArtifactBytes)))
	}

	if s.SkippedBytes > 0 {
		parts = append(parts, byteSize(s.SkippedBytes)+" of log skipped unread")
	}

	if s.Truncations > 0 {
		parts = append(parts, fmt.Sprintf("log file truncated %s while read", countOf(s.Truncations, "time", "times")))
	}

	if s.EntriesCut > 0 {
		parts = append(parts, fmt.Sprintf("%s cut at %s",
			countOf(s.EntriesCut, "log entry", "log entries"), byteSize(MaxEventBytes)))
	}

	if s.LinesDropped > 0 {
		parts = append(parts, countOf(s.LinesDropped, "unfinished line", "unfinished lines")+" dropped")
	}

	return strings.Join(parts, ", ")
}

func notReadText(reason, path string, settingsHidden bool) string {
	switch reason {
	case reasonUnreadable:
		return "cannot open " + path
	case reasonUnresolved:
		if settingsHidden {
			return "this role cannot see where the log is"
		}

		return "no log file where the settings point"
	case reasonCollectorOff:
		return "logging_collector is off"
	case reasonSettingsUnread:
		return "log settings not read"
	}

	return reason
}

// LogState is what the tail found of the log across the window, for the console: read
// where any sample read it. ok is false for a tail that never sampled.
func (s TailSummary) LogState() (state dbcore.LogState, ok bool) {
	if s.Read {
		return dbcore.LogState{Read: true}, true
	}

	if s.UnreadSamples == 0 {
		return dbcore.LogState{}, false
	}

	return s.unread, true
}

// unreadState says why the log could not be read from s, and what would let it be read.
func (s logSource) unreadState() dbcore.LogState {
	state := dbcore.LogState{Path: s.path}

	switch s.reason {
	case reasonUnreadable:
		if s.missing {
			state.Why = s.path + " does not exist on this machine"
			state.Fix = "Run the agent on the database's machine to read the log."

			break
		}

		state.Why = "the agent cannot open " + s.path
		state.Fix = "Run the agent as the postgres OS user, or let its account read the log: a log_directory " +
			"outside the data directory, log_file_mode = 0640, and the account in the postgres group."

	case reasonCollectorOff:
		state.Why = "logging_collector is off, so PostgreSQL writes no log file the agent can find"
		state.Fix = "Set logging_collector = on and restart PostgreSQL."

	case reasonUnresolved:
		state.Why = "no log file was found where the server's settings point"

		if s.settingsHidden {
			state.Why = "this role cannot see where the server log is"
			state.Fix = "Grant the role pg_monitor, or pg_read_all_settings, so that it may read " +
				"data_directory and log_directory."
		}

	case reasonSettingsUnread:
		state.Why = "the server's log settings could not be read"

	default:
		state.Why = "the server log could not be found"
	}

	return state
}

func countOf(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}

	return fmt.Sprintf("%d %s", n, many)
}

// byteSize writes n in the largest of bytes, KB and MB (powers of 1024) that leaves
// at least 1, with one decimal where it is not whole.
func byteSize(n int64) string {
	for _, unit := range []struct {
		size int64
		name string
	}{{1 << 20, "MB"}, {1 << 10, "KB"}} {
		if n < unit.size {
			continue
		}

		if n%unit.size == 0 {
			return fmt.Sprintf("%d %s", n/unit.size, unit.name)
		}

		return fmt.Sprintf("%.1f %s", float64(n)/float64(unit.size), unit.name)
	}

	return countOf(int(n), "byte", "bytes")
}
