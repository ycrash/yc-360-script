package common

import (
	"time"

	"github.com/thlib/go-timezone-local/tzlocal"
)

// GetAgentCurrentTime returns current time and the associated timezone in IANA format.
// This can be used for communication with yc-server's endpoints which require timestamp and timezone.
func GetAgentCurrentTime() (time.Time, string) {
	return InAgentTimeZone(time.Now())
}

// InAgentTimeZone returns t in the time zone the agent's requests name, and that
// zone's IANA name.
func InAgentTimeZone(t time.Time) (time.Time, string) {
	tz, err := tzlocal.RuntimeTZ()
	if err != nil {
		// if err, fallback to UTC
		return t.UTC(), "UTC"
	}

	// The name can differ from the process's own zone: TZ=:/etc/localtime is named UTC.
	if location, err := time.LoadLocation(tz); err == nil {
		t = t.In(location)
	}

	return t, tz
}
