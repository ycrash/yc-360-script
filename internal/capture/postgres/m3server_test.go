package postgres

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestM3ServerSettingsAreTheStatementsOwn(t *testing.T) {
	var asked []string

	for _, match := range regexp.MustCompile(`'([a-z_.]+)'`).FindAllStringSubmatch(m3ServerSettingsSQL, -1) {
		asked = append(asked, match[1])
	}

	assert.Equal(t, asked, m3ServerSettings)
}

func TestSamplerServerBlockNamesTheSettingsWithNoRow(t *testing.T) {
	conn := newFakeM3Conn()

	settings := m3Settings()
	delete(settings, "reserved_connections")
	delete(settings, "pg_stat_statements.track")
	conn.answers[m3ServerSettingsSQL] = fakeAnswer{rows: settingRows(settings)}

	_, body, ok := sampleBlockOf(t, sampleWith(t, conn), "pg_metadata_server")
	require.True(t, ok)

	assert.Contains(t, body, "reserved_connections,")
	assert.Contains(t, body, "pg_stat_statements.track,")
	assert.Contains(t, body, `settings_unavailable,"reserved_connections,pg_stat_statements.track"`)
}

func TestSamplerServerStateUnread(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3ServerStateSQL] = fakeAnswer{err: statementTimedOut()}

	file := sampleWith(t, conn)

	header, body, ok := sampleBlockOf(t, file, "pg_metadata_server")
	require.True(t, ok)

	assert.Equal(t, statusTimeout, header["status"])
	assert.Equal(t, "ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", header["error"])
	assert.Equal(t, "19", header["rows"], "every key is written, empty where it was not read")
	assert.Contains(t, body, "server_version_num,170004", "the settings were read")
	assert.Contains(t, body, "is_in_recovery,")
	assert.Contains(t, body, "has_pg_read_all_stats,")
	assert.Contains(t, body, "settings_unavailable,")
}

func TestSamplerServerSettingsUnread(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers = standbyAnswers()
	conn.answers[m3ServerSettingsSQL] = fakeAnswer{err: statementTimedOut()}

	file := sampleWith(t, conn)

	header, body, ok := sampleBlockOf(t, file, "pg_metadata_server")
	require.True(t, ok)

	assert.Equal(t, statusTimeout, header["status"])
	assert.Contains(t, body, "server_version_num,")
	assert.Contains(t, body, "settings_unavailable,", "not read, so it lists nothing")
	assert.NotContains(t, conn.ran, m3ServerStateSQL, "a block stops at its first failed statement")
	assert.NotContains(t, file, " source=pg_wal_replay ", "whether the server is a standby was not read")
}
