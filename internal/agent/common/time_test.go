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
