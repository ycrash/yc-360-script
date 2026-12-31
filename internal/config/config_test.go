package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestConfig(t *testing.T) {
	t.Run("encode", func(t *testing.T) {
		c := &Config{
			Version: "1",
			Options: Options{
				Pid:            "0",
				ApiKey:         "buggycompany@00000000-0000-0000-0000-000000000000",
				Server:         "https://test.gceasy.io",
				AppName:        "aps",
				HeapDump:       true,
				HeapDumpPath:   "",
				ThreadDumpPath: "",
				GCPath:         "",
				JavaHomePath:   "",

				Commands: []Command{
					{
						UrlParams: "vmstat",
						Cmd:       "vmstat",
					},
					{
						UrlParams: "pidstat",
						Cmd:       "pidstat",
					},
				},
			},
		}
		out, err := yaml.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		t.Log(string(out))
	})

	// https://tier1app.atlassian.net/browse/GCEA-1781
	// https://tier1app.atlassian.net/browse/GCEA-1782
	t.Run("ParseArgs", func(t *testing.T) {
		args := []string{"yc", "-c", "testdata/config.yaml", "-s", "https://test.gceasy.io"}
		err := ParseFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		if GlobalConfig.ApiKey != "buggycompany@00000000-0000-0000-0000-000000000000" {
			t.Fatalf("expect %s == buggycompany@00000000-0000-0000-0000-000000000000", GlobalConfig.ApiKey)
		}
		if GlobalConfig.Server != "https://test.gceasy.io" {
			t.Fatalf("expect %s == https://test.gceasy.io", GlobalConfig.Server)
		}
		if len(GlobalConfig.ProcessTokens) != 2 || GlobalConfig.ProcessTokens[0] != "uploadDir" || GlobalConfig.ProcessTokens[1] != "buggyApp" {
			t.Fatal("valid processTokens")
		}
	})

	t.Run("Parse Cmd Args", func(t *testing.T) {
		args := []string{"yc", "-urlParams", "tp=pidstat", "-cmd", "pidstat", "-urlParams", "tp=vmstat", "-cmd", "vmstat"}
		err := ParseFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		t.Log(GlobalConfig)
		command := GlobalConfig.Commands[0]
		if command.UrlParams != "tp=pidstat" {
			t.Fatalf("expect %s == 'tp=pidstat'", command.UrlParams)
		}
		if command.Cmd != "pidstat" {
			t.Fatalf("expect %s == 'pidstat'", command.Cmd)
		}

		command = GlobalConfig.Commands[1]
		if command.UrlParams != "tp=vmstat" {
			t.Fatalf("expect %s == 'tp=vmstat'", command.UrlParams)
		}
		if command.Cmd != "vmstat" {
			t.Fatalf("expect %s == 'vmstat'", command.Cmd)
		}
	})

	t.Run("Parse verifySSL flag", func(t *testing.T) {
		args := []string{"yc", "-verifySSL", "false"}
		err := ParseFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		if GlobalConfig.VerifySSL {
			t.Fail()
		}
		t.Log(GlobalConfig)
	})

	t.Run("ParseArgs", func(t *testing.T) {
		args := []string{"yc", "-c", "testdata/config.yaml", "-verifySSL", "false"}
		err := ParseFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		if GlobalConfig.VerifySSL {
			t.Fail()
		}
		if GlobalConfig.ApiKey != "buggycompany@00000000-0000-0000-0000-000000000000" {
			t.Fatalf("expect %s == buggycompany@00000000-0000-0000-0000-000000000000", GlobalConfig.ApiKey)
		}
		if GlobalConfig.Server != "http://test.abc.io" {
			t.Fatalf("expect %s == http://test.abc.io", GlobalConfig.Server)
		}
	})

	t.Run("ParseAPArgs", func(t *testing.T) {
		args := []string{"yc", "-m3Frequency", "5m", "-processTokens", "abc", "-processTokens", "cba", "-m3"}
		err := ParseFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		if !GlobalConfig.M3 {
			t.Fail()
		}
		if len(GlobalConfig.ProcessTokens) != 2 {
			t.Fail()
		}
		if GlobalConfig.M3Frequency != Duration(5*time.Minute) {
			t.Fail()
		}
	})

	t.Run("Parse appRuntime override with equals", func(t *testing.T) {
		originalConfig := GlobalConfig
		defer func() {
			GlobalConfig = originalConfig
		}()

		GlobalConfig = defaultConfig()
		args := []string{"yc", "-appRuntime=dotnet"}
		require.NoError(t, ParseFlags(args))
		assert.Equal(t, "dotnet", GlobalConfig.AppRuntime)
	})

	t.Run("Parse appRuntime override with space", func(t *testing.T) {
		originalConfig := GlobalConfig
		defer func() {
			GlobalConfig = originalConfig
		}()

		GlobalConfig = defaultConfig()
		args := []string{"yc", "-appRuntime", "java"}
		require.NoError(t, ParseFlags(args))
		assert.Equal(t, "java", GlobalConfig.AppRuntime)
	})

	t.Run("GetAppRuntime uses override before autodetect", func(t *testing.T) {
		originalConfig := GlobalConfig
		defer func() {
			GlobalConfig = originalConfig
		}()

		GlobalConfig = defaultConfig()
		GlobalConfig.AppRuntime = "dotnet"
		assert.Equal(t, "dotnet", GetAppRuntime(12345))

		GlobalConfig.AppRuntime = "java"
		assert.Equal(t, "java", GetAppRuntime(12345))
	})

	t.Run("should return helpful error for malformed YAML", func(t *testing.T) {
		// The space-issue.yaml has intentional formatting problems (inconsistent indentation)
		// This test verifies that the parser returns a helpful error message
		args := []string{"yc", "-c", "testdata/space-issue.yaml"}
		err := ParseFlags(args)

		// Should return an error for malformed YAML
		if err == nil {
			t.Fatal("expected error for malformed YAML file, got nil")
		}

		// Error message should include the file path for context
		errMsg := err.Error()
		if !strings.Contains(errMsg, "space-issue.yaml") {
			t.Errorf("error message should include file path, got: %s", errMsg)
		}

		// Error message should include line number from YAML parser
		if !strings.Contains(errMsg, "line") {
			t.Errorf("error message should include line number, got: %s", errMsg)
		}
	})
}

