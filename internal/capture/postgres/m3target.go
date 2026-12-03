package postgres

import (
	"context"
	"io"

	"yc-agent/internal/capture/dbcore"
)

// m3TargetSource is source= on the M3 sample's target block.
const m3TargetSource = "pg_metadata_target"

// m3TargetBlock is the target as configured, under pg_metadata.txt's keys. It needs
// no connection, so it is in every sample.
type m3TargetBlock struct {
	target       Target
	yc360Version string
}

func (m3TargetBlock) Info() dbcore.BlockInfo { return dbcore.BlockInfo{Source: m3TargetSource} }

func (b m3TargetBlock) Read(_ context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	fields := configuredTargetFields(withTarget(Metadata{
		AgentTS:      c.Sample.Now(),
		YC360Version: b.yc360Version,
	}, b.target))

	return dbcore.SampleHeader{Status: statusOK, Rows: len(fields)}, writeKeyValueBody(body, fields)
}
