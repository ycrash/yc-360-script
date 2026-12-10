package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func withCleanGlobalConfig(t *testing.T) {
	t.Helper()
	saved := GlobalConfig
	t.Cleanup(func() { GlobalConfig = saved })
	GlobalConfig = defaultConfig()
}

// validPostgres is a fully specified block. Frequency is set because the
// 5m default does not fit a 2m window and Validate says so; a fixture that
// left it unset would carry that warning into every test that counts warnings.
func validPostgres() *Postgres {
	return &Postgres{
		DBTarget: DBTarget{
			ID:              "orders-primary",
			Host:            "db-prod-01.internal",
			Port:            5432,
			Database:        "orders_db",
			Username:        "ycrash_monitor",
			Password:        "s3cr3t",
			CaptureDuration: newDuration(2 * time.Minute),
			Frequency:       newDuration(30 * time.Second),
		},
	}
}

func boolPtr(v bool) *bool { return &v }

func TestPostgresIsConfigured(t *testing.T) {
	var absent *Postgres
	assert.False(t, absent.IsConfigured(), "a nil pointer means no postgres: block was supplied")
	assert.True(t, (&Postgres{}).IsConfigured(), "an allocated zero block is configured")
	assert.True(t, validPostgres().IsConfigured())
}

func TestPostgresValidateNilReceiver(t *testing.T) {
	var absent *Postgres
	warnings, err := absent.Validate()
	assert.NoError(t, err, "no block supplied is not an error")
	assert.Empty(t, warnings)
}

func TestPostgresValidateDefaults(t *testing.T) {
	t.Run("filled when omitted", func(t *testing.T) {
		p := &Postgres{
			DBTarget: DBTarget{ID: "orders-primary", Host: "db-prod-01.internal", Username: "ycrash_monitor",
				CaptureDuration: newDuration(2 * time.Minute),
			},
		}

		warnings, err := p.Validate()
		require.NoError(t, err)

		assert.Equal(t, DefaultPostgresPort, p.Port)
		assert.Equal(t, DefaultPostgresDatabase, p.Database)
		require.NotNil(t, p.TLS, "filled in, so what the run uses is what the block says")
		assert.True(t, *p.TLS.Enabled, "encrypted")
		assert.False(t, *p.TLS.VerifyServerCertificate, "and not verified")

		require.Len(t, warnings, 2)
		assert.Equal(t, `postgres.database not set - defaulting to "postgres". Table health covers only the connected `+
			"database, and query statistics require connecting to a database where pg_stat_statements is installed "+
			"- name the application database to capture both.", warnings[0])
		assert.Contains(t, warnings[1], "postgres.frequency is unset and defaults to 5m0s",
			"the default does not fit a 2m window, and a block that set no frequency is told")
	})

	t.Run("explicit values untouched", func(t *testing.T) {
		p := validPostgres()

		warnings, err := p.Validate()
		require.NoError(t, err)
		assert.Empty(t, warnings, "a fully specified block has nothing to warn about")
		assert.Equal(t, 30*time.Second, p.Frequency.Duration())

		assert.Equal(t, "db-prod-01.internal", p.Host)
		assert.Equal(t, 5432, p.Port)
		assert.Equal(t, "orders_db", p.Database)
		assert.Equal(t, "ycrash_monitor", p.Username)
		assert.Equal(t, "s3cr3t", p.Password)
		assert.True(t, p.TLSEnabled())
	})
}

func TestPostgresValidateNormalization(t *testing.T) {
	caFile := writeTestCA(t, t.TempDir())

	p := &Postgres{
		DBTarget: DBTarget{
			ID:              "  orders-primary  ",
			Host:            "  db-prod-01.internal  ",
			Database:        "  orders_db  ",
			Username:        "  ycrash_monitor  ",
			Password:        "  s3cr3t  ",
			CaptureDuration: newDuration(2 * time.Minute),
			TLS: &PostgresTLS{
				VerifyServerCertificate: boolPtr(true),
				CAFile:                  "  " + caFile + "  ",
				ServerName:              "  db-prod-01.internal  ",
			},
		},
	}

	_, err := p.Validate()
	require.NoError(t, err)

	assert.Equal(t, "orders-primary", p.ID)
	assert.Equal(t, "db-prod-01.internal", p.Host)
	assert.Equal(t, "orders_db", p.Database)
	assert.Equal(t, "ycrash_monitor", p.Username)
	assert.Equal(t, caFile, p.TLS.CAFile)
	assert.Equal(t, "db-prod-01.internal", p.TLS.ServerName)

	assert.Equal(t, "  s3cr3t  ", p.Password)
}

func TestPostgresValidateEmptyBlock(t *testing.T) {
	const wantMsg = "postgres block is present but empty or has no recognised keys " +
		"(valid keys: id, host, port, database, username, password, tls, captureDuration, frequency, " +
		"explain, agentOnDbHost)"

	t.Run("zero block", func(t *testing.T) {
		warnings, err := (&Postgres{}).Validate()
		require.Error(t, err)
		assert.Equal(t, wantMsg, err.Error())

		assert.NotContains(t, err.Error(), "is required")

		assert.Empty(t, warnings)
	})

	t.Run("whitespace-only values are empty", func(t *testing.T) {
		_, err := (&Postgres{DBTarget: DBTarget{Host: "   ", Username: "  "}}).Validate()
		require.Error(t, err)
		assert.Equal(t, wantMsg, err.Error())
	})

	t.Run("a single key is not an empty block", func(t *testing.T) {
		_, err := (&Postgres{DBTarget: DBTarget{Port: 5432}}).Validate()
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "empty or has no recognised keys")
	})

	t.Run("a block whose only key is captureDuration is an empty block", func(t *testing.T) {
		p := decodePostgresBlock(t, "captureDuration: 90s")

		_, err := p.Validate()
		require.Error(t, err)
		assert.Equal(t, wantMsg, err.Error(),
			"a duration alone names nothing to capture")
	})

	t.Run("a block whose only key is agentOnDbHost is an empty block", func(t *testing.T) {
		p := decodePostgresBlock(t, "agentOnDbHost: true")

		_, err := p.Validate()
		require.Error(t, err)
		assert.Equal(t, wantMsg, err.Error(),
			"a declaration about this machine names no database to declare it about")
	})

	t.Run("a block whose only key is frequency is an empty block", func(t *testing.T) {
		p := decodePostgresBlock(t, "frequency: 30s")

		_, err := p.Validate()
		require.Error(t, err)
		assert.Equal(t, wantMsg, err.Error(),
			"a cadence alone names no database to sample")
	})

	t.Run("a block whose only key is explain is an empty block", func(t *testing.T) {
		p := decodePostgresBlock(t, "explain: all")

		_, err := p.Validate()
		require.Error(t, err)
		assert.Equal(t, wantMsg, err.Error(),
			"a mode alone names no database to explain against; the alternative is an obscure connect failure")
	})
}

