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
}

// NewSampler returns the sampler for t. Its monitor holds the connection from one
// cycle to the next.
func NewSampler(t Target, opts SamplerOptions) *Sampler {
	return newSampler(t, opts, nil, newProcessInspector)
}

// newSampler is NewSampler with connect and inspect replaced, for tests. A cycle also
// runs currentDatabaseSQL, sameHostFactsSQL and m3ExtensionSQL on the held connection,
// and the health check runs healthCheckSQL on connections of its own.
func newSampler(t Target, opts SamplerOptions, connect connectFunc,
	inspect func(updateProcessTitle string) processInspector,
) *Sampler {
	sameHost := m3SameHost{target: t, inspect: inspect}
	facts := &m3CycleFacts{}

	return &Sampler{
		Monitor:  newMonitor(t, connect),
		Source:   m3Source,
		Version:  m3Version,
		Interval: opts.Interval,
		Blocks: []dbcore.SampleBlock[RowQuerier, Facts]{
			m3TargetBlock{target: t, yc360Version: opts.YC360Version},
			&dbcore.SameHostBlock[RowQuerier, Facts]{
				Runner:           opts.Runner,
				DeclaredOnDBHost: opts.DeclaredOnDBHost,
				CheckSameHost:    sameHost.check,
			},
			// The reads of the database, the most expensive last.
			m3ServerBlock{facts: facts},
			m3DatabaseBlock(),
			m3ActivityCountsBlock(),
			m3LockWaitsBlock(),
			m3PreparedBlock(),
			m3HealthCheckBlock(),
			m3ByApplicationBlock(),
			m3SendersBlock(),
			m3ReplayBlock(facts),
			m3WALReceiverBlock(facts),
			m3SlotsBlock(),
			m3WALDirBlock{},
			m3StatementInfoBlock{facts: facts},
			m3StatementsBlock{facts: facts},
			&m3TextsBlock{facts: facts},
		},
	}
}
