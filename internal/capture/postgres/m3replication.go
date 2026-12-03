package postgres

import (
	"context"
	"io"

	"yc-agent/internal/capture/dbcore"
)

// m3SendersSQL reads each WAL sender's lag. On a standby, which can feed others, the
// lag is measured from the greater of the WAL received and replayed.
const m3SendersSQL = `SELECT pid,
       application_name,
       host(client_addr)                                       AS client_addr,
       state,
       extract(epoch FROM replay_lag)::float8                  AS replay_lag_seconds,
       pg_wal_lsn_diff(CASE WHEN pg_is_in_recovery()
                            THEN greatest(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn())
                            ELSE pg_current_wal_lsn() END,
                       replay_lsn)                             AS lag_bytes
  FROM pg_catalog.pg_stat_replication
 ORDER BY pid`

var m3SendersColumns = []column{
	{"pid", intValue},
	{"application_name", textValue},
	{"client_addr", textValue},
	{"state", textValue},
	{"replay_lag_seconds", floatValue},
	{"lag_bytes", textValue},
}

// m3ReplaySQL reads a standby's replay position and how long ago it last replayed a
// transaction, 0 when it has replayed everything it received.
const m3ReplaySQL = `SELECT pg_last_wal_receive_lsn()       AS receive_lsn,
       pg_last_wal_replay_lsn()        AS replay_lsn,
       pg_last_xact_replay_timestamp() AS last_xact_replay_timestamp,
       CASE WHEN pg_last_wal_receive_lsn() <= pg_last_wal_replay_lsn() THEN 0
            ELSE extract(epoch FROM clock_timestamp() - pg_last_xact_replay_timestamp())::float8
       END                             AS replay_delay_seconds`

var m3ReplayColumns = []column{
	{"receive_lsn", textValue},
	{"replay_lsn", textValue},
	{"last_xact_replay_timestamp", timeValue},
	{"replay_delay_seconds", floatValue},
}

// m3WALReceiverSQL reads a standby's link to its upstream; no row means it has none.
const m3WALReceiverSQL = `SELECT status,
       sender_host,
       sender_port,
       latest_end_lsn,
       last_msg_receipt_time,
       extract(epoch FROM clock_timestamp() - last_msg_receipt_time)::float8 AS last_msg_age_seconds
  FROM pg_catalog.pg_stat_wal_receiver`

var m3WALReceiverColumns = []column{
	{"status", textValue},
	{"sender_host", textValue},
	{"sender_port", intValue},
	{"latest_end_lsn", textValue},
	{"last_msg_receipt_time", timeValue},
	{"last_msg_age_seconds", floatValue},
}

// m3SlotsSQL reads each replication slot and the WAL it holds back, measured on a
// standby as m3SendersSQL measures lag.
const m3SlotsSQL = `SELECT slot_name, slot_type, active, wal_status,
       pg_wal_lsn_diff(CASE WHEN pg_is_in_recovery()
                            THEN greatest(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn())
                            ELSE pg_current_wal_lsn() END,
                       restart_lsn)                            AS retained_bytes
  FROM pg_catalog.pg_replication_slots
 ORDER BY slot_name`

var m3SlotsColumns = []column{
	{"slot_name", textValue},
	{"slot_type", textValue},
	{"active", boolValue},
	{"wal_status", textValue},
	{"retained_bytes", textValue},
}

func m3SendersBlock() m3QueryBlock {
	return m3QueryBlock{source: "pg_stat_replication", sql: m3SendersSQL, columns: m3SendersColumns}
}

func m3ReplayBlock(facts *m3CycleFacts) m3QueryBlock {
	return m3QueryBlock{
		source:      "pg_wal_replay",
		sql:         m3ReplaySQL,
		columns:     m3ReplayColumns,
		standbyOnly: true,
		facts:       facts,
	}
}

func m3WALReceiverBlock(facts *m3CycleFacts) m3QueryBlock {
	return m3QueryBlock{
		source:      "pg_stat_wal_receiver",
		sql:         m3WALReceiverSQL,
		columns:     m3WALReceiverColumns,
		standbyOnly: true,
		facts:       facts,
	}
}

func m3SlotsBlock() m3QueryBlock {
	return m3QueryBlock{source: "pg_replication_slots", sql: m3SlotsSQL, columns: m3SlotsColumns}
}

// m3WALDirPrivilegeSQL asks before pg_ls_waldir() is called, so a role that may not
// call it leaves no refusal in the server's log.
const m3WALDirPrivilegeSQL = `SELECT has_function_privilege(current_user, 'pg_ls_waldir()', 'EXECUTE')`

// m3WALDirSQL sums the WAL directory's files.
const m3WALDirSQL = `SELECT count(*) AS wal_files, coalesce(sum(size), 0) AS wal_bytes
  FROM pg_ls_waldir()`

var m3WALDirColumns = []column{
	{"wal_files", intValue},
	{"wal_bytes", textValue},
}

// m3WALDirBlock is the sample's pg_ls_waldir block: the WAL directory's size, where
// the role may call the function.
type m3WALDirBlock struct{}

// Info implements dbcore.SampleBlock.
func (m3WALDirBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: "pg_ls_waldir", NeedsConnection: true}
}

// Read asks for the privilege, then reads. A role without it gets no rows and
// reason=permission_denied.
func (m3WALDirBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	var reads span

	allowed, err := timed(c, &reads, func() ([][]string, error) {
		return readTable(ctx, c.Querier, m3WALDirPrivilegeSQL, []valueType{boolValue})
	})

	var (
		cells  [][]string
		fields []dbcore.HeaderField
	)

	if err == nil {
		if len(allowed) == 1 && allowed[0][0] == "true" {
			cells, err = timed(c, &reads, func() ([][]string, error) {
				return readTable(ctx, c.Querier, m3WALDirSQL, columnTypes(m3WALDirColumns))
			})
		} else {
			fields = []dbcore.HeaderField{{Key: "reason", Value: reasonPermissionDenied}}
		}
	}

	if err != nil {
		fields = []dbcore.HeaderField{{Key: "error", Value: c.Sample.ErrorText(err)}}
	}

	return dbcore.SampleHeader{
		Reads:  dbcore.Span{Start: reads.start, End: reads.end},
		Status: readStatus(err),
		Rows:   len(cells),
		Fields: fields,
	}, writeRows(body, columnNames(m3WALDirColumns), cells)
}
