//go:build e2e

package postgres

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestOnDemandConfigOthersCanReadIsRefused(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, serverOptions())
	config := writeConfig(t, dir, configFile{host: "127.0.0.1", port: harness.FreePort(t)})
	require.NoError(t, os.Chmod(filepath.Join(dir, config), 0o644))

	res := harness.Run(t, harness.Command{
		Bin: yc, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, srv.URL(), srv.APIKey()),
	})

	assert.NotEqual(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console,
		"Stopped before connecting to your database: other users on this machine can read the configuration file db.yaml.",
		"the console")
	assert.Contains(t, res.Console, "pulls it from the environment variable YC_PG_PASSWORD", "the console")
	assert.Contains(t, res.Console, "Currently, every user on this machine can read it (-rw-r--r--, mode 0644).", "the console")
	assert.Contains(t, res.Console, "\n    chmod 600 db.yaml\n", "the console")
	assert.NotContains(t, res.Console, "Usage of", "the console: no usage text around the fix")
	assert.NotContains(t, res.Console, "Run yc -h", "the console")
	assert.Empty(t, srv.Requests(), "requests to the server")
}

// goodConfig is a database config the agent accepts; each mistake changes one thing in it.
const goodConfig = `version: "1"
options:
  db:
    - id: e2e-db
      engine: postgres
      host: 127.0.0.1
      port: 5432
      username: yc_monitor
      password: ${YC_PG_PASSWORD}
      tls:
        enabled: false
      captureDuration: 30s
`

