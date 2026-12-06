package postgres

import (
	"context"
	"io"
	"path/filepath"
	"strings"

	"yc-agent/internal/capture/dbcore"
)

// m3ServerSettingsSQL reads the settings the server block writes, and where each was
// set. A setting the role may not read, or the server does not have, has no row.
const m3ServerSettingsSQL = `SELECT name, setting, source
  FROM pg_catalog.pg_settings
 WHERE name IN ('server_version_num', 'max_connections', 'superuser_reserved_connections',
                'reserved_connections', 'data_directory', 'logging_collector',
                'log_destination', 'log_directory', 'log_filename', 'log_timezone', 'lc_messages',
                'track_activities', 'compute_query_id', 'pg_stat_statements.track')`

// m3ServerSettings are the settings m3ServerSettingsSQL asks for, in its order.
var m3ServerSettings = []string{
	"server_version_num",
	"max_connections",
	"superuser_reserved_connections",
	"reserved_connections",
	"data_directory",
	"logging_collector",
	"log_destination",
	"log_directory",
	"log_filename",
	"log_timezone",
	"lc_messages",
	"track_activities",
	"compute_query_id",
	"pg_stat_statements.track",
}

// m3ServerStateSQL reads whether the server is a standby, and the two values that
// change when its counters restart.
const m3ServerStateSQL = `SELECT pg_is_in_recovery()                                     AS is_in_recovery,
       pg_postmaster_start_time()                              AS postmaster_start_time,
       (SELECT stats_reset FROM pg_catalog.pg_stat_bgwriter)   AS bgwriter_stats_reset,
       pg_has_role(current_user, 'pg_read_all_stats', 'USAGE') AS has_pg_read_all_stats`

var m3ServerStateTypes = []valueType{boolValue, timeValue, timeValue, boolValue}

// m3ServerBlock is the sample's pg_metadata_server block, one key a row. It tells the
// cycle's later reads whether the server is a standby, names the directories
// host_volumes measures, and the language the log block reads messages in, and keeps
// log_timezone for a full capture the cycles start.
type m3ServerBlock struct {
	facts       *m3CycleFacts
	directories *dbcore.VolumeDirectories
	language    *logLanguage
	logTimezone *string
}

// Info implements dbcore.SampleBlock.
func (m3ServerBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: "pg_metadata_server", NeedsConnection: true}
}

// Read runs the two statements, the second only where the first succeeded, and
// writes every key, empty where it was not read.
func (b m3ServerBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	var reads span

	settings, settingsErr := timed(c, &reads, func() ([][]string, error) {
		return readTable(ctx, c.Querier, m3ServerSettingsSQL, []valueType{textValue, textValue, textValue})
	})

	if settingsErr == nil {
		b.directories.Set(volumeDirectories(settings))

		if row, ok := findSetting(settings, "lc_messages"); ok {
			b.language.set(row[1], row[2])
		}

		if timezone, ok := settingValue(settings, "log_timezone"); ok {
			*b.logTimezone = timezone
		}
	}

	err := settingsErr

	var state []string

	if err == nil {
		var rows [][]string

		rows, err = timed(c, &reads, func() ([][]string, error) {
			return readTable(ctx, c.Querier, m3ServerStateSQL, m3ServerStateTypes)
		})

		if err == nil && len(rows) == 1 {
			state = rows[0]
		}
	}

	if state != nil && state[0] != "" {
		inRecovery := state[0] == "true"
		b.facts.forCycle(c).inRecovery = &inRecovery
	}

	header := dbcore.SampleHeader{
		Reads:  dbcore.Span{Start: reads.start, End: reads.end},
		Status: readStatus(err),
	}

	if err != nil {
		header.Fields = []dbcore.HeaderField{{Key: "error", Value: c.Sample.ErrorText(err)}}
	}

	fields := m3ServerFields(settings, state, settingsErr == nil)
	header.Rows = len(fields)

	return header, writeKeyValueBody(body, fields)
}

// m3ServerFields are the block's rows. settingsRead says whether the settings
// statement succeeded, so that settings_unavailable lists only what it lacked.
func m3ServerFields(settings [][]string, state []string, settingsRead bool) []field {
	values := make(map[string]string, len(settings))
	for _, row := range settings {
		values[row[0]] = row[1]
	}

	var unavailable []string

	if settingsRead {
		for _, name := range m3ServerSettings {
			if _, ok := values[name]; !ok {
				unavailable = append(unavailable, name)
			}
		}
	}

	if state == nil {
		state = make([]string, len(m3ServerStateTypes))
	}

	setting := func(name string) field { return field{name, values[name]} }

	return []field{
		setting("server_version_num"),
		setting("max_connections"),
		setting("superuser_reserved_connections"),
		setting("reserved_connections"),
		{"is_in_recovery", state[0]},
		{"postmaster_start_time", state[1]},
		{"bgwriter_stats_reset", state[2]},
		{"has_pg_read_all_stats", state[3]},
		setting("data_directory"),
		setting("logging_collector"),
		setting("log_destination"),
		setting("log_directory"),
		setting("log_filename"),
		setting("log_timezone"),
		setting("lc_messages"),
		setting("track_activities"),
		setting("compute_query_id"),
		setting("pg_stat_statements.track"),
		{"settings_unavailable", strings.Join(unavailable, ",")},
	}
}

// settingValue returns a setting's value from the settings read, false where it has no row.
func settingValue(settings [][]string, name string) (string, bool) {
	row, ok := findSetting(settings, name)
	if !ok {
		return "", false
	}

	return row[1], true
}

// findSetting returns a setting's row from the settings read: its name, value and source.
func findSetting(settings [][]string, name string) ([]string, bool) {
	for _, row := range settings {
		if row[0] == name {
			return row, true
		}
	}

	return nil, false
}

// volumeDirectories are the directories whose volumes host_volumes measures, as the
// settings name them: the data directory and its pg_wal, often a link to a volume of
// its own. None where the role may not read data_directory.
func volumeDirectories(settings [][]string) []dbcore.VolumeDirectory {
	dataDirectory, _ := settingValue(settings, "data_directory")
	if dataDirectory == "" {
		return nil
	}

	return []dbcore.VolumeDirectory{
		{Name: "data_directory", Path: dataDirectory},
		{Name: "wal", Path: filepath.Join(dataDirectory, "pg_wal")},
	}
}
