package dbcore

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestHistorySummaryText(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary HistorySummary
		want    string
	}{
		{"a history that covers its time", HistorySummary{Before: 15 * time.Minute, Kept: 120}, ""},
		{
			"older entries dropped",
			HistorySummary{Before: 15 * time.Minute, Kept: 10_000, Dropped: 523},
			"10000 entries kept, 523 older ones dropped",
		},
		{
			"not going back far enough",
			HistorySummary{Before: 15 * time.Minute, Kept: 40, NotReached: "the log has no earlier file"},
			"does not go back the full 15 minutes before the incident (the log has no earlier file)",
		},
		{"one of each", HistorySummary{Before: 15 * time.Minute, Kept: 1, Dropped: 1}, "1 entry kept, 1 older one dropped"},
		{
			"both",
			HistorySummary{Before: time.Minute, Kept: 10, Dropped: 2, NotReached: "a read of the log failed"},
			"10 entries kept, 2 older ones dropped, " +
				"does not go back the full 1 minute before the incident (a read of the log failed)",
		},
		{
			"no entry placed",
			HistorySummary{Before: 15 * time.Minute, Unplaced: "log_line_prefix gives the entries no time"},
			"no entries written (log_line_prefix gives the entries no time)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.summary.String())
		})
	}
}