func decodePostgresBlock(t *testing.T, body string) *Postgres {
	t.Helper()

	var doc strings.Builder
	doc.WriteString("postgres:\n")
	for i, line := range strings.Split(body, "\n") {
		indent := "    "
		if i == 0 {
			indent = "  - "
		}

		doc.WriteString(indent + line + "\n")
	}

	var block struct {
		Postgres *Postgres `yaml:"postgres"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(doc.String()), &block))
	require.NotNil(t, block.Postgres, "the block itself must decode")

	return block.Postgres
}

func TestPostgresValidateCaptureDuration(t *testing.T) {
	withTarget := func(t *testing.T, body string) *Postgres {
		t.Helper()

		return decodePostgresBlock(t, "id: orders-primary\nhost: db-prod-01.internal\n"+
			"database: orders_db\nusername: ycrash_monitor\nfrequency: 30s\n"+body)
	}

	t.Run("absent is refused: there is no default", func(t *testing.T) {
		p := withTarget(t, "")

		warnings, err := p.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "postgres.captureDuration is required")
		assert.Contains(t, err.Error(), "at most 2h0m0s")

		assert.Empty(t, warnings, "one fault, one message: no bookend warning without a window")
	})

	t.Run("an explicit value is kept", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 90s")

		warnings, err := p.Validate()
		require.NoError(t, err)

		require.NotNil(t, p.CaptureDuration)
		assert.Equal(t, 90*time.Second, p.CaptureDuration.Duration())

		assert.Empty(t, warnings)
	})

	t.Run("the ceiling clamps and the warning names both values", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 3h")

		warnings, err := p.Validate()
		require.NoError(t, err, "an over-large window is honoured in part, not rejected")

		require.NotNil(t, p.CaptureDuration)
		assert.Equal(t, MaxPostgresCaptureDuration, p.CaptureDuration.Duration())

		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "3h0m0s", "the warning must name what was asked for")
		assert.Contains(t, warnings[0], "2h0m0s", "the warning must name what was done")
		assert.Contains(t, warnings[0], "A run with -onlyCapture, outside M3 mode, may capture for up to 24h0m0s.",
			"the warning must say how to get the longer window")
	})

	t.Run("the ceiling is two hours", func(t *testing.T) {
		assert.Equal(t, 2*time.Hour, MaxPostgresCaptureDuration,
			"raised from 10m; the host files stretch with it")
	})

	t.Run("the ceiling itself is not clamped", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 2h")

		warnings, err := p.Validate()
		require.NoError(t, err)

		assert.Equal(t, MaxPostgresCaptureDuration, p.CaptureDuration.Duration())
		assert.Empty(t, warnings, "the boundary is allowed, so it does not warn")
	})

	t.Run("-onlyCapture's ceiling is a day", func(t *testing.T) {
		assert.Equal(t, 24*time.Hour, MaxOnlyCaptureDuration)
	})

	t.Run("-onlyCapture keeps a window past two hours", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 16h")

		warnings, err := p.ValidateFor(true)
		require.NoError(t, err)

		assert.Equal(t, 16*time.Hour, p.CaptureDuration.Duration())
		assert.Empty(t, warnings)
	})

	t.Run("-onlyCapture's ceiling itself is not clamped", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 24h")

		warnings, err := p.ValidateFor(true)
		require.NoError(t, err)

		assert.Equal(t, MaxOnlyCaptureDuration, p.CaptureDuration.Duration())
		assert.Empty(t, warnings, "the boundary is allowed, so it does not warn")
	})

	t.Run("-onlyCapture clamps past a day", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 25h")

		warnings, err := p.ValidateFor(true)
		require.NoError(t, err, "an over-large window is honoured in part, not rejected")

		assert.Equal(t, MaxOnlyCaptureDuration, p.CaptureDuration.Duration())

		require.Len(t, warnings, 1)
		assert.Equal(t, "postgres.captureDuration 25h0m0s exceeds the 24h0m0s maximum for -onlyCapture - "+
			"capturing for 24h0m0s instead. The window is a load commitment against a shared database.",
			warnings[0])
	})

	t.Run("refusals name the ceiling in force", func(t *testing.T) {
		_, err := withTarget(t, "").Validate()
		assert.ErrorContains(t, err, "for example 2m (at most 2h0m0s, or 24h0m0s with -onlyCapture)")

		_, err = withTarget(t, "").ValidateFor(true)
		assert.ErrorContains(t, err, "for example 2m (at most 24h0m0s with -onlyCapture)")

		_, err = withTarget(t, "captureDuration: 0s").ValidateFor(true)
		assert.ErrorContains(t, err, "postgres.captureDuration is 0s - it must be positive (at most 24h0m0s with -onlyCapture)")
	})

	t.Run("non-positive values are rejected", func(t *testing.T) {
		for _, value := range []string{"0s", "-5s", "0ms"} {
			t.Run(value, func(t *testing.T) {
				p := withTarget(t, "captureDuration: "+value)
				require.NotNil(t, p.CaptureDuration, "an explicit zero decodes to a non-nil pointer")

				_, err := p.Validate()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "postgres.captureDuration")
				assert.Contains(t, err.Error(), "must be positive")
			})
		}
	})

	t.Run("a bare key decodes to nil and is refused as absent", func(t *testing.T) {
		p := withTarget(t, "captureDuration:")
		require.Nil(t, p.CaptureDuration, "an explicit null does not reach UnmarshalYAML")

		_, err := p.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "postgres.captureDuration is required")
	})

	t.Run("an unparseable value is the decoder's error, naming the line", func(t *testing.T) {
		var block struct {
			Postgres *Postgres `yaml:"postgres"`
		}
		err := yaml.Unmarshal([]byte("postgres:\n  - captureDuration: 2 minutes\n"), &block)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid duration format '2 minutes' at line 2",
			"the decoder does not name the key, and a file carries several duration keys")
	})
}

func TestPostgresValidateFrequency(t *testing.T) {
	withTarget := func(t *testing.T, body string) *Postgres {
		t.Helper()

		if !strings.Contains(body, "captureDuration") {
			body = "captureDuration: 2m\n" + body
		}

		return decodePostgresBlock(t, "id: orders-primary\nhost: db-prod-01.internal\n"+
			"database: orders_db\nusername: ycrash_monitor\n"+body)
	}

	t.Run("absent takes the 5m default, which a 2m window cannot fit", func(t *testing.T) {
		p := withTarget(t, "")

		warnings, err := p.Validate()
		require.NoError(t, err, "the bookend still gives two samples, so this is a warning")

		require.NotNil(t, p.Frequency)
		assert.Equal(t, DefaultPostgresFrequency, p.Frequency.Duration())

		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "postgres.frequency is unset and defaults to 5m0s")
		assert.Contains(t, warnings[0], "meets or exceeds postgres.captureDuration (2m0s)")
		assert.Contains(t, warnings[0], "normal-speed and expensive-speed files will produce only "+
			"the opening and closing samples, no samples in between")
		assert.Contains(t, warnings[0], "fast-speed files (pg_sessions.txt) are unaffected, sampled every 15s")
		assert.Contains(t, warnings[0], "for example 30s",
			"a value that fits the window, named as the fix")
	})

	t.Run("an explicit cadence at the window is warned in the same terms", func(t *testing.T) {
		p := withTarget(t, "frequency: 2m")

		warnings, err := p.Validate()
		require.NoError(t, err)

		require.Len(t, warnings, 1)
		assert.Equal(t, "postgres.frequency (2m0s) meets or exceeds postgres.captureDuration (2m0s) - "+
			"normal-speed and expensive-speed files will produce only the opening and closing samples, "+
			"no samples in between; fast-speed files (pg_sessions.txt) are unaffected, sampled every 15s.",
			warnings[0])
	})

	t.Run("a window no longer than the fast speed does not claim it is unaffected", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 12s\nfrequency: 12s")

		warnings, err := p.Validate()
		require.NoError(t, err)

		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "only the opening and closing samples")
		assert.NotContains(t, warnings[0], "unaffected", "12s at 12s: sessions get the bookend alone too")
	})

	t.Run("absent on a window longer than the default takes it without warning", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 2h")

		warnings, err := p.Validate()
		require.NoError(t, err)

		assert.Equal(t, DefaultPostgresFrequency, p.Frequency.Duration(),
			"2h at 5m: twenty-five samples")
		assert.Empty(t, warnings)
	})

	t.Run("an explicit value is kept", func(t *testing.T) {
		p := withTarget(t, "frequency: 30s")

		warnings, err := p.Validate()
		require.NoError(t, err)

		require.NotNil(t, p.Frequency)
		assert.Equal(t, 30*time.Second, p.Frequency.Duration(),
			"30s on the 2m default window")
		assert.Empty(t, warnings)
	})

	t.Run("the floor clamps and the warning names both values", func(t *testing.T) {
		p := withTarget(t, "frequency: 2s")

		warnings, err := p.Validate()
		require.NoError(t, err, "a too-fast cadence is honoured in part, not rejected")

		require.NotNil(t, p.Frequency)
		assert.Equal(t, MinPostgresFrequency, p.Frequency.Duration())

		require.Len(t, warnings, 1)
		assert.Equal(t, "postgres.frequency 2s is below the 5s minimum - sampling every 5s instead. "+
			"A sample's statements are bounded at 5s, so a faster cadence would let one slow "+
			"sample outrun the tick behind it.", warnings[0], "naming what was asked for and what was done")
	})

	t.Run("the floor itself is not clamped", func(t *testing.T) {
		p := withTarget(t, "frequency: 5s")

		warnings, err := p.Validate()
		require.NoError(t, err)

		assert.Equal(t, MinPostgresFrequency, p.Frequency.Duration())
		assert.Empty(t, warnings, "the boundary is allowed, so it does not warn")
	})

	t.Run("a cadence no shorter than the window warns that only the bookend remains", func(t *testing.T) {
		for _, body := range []string{
			"frequency: 5m",
			"captureDuration: 2m\nfrequency: 2m",
			"captureDuration: 3h\nfrequency: 2h",
		} {
			t.Run(body, func(t *testing.T) {
				p := withTarget(t, body)

				warnings, err := p.Validate()
				require.NoError(t, err, "the bookend still gives two samples, so this is a warning")

				require.NotEmpty(t, warnings)
				assert.Contains(t, warnings[len(warnings)-1], "only the opening and closing samples")
			})
		}
	})

	t.Run("a cadence shorter than the window does not warn", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 2m\nfrequency: 1m59s")

		warnings, err := p.Validate()
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})

	t.Run("non-positive values are rejected", func(t *testing.T) {
		for _, value := range []string{"0s", "-5s", "0ms"} {
			t.Run(value, func(t *testing.T) {
				p := withTarget(t, "frequency: "+value)
				require.NotNil(t, p.Frequency, "an explicit zero decodes to a non-nil pointer")

				_, err := p.Validate()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "postgres.frequency")
				assert.Contains(t, err.Error(), "must be positive")
				assert.Contains(t, err.Error(), "omit the key for the 5m0s default")
			})
		}
	})

	t.Run("a bare key decodes to nil and is treated as absent", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 1h\nfrequency:")
		require.Nil(t, p.Frequency, "an explicit null does not reach UnmarshalYAML")

		warnings, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, DefaultPostgresFrequency, p.Frequency.Duration())
		assert.Empty(t, warnings)
	})

	t.Run("a rejected window does not also produce a bookend warning", func(t *testing.T) {
		p := withTarget(t, "captureDuration: 0s")

		warnings, err := p.Validate()
		require.Error(t, err)
		assert.Empty(t, warnings, "one fault, one message")
	})
}

func TestPostgresSpeeds(t *testing.T) {
	for _, tt := range []struct {
		frequency, fast, expensive time.Duration
	}{
		{5 * time.Second, 5 * time.Second, 5 * time.Minute},
		{10 * time.Second, 10 * time.Second, 5 * time.Minute},
		{15 * time.Second, 15 * time.Second, 5 * time.Minute},
		{30 * time.Second, 15 * time.Second, 5 * time.Minute},
		{5 * time.Minute, 15 * time.Second, 5 * time.Minute},
		{20 * time.Minute, 15 * time.Second, 20 * time.Minute},
	} {
		t.Run(tt.frequency.String(), func(t *testing.T) {
			assert.Equal(t, tt.fast, PostgresFastFrequency(tt.frequency), "fast is frequency, at most 15s")
			assert.Equal(t, tt.expensive, PostgresExpensiveFrequency(tt.frequency),
				"expensive is frequency, at least 5m")
		})
	}
}

func TestPostgresValidateRequiredFields(t *testing.T) {
	tests := []struct {
		name     string
		block    *Postgres
		wantMsgs []string
		notMsgs  []string
	}{
		{
			name:  "missing id",
			block: &Postgres{DBTarget: DBTarget{Host: "db-prod-01.internal", Username: "ycrash_monitor"}},
			wantMsgs: []string{"postgres.id is required - a name for this target, for example orders-primary; " +
				"every sample block carries it as target_id"},
			notMsgs: []string{"postgres.host is required", "postgres.username is required"},
		},
		{
			name:     "missing host",
			block:    &Postgres{DBTarget: DBTarget{Username: "ycrash_monitor"}},
			wantMsgs: []string{"postgres.host is required"},
			notMsgs:  []string{"postgres.username is required"},
		},
		{
			name:     "missing username",
			block:    &Postgres{DBTarget: DBTarget{Host: "db-prod-01.internal"}},
			wantMsgs: []string{"postgres.username is required"},
			notMsgs:  []string{"postgres.host is required"},
		},
		{
			name:     "both missing",
			block:    &Postgres{DBTarget: DBTarget{Port: 5432}},
			wantMsgs: []string{"postgres.host is required", "postgres.username is required"},
		},
		{
			name:     "no cascade from defaulted keys",
			block:    &Postgres{DBTarget: DBTarget{Host: "db-prod-01.internal"}},
			wantMsgs: []string{"postgres.username is required"},
			notMsgs:  []string{"postgres.port", "postgres.tls"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.block.Validate()
			require.Error(t, err)
			for _, msg := range tt.wantMsgs {
				assert.Contains(t, err.Error(), msg)
			}
			for _, msg := range tt.notMsgs {
				assert.NotContains(t, err.Error(), msg)
			}
		})
	}
}

func TestPostgresTargetIDRule(t *testing.T) {
	for _, id := range []string{"orders-primary", "orders_db.eu-1", "1st-replica", "Orders-Primary", strings.Repeat("a", 64)} {
		t.Run("accepts "+id, func(t *testing.T) {
			p := validPostgres()
			p.ID = id

			_, err := p.Validate()
			assert.NoError(t, err, "letters, digits, -, _ and ., starting with a letter or a digit, at most 64")
		})
	}

	for _, tt := range []struct{ id, want string }{
		{"orders primary", `postgres.id "orders primary" contains ' ' - an id takes only letters, digits, -, _ and .`},
		{"orders/eu", `postgres.id "orders/eu" contains '/'`},
		{"ordérs", `postgres.id "ordérs" contains 'é'`},
		{"-orders", `postgres.id "-orders" starts with '-' - an id starts with a letter or a digit`},
		{"_orders", `postgres.id "_orders" starts with '_'`},
		{".orders", `postgres.id ".orders" starts with '.'`},
		{strings.Repeat("a", 65), "postgres.id is 65 characters long - at most 64 are allowed"},
	} {
		t.Run("refuses "+tt.id, func(t *testing.T) {
			p := validPostgres()
			p.ID = tt.id

			_, err := p.Validate()
			assert.ErrorContains(t, err, tt.want, "the message names the character that is refused")
		})
	}
}

func TestPostgresValidatePortRange(t *testing.T) {
	tests := []struct {
		name     string
		port     int
		wantPort int
		wantErr  string
	}{
		{name: "zero takes the default", port: 0, wantPort: DefaultPostgresPort},
		{name: "lower bound", port: 1, wantPort: 1},
		{name: "upper bound", port: 65535, wantPort: 65535},
		{name: "negative", port: -1, wantPort: -1, wantErr: "postgres.port -1 is out of range (1-65535)"},
		{name: "above range", port: 70000, wantPort: 70000, wantErr: "postgres.port 70000 is out of range (1-65535)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validPostgres()
			p.Port = tt.port

			_, err := p.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			}
			assert.Equal(t, tt.wantPort, p.Port)
		})
	}
}

func TestPostgresValidateSSLModeIsRefused(t *testing.T) {
	tests := []struct {
		mode, form string
	}{
		{"disable", "sslmode: disable is tls: {enabled: false}"},
		{"require", "sslmode: require is tls: {enabled: true}, which is also what omitting tls: gives"},
		{"verify-full", "sslmode: verify-full is tls: {enabled: true, verifyServerCertificate: true}, " +
			"with caFile: set to the file sslrootcert named, if any"},
		{"verify-ca", "sslmode: verify-ca has no tls: form"},
		{"prefer", "sslmode: prefer has no tls: form, since it can fall back to plaintext"},
		{"allow", "sslmode: allow has no tls: form, since it can fall back to plaintext"},
		{"verify-fully", `sslmode: "verify-fully" is not a mode; the tls: block takes enabled, ` +
			"verifyServerCertificate, caFile and serverName"},
	}

	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			p := validPostgres()
			p.SSLMode = tt.mode

			_, err := p.Validate()
			require.Error(t, err, "refused, not ignored: a dropped key would turn verify-full into unverified")
			assert.Contains(t, err.Error(), "postgres.sslmode is no longer accepted - use the tls: block: ")
			assert.Contains(t, err.Error(), tt.form, "the message gives its tls: form")
		})
	}

	t.Run("case and whitespace are normalized before the mode is named", func(t *testing.T) {
		p := validPostgres()
		p.SSLMode = " Disable "

		_, err := p.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sslmode: disable is tls: {enabled: false}")
	})

	t.Run("beside a tls: block too", func(t *testing.T) {
		p := validPostgres()
		p.SSLMode = "require"
		p.TLS = &PostgresTLS{Enabled: boolPtr(true)}

		_, err := p.Validate()
		assert.ErrorContains(t, err, "postgres.sslmode is no longer accepted")
	})

	t.Run("a block with only sslmode is refused for it, not reported empty", func(t *testing.T) {
		p := &Postgres{SSLMode: "require"}

		_, err := p.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "postgres.sslmode is no longer accepted")
		assert.NotContains(t, err.Error(), "empty or has no recognised keys")
	})

	t.Run("decoded from a file, it gets its own message, not an unknown key's", func(t *testing.T) {
		p := decodePostgresBlock(t, "id: a\nhost: db\nusername: u\ncaptureDuration: 2m\nsslmode: require")

		_, err := p.Validate()
		assert.ErrorContains(t, err, "postgres.sslmode is no longer accepted")
	})
}

func TestPostgresRefusesAKeyItDoesNotTake(t *testing.T) {
	p := decodePostgresBlock(t, "id: a\nhost: db\nusername: u\ncaptureDuration: 2m\n"+
		"tls:\n  enabled: true\n  verifyservercertificate: true")

	_, err := p.Validate()
	require.Error(t, err, "a dropped verifyServerCertificate: true would run unverified, without a word")
	assert.ErrorContains(t, err, "postgres.tls.verifyservercertificate (line 8) is not a key tls: takes - "+
		"its keys are enabled, verifyServerCertificate, caFile, serverName")
}

func TestPostgresNamesALoneKeyItDoesNotTake(t *testing.T) {
	p := decodePostgresBlock(t, "hostname: db-prod-01.internal")

	_, err := p.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "postgres.hostname (line 2) is not a key postgres: takes")
	assert.NotContains(t, err.Error(), "empty or has no recognised keys", "the key is named, not the block called empty")
}

func TestPostgresValidateTLS(t *testing.T) {
	validate := func(t *testing.T, tls *PostgresTLS) (*Postgres, []string, error) {
		t.Helper()

		p := validPostgres()
		p.TLS = tls
		warnings, err := p.Validate()

		return p, warnings, err
	}

	t.Run("omitted is encrypted and unverified, without a warning", func(t *testing.T) {
		p, warnings, err := validate(t, nil)
		require.NoError(t, err)
		assert.Empty(t, warnings)

		assert.True(t, p.TLSEnabled())
		assert.False(t, p.TLSVerified())
	})

	t.Run("an empty block is the same", func(t *testing.T) {
		p, warnings, err := validate(t, &PostgresTLS{})
		require.NoError(t, err)
		assert.Empty(t, warnings)

		assert.True(t, *p.TLS.Enabled, "enabled defaults to true")
		assert.False(t, *p.TLS.VerifyServerCertificate, "and verification defaults to off")
	})

	t.Run("verification without enabled: is enabled", func(t *testing.T) {
		p, _, err := validate(t, &PostgresTLS{VerifyServerCertificate: boolPtr(true)})
		require.NoError(t, err)

		assert.True(t, p.TLSEnabled())
		assert.True(t, p.TLSVerified())
	})

	t.Run("verified against a CA file, under a name of its own", func(t *testing.T) {
		caFile := writeTestCA(t, t.TempDir())

		p, warnings, err := validate(t, &PostgresTLS{
			Enabled: boolPtr(true), VerifyServerCertificate: boolPtr(true),
			CAFile: caFile, ServerName: "db-prod-01.internal",
		})
		require.NoError(t, err)
		assert.Empty(t, warnings)

		assert.True(t, p.TLSVerified())
		assert.Equal(t, caFile, p.TLS.CAFile)
	})

	t.Run("a server name without verification is only sent, and accepted", func(t *testing.T) {
		_, _, err := validate(t, &PostgresTLS{ServerName: "db-prod-01.internal"})
		assert.NoError(t, err)
	})

	t.Run("disabled warns that the connection is plaintext", func(t *testing.T) {
		p, warnings, err := validate(t, &PostgresTLS{Enabled: boolPtr(false)})
		require.NoError(t, err)

		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "postgres.tls.enabled=false - the connection will not be encrypted")
		assert.False(t, p.TLSEnabled())
		assert.False(t, *p.TLS.VerifyServerCertificate)
	})

	for name, tt := range map[string]struct {
		tls  *PostgresTLS
		want string
	}{
		"verification over plaintext": {
			&PostgresTLS{Enabled: boolPtr(false), VerifyServerCertificate: boolPtr(true)},
			"postgres.tls.verifyServerCertificate is true but tls.enabled is false - a certificate can only be checked over TLS",
		},
		"a CA file over plaintext": {
			&PostgresTLS{Enabled: boolPtr(false), CAFile: "/etc/ycrash/ca.pem"},
			"postgres.tls.caFile and tls.serverName have no effect when tls.enabled is false",
		},
		"a server name over plaintext": {
			&PostgresTLS{Enabled: boolPtr(false), ServerName: "db-prod-01.internal"},
			"postgres.tls.caFile and tls.serverName have no effect when tls.enabled is false",
		},
		"a CA file that nothing is verified against": {
			&PostgresTLS{Enabled: boolPtr(true), CAFile: "/etc/ycrash/ca.pem"},
			"postgres.tls.caFile is set but tls.verifyServerCertificate is not",
		},
	} {
		t.Run(name+" is refused", func(t *testing.T) {
			_, _, err := validate(t, tt.tls)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestPostgresReadsTheCAFileAtStartup(t *testing.T) {
	verified := func(caFile string) *Postgres {
		p := validPostgres()
		p.TLS = &PostgresTLS{VerifyServerCertificate: boolPtr(true), CAFile: caFile}

		return p
	}

	t.Run("a relative path is resolved before the capture leaves this directory", func(t *testing.T) {
		dir := t.TempDir()
		writeTestCA(t, dir)
		t.Chdir(dir)

		p := verified("ca.pem")

		_, err := p.Validate()
		require.NoError(t, err)

		resolved, err := filepath.EvalSymlinks(p.TLS.CAFile)
		require.NoError(t, err)

		want, err := filepath.EvalSymlinks(filepath.Join(dir, "ca.pem"))
		require.NoError(t, err)

		assert.True(t, filepath.IsAbs(p.TLS.CAFile))
		assert.Equal(t, want, resolved)
	})

	t.Run("a missing file is refused", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.pem")

		_, err := verified(missing).Validate()
		assert.ErrorContains(t, err, "postgres.tls.caFile: open "+missing)
	})

	t.Run("a file with no certificate is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "key.pem")
		require.NoError(t, os.WriteFile(path, []byte("not a certificate\n"), 0o600))

		_, err := verified(path).Validate()
		assert.ErrorContains(t, err, "postgres.tls.caFile: "+path+" holds no PEM certificate")
	})
}

func TestPostgresValidateExplain(t *testing.T) {
	withTarget := func(t *testing.T, body string) *Postgres {
		t.Helper()

		return decodePostgresBlock(t, "id: orders-primary\nhost: db-prod-01.internal\n"+
			"database: orders_db\nusername: ycrash_monitor\ncaptureDuration: 2m\nfrequency: 30s\n"+body)
	}

	t.Run("the two accepted values", func(t *testing.T) {
		for _, mode := range []string{ExplainLogged, ExplainAll} {
			p := validPostgres()
			p.Explain = mode

			_, err := p.Validate()
			assert.NoError(t, err, "mode %q should be accepted", mode)
			assert.Equal(t, mode, p.Explain)
		}
	})

	t.Run("omitted is off, and says nothing", func(t *testing.T) {
		p := validPostgres()

		warnings, err := p.Validate()
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Empty(t, p.Explain)
		assert.Equal(t, ExplainOff, p.ExplainMode())
	})

	t.Run("an empty value is the same as omitting the key", func(t *testing.T) {
		for _, body := range []string{"explain:", "explain: \"\"", "explain: ~"} {
			p := withTarget(t, body)

			warnings, err := p.Validate()
			require.NoError(t, err, "%q should decode to an unset mode", body)
			assert.Empty(t, warnings)
			assert.Equal(t, ExplainOff, p.ExplainMode())
		}
	})

	t.Run("the boolean a human types is named, not rejected generically", func(t *testing.T) {
		for _, typed := range []string{"true", "false", "on", "off", "yes", "no"} {
			p := withTarget(t, "explain: "+typed)

			_, err := p.Validate()
			require.Error(t, err, "%q should be rejected", typed)
			assert.Equal(t,
				`postgres.explain is "`+typed+`" - it takes "logged" or "all"; `+
					`omit the key to capture no plans`,
				err.Error())
		}
	})

	t.Run("True is lowercased before the boolean check, not after it", func(t *testing.T) {
		p := withTarget(t, "explain: True")
		require.Equal(t, "True", p.Explain, "yaml.v3 delivers it capitalised")

		_, err := p.Validate()
		require.Error(t, err)
		assert.Equal(t,
			`postgres.explain is "true" - it takes "logged" or "all"; `+
				`omit the key to capture no plans`,
			err.Error(),
			"lowercasing first is what keeps this out of the generic invalid-value path")
	})

	t.Run("an unknown value is rejected with the valid set", func(t *testing.T) {
		p := validPostgres()
		p.Explain = "estimated"

		_, err := p.Validate()
		require.Error(t, err)
		assert.Equal(t,
			`postgres.explain "estimated" is invalid (valid values: logged, all)`,
			err.Error())
	})

	t.Run("case and whitespace are normalized before the membership check", func(t *testing.T) {
		p := validPostgres()
		p.Explain = "  LOGGED  "

		_, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, ExplainLogged, p.Explain)
	})

	t.Run("all warns once, and says what leaves and what lands", func(t *testing.T) {
		p := validPostgres()
		p.Explain = ExplainAll

		warnings, err := p.Validate()
		require.NoError(t, err)
		require.Len(t, warnings, 1, "a fully specified block has nothing else to warn about")
		assert.Contains(t, warnings[0], "postgres.explain=all")
		assert.Contains(t, warnings[0], "submitted back to the database as EXPLAIN")
		assert.Contains(t, warnings[0], "the plans written to the bundle have their literal values replaced")
	})

	t.Run("logged does not warn: nothing is submitted", func(t *testing.T) {
		p := validPostgres()
		p.Explain = ExplainLogged

		warnings, err := p.Validate()
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})
}

func TestPostgresExplainMode(t *testing.T) {
	var absent *Postgres
	assert.Equal(t, ExplainOff, absent.ExplainMode(), "nil block is a run with no plans")
	assert.Equal(t, ExplainOff, (&Postgres{}).ExplainMode())
	assert.Equal(t, ExplainAll, (&Postgres{DBTarget: DBTarget{Explain: ExplainAll}}).ExplainMode())

	assert.NotContains(t, postgresExplainModes, ExplainOff,
		`"off" reports the omitted key; accepting it as input would be a second way to say one thing`)
}

func requireUnsetEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "placeholder-to-register-cleanup")
	require.NoError(t, os.Unsetenv(name))
}

func TestPostgresValidatePasswordExpansion(t *testing.T) {
	t.Run("whole value", func(t *testing.T) {
		t.Setenv("PG_TEST_PASSWORD", "s3cr3t")

		p := validPostgres()
		p.Password = "${PG_TEST_PASSWORD}"

		_, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, "s3cr3t", p.Password)
	})

	t.Run("embedded in a larger value", func(t *testing.T) {
		t.Setenv("PG_TEST_PASSWORD", "s3cr3t")

		p := validPostgres()
		p.Password = "pre-${PG_TEST_PASSWORD}-post"

		_, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, "pre-s3cr3t-post", p.Password)
	})

	t.Run("two references in one value", func(t *testing.T) {
		t.Setenv("PG_TEST_USER_PART", "alpha")
		t.Setenv("PG_TEST_SECRET_PART", "beta")

		p := validPostgres()
		p.Password = "${PG_TEST_USER_PART}:${PG_TEST_SECRET_PART}"

		_, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, "alpha:beta", p.Password)
	})

	t.Run("unset variable is an error naming it", func(t *testing.T) {
		requireUnsetEnv(t, "PG_YCRASH_PASSWORD")

		p := validPostgres()
		p.Password = "${PG_YCRASH_PASSWORD}"

		_, err := p.Validate()
		require.Error(t, err)
		assert.Equal(t,
			"postgres.password references ${PG_YCRASH_PASSWORD}, which is not set in the environment",
			err.Error())

		assert.Equal(t, "${PG_YCRASH_PASSWORD}", p.Password)
	})

	t.Run("set-but-empty variable is an error naming it", func(t *testing.T) {
		t.Setenv("PG_YCRASH_PASSWORD", "")

		p := validPostgres()
		p.Password = "${PG_YCRASH_PASSWORD}"

		_, err := p.Validate()
		require.Error(t, err)
		assert.Equal(t,
			"postgres.password references ${PG_YCRASH_PASSWORD}, which is set but empty",
			err.Error())
	})

	t.Run("a repeated bad reference is reported once", func(t *testing.T) {
		requireUnsetEnv(t, "PG_TEST_MISSING")

		p := validPostgres()
		p.Password = "${PG_TEST_MISSING}-${PG_TEST_MISSING}"

		_, err := p.Validate()
		require.Error(t, err)
		assert.Equal(t,
			"postgres.password references ${PG_TEST_MISSING}, which is not set in the environment",
			err.Error(), "one mistake with one fix should produce one line")
	})

	t.Run("bare $NAME is not a reference", func(t *testing.T) {
		t.Setenv("PG_TEST_PASSWORD", "SHOULD_NOT_APPEAR")

		p := validPostgres()
		p.Password = "s3cr3t$PG_TEST_PASSWORD"

		_, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, "s3cr3t$PG_TEST_PASSWORD", p.Password)
	})

	t.Run("a literal dollar survives", func(t *testing.T) {
		p := validPostgres()
		p.Password = "s3cr3t$dollar"

		_, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, "s3cr3t$dollar", p.Password)
	})

	t.Run("an unclosed brace is not a reference", func(t *testing.T) {
		p := validPostgres()
		p.Password = "s3cr3t${oops"

		_, err := p.Validate()
		require.NoError(t, err, "an unterminated reference is just a password containing '${'")
		assert.Equal(t, "s3cr3t${oops", p.Password)
	})

	t.Run("replacements are never rescanned", func(t *testing.T) {
		t.Setenv("PG_TEST_PASSWORD", "a${PG_TEST_INNER}c")
		t.Setenv("PG_TEST_INNER", "SHOULD_NOT_APPEAR")

		p := validPostgres()
		p.Password = "${PG_TEST_PASSWORD}"

		_, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, "a${PG_TEST_INNER}c", p.Password)
		assert.NotContains(t, p.Password, "SHOULD_NOT_APPEAR")
	})

	t.Run("no rescan even when the inner name is unset", func(t *testing.T) {
		requireUnsetEnv(t, "PG_TEST_INNER")
		t.Setenv("PG_TEST_PASSWORD", "a${PG_TEST_INNER}c")

		p := validPostgres()
		p.Password = "${PG_TEST_PASSWORD}"

		_, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, "a${PG_TEST_INNER}c", p.Password)
	})

	t.Run("a password with no reference is untouched", func(t *testing.T) {
		p := validPostgres()
		p.Password = "  plain s3cr3t  "

		_, err := p.Validate()
		require.NoError(t, err)
		assert.Equal(t, "  plain s3cr3t  ", p.Password, "and still not trimmed")
	})

	t.Run("an omitted password expands to nothing and is not an error", func(t *testing.T) {
		p := validPostgres()
		p.Password = ""

		warnings, err := p.Validate()
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Equal(t, "", p.Password)
	})

	t.Run("expansion errors surface alongside required-field errors", func(t *testing.T) {
		requireUnsetEnv(t, "PG_YCRASH_PASSWORD")

		p := &Postgres{DBTarget: DBTarget{Port: 5432, Password: "${PG_YCRASH_PASSWORD}"}}

		_, err := p.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "references ${PG_YCRASH_PASSWORD}")
		assert.Contains(t, err.Error(), "postgres.host is required")
		assert.Contains(t, err.Error(), "postgres.username is required")
	})

	t.Run("a block whose only key is a broken password is not an empty block", func(t *testing.T) {
		requireUnsetEnv(t, "PG_YCRASH_PASSWORD")

		p := &Postgres{DBTarget: DBTarget{Password: "${PG_YCRASH_PASSWORD}"}}

		_, err := p.Validate()
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "empty or has no recognised keys")
		assert.Contains(t, err.Error(), "references ${PG_YCRASH_PASSWORD}")
	})
}

func TestPostgresString(t *testing.T) {
	t.Run("renders every field with the password redacted", func(t *testing.T) {
		p := validPostgres()
		window := Duration(90 * time.Second)
		p.CaptureDuration = &window

		got := p.String()

		assert.Equal(t,
			`id="orders-primary" host="db-prod-01.internal" port=5432 database="orders_db" `+
				`username="ycrash_monitor" password=<redacted> `+
				`tls.enabled=true tls.verifyServerCertificate=false tls.caFile="" tls.serverName="" `+
				`captureDuration=1m30s frequency=30s explain=off agentOnDbHost=false`,
			got)
		assert.NotContains(t, got, "s3cr3t")
	})

	t.Run("an omitted mode reads as off rather than blank", func(t *testing.T) {
		assert.Contains(t, validPostgres().String(), "explain=off")
	})

	t.Run("a configured mode is echoed", func(t *testing.T) {
		p := validPostgres()
		p.Explain = ExplainAll

		assert.Contains(t, p.String(), "explain=all")
	})

	t.Run("an unset window says so rather than reading as a value", func(t *testing.T) {
		p := validPostgres()
		p.CaptureDuration = nil

		assert.Contains(t, p.String(), "captureDuration=(unset, required)")
	})

	t.Run("an unset cadence says so rather than reading as a value", func(t *testing.T) {
		p := validPostgres()
		p.Frequency = nil

		assert.Contains(t, p.String(), "frequency=(unset, defaults to 5m0s)")
	})

	t.Run("free-form values are quoted so a comma cannot read as a separator", func(t *testing.T) {
		p := validPostgres()
		p.Database = "orders,archive"

		assert.Contains(t, p.String(), `database="orders,archive"`)
	})

	t.Run("an empty password is not redacted", func(t *testing.T) {
		p := validPostgres()
		p.Password = ""

		got := p.String()
		assert.Contains(t, got, `password=""`)
		assert.NotContains(t, got, "<redacted>")
	})

	t.Run("nil receiver is safe", func(t *testing.T) {
		var absent *Postgres
		assert.Equal(t, "<nil>", absent.String())
	})

	t.Run("fmt verbs route through String", func(t *testing.T) {
		p := validPostgres()

		assert.NotContains(t, fmt.Sprintf("%v", p), "s3cr3t")

		assert.NotContains(t, fmt.Sprintf("postgres: %s", p), "s3cr3t")
		assert.Contains(t, fmt.Sprintf("%v", p), "password=<redacted>")

		wrapper := struct{ Postgres *Postgres }{Postgres: p}
		assert.NotContains(t, fmt.Sprintf("%v", wrapper), "s3cr3t")
	})
}

func TestPostgresGoString(t *testing.T) {
	t.Run("%#v redacts, through the pointer and through the value", func(t *testing.T) {
		p := validPostgres()

		for _, operand := range []any{p, *p} {
			got := fmt.Sprintf("%#v", operand)

			assert.NotContains(t, got, "s3cr3t")
			assert.Contains(t, got, "password=<redacted>")
			assert.Contains(t, got, `host="db-prod-01.internal"`,
				"redacting must not cost the fields that make the log useful")
		}
	})

	t.Run("reached as a struct field, which is the shape WrapRun formats", func(t *testing.T) {
		p := validPostgres()

		pointerField := struct{ Target *Postgres }{Target: p}
		valueField := struct{ Target Postgres }{Target: *p}

		assert.NotContains(t, fmt.Sprintf("%#v", pointerField), "s3cr3t")
		assert.NotContains(t, fmt.Sprintf("%#v", valueField), "s3cr3t")
	})

	t.Run("the pointer is safe under every verb a log line uses", func(t *testing.T) {
		p := validPostgres()

		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			assert.NotContains(t, fmt.Sprintf(verb, p), "s3cr3t",
				"the block leaked the password through %s", verb)
		}
	})

	t.Run("an empty password is not redacted", func(t *testing.T) {
		p := validPostgres()
		p.Password = ""

		got := fmt.Sprintf("%#v", p)
		assert.Contains(t, got, `password=""`)
		assert.NotContains(t, got, "<redacted>")
	})

	t.Run("a nil pointer renders <nil> rather than panicking", func(t *testing.T) {
		var absent *Postgres

		assert.Equal(t, "<nil>", fmt.Sprintf("%#v", absent))
	})
}

func decodeConfig(t *testing.T, doc string) Config {
	t.Helper()
	var c Config
	require.NoError(t, yaml.Unmarshal([]byte(doc), &c))
	return c
}

func TestPostgresYAMLShapes(t *testing.T) {
	tests := []struct {
		name         string
		doc          string
		wantNil      bool
		wantZero     bool
		wantShapeErr string
		wantAssert   func(t *testing.T, p *Postgres)
		wantDescribe string
	}{
		{
			name:         "key absent",
			doc:          "version: \"1\"\noptions:\n  k: test-key\n",
			wantNil:      true,
			wantDescribe: "no postgres: block at all — the case for every existing customer",
		},
		{
			name:         "bare key with no value",
			doc:          "version: \"1\"\noptions:\n  postgres:\n",
			wantNil:      true,
			wantDescribe: "yaml.v3 short-circuits a null before allocating, so this reads as absent. Accepted residual: detecting it would need a custom unmarshal on Config itself, for a shape nobody writes deliberately",
		},
		{
			name:         "empty list",
			doc:          "version: \"1\"\noptions:\n  postgres: []\n",
			wantZero:     true,
			wantShapeErr: "postgres: lists no target - it takes one entry, starting with - id: <a name for this target>",
			wantDescribe: "allocated, so it is configured and must fail validation rather than silently skip the capture",
		},
		{
			name:         "one empty entry",
			doc:          "version: \"1\"\noptions:\n  postgres:\n    - {}\n",
			wantZero:     true,
			wantDescribe: "a list of one, so the empty-block error applies",
		},
		{
			name:         "only unrecognised keys",
			doc:          "version: \"1\"\noptions:\n  postgres:\n    - hostname: db-prod-01.internal\n      sslMode: disable\n",
			wantZero:     true,
			wantDescribe: "yaml key matching is case-sensitive and lenient, so `hostname` and `sslMode` are both discarded — this is exactly why the empty-block error lists the valid keys",
		},
		{
			name:     "partial entry",
			doc:      "version: \"1\"\noptions:\n  postgres:\n    - port: 5432\n",
			wantZero: false,
			wantAssert: func(t *testing.T, p *Postgres) {
				assert.Equal(t, 5432, p.Port)
				assert.Empty(t, p.Host)
			},
			wantDescribe: "one recognised key means the entry decoded; validation reports what is missing",
		},
		{
			name: "full entry",
			doc: "version: \"1\"\noptions:\n  postgres:\n    - id: orders-primary\n      host: db-prod-01.internal\n" +
				"      port: 5432\n      database: orders_db\n      username: ycrash_monitor\n" +
				"      password: ${PG_YCRASH_PASSWORD}\n" +
				"      tls:\n        enabled: true\n        verifyServerCertificate: true\n" +
				"        caFile: /etc/ycrash/ca.pem\n        serverName: db-prod-01.internal\n",
			wantAssert: func(t *testing.T, p *Postgres) {
				assert.Equal(t, "orders-primary", p.ID)
				assert.Equal(t, "db-prod-01.internal", p.Host)
				assert.Equal(t, "${PG_YCRASH_PASSWORD}", p.Password)
				require.NotNil(t, p.TLS)
				assert.True(t, *p.TLS.Enabled)
				assert.True(t, *p.TLS.VerifyServerCertificate)
				assert.Equal(t, "/etc/ycrash/ca.pem", p.TLS.CAFile)
				assert.Equal(t, "db-prod-01.internal", p.TLS.ServerName)
			},
			wantDescribe: "every recognised key, nested correctly",
		},
		{
			name: "the single-target form",
			doc: "version: \"1\"\noptions:\n  postgres:\n    host: db-prod-01.internal\n" +
				"    username: ycrash_monitor\n",
			wantZero: true,
			wantShapeErr: "postgres: is a list of targets - write this block as its one entry, " +
				"starting with - id: <a name for this target>",
			wantDescribe: "the old shape is configured, refused, and told what to write; nothing in it is read",
		},
		{
			name: "two targets",
			doc: "version: \"1\"\noptions:\n  postgres:\n    - id: orders-primary\n      host: db-a\n" +
				"    - id: orders-replica\n      host: db-b\n",
			wantZero:     true,
			wantShapeErr: "postgres: lists 2 targets - a run captures one; run the agent once for each",
			wantDescribe: "one run captures one target",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Log(tt.wantDescribe)
			p := decodeConfig(t, tt.doc).Postgres

			if tt.wantNil {
				assert.Nil(t, p)
				assert.False(t, p.IsConfigured())
				return
			}

			require.NotNil(t, p)
			assert.True(t, p.IsConfigured())
			assert.Equal(t, tt.wantZero, p.isZero())

			if tt.wantShapeErr != "" {
				warnings, err := p.Validate()
				require.EqualError(t, err, tt.wantShapeErr)
				assert.Empty(t, warnings, "the shape is the one thing wrong until it is fixed")
			}

			if tt.wantAssert != nil {
				tt.wantAssert(t, p)
			}
		})
	}
}

func TestPostgresScalarBlockIsTheDecodersError(t *testing.T) {
	var c Config

	err := yaml.Unmarshal([]byte("version: \"1\"\noptions:\n  postgres: db-prod-01.internal\n"), &c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "line 3: postgres: is a list of targets, not a !!str")
}

func TestPostgresBlockMustBeNestedUnderOptions(t *testing.T) {
	c := decodeConfig(t, "version: \"1\"\noptions:\n  k: test-key\npostgres:\n  host: db-prod-01.internal\n  username: ycrash_monitor\n")

	assert.Nil(t, c.Postgres, "a top-level postgres: key decodes to nothing")
	assert.Equal(t, "test-key", c.ApiKey, "...while the correctly nested options still decode")
}

func TestPostgresFixtureParsesEndToEnd(t *testing.T) {
	withCleanGlobalConfig(t)

	require.NoError(t, ParseFlags([]string{"yc", "-c", "testdata/postgres.yaml"}))

	pg := GlobalConfig.Postgres
	require.NotNil(t, pg, "the fixture's block must decode")

	assert.Equal(t, "db-prod-01.internal", pg.Host)
	assert.Equal(t, 5432, pg.Port)
	assert.Equal(t, "orders_db", pg.Database)
	assert.Equal(t, "ycrash_monitor", pg.Username)
	require.NotNil(t, pg.TLS, "the tls: block decodes")
	assert.True(t, *pg.TLS.Enabled)
	assert.True(t, *pg.TLS.VerifyServerCertificate)
	assert.Equal(t, "/etc/ycrash/ca.pem", pg.TLS.CAFile)
	assert.Equal(t, "db-prod-01.internal", pg.TLS.ServerName)

	assert.Equal(t, "${PG_YCRASH_PASSWORD}", pg.Password)
}

func TestPostgresIsNotRegisteredAsAFlag(t *testing.T) {
	withCleanGlobalConfig(t)

	flagSet, _ := registerFlags("yc")

	assert.Nil(t, flagSet.Lookup("postgres"),
		"there must be no -postgres flag: credentials never go on the command line")
}

func TestPostgresInEffectiveFlags(t *testing.T) {
	t.Run("omitted when no block is configured", func(t *testing.T) {
		withCleanGlobalConfig(t)
		GlobalConfig.Postgres = nil

		assert.NotContains(t, EffectiveFlags(), "postgres",
			"runs with no block must be completely unchanged")
	})

	t.Run("echoed with the password redacted", func(t *testing.T) {
		withCleanGlobalConfig(t)
		t.Setenv("PG_YCRASH_PASSWORD", "sup3r-s3cr3t")

		GlobalConfig.Postgres = &Postgres{
			DBTarget: DBTarget{
				ID:       "orders-primary",
				Host:     "db-prod-01.internal",
				Database: "orders_db",
				Username: "ycrash_monitor",
				Password: "${PG_YCRASH_PASSWORD}",

				CaptureDuration: newDuration(2 * time.Minute),
			},
		}
		_, err := GlobalConfig.Postgres.Validate()
		require.NoError(t, err)

		flags := EffectiveFlags()

		assert.Contains(t, flags, `postgres: id="orders-primary" host="db-prod-01.internal"`)
		assert.Contains(t, flags, "password=<redacted>")

		assert.NotContains(t, flags, "sup3r-s3cr3t")
		assert.NotContains(t, flags, "${PG_YCRASH_PASSWORD}")

		assert.Contains(t, flags, "port=5432")
		assert.Contains(t, flags, "tls.enabled=true tls.verifyServerCertificate=false")
		assert.Contains(t, flags, "explain=off",
			"the run's plan-capture intent belongs in the echo; it is not a credential")
	})
}

func TestPostgresAgentOnDBHost(t *testing.T) {
	t.Run("omitted is the default and says nothing", func(t *testing.T) {
		p := validPostgres()

		warnings, err := p.Validate()
		require.NoError(t, err)

		assert.False(t, p.AgentOnDBHost)
		assert.Empty(t, warnings)
	})

	t.Run("a declaration is decoded and warned about", func(t *testing.T) {
		p := decodePostgresBlock(t, `id: orders-primary
host: db-prod-01.internal
username: ycrash_monitor
captureDuration: 2m
agentOnDbHost: true`)

		warnings, err := p.Validate()
		require.NoError(t, err)

		assert.True(t, p.AgentOnDBHost)
		require.Len(t, warnings, 3, "the database and frequency defaults warn too")
		assert.Contains(t, strings.Join(warnings, " "), "postgres.agentOnDbHost=true")
	})
}
