package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTimestampParserReadsEachFormOfAnEntrysTime(t *testing.T) {
	newYork := newTimestampParser("America/New_York")
	require.NotNil(t, newYork.zone)

	tests := []struct {
		name   string
		parser timestampParser
		text   string
		want   time.Time
	}{
		{
			name:   "%m in UTC",
			parser: newTimestampParser("UTC"),
			text:   "2026-08-15 10:00:34.543 UTC [25666] ",
			want:   time.Date(2026, 8, 15, 10, 0, 34, 543_000_000, time.UTC),
		},
		{
			name:   "%t, to the second",
			parser: newTimestampParser("Etc/UTC"),
			text:   "2026-08-15 10:00:34 UTC [25666] ",
			want:   time.Date(2026, 8, 15, 10, 0, 34, 0, time.UTC),
		},
		{
			name:   "%n, seconds since the epoch",
			parser: timestampParser{},
			text:   "[25666] 1786788034.543 ",
			want:   time.UnixMilli(1786788034543).UTC(),
		},
		{
			name:   "a zone with no abbreviation writes its offset",
			parser: newTimestampParser("Asia/Dubai"),
			text:   "2026-08-15 14:00:34.543 +04 [25666] ",
			want:   time.Date(2026, 8, 15, 10, 0, 34, 543_000_000, time.UTC),
		},
		{
			name:   "an offset is read without the zone",
			parser: timestampParser{},
			text:   "2026-08-15 15:30:34.543 +0530 [25666] ",
			want:   time.Date(2026, 8, 15, 10, 0, 34, 543_000_000, time.UTC),
		},
		{
			name:   "the first time of a repeated hour",
			parser: newYork,
			text:   "2026-11-01 01:30:00.000 EDT [25666] ",
			want:   time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC),
		},
		{
			name:   "the second time of a repeated hour",
			parser: newYork,
			text:   "2026-11-01 01:30:00.000 EST [25666] ",
			want:   time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC),
		},
		{
			name:   "the first time of a repeated hour east of UTC",
			parser: newTimestampParser("Europe/Berlin"),
			text:   "2026-10-25 02:30:00.000 CEST [25666] ",
			want:   time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC),
		},
		{
			name:   "the second time of a repeated hour east of UTC",
			parser: newTimestampParser("Europe/Berlin"),
			text:   "2026-10-25 02:30:00.000 CET [25666] ",
			want:   time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC),
		},
		{
			name:   "the first time of a repeated hour at UTC",
			parser: newTimestampParser("Europe/London"),
			text:   "2026-10-25 01:30:00.000 BST [25666] ",
			want:   time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC),
		},
		{
			name:   "the second time of a repeated hour at UTC",
			parser: newTimestampParser("Europe/London"),
			text:   "2026-10-25 01:30:00.000 GMT [25666] ",
			want:   time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC),
		},
		{
			name:   "the first time of a repeated hour in the southern hemisphere",
			parser: newTimestampParser("Australia/Sydney"),
			text:   "2026-04-05 02:30:00.000 AEDT [25666] ",
			want:   time.Date(2026, 4, 4, 15, 30, 0, 0, time.UTC),
		},
		{
			name:   "the second time of a repeated hour in the southern hemisphere",
			parser: newTimestampParser("Australia/Sydney"),
			text:   "2026-04-05 02:30:00.000 AEST [25666] ",
			want:   time.Date(2026, 4, 4, 16, 30, 0, 0, time.UTC),
		},
		{
			name:   "%n is read to the millisecond without rounding",
			parser: timestampParser{},
			text:   "[25666] 1786788034.999 ",
			want:   time.UnixMilli(1786788034999).UTC(),
		},
		{
			name:   "%s writes the session's start first",
			parser: newTimestampParser("UTC").forPrefix("%s %m [%p] "),
			text:   "2026-08-15 09:00:00 UTC 2026-08-15 10:00:34.543 UTC [25666] ",
			want:   time.Date(2026, 8, 15, 10, 0, 34, 543_000_000, time.UTC),
		},
		{
			name:   "%n after %s",
			parser: newTimestampParser("UTC").forPrefix("%s %n [%p] "),
			text:   "2026-08-15 09:00:00 UTC 1786788034.543 [25666] ",
			want:   time.UnixMilli(1786788034543).UTC(),
		},
		{
			name:   "UTC in another zone, as before log_timezone changed",
			parser: newYork,
			text:   "2026-08-15 10:00:34.543 UTC [25666] ",
			want:   time.Date(2026, 8, 15, 10, 0, 34, 543_000_000, time.UTC),
		},
		{
			name:   "UTC needs no zone loaded",
			parser: newTimestampParser("Mars/Olympus_Mons"),
			text:   "2026-08-15 10:00:34.543 UTC [25666] ",
			want:   time.Date(2026, 8, 15, 10, 0, 34, 543_000_000, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, outcome := tt.parser.parse(tt.text)

			require.Equal(t, timeRead, outcome)
			assert.True(t, tt.want.Equal(got), "want %s, got %s", tt.want, got)
		})
	}
}

func TestTimestampParserSaysWhyItReadNoTime(t *testing.T) {
	_, outcome := newTimestampParser("Mars/Olympus_Mons").parse("2026-08-15 10:00:34.543 CEST [25666] ")
	assert.Equal(t, timeZoneUnknown, outcome, "an abbreviation names no zone by itself")

	_, outcome = newTimestampParser("UTC").parse("[25666] user=app,db=orders ")
	assert.Equal(t, timeAbsent, outcome)
}

func TestPrefixHasTimeKnowsTheEscapesThatWriteOne(t *testing.T) {
	for prefix, want := range map[string]bool{
		"%m [%p] ":             true,
		"%t [%p]: user=%u ":    true,
		"%n %p ":               true,
		"[%p] %q%u@%d ":        false,
		"":                     false,
		"%a %h %r %s %v %x %e": false,
	} {
		assert.Equal(t, want, prefixHasTime(prefix), "%q", prefix)
	}
}
