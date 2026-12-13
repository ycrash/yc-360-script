package dbcore

import (
	"fmt"
	"strings"
	"time"
)

// HistorySummary is what a log history kept of the time before an incident, for the
// run's console line about its file.
type HistorySummary struct {
	// Before is how long before the incident the history starts.
	Before time.Duration

	// Kept counts the entries written, and Dropped the older ones the limits left out.
	Kept, Dropped int

	// NotReached says why the history does not go back as far as Before, and Unplaced
	// why no entry could be placed in time, in words; each empty where it does not apply.
	NotReached, Unplaced string
}

// String is the summary as the console line gives it: empty for a history that covers
// all of its time.
func (s HistorySummary) String() string {
	var parts []string

	if s.Unplaced != "" {
		parts = append(parts, "no entries written ("+s.Unplaced+")")
	}

	if s.Dropped > 0 {
		parts = append(parts, countOf(s.Kept, "entry", "entries")+" kept, "+
			countOf(s.Dropped, "older one", "older ones")+" dropped")
	}

	if s.NotReached != "" {
		parts = append(parts, fmt.Sprintf("does not go back the full %s before the incident (%s)",
			minutes(s.Before), s.NotReached))
	}

	return strings.Join(parts, ", ")
}

// minutes writes d as a whole number of minutes.
func minutes(d time.Duration) string {
	return countOf(int(d/time.Minute), "minute", "minutes")
}

// countOf writes n with the noun that agrees with it.
func countOf(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}

	return fmt.Sprintf("%d %s", n, many)
}
