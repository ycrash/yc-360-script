package postgres

import (
	"fmt"
	"strings"
)

// TailSummary is what a log tail did across the window: what its block headers say,
// added up for a file that has none.
type TailSummary struct {
	// Read is whether the log file was read at least once.
	Read bool

	// Entries is how many log entries were copied.
	Entries int

	// UnreadSamples counts the samples in which the log file could not be read.
	// NotRead is the reason the last of them gave and NotReadPath the file it names.
	UnreadSamples int
	NotRead       string
	NotReadPath   string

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
		why := notReadText(s.NotRead, s.NotReadPath)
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

func notReadText(reason, path string) string {
	switch reason {
	case reasonUnreadable:
		return "cannot open " + path
	case reasonUnresolved:
		return "log file not found"
	case reasonCollectorOff:
		return "logging_collector is off"
	case reasonSettingsUnread:
		return "log settings not read"
	}

	return reason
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
