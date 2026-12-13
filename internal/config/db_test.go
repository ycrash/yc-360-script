package config

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const firstEntryHint = "starting with - id: <a name for this target>"

func TestDBBlockShapes(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{
			name:    "a bare key with no value",
			doc:     "version: \"1\"\noptions:\n  db:\n",
			wantErr: "db: lists no target - it takes one entry, " + firstEntryHint,
		},
		{
			name:    "an empty list",
			doc:     "version: \"1\"\noptions:\n  db: []\n",
			wantErr: "db: lists no target - it takes one entry, " + firstEntryHint,
		},
		{
			name: "a single target written without the list",
			doc: "version: \"1\"\noptions:\n  db:\n    engine: postgres\n    host: db-prod-01.internal\n" +
				"    username: ycrash_monitor\n",
			wantErr: "db: (line 4) holds one target written as keys, but db: is a list - write it as its one entry, " + firstEntryHint,
		},
		{
			name:    "a scalar",
			doc:     "version: \"1\"\noptions:\n  db: db-prod-01.internal\n",
			wantErr: "db: (line 3) holds a text value, but db: is a list - write the target as its one entry, " + firstEntryHint,
		},
		{
			name:    "an entry that is not a mapping",
			doc:     "version: \"1\"\noptions:\n  db:\n    - db-prod-01.internal\n",
			wantErr: "db: (line 4) holds a text value, not a target - write its one entry as keys, " + firstEntryHint,
		},
		{
			name: "two targets of different engines",
			doc: "version: \"1\"\noptions:\n  db:\n    - id: orders-primary\n      engine: postgres\n" +
				"    - id: inventory\n      engine: mysql\n    - host: db-c\n",
			wantErr: "db: lists 3 targets (orders-primary: postgres, inventory: mysql, no id: no engine) - " +
				"a run captures one; write a configuration file for each database and run the agent once for each",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := decodeConfigText(tt.doc)

			require.EqualError(t, err, "invalid configuration file db.yaml: "+tt.wantErr)
			assert.False(t, c.DBTargetConfigured(), "nothing in a refused block is read")
		})
	}

	t.Run("no db: key leaves the run without a database target", func(t *testing.T) {
		c := decodeConfig(t, "version: \"1\"\noptions:\n  k: test-key\n")

		assert.False(t, c.DBTargetConfigured())
		assert.Equal(t, "test-key", c.ApiKey)
	})
}

func TestDBEngineSelectsTheTarget(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		c := decodeConfig(t, "options:\n  db:\n    - id: orders\n      engine: postgres\n      host: db\n")

		require.NotNil(t, c.Postgres)
		assert.Nil(t, c.MySQL)
		assert.Equal(t, "db", c.Postgres.Host)
		assert.Equal(t, EnginePostgres, c.DBEngine())
	})

	t.Run("mysql", func(t *testing.T) {
		c := decodeConfig(t, "options:\n  db:\n    - id: orders\n      engine: mysql\n      host: db\n      database: orders\n")

		require.NotNil(t, c.MySQL)
		assert.Nil(t, c.Postgres)
		assert.Equal(t, "orders", c.MySQL.Database, "the shared keys decode inline")
		assert.Equal(t, EngineMySQL, c.DBEngine())
	})

	t.Run("written anywhere in the entry, in any case", func(t *testing.T) {
		c := decodeConfig(t, "options:\n  db:\n    - id: orders\n      host: db\n      engine: ' MySQL '\n")

		require.NotNil(t, c.MySQL)
	})

	t.Run("merged in from an anchor", func(t *testing.T) {
		c := decodeConfig(t, "shared: &shared\n  engine: postgres\n  username: u\noptions:\n  db:\n"+
			"    - <<: *shared\n      id: orders\n      host: db\n")

		require.NotNil(t, c.Postgres)
		assert.Equal(t, "u", c.Postgres.Username)
	})
}

func TestDBEngineIsRequiredAndKnown(t *testing.T) {
	tests := []struct {
		name, engine, wantErr string
	}{
		{
			name:    "missing",
			wantErr: "db.engine is required - the database this target runs: postgres or mysql",
		},
		{
			name:    "empty",
			engine:  "      engine:\n",
			wantErr: "db.engine (line 6) names no engine - write postgres or mysql",
		},
		{
			name:    "a list",
			engine:  "      engine: [postgres]\n",
			wantErr: "db.engine (line 6) names no engine - write postgres or mysql",
		},
		{
			name:    "an engine this agent does not capture",
			engine:  "      engine: oracle\n",
			wantErr: `db.engine "oracle" (line 6) is not an engine this agent captures - it captures postgres and mysql - write engine: postgres or engine: mysql`,
		},
		{
			name:    "another name for an engine it does",
			engine:  "      engine: postgresql\n",
			wantErr: `db.engine "postgresql" (line 6) is not an engine this agent captures - write engine: postgres`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := decodeConfigText("options:\n  db:\n    - id: orders\n      host: db\n      username: u\n" + tt.engine)

			require.EqualError(t, err, "invalid configuration file db.yaml: "+tt.wantErr,
				"a guessed engine would connect with the wrong driver; a skipped entry would leave no target")
			assert.False(t, c.DBTargetConfigured())
		})
	}
}

