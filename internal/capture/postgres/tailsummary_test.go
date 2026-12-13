package postgres

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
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
		{
			"no file where the settings point",
			TailSummary{UnreadSamples: 2, NotRead: reasonUnresolved},
			"log file not read (no log file where the settings point)",
		},
		{
			"settings the role may not see",
			TailSummary{UnreadSamples: 2, NotRead: reasonUnresolved, SettingsHidden: true},
			"log file not read (this role cannot see where the log is)",
		},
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

func TestTailSummaryLogState(t *testing.T) {
	_, sampled := TailSummary{}.LogState()
	assert.False(t, sampled, "a tail that never sampled")

	state, sampled := TailSummary{Read: true, UnreadSamples: 3, NotRead: reasonUnreadable}.LogState()
	assert.True(t, sampled)
	assert.Equal(t, dbcore.LogState{Read: true}, state, "read in some samples")

	unread := logSource{reason: reasonUnresolved, settingsHidden: true}.unreadState()

	state, sampled = TailSummary{UnreadSamples: 3, NotRead: reasonUnresolved, unread: unread}.LogState()
	assert.True(t, sampled)
	assert.Equal(t, unread, state)
}

func TestUnreadStateSaysWhyAndWhatWouldLetTheLogBeRead(t *testing.T) {
	const path = "/var/lib/postgresql/data/log/postgresql.log"

	for _, tc := range []struct {
		name                    string
		reason                  string
		settingsHidden, missing bool
		why, fix                string
	}{
		{
			name: "a file the agent may not open", reason: reasonUnreadable,
			why: "the agent cannot open " + path,
			fix: "Run the agent as the postgres OS user, or let its account read the log: a log_directory " +
				"outside the data directory, log_file_mode = 0640, and the account in the postgres group.",
		},
		{
			name: "a file not on this machine", reason: reasonUnreadable, missing: true,
			why: path + " does not exist on this machine",
			fix: "Run the agent on the database's machine to read the log.",
		},
		{
			name: "no log file written", reason: reasonCollectorOff,
			why: "logging_collector is off, so PostgreSQL writes no log file the agent can find",
			fix: "Set logging_collector = on and restart PostgreSQL.",
		},
		{
			name: "settings the role may not see", reason: reasonUnresolved, settingsHidden: true,
			why: "this role cannot see where the server log is",
			fix: "Grant the role pg_monitor, or pg_read_all_settings, so that it may read data_directory and log_directory.",
		},
		{
			name: "no file where the settings point", reason: reasonUnresolved,
			why: "no log file was found where the server's settings point",
		},
		{name: "settings not read", reason: reasonSettingsUnread, why: "the server's log settings could not be read"},
		{name: "no reason", why: "the server log could not be found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := logSource{reason: tc.reason, path: path, settingsHidden: tc.settingsHidden, missing: tc.missing}
			assert.Equal(t, dbcore.LogState{Path: path, Why: tc.why, Fix: tc.fix}, source.unreadState())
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
