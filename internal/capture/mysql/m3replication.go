package mysql

import (
	"context"
	"io"

	"yc-agent/internal/capture/dbcore"
)

// m3ReplicaStatusColumns are the six replica status columns the block writes, as 8.0.22
// and later name them; m3SlaveStatusColumns as older servers do.
var (
	m3ReplicaStatusColumns = []string{
		"Channel_Name", "Seconds_Behind_Source", "Replica_IO_Running", "Replica_SQL_Running", "Last_IO_Errno",
		"Last_SQL_Errno",
	}
	m3SlaveStatusColumns = []string{
		"Channel_Name", "Seconds_Behind_Master", "Slave_IO_Running", "Slave_SQL_Running", "Last_IO_Errno",
		"Last_SQL_Errno",
	}
)

// m3ReplicaStatusSource is the replica status block's source=, and its statement in
// RunState.Refused.
const m3ReplicaStatusSource = "replica_status"

// m3ReplicaStatusBlock is the sample's replica_status block, one row per channel. Its
// SHOW is bounded only by the client's time limit, which closes the connection.
type m3ReplicaStatusBlock struct{}

// Info implements dbcore.SampleBlock.
func (m3ReplicaStatusBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: m3ReplicaStatusSource, NeedsConnection: true}
}

// NeedsConnection implements dbcore.ConditionalReadBlock.
func (b m3ReplicaStatusBlock) NeedsConnection(c MonitorCycle) bool {
	return b.queryFor(c).NeedsConnection(c)
}

// Read runs the statement the server's version takes and writes six of its columns, as
// that server names them.
func (b m3ReplicaStatusBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	return b.queryFor(c).Read(ctx, c, body)
}

// queryFor is the read for the cycle's server: SHOW SLAVE STATUS and its column names
// on a server older than 8.0.22, SHOW REPLICA STATUS on any other.
func (m3ReplicaStatusBlock) queryFor(c MonitorCycle) m3QueryBlock {
	version := c.Sample.Engine.Version

	columns := m3ReplicaStatusColumns
	if usesShowSlaveStatus(version) {
		columns = m3SlaveStatusColumns
	}

	return m3QueryBlock{
		source:  m3ReplicaStatusSource,
		query:   replicaStatusSQL(version),
		columns: columns,
		fields:  []dbcore.HeaderField{kv("replication_covered", mechanismAsync)},
	}
}
