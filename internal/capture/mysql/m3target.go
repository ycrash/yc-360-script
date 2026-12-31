package mysql

import (
	"context"
	"io"

	"yc-agent/internal/capture/dbcore"
)

// m3TargetSource is source= on the M3 sample's target block.
const m3TargetSource = "my_metadata_target"

// m3TargetBlock is the target as configured, under my_metadata.txt's keys. It needs
// no connection, so it is in every sample.
type m3TargetBlock struct {
	target       Target
	yc360Version string
}

func (m3TargetBlock) Info() dbcore.BlockInfo { return dbcore.BlockInfo{Source: m3TargetSource} }

func (b m3TargetBlock) Read(_ context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	m := targetMetadata(b.target, c.Sample.Now())
	m.YC360Version = b.yc360Version

	fields := configuredTargetFields(m)

	return dbcore.SampleHeader{Status: dbcore.StatusOK, Rows: len(fields)}, dbcore.WriteKeyValueBody(body, fields)
}
