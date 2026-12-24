package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestM3FrequencyDefault(t *testing.T) {
	const (
		postgres = "  db:\n    - id: orders\n      engine: postgres\n      host: db\n"
		mysql    = "  db:\n    - id: orders\n      engine: mysql\n      host: db\n"
	)

	cases := []struct {
		name   string
		file   string
		args   []string
		want   time.Duration
		listed string
	}{
		{"PostgreSQL target", "options:\n" + postgres, nil, time.Minute, "m3Frequency: 1m0s (default)"},
		{"MySQL target", "options:\n" + mysql, nil, time.Minute, "m3Frequency: 1m0s (default)"},
		{"target merged in from an anchor", "shared: &shared\n" + postgres + "options:\n  <<: *shared\n", nil,
			time.Minute, "m3Frequency: 1m0s (default)"},
		{"application", "options:\n  processTokens: [java]\n", nil, 3 * time.Minute, "m3Frequency: 3m0s (default)"},
		{"target, 3m in the file", "options:\n  m3Frequency: 3m\n" + postgres, nil,
			3 * time.Minute, "m3Frequency: 3m0s (set)"},
		{"target, 3m in the file after it", "options:\n" + postgres + "  m3Frequency: 3m\n", nil,
			3 * time.Minute, "m3Frequency: 3m0s (set)"},
		{"target, 3m merged in from an anchor", "shared: &shared\n  m3Frequency: 3m\noptions:\n  <<: *shared\n" + postgres, nil,
			3 * time.Minute, "m3Frequency: 3m0s (set)"},
		{"target, the key with no value", "options:\n  m3Frequency:\n" + postgres, nil,
			time.Minute, "m3Frequency: 1m0s (default)"},
		{"target, 3m on the command line", "options:\n" + postgres, []string{"-m3Frequency", "3m"},
			3 * time.Minute, "m3Frequency: 3m0s (set)"},
		{"application, 1m in the file", "options:\n  m3Frequency: 1m\n", nil, time.Minute, "m3Frequency: 1m0s (set)"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withCleanGlobalConfig(t)

			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte("version: \"1\"\n"+tc.file), 0o600))
			require.NoError(t, ParseFlags(append([]string{"yc", "-c", path, "-m3"}, tc.args...)))

			assert.Equal(t, tc.want, GlobalConfig.M3Frequency.Duration())
			assert.Contains(t, EffectiveFlags(), tc.listed)
		})
	}
}
