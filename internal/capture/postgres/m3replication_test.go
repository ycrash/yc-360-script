package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSamplerWALDirPrivilegeUnread(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3WALDirPrivilegeSQL] = fakeAnswer{err: statementTimedOut()}

	header, body, ok := sampleBlockOf(t, sampleWith(t, conn), "pg_ls_waldir")
	require.True(t, ok)

	assert.Equal(t, statusTimeout, header["status"])
	assert.NotContains(t, header, "reason", "a privilege not read is not a refusal")
	assert.Equal(t, "ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", header["error"])
	assert.Len(t, body, 1)
	assert.NotContains(t, conn.ran, m3WALDirSQL)
}

func TestSamplerWALDirReadFails(t *testing.T) {
	conn := newFakeM3Conn()
	conn.answers[m3WALDirSQL] = fakeAnswer{err: statementTimedOut()}

	header, body, ok := sampleBlockOf(t, sampleWith(t, conn), "pg_ls_waldir")
	require.True(t, ok)

	assert.Equal(t, statusTimeout, header["status"])
	assert.Equal(t, "0", header["rows"])
	assert.Len(t, body, 1)
	assert.NotEmpty(t, header["start_ts"], "both statements are timed")
}