func TestOnDemandConfigMistakesAreRefusedWithWhatToWrite(t *testing.T) {
	t.Parallel()

	apiPort := strconv.Itoa(harness.FreePort(t))

	tests := []struct {
		name string
		// old and new change goodConfig.
		old, new string
		args     []string
		// want is what the refusal says.
		want []string
		// afterStartup is a refusal that comes after the agent's startup call to the
		// server, its only request.
		afterStartup bool
	}{
		{
			name: "sslmode",
			old:  "      tls:\n        enabled: false\n", new: "      sslmode: disable\n",
			want: []string{"db.sslmode is no longer accepted - use the tls: block: sslmode: disable is tls: {enabled: false}"},
		},
		{
			name: "a misspelled key",
			old:  "captureDuration:", new: "captureDuraton:",
			want: []string{
				"db.captureDuraton (line 12) is not a key a postgres target takes - its keys are " +
					"engine, id, host, port, database, username, password, tls, captureDuration,",
			},
		},
		{
			name: "one target written without the list",
			old:  "    - id: e2e-db\n      engine: postgres\n      host: 127.0.0.1\n      port: 5432\n      username: yc_monitor\n      password: ${YC_PG_PASSWORD}\n      tls:\n        enabled: false\n      captureDuration: 30s\n",
			new:  "    id: e2e-db\n    engine: postgres\n    host: 127.0.0.1\n    port: 5432\n    username: yc_monitor\n    password: ${YC_PG_PASSWORD}\n    tls:\n      enabled: false\n    captureDuration: 30s\n",
			want: []string{"db: (line 4) holds one target written as keys, but db: is a list - write it as its one entry, starting with - id: <a name for this target>"},
		},
		{
			name: "two targets",
			old:  "  db:\n", new: "  db:\n    - id: e2e-db-replica\n      engine: mysql\n      host: 127.0.0.2\n      username: yc_monitor\n      captureDuration: 30s\n",
			want: []string{"db: lists 2 targets (e2e-db-replica: mysql, e2e-db: postgres) - a run captures one; " +
				"write a configuration file for each database and run the agent once for each"},
		},
		{
			name: "no engine",
			old:  "      engine: postgres\n", new: "",
			want: []string{"db.engine is required - the database this target runs: postgres or mysql"},
		},
		{
			name: "an engine this agent does not capture",
			old:  "      engine: postgres\n", new: "      engine: oracle\n",
			want: []string{`db.engine "oracle" (line 5) is not an engine this agent captures - it captures postgres and mysql - write engine: postgres or engine: mysql`},
		},
		{
			name: "a postgres: block, which db: replaced",
			old:  "  db:\n    - id: e2e-db\n      engine: postgres\n", new: "  postgres:\n    - id: e2e-db\n",
			want: []string{"options.postgres (line 3) is not a key the configuration file takes - " +
				"write the target under options: as db:, a list of one target: - id: <a name for this target>, then engine: postgres and its other keys beside it"},
		},
		{
			name: "no id",
			old:  "    - id: e2e-db\n      engine: postgres\n", new: "    - engine: postgres\n",
			want: []string{"db.id is required: a name for this database, for example orders-primary"},
		},
		{
			name: "no captureDuration",
			old:  "      captureDuration: 30s\n", new: "",
			want: []string{"db.captureDuration is required: how long to capture, for example 2m"},
		},
		{
			name: "caFile without TLS",
			old:  "        enabled: false\n", new: "        enabled: false\n        caFile: ca.crt\n",
			want: []string{"db.tls.caFile has no effect when tls.enabled is false - remove it, or enable TLS"},
		},
		{
			name: "a databases list",
			old:  "options:\n", new: "options:\n  databases: []\n",
			want: []string{"options.databases (line 3) is not a key the configuration file takes - write the database under options: as db:, a list of one target: - id: <a name for this target>, then engine: postgres or mysql and its other keys beside it"},
		},
		{
			name: "a password variable that is not set",
			old:  "password: ${YC_PG_PASSWORD}", new: "password: ${YC_PG_PASSWORD_NOT_SET}",
			want: []string{
				"Stopped before connecting to your database: the environment variable YC_PG_PASSWORD_NOT_SET is not set.",
				"\n    export YC_PG_PASSWORD_NOT_SET='<your-password>'\n",
			},
		},
		{
			name: "explain: true",
			old:  "      captureDuration: 30s\n", new: "      captureDuration: 30s\n      explain: true\n",
			want: []string{`db.explain is "true" - it takes "logged" or "all"; omit the key to capture no plans`},
		},
		{
			name: "the block at the top level, not under options:",
			old:  "options:\n  db:\n", new: "db:\n",
			want: []string{"db (line 2) is at the top level of the configuration file - move it under options"},
		},
		{
			name:         "-p",
			args:         []string{"-p", "1"},
			want:         []string{"A db: block and an application target can not run together - the database capture is a separate run."},
			afterStartup: true,
		},
		{
			name:         "-port",
			args:         []string{"-port", apiPort},
			want:         []string{"A db: block and an application target can not run together - the database capture is a separate run."},
			afterStartup: true,
		},
		{
			name: "processTokens under -m3",
			old:  "options:\n", new: "options:\n  processTokens: [java]\n",
			args:         []string{"-m3"},
			want:         []string{"A db: block and an application target can not run together - the database capture is a separate run."},
			afterStartup: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := harness.TestDir(t)
			srv := harness.StartServer(t, dir, serverOptions())

			config := goodConfig
			if tt.old != "" {
				require.Equal(t, 1, strings.Count(config, tt.old), "the text the case changes")
				config = strings.Replace(config, tt.old, tt.new, 1)
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "db.yaml"), []byte(config), 0o600))

			res := harness.Run(t, harness.Command{
				Bin: yc, Dir: dir, Env: []string{passwordEnv},
				Args: append(captureArgs("db.yaml", srv.URL(), srv.APIKey()), tt.args...),
			})

			assert.NotEqual(t, 0, res.ExitCode, "exit code")
			for _, want := range tt.want {
				assert.Contains(t, res.Console, want, "the console")
			}
			assert.NotContains(t, res.Console, "Usage of", "the console: no list of arguments around the refusal")

			if !tt.afterStartup {
				assert.Empty(t, srv.Requests(), "requests to the server")

				return
			}

			for _, r := range srv.Requests() {
				assert.Equal(t, string(fakeserver.Attendance)+" startup", r.Path+" "+r.Query.Get("type"),
					"the only request to the server")
			}
		})
	}
}
