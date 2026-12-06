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
// dbcore.Sampler), and keeps what its cycles last read for a full capture they start.
type Sampler struct {
	*dbcore.Sampler[RowQuerier, Facts]

	sameHost    *dbcore.SameHostBlock[RowQuerier, Facts]
	log         *m3LogBlock
	language    *logLanguage
	logTimezone *string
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
	return newSampler(t, opts, nil, newProcessInspector)
}

// newSampler is NewSampler with connect and inspect replaced, for tests. A cycle also
// runs currentDatabaseSQL, sameHostFactsSQL, m3ExtensionSQL, logSettingsSQL and the
// pg_current_logfile calls on the held connection, and the health check runs
// healthCheckSQL on connections of its own.
func newSampler(t Target, opts SamplerOptions, connect connectFunc,
	inspect func(updateProcessTitle string) processInspector,
) *Sampler {
	language := &logLanguage{}
	logTimezone := new(string)
	logBlock := newM3LogBlock(t.Username, language)
	check := m3SameHost{target: t, inspect: inspect, logDirect: logBlock.direct}
	sameHost := &dbcore.SameHostBlock[RowQuerier, Facts]{
		Runner:             opts.Runner,
		DeclaredOnDBHost:   opts.DeclaredOnDBHost,
		CheckSameHost:      check.check,
		FullCaptureStarted: opts.FullCaptureStarted,
	}
	facts := &m3CycleFacts{}
	directories := &dbcore.VolumeDirectories{}

	core := &dbcore.Sampler[RowQuerier, Facts]{
		Monitor:  newMonitor(t, connect),
		Source:   m3Source,
		Version:  m3Version,
		Interval: opts.Interval,
		Blocks: []dbcore.SampleBlock[RowQuerier, Facts]{
			m3TargetBlock{target: t, yc360Version: opts.YC360Version},
			sameHost,
			// The reads of the database, the most expensive last. The log block follows
			// the server's facts, whose lc_messages it redacts by, so that it reads the
			// settings naming the log before a deadline can stop the reads.
			m3ServerBlock{facts: facts, directories: directories, language: language, logTimezone: logTimezone},
			logBlock,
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
			&dbcore.HostVolumesBlock[RowQuerier, Facts]{SameHost: sameHost, Directories: directories},
		},
	}

	return &Sampler{Sampler: core, sameHost: sameHost, log: logBlock, language: language, logTimezone: logTimezone}
}
