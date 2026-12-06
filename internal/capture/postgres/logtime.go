package postgres

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	// The server names log_timezone from the IANA database, which a host without one, such
	// as a minimal container, lacks.
	_ "time/tzdata"
)

// entryDateTime is a time as %m, %t, csvlog and jsonlog write it: a date and a time,
// then the zone's abbreviation, or its offset where the zone has none.
var entryDateTime = regexp.MustCompile(
	`(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?) ([A-Za-z]+|[+-]\d{2}(?::?\d{2})?)\b`)

// entryEpoch is a time as %n writes it: seconds since the epoch, to the millisecond.
var entryEpoch = regexp.MustCompile(`(?:^|[^\d.])(\d{9,11})\.(\d{3})(?:$|[^\d.])`)

// prefixHasTime reports whether log_line_prefix writes each entry's time. An empty
// prefix writes none.
func prefixHasTime(prefix string) bool {
	for _, escape := range []string{"%m", "%t", "%n"} {
		if strings.Contains(prefix, escape) {
			return true
		}
	}

	return false
}

// timeOutcome is what parsing an entry's time came to.
type timeOutcome int

const (
	timeRead timeOutcome = iota

	// timeAbsent: the text carries no time.
	timeAbsent

	// timeZoneUnknown: the time is written in a zone this process could not load.
	timeZoneUnknown
)

// timestampParser parses the times log entries are written with, in log_timezone.
type timestampParser struct {
	// zone is log_timezone, nil where it could not be loaded.
	zone *time.Location

	// skip is how many dates a stderr prefix writes before the entry's own (%s, the
	// session's start). epoch: the prefix writes the entry's time only as %n.
	skip  int
	epoch bool
}

// newTimestampParser loads name, as log_timezone gives it. An empty or unknown name
// leaves the zone nil; offsets and epoch times are still parsed.
func newTimestampParser(name string) timestampParser {
	if name == "" {
		return timestampParser{}
	}

	zone, err := time.LoadLocation(name)
	if err != nil {
		return timestampParser{}
	}

	return timestampParser{zone: zone}
}

// forPrefix is p parsing stderr entries written under log_line_prefix prefix.
func (p timestampParser) forPrefix(prefix string) timestampParser {
	at := -1

	for _, escape := range []string{"%m", "%t"} {
		if i := strings.Index(prefix, escape); i >= 0 && (at < 0 || i < at) {
			at = i
		}
	}

	if at < 0 {
		p.epoch = strings.Contains(prefix, "%n")

		return p
	}

	p.skip = strings.Count(prefix[:at], "%s")

	return p
}

// parse finds the entry's time in text: a date and time, or else epoch seconds.
func (p timestampParser) parse(text string) (time.Time, timeOutcome) {
	if !p.epoch {
		if m := entryDateTime.FindAllStringSubmatch(text, p.skip+1); len(m) > p.skip {
			return p.dateTime(m[p.skip][1], m[p.skip][2])
		}
	}

	if m := entryEpoch.FindStringSubmatch(text); m != nil {
		seconds, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return time.Time{}, timeAbsent
		}

		millis, _ := strconv.Atoi(m[2])

		return time.UnixMilli(seconds*1000 + int64(millis)).UTC(), timeRead
	}

	return time.Time{}, timeAbsent
}

// dateTime parses wall in the zone abbreviation names: an offset as written, otherwise
// log_timezone, where the abbreviation picks between the two times of a repeated hour.
func (p timestampParser) dateTime(wall, abbreviation string) (time.Time, timeOutcome) {
	if offset, ok := parseOffset(abbreviation); ok {
		t, err := time.ParseInLocation(time.DateTime, wall, time.FixedZone(abbreviation, offset))
		if err != nil {
			return time.Time{}, timeAbsent
		}

		return t, timeRead
	}

	// UTC and GMT are offset 0 in any zone, as in entries written before log_timezone changed.
	zone := p.zone
	if abbreviation == "UTC" || abbreviation == "GMT" {
		zone = time.UTC
	}

	if zone == nil {
		return time.Time{}, timeZoneUnknown
	}

	t, err := time.ParseInLocation(time.DateTime, wall, zone)
	if err != nil {
		return time.Time{}, timeAbsent
	}

	if name, _ := t.Zone(); name == abbreviation {
		return t, timeRead
	}

	// Go reads a repeated hour as one of its two times; the abbreviation names which.
	for _, other := range []time.Time{t.Add(-time.Hour), t.Add(time.Hour)} {
		if name, _ := other.Zone(); name == abbreviation && other.Hour() == t.Hour() && other.Minute() == t.Minute() {
			return other, timeRead
		}
	}

	return t, timeRead
}

// parseOffset parses an offset written as +HH, +HHMM or +HH:MM, in seconds east of UTC.
func parseOffset(s string) (int, bool) {
	if len(s) < 3 || (s[0] != '+' && s[0] != '-') {
		return 0, false
	}

	digits := strings.ReplaceAll(s[1:], ":", "")
	if len(digits) != 2 && len(digits) != 4 {
		return 0, false
	}

	hours, err := strconv.Atoi(digits[:2])
	if err != nil {
		return 0, false
	}

	minutes := 0
	if len(digits) == 4 {
		if minutes, err = strconv.Atoi(digits[2:]); err != nil {
			return 0, false
		}
	}

	offset := hours*3600 + minutes*60
	if s[0] == '-' {
		offset = -offset
	}

	return offset, true
}
