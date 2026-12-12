package capture

import (
	"time"

	"yc-agent/internal/capture/executils"
	"yc-agent/internal/capture/mysql"
	"yc-agent/internal/config"
)

// MySQLM3DataType is dt= on the upload of the M3 sample, mysql.M3FileName.
const MySQLM3DataType = "myM3"

// NewMySQLSampler returns the M3 sampler for my, whose cycles run every interval.
// fullCaptureStarted returns when the full capture running concurrently with the
// cycles started, zero while none runs.
func NewMySQLSampler(my *config.MySQL, interval time.Duration, fullCaptureStarted func() time.Time) *mysql.Sampler {
	return mysql.NewSampler(mysqlTarget(my), mysql.SamplerOptions{
		Interval:           interval,
		YC360Version:       executils.SCRIPT_VERSION,
		Runner:             runnerName(),
		DeclaredOnDBHost:   my.AgentOnDBHost,
		FullCaptureStarted: fullCaptureStarted,
	})
}
