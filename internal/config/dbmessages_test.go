package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShortDurationDropsZeroUnits(t *testing.T) {
	for d, want := range map[time.Duration]string{
		2 * time.Hour:                      "2h",
		5 * time.Minute:                    "5m",
		90 * time.Minute:                   "1h30m",
		90 * time.Second:                   "1m30s",
		30 * time.Second:                   "30s",
		0:                                  "0s",
		2*time.Hour + 5*time.Second:        "2h0m5s",
		-5 * time.Second:                   "-5s",
		24 * time.Hour:                     "24h",
		time.Minute + 500*time.Millisecond: "1m0.5s",
	} {
		assert.Equal(t, want, ShortDuration(d))
	}
}

func TestMonitoringWindowMessagesNameTheFullCapture(t *testing.T) {
	t.Run("a missing captureDuration offers no -onlyCapture ceiling", func(t *testing.T) {
		p := validPostgres()
		p.CaptureDuration = nil

		_, err := p.ValidateForMonitoring()

		require.EqualError(t, err,
			"db.captureDuration is required: how long a full capture lasts, for example 2m (at most 2h)")
	})

	t.Run("a non-positive captureDuration names the ceiling without -onlyCapture", func(t *testing.T) {
		p := validPostgres()
		p.CaptureDuration = newDuration(0)

		_, err := p.ValidateForMonitoring()

		require.EqualError(t, err, "db.captureDuration is 0s - it must be positive (at most 2h)")
	})

	t.Run("an over-long captureDuration is cut for the full capture", func(t *testing.T) {
		m := validMySQL()
		m.CaptureDuration = newDuration(3 * time.Hour)

		warnings, err := m.ValidateForMonitoring()

		require.NoError(t, err)
		assert.Equal(t, []string{"db.captureDuration 3h exceeds the 2h maximum - a full capture will last 2h instead. " +
			"The window is a load commitment against a shared database."}, warnings)
	})

	t.Run("a frequency below the floor is raised for the full capture", func(t *testing.T) {
		p := validPostgres()
		p.Frequency = newDuration(2 * time.Second)

		warnings, err := p.ValidateForMonitoring()

		require.NoError(t, err)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "db.frequency 2s is below the 5s minimum - a full capture will sample every 5s instead.")
	})

	t.Run("a default frequency that meets the window says what a full capture will do", func(t *testing.T) {
		p := validPostgres()
		p.Frequency = nil

		warnings, err := p.ValidateForMonitoring()

		require.NoError(t, err)
		require.Equal(t, []string{"db.frequency is unset and defaults to 5m, which meets or exceeds " +
			"db.captureDuration (2m). A full capture, started when the yCrash server asks for one, will then " +
			"produce only the opening and closing samples of the normal-speed and expensive-speed files, " +
			"none in between; fast-speed files (pg_sessions.txt) are unaffected, sampled every 15s. " +
			"Set db.frequency (for example 30s) to sample the normal-speed files within the window."}, warnings)
	})

	t.Run("an explicit frequency that meets the window says it too", func(t *testing.T) {
		p := validPostgres()
		p.Frequency = newDuration(2 * time.Minute)

		warnings, err := p.ValidateForMonitoring()

		require.NoError(t, err)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "db.frequency (2m) meets or exceeds db.captureDuration (2m). "+
			"A full capture, started when the yCrash server asks for one, will then produce only")
	})

	t.Run("a run that uploads keeps its own wording", func(t *testing.T) {
		p := validPostgres()
		p.CaptureDuration = nil

		_, err := p.ValidateFor(false)

		require.EqualError(t, err,
			"db.captureDuration is required: how long to capture, for example 2m (at most 2h, or 24h with -onlyCapture)")
	})
}

func TestRequiredKeysSayWhatGoesThere(t *testing.T) {
	_, err := (&Postgres{DBTarget: DBTarget{Port: 5432}}).Validate()

	require.Error(t, err)
	assert.ErrorContains(t, err, "db.host is required: the database server's host name or address")
	assert.ErrorContains(t, err, "db.username is required: the database user to connect as")
}

func TestAgentOnDBHostWarningNamesWhatItDeclares(t *testing.T) {
	assert.Contains(t, agentOnDBHostWarning("db"),
		"cannot establish for itself that this machine is the database's machine")
}

func TestEngineAdviceSaysWhatToWrite(t *testing.T) {
	for _, value := range []string{"postgresql", "pg", "pgsql"} {
		assert.Equal(t, "write engine: postgres", engineAdvice(value))
	}

	assert.Equal(t, "it captures postgres and mysql - write engine: postgres or engine: mysql", engineAdvice("mariadb"))
}

func TestDBBlockHoldingOtherKindsIsDescribedInWords(t *testing.T) {
	for doc, want := range map[string]string{
		"options:\n  db: 5\n":          "db: (line 2) holds a number, but db: is a list",
		"options:\n  db: true\n":       "db: (line 2) holds true or false, but db: is a list",
		"options:\n  db:\n    - 5\n":   "db: (line 3) holds a number, not a target",
		"options:\n  db:\n    - [a]\n": "db: (line 3) holds a list, not a target",
		"options:\n  db:\n    -\n":     "db: (line 3) holds an empty value, not a target",
	} {
		_, err := decodeConfigText(doc)

		require.Error(t, err, doc)
		assert.ErrorContains(t, err, want)
		assert.NotContains(t, err.Error(), "!!")
	}
}
