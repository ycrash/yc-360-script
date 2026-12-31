package common

import (
	"time"

	"github.com/thlib/go-timezone-local/tzlocal"
)

// TimestampLayout is the form of ts= on the agent's requests, written in the time
// zone they name.
const TimestampLayout = "2006-01-02T15-04-05"

// GetAgentCurrentTime returns current time and the associated timezone in IANA format.
// This can be used for communication with yc-server's endpoints which require timestamp and timezone.
func GetAgentCurrentTime() (time.Time, string) {
	return InAgentTimeZone(time.Now())
}

// InAgentTimeZone returns t in the time zone the agent's requests name, and that
// zone's IANA name.
func InAgentTimeZone(t time.Time) (time.Time, string) {
	location, name := agentLocation()

	return t.In(location), name
}

// FormatAgentTimestamp writes t as the agent writes ts=: in TimestampLayout, in the
// zone the agent's requests name.
func FormatAgentTimestamp(t time.Time) string {
	local, _ := InAgentTimeZone(t)

	return local.Format(TimestampLayout)
}

// ParseAgentTimestamp reads a time written as the agent writes ts=: in
// TimestampLayout, in the zone the agent's requests name.
func ParseAgentTimestamp(value string) (time.Time, error) {
	location, _ := agentLocation()

	return time.ParseInLocation(TimestampLayout, value, location)
}

// agentLocation returns the time zone the agent's requests name, and its IANA name.
func agentLocation() (*time.Location, string) {
	tz, err := tzlocal.RuntimeTZ()
	if err != nil {
		// if err, fallback to UTC
		return time.UTC, "UTC"
	}

	// The name can differ from the process's own zone: TZ=:/etc/localtime is named UTC.
	if location, err := time.LoadLocation(tz); err == nil {
		return location, tz
	}

	return time.Local, tz
}
