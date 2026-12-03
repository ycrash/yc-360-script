package postgres

import (
	"time"

	"yc-agent/internal/capture/dbcore"
)

// M3FileName is the M3 sample's file name, and m3Source its source=.
const M3FileName = "pg_m3.txt"

const m3Source = "pg_m3"

// m3Version is v= on every line of the M3 sample.
const m3Version = 1

// Sampler writes one PostgreSQL target's M3 sample, a file per cycle (see
// dbcore.Sampler).
type Sampler = dbcore.Sampler[RowQuerier, Facts]

// NewSampler returns the sampler for t, whose cycles come every interval. Its monitor
// holds the connection from one cycle to the next.
func NewSampler(t Target, interval time.Duration) *Sampler {
	return newSampler(t, interval, nil)
}

// newSampler is NewSampler with connect in place of Connect, for tests.
func newSampler(t Target, interval time.Duration, connect connectFunc) *Sampler {
	return &Sampler{
		Monitor:  newMonitor(t, connect),
		Source:   m3Source,
		Version:  m3Version,
		Interval: interval,
	}
}
