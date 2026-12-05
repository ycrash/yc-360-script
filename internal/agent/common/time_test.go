package common

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetAgentCurrentTimeIsTheWallClockOfTheZoneItNames(t *testing.T) {
	// Read before TZ is set, so the process's own zone cannot become the one set below.
	ownZone, _ := time.Now().Zone()

	for _, tz := range []string{"Pacific/Kiritimati", ":/etc/localtime"} {
		t.Run(tz, func(t *testing.T) {
			t.Setenv("TZ", tz)

			now, name := GetAgentCurrentTime()

			location, err := time.LoadLocation(name)
			require.NoError(t, err)

			const layout = "2006-01-02T15-04-05"
			assert.Equal(t, now.In(location).Format(layout), now.Format(layout),
				"the server reads ts= in the zone timezoneID names (%s), not the process's own (%s)", name, ownZone)
		})
	}
}

func TestInAgentTimeZoneKeepsTheInstant(t *testing.T) {
	t.Setenv("TZ", "Pacific/Kiritimati")

	at := time.Date(2026, 12, 4, 9, 12, 0, 0, time.UTC)
	local, name := InAgentTimeZone(at)

	assert.Equal(t, "Pacific/Kiritimati", name)
	assert.True(t, local.Equal(at), "the same instant: %s", local)
	assert.Equal(t, "2026-12-04T23-12-00", local.Format("2006-01-02T15-04-05"), "written in the zone it names")
}

func TestFormatAgentTimestampWritesTheZoneTheRequestsName(t *testing.T) {
	t.Setenv("TZ", "Pacific/Kiritimati")

	assert.Equal(t, "2026-12-04T23-12-00", FormatAgentTimestamp(time.Date(2026, 12, 4, 9, 12, 0, 0, time.UTC)))
}

func TestParseAgentTimestampReadsTheZoneTheRequestsName(t *testing.T) {
	t.Setenv("TZ", "Pacific/Kiritimati")

	at, err := ParseAgentTimestamp("2026-12-04T23-12-00")
	require.NoError(t, err)

	assert.True(t, at.Equal(time.Date(2026, 12, 4, 9, 12, 0, 0, time.UTC)), "read in the zone timezoneID names: %s", at)
}

func TestParseAgentTimestampReadsWhatInAgentTimeZoneWrites(t *testing.T) {
	for _, tz := range []string{"Pacific/Kiritimati", ":/etc/localtime"} {
		t.Run(tz, func(t *testing.T) {
			t.Setenv("TZ", tz)

			now, _ := GetAgentCurrentTime()

			at, err := ParseAgentTimestamp(now.Format(TimestampLayout))
			require.NoError(t, err)

			assert.True(t, at.Equal(now.Truncate(time.Second)), "%s read back as %s", now, at)
		})
	}
}

func TestParseAgentTimestampRefusesAnotherForm(t *testing.T) {
	for _, value := range []string{"", "2026-12-04 23:12:00", "2026-12-04T23:12:00Z", "2026-12-04T23-12"} {
		_, err := ParseAgentTimestamp(value)
		assert.Error(t, err, value)
	}
}
