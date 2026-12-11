package mysql

import (
	"time"

	"yc-agent/internal/capture/dbcore"
)

// M3FileName is the M3 sample's file name, and m3Source its source=.
const M3FileName = "my_m3.txt"

const m3Source = "my_m3"

// m3Version is v= on every line of the M3 sample.
const m3Version = 1

// Sampler writes one MySQL target's M3 sample, a file per cycle (see dbcore.Sampler).
type Sampler = dbcore.Sampler[Querier, Facts]

// SamplerOptions is what an M3 sampler needs beyond its target.
type SamplerOptions struct {
	// Interval is the cycles' period.
	Interval time.Duration
}

// NewSampler returns the sampler for t. Its monitor holds the connection from one
// cycle to the next.
func NewSampler(t Target, opts SamplerOptions) *Sampler {
	return newSampler(t, opts, nil)
}

// newSampler is NewSampler with dial in place of Connect, for tests.
func newSampler(t Target, opts SamplerOptions, dial dialFunc) *Sampler {
	return &Sampler{
		Monitor:  newMonitor(t, dial),
		Source:   m3Source,
		Version:  m3Version,
		Interval: opts.Interval,
	}
}