func TestParseFlagsRefusesADatabaseWrittenOutsideOptionsDB(t *testing.T) {
	tests := []struct {
		name, doc, want, write string
	}{
		{
			name:  "a databases: list at the top level",
			doc:   "version: \"1\"\ndatabases:\n  - engine: postgres\n    host: 127.0.0.1\noptions:\n  m3Frequency: 1m\n",
			want:  ": databases (line 2) is not a key the configuration file takes",
			write: "write the database under options: as db:, a list of one target: - id: <a name for this target>, then engine: postgres or mysql and its other keys beside it",
		},
		{
			name:  "a databases: list under options",
			doc:   "version: \"1\"\noptions:\n  m3Frequency: 1m\n  databases:\n    - engine: postgres\n      host: 127.0.0.1\n",
			want:  "options.databases (line 4) is not a key the configuration file takes",
			write: "write the database under options: as db:",
		},
		{
			name:  "a databases: list merged into options",
			doc:   "version: \"1\"\nshared: &shared\n  databases:\n    - engine: postgres\noptions:\n  <<: *shared\n  m3Frequency: 1m\n",
			want:  "options.databases (line 3) is not a key the configuration file takes",
			write: "write the database under options: as db:",
		},
		{
			name:  "a databases: list merged into the top level",
			doc:   "version: \"1\"\nshared: &shared\n  databases:\n    - engine: postgres\n<<: *shared\noptions:\n  m3Frequency: 1m\n",
			want:  ": databases (line 3) is not a key the configuration file takes",
			write: "write the database under options: as db:",
		},
		{
			name:  "a postgres: block under options",
			doc:   "version: \"1\"\noptions:\n  postgres:\n    - id: orders\n      host: db\n",
			want:  "options.postgres (line 3) is not a key the configuration file takes",
			write: "write the target under options: as db:, a list of one target: - id: <a name for this target>, then engine: postgres and its other keys beside it",
		},
		{
			name:  "a mysql: block under options",
			doc:   "version: \"1\"\noptions:\n  mysql:\n    - id: orders\n      host: db\n",
			want:  "options.mysql (line 3) is not a key the configuration file takes",
			write: "write the target under options: as db:, a list of one target: - id: <a name for this target>, then engine: mysql and its other keys beside it",
		},
		{
			name:  "a postgres: block at the top level",
			doc:   "version: \"1\"\noptions:\n  k: test-key\npostgres:\n  host: db-prod-01.internal\n",
			want:  ": postgres (line 4) is not a key the configuration file takes",
			write: "then engine: postgres and its other keys beside it",
		},
		{
			name: "a db: block at the top level",
			doc:  "version: \"1\"\noptions:\n  k: test-key\ndb:\n  - id: orders\n    engine: postgres\n",
			want: ": db (line 4) is at the top level of the configuration file - move it under options",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withCleanGlobalConfig(t)

			path := filepath.Join(t.TempDir(), "db.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tt.doc), 0o600))

			err := ParseFlags([]string{"yc", "-c", path})

			require.Error(t, err, "the run would otherwise have no database target, without a word")
			assert.Contains(t, err.Error(), path)
			assert.Contains(t, err.Error(), tt.want)
			assert.Contains(t, err.Error(), tt.write)
			assert.False(t, GlobalConfig.DBTargetConfigured())
		})
	}

	t.Run("a db: block passes", func(t *testing.T) {
		withCleanGlobalConfig(t)

		require.NoError(t, ParseFlags([]string{"yc", "-c", "testdata/postgres.yaml"}))
		require.NotNil(t, GlobalConfig.Postgres)
	})
}
