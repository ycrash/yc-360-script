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
type Sampler struct {
	*dbcore.Sampler[Querier, Facts]

	sameHost        *dbcore.SameHostBlock[Querier, Facts]
	sameHostChecker *sameHostChecker
	logSettings     *errorLogSettings
}

// SamplerOptions is what an M3 sampler needs beyond its target.
type SamplerOptions struct {
	// Interval is the cycles' period.
	Interval time.Duration

	// YC360Version is the agent's version, written in the target block.
	YC360Version string

	// Runner names the machine the agent runs on.
	Runner string

	// DeclaredOnDBHost is the target's agentOnDbHost.
	DeclaredOnDBHost bool

	// FullCaptureStarted returns when the full capture running concurrently with the
	// cycles started, zero while none runs; nil where none can run.
	FullCaptureStarted func() time.Time
}

// NewSampler returns the sampler for t. Its monitor holds the connection from one
// cycle to the next.
func NewSampler(t Target, opts SamplerOptions) *Sampler {
	return newSampler(t, opts, nil, nil)
}

// newSampler is NewSampler with dial and inspect in place of Connect and the process
// table. ownStatements lists every statement a cycle sends.
func newSampler(t Target, opts SamplerOptions, dial dialFunc, inspect processLister) *Sampler {
	checker := &sameHostChecker{inspect: inspect}
	sameHost := &dbcore.SameHostBlock[Querier, Facts]{
		Runner:             opts.Runner,
		DeclaredOnDBHost:   opts.DeclaredOnDBHost,
		CheckSameHost:      (&m3SameHost{checker: checker}).check,
		FullCaptureStarted: opts.FullCaptureStarted,
	}
	directories := &dbcore.VolumeDirectories{}
	logSettings := &errorLogSettings{}
	instrumented := &cycleValue[string]{}
	digests := &m3DigestList{}

	core := &dbcore.Sampler[Querier, Facts]{
		Monitor:  newMonitor(t, dial),
		Source:   m3Source,
		Version:  m3Version,
		Interval: opts.Interval,
		Blocks: []dbcore.SampleBlock[Querier, Facts]{
			m3TargetBlock{target: t, yc360Version: opts.YC360Version},
			sameHost,
			// Cheapest first, so the deadline stops the digest list first; replica_status
			// last, since a SHOW past the client's time limit closes the connection.
			m3ServerBlock{directories: directories, errorLog: logSettings, instrumented: instrumented},
			&m3LogBlock{settings: logSettings},
			m3GlobalStatusBlock(),
			m3StatementTotalsBlock(),
			m3InnoDBMetricsBlock(),
			m3WaitInstrumentsBlock(),
			m3ThreadsCountsBlock(),
			m3HealthCheckBlock(),
			m3ThreadsByApplicationBlock(),
			m3DigestOverflowBlock(),
			m3DigestsBlock(digests),
			&m3DigestTextsBlock{list: digests},
			&m3OwnDigestsBlock{instrumented: instrumented},
			m3ReplicaStatusBlock{},
			&dbcore.HostVolumesBlock[Querier, Facts]{SameHost: sameHost, Directories: directories},
		},
	}

	return &Sampler{Sampler: core, sameHost: sameHost, sameHostChecker: checker, logSettings: logSettings}
}
