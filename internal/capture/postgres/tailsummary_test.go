package postgres

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTailSummaryText(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary TailSummary
		want    string
	}{
		{"a tail that never sampled", TailSummary{}, ""},
		{"a quiet window", TailSummary{Read: true}, "0 log entries copied"},
		{"one entry", TailSummary{Read: true, Entries: 1}, "1 log entry copied"},
		{
			"a log never read, no count beside it",
			TailSummary{UnreadSamples: 12, NotRead: reasonUnreadable, NotReadPath: "/var/lib/postgresql/data/log/postgresql.log"},
			"log file not read (cannot open /var/lib/postgresql/data/log/postgresql.log)",
		},
		{"no path found", TailSummary{UnreadSamples: 2, NotRead: reasonUnresolved}, "log file not read (log file not found)"},
		{"no log file written", TailSummary{UnreadSamples: 2, NotRead: reasonCollectorOff}, "log file not read (logging_collector is off)"},
		{
			"read in some samples only",
			TailSummary{Read: true, Entries: 3, UnreadSamples: 1, NotRead: reasonSettingsUnread},
			"3 log entries copied, log file not read in 1 sample (log settings not read)",
		},
		{
			"everything the headers used to say",
			TailSummary{
				Read: true, Entries: 81234, UnreadSamples: 2, NotRead: reasonUnreadable, NotReadPath: "/log/b.log",
				LimitReached: true, SkippedBytes: 40 << 20, Truncations: 1, EntriesCut: 2, LinesDropped: 3,
			},
			"81234 log entries copied, log file not read in 2 samples (cannot open /log/b.log), " +
				"size limit of 32 MB reached, later entries not copied, 40 MB of log skipped unread, " +
				"log file truncated 1 time while read, 2 log entries cut at 256 KB, 3 unfinished lines dropped",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.summary.String())
		})
	}
}

func TestByteSize(t *testing.T) {
	for n, want := range map[int64]string{
		1:                "1 byte",
		1023:             "1023 bytes",
		1536:             "1.5 KB",
		MaxEventBytes:    "256 KB",
		MaxArtifactBytes: "32 MB",
		17<<20 + 1<<19:   "17.5 MB",
	} {
		assert.Equal(t, want, byteSize(n), n)
	}
}

func TestErrorsSummaryCountsWhatTheFileCannotSay(t *testing.T) {
	dir := newLogDir(t)
	dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

	q := deniedQuerier(dir.settings())
	q.settingsErr = errors.New("ERROR: canceling statement due to statement timeout (SQLSTATE 57014)")

	collector := NewErrors()
	h := &tailHarness{t: t, collector: collector, q: q}

	assert.Empty(t, h.nextText(), "a log not read: nothing in the file says so")

	q.settingsErr = nil

	assert.Empty(t, h.nextText(), "opened at the log's end")

	dir.append(measuredUniqueViolation + measuredWarning)
	assert.Contains(t, h.nextText(), "duplicate key value violates unique constraint")

	filler := strings.Repeat("2026-08-15 10:00:36.000 UTC [1] LOG:  noise\n", (MaxScanBytes/43)+64)
	dir.append(filler)
	require.Empty(t, h.nextText(), "more than one read's worth arrived, and was skipped")

	summary := collector.Summary()

	assert.True(t, summary.Read)
	assert.Equal(t, 1, summary.Entries)
	assert.Equal(t, 1, summary.UnreadSamples, "the first sample, before the settings could be read")
	assert.Equal(t, reasonSettingsUnread, summary.NotRead)
	assert.Equal(t, int64(len(filler)), summary.SkippedBytes)
	assert.False(t, summary.LimitReached)

	assert.Equal(t, "1 log entry copied, log file not read in 1 sample (log settings not read), "+
		byteSize(int64(len(filler)))+" of log skipped unread", summary.String())
}
