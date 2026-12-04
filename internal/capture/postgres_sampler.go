package capture

import (
	"os"
	"time"

	"yc-agent/internal/capture/executils"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/config"
)

// NewPostgresSampler returns the M3 sampler for pg, whose cycles run every interval.
func NewPostgresSampler(pg *config.Postgres, interval time.Duration) *postgres.Sampler {
	return postgres.NewSampler(postgresTarget(pg), postgres.SamplerOptions{
		Interval:         interval,
		YC360Version:     executils.SCRIPT_VERSION,
		Runner:           runnerName(),
		DeclaredOnDBHost: pg.AgentOnDBHost,
	})
}

// runnerName names the machine the runner-health and disk figures describe. An
// unreadable hostname leaves it empty rather than guessing: the server uses it to
// spot two runners polling one database, and a made-up name would hide that.
func runnerName() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}

	return name
}
