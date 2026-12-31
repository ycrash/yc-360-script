package capture

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

var unreadableLog = dbcore.LogState{
	Path: "/var/lib/postgresql/data/log/postgresql.log",
	Why:  "the agent cannot open /var/lib/postgresql/data/log/postgresql.log",
	Fix:  "Run the agent as the postgres OS user.",
}

func TestALogTheCaptureCouldNotReadIsAWarningOnTheDatabasesMachine(t *testing.T) {
	for _, onDBHost := range []string{dbcore.OnDBHostYes, dbcore.OnDBHostUnknown} {
		t.Run(onDBHost, func(t *testing.T) {
			logs := captureLogOutput(t)

			logUnreadServerLog("PostgreSQL server log", "This capture has none of the log's errors", onDBHost,
				unreadableLog, true)

			entries := logEntries(t, logs)
			require.Len(t, entries, 1)
			assert.Equal(t, "warn", entries[0].Level)
			assert.Equal(t, "The PostgreSQL server log was not read: the agent cannot open "+
				"/var/lib/postgresql/data/log/postgresql.log. This capture has none of the log's errors. "+
				"Run the agent as the postgres OS user.", entries[0].Message)
		})
	}
}

func TestALogTheCaptureCouldNotReadWithNothingToSuggestEndsAtWhatIsMissing(t *testing.T) {
	logs := captureLogOutput(t)

	logUnreadServerLog("MySQL error log", "This capture has only the latest deadlock", dbcore.OnDBHostYes,
		dbcore.LogState{Why: "the server's log settings could not be read"}, true)

	entries := logEntries(t, logs)
	require.Len(t, entries, 1)
	assert.Equal(t, "The MySQL error log was not read: the server's log settings could not be read. "+
		"This capture has only the latest deadlock.", entries[0].Message)
}

func TestALogOnAnotherMachineIsSaidPlainly(t *testing.T) {
	logs := captureLogOutput(t)

	logUnreadServerLog("PostgreSQL server log", "This capture has none of the log's errors", dbcore.OnDBHostNo,
		unreadableLog, true)

	entries := logEntries(t, logs)
	require.Len(t, entries, 1)
	assert.Equal(t, "info", entries[0].Level, "the log is out of the agent's reach, and nothing failed")
	assert.Equal(t, "The PostgreSQL server log was not read, since the agent does not run on the database's "+
		"machine. This capture has none of the log's errors.", entries[0].Message)
}

func TestALogTheCaptureReadOrNeverSampledIsNotMentioned(t *testing.T) {
	logs := captureLogOutput(t)

	logUnreadServerLog("PostgreSQL server log", "This capture has none of the log's errors", dbcore.OnDBHostYes,
		dbcore.LogState{Read: true, Path: "/log/a.log"}, true)
	logUnreadServerLog("PostgreSQL server log", "This capture has none of the log's errors", dbcore.OnDBHostYes,
		dbcore.LogState{}, false)

	assert.Empty(t, logs.String())
}