func TestDBEntryKeysAreCheckedAgainstItsEngine(t *testing.T) {
	t.Run("a key no engine takes, and one misspelt inside tls:", func(t *testing.T) {
		_, err := decodeConfigText(`options:
  db:
    - id: a
      engine: mysql
      host: db
      captureDuraton: 2m
      tls:
        verifyServerCertifcate: true
`)

		require.Error(t, err, "a dropped verifyServerCertificate: true would run unverified, without a word")
		assert.ErrorContains(t, err, "db.captureDuraton (line 6) is not a key a mysql target takes - its keys are "+
			"engine, id, host, port, database, username, password, tls, captureDuration, frequency, explain, agentOnDbHost")
		assert.ErrorContains(t, err, "db.tls.verifyServerCertifcate (line 8) is not a key tls: takes - its keys are "+
			"enabled, verifyServerCertificate, caFile, serverName")
	})

	t.Run("a key only another engine takes", func(t *testing.T) {
		_, err := decodeConfigText("options:\n  db:\n    - id: a\n      engine: mysql\n      host: db\n      sslmode: require\n")

		assert.ErrorContains(t, err, "db.sslmode (line 6) is not a key a mysql target takes")
	})

	t.Run("the same key is the engine's own under postgres", func(t *testing.T) {
		c := decodeConfig(t, "options:\n  db:\n    - id: a\n      engine: postgres\n      host: db\n      sslmode: require\n")

		_, err := c.Postgres.Validate()
		assert.ErrorContains(t, err, "db.sslmode is no longer accepted - use the tls: block",
			"refused by its value rule, which says what to write")
	})

	t.Run("keys merged from an anchor are checked too", func(t *testing.T) {
		c := decodeConfig(t, `defaults:
  tls: &tls
    verifyServerCertificate: true
  target: &target
    username: u
    captureDuration: 2m
options:
  db:
    - <<: *target
      id: a
      engine: mysql
      host: db
      tls: *tls
`)

		_, err := c.MySQL.Validate()
		require.NoError(t, err, "a merge key and an alias are YAML, not keys of the entry")
		assert.True(t, c.MySQL.TLSVerified())

		_, err = decodeConfigText(`defaults:
  target: &target
    username: u
    captureDuration: 2m
    tls: {verifyServerCertifcate: true}
options:
  db:
    - <<: *target
      id: a
      engine: mysql
      host: db
`)
		assert.ErrorContains(t, err, "db.tls.verifyServerCertifcate (line 5) is not a key tls: takes")
	})

	t.Run("a value of the wrong kind names its key, its line and what to write", func(t *testing.T) {
		tests := []struct{ name, key, want string }{
			{"a word for a port", "port: five", `db.port (line 5) must be a whole number, found "five"`},
			{"a list for a port", "port:\n        - 1", `db.port (line 5) must be a whole number, found a list`},
			{"a fraction for a port", "port: 54.5", `db.port (line 5) must be a whole number, found 54.5`},
			{"a word for a duration", "captureDuration: soon", `db.captureDuration (line 5) must be a length of time such as 2m, 30s or 1h30m, found "soon"`},
			{"a number for a duration", "frequency: 30", `db.frequency (line 5) must be a length of time such as 2m, 30s or 1h30m, found 30`},
			{"a word for true or false", "agentOnDbHost: maybe", `db.agentOnDbHost (line 5) must be true or false, found "maybe"`},
			{"a block for text", "host:\n        name: db", `db.host (line 5) must be text, found a block of keys`},
			{"false for the tls block", "tls: false", `db.tls (line 5) must be a block of keys (enabled, verifyServerCertificate, caFile, serverName), found false`},
			{"a word inside the tls block", "tls:\n        enabled: sure", `db.tls.enabled (line 6) must be true or false, found "sure"`},
			{"a list for the engine", "engine: [postgres]", ""},
		}

		for _, tt := range tests {
			if tt.want == "" {
				continue
			}

			t.Run(tt.name, func(t *testing.T) {
				_, err := decodeConfigText("options:\n  db:\n    - id: a\n      engine: postgres\n      " + tt.key + "\n")

				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.want)
				assert.NotContains(t, err.Error(), "!!", "no YAML tag in a refusal")
				assert.NotContains(t, err.Error(), "config.", "no Go type in a refusal")
			})
		}
	})

	t.Run("a value the decoder reads is not refused", func(t *testing.T) {
		c, err := decodeConfigText("options:\n  db:\n    - id: 42\n      engine: postgres\n      port: 5432.0\n" +
			"      agentOnDbHost: yes\n      frequency: 1m\n      database: 2024\n      password: 12345\n" +
			"      tls:\n        enabled: false\n")

		require.NoError(t, err)
		assert.Equal(t, 5432, c.Postgres.Port)
		assert.True(t, c.Postgres.AgentOnDBHost)
		assert.Equal(t, "42", c.Postgres.ID, "a number in a text key is read as its text")
		assert.Equal(t, "2024", c.Postgres.Database, "a number in a text key is read as its text")
		assert.Equal(t, "12345", c.Postgres.Password, "a number in a text key is read as its text")
	})
}

func TestDBEntryValueRulesAreTheEngines(t *testing.T) {
	entry := "options:\n  db:\n    - id: a\n      engine: %s\n      host: db\n      username: u\n" +
		"      captureDuration: 2m\n      explain: logged\n"

	c := decodeConfig(t, fmt.Sprintf(entry, EnginePostgres))
	_, err := c.Postgres.Validate()
	require.NoError(t, err, "postgres logs plans through auto_explain")

	c = decodeConfig(t, fmt.Sprintf(entry, EngineMySQL))
	_, err = c.MySQL.Validate()
	assert.ErrorContains(t, err, `db.explain is "logged" - MySQL has no auto_explain`)
}
