package capture

import (
	"os"
	"time"

	"yc-agent/internal/capture/executils"
	"yc-agent/internal/capture/postgres"
	"yc-agent/internal/config"
)

// NewPostgresSampler returns the M3 sampler for pg, whose cycles run every interval.
// fullCaptureStarted returns when the full capture running concurrently with the
// cycles started, zero while none runs.
func NewPostgresSampler(pg *config.Postgres, interval time.Duration, fullCaptureStarted func() time.Time) *postgres.Sampler {
	return postgres.NewSampler(postgresTarget(pg), postgres.SamplerOptions{
		Interval:           interval,
		YC360Version:       executils.SCRIPT_VERSION,
		Runner:             runnerName(),
		DeclaredOnDBHost:   pg.AgentOnDBHost,
		FullCaptureStarted: fullCaptureStarted,
	})
}

// runnerName names the machine the agent runs on. An unreadable hostname leaves it
// empty rather than guessing: the server uses it to tell when two runners sample one
// database, and a made-up name would hide that.
func runnerName() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}

	return name
}
