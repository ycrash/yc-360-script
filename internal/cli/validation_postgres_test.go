package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"yc-agent/internal/config"
	"yc-agent/internal/logger"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// onlyCaptureConfig returns an -onlyCapture configuration whose PostgreSQL target is pg,
// none where pg is nil.
func onlyCaptureConfig(pg *config.Postgres) config.Config {
	return config.Config{
		Options: config.Options{
			OnlyCapture:  true,
			JavaHomePath: "/usr/lib/jvm/java-11",
			Postgres:     pg,
		},
	}
}

func TestValidatePostgres(t *testing.T) {
	saved := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = saved })

	logger.Init("", 0, 0, "info")

	t.Run("no block leaves the run untouched", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(nil)

		require.NoError(t, validate())
		assert.Nil(t, config.GlobalConfig.Postgres)
	})

	t.Run("valid block passes and is normalized in place", func(t *testing.T) {
		t.Setenv("PG_YCRASH_PASSWORD", "sup3r-s3cr3t")

		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{
			DBTarget: config.DBTarget{
				ID:       "orders-primary",
				Host:     "  db-prod-01.internal  ",
				Database: "orders_db",
				Username: "ycrash_monitor",

				CaptureDuration: twoMinutes(),
				Password:        "${PG_YCRASH_PASSWORD}",
			},
		})

		require.NoError(t, validate())

		pg := config.GlobalConfig.Postgres
		require.NotNil(t, pg)
		assert.Equal(t, "db-prod-01.internal", pg.Host, "trimmed")
		assert.Equal(t, config.DefaultPostgresPort, pg.Port, "defaulted")
		assert.True(t, pg.TLSEnabled(), "tls defaulted to encrypted")
		assert.False(t, pg.TLSVerified())
		assert.Equal(t, "sup3r-s3cr3t", pg.Password, "expanded")

		assert.NotContains(t, pg.String(), "sup3r-s3cr3t")
	})

	t.Run("warnings do not stop the run", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{
			DBTarget: config.DBTarget{
				ID:       "orders-primary",
				Host:     "db-prod-01.internal",
				Username: "ycrash_monitor",

				CaptureDuration: twoMinutes(),
				TLS:             &config.PostgresTLS{Enabled: new(bool)},
			},
		})

		require.NoError(t, validate(), "a plaintext connection is warned about, not refused")
		assert.Equal(t, config.DefaultPostgresDatabase, config.GlobalConfig.Postgres.Database)
	})

	t.Run("missing host stops the run", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{
			DBTarget: config.DBTarget{
				Username: "ycrash_monitor",

				CaptureDuration: twoMinutes(),
			},
		})

		assert.Equal(t, ErrDatabaseConfigRefused, validate())
	})

	t.Run("a block without captureDuration stops the run", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{
			DBTarget: config.DBTarget{
				ID:       "orders-primary",
				Host:     "db-prod-01.internal",
				Username: "ycrash_monitor",
			},
		})

		assert.Equal(t, ErrDatabaseConfigRefused, validate(), "there is no default window")
	})

	t.Run("empty block stops the run", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{})

		assert.Equal(t, ErrDatabaseConfigRefused, validate())
	})

	t.Run("unresolvable password reference stops the run", func(t *testing.T) {
		t.Setenv("PG_YCRASH_PASSWORD", "")

		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{
			DBTarget: config.DBTarget{
				ID:       "orders-primary",
				Host:     "db-prod-01.internal",
				Username: "ycrash_monitor",

				CaptureDuration: twoMinutes(),
				Password:        "${PG_YCRASH_PASSWORD}",
			},
		})
		invalidArgReason = ""

		assert.Equal(t, ErrDatabaseConfigRefused, validate(), "the refusal is printed on its own, without the usage text")
		assert.Empty(t, invalidArgReason, "nothing to repeat after a usage text that is not printed")
	})

	t.Run("a config file other users can read stops the run without the usage text", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no owner, group and other bits to check on Windows")
		}

		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{
			DBTarget: config.DBTarget{
				ID:       "orders-primary",
				Host:     "db-prod-01.internal",
				Username: "ycrash_monitor",

				CaptureDuration: twoMinutes(),
			},
		})
		config.GlobalConfig.ConfigPath = configFileWithMode(t, 0o644)
		invalidArgReason = ""

		assert.Equal(t, ErrDatabaseConfigRefused, validate(),
			"whatever the password holds: the file carries the host, port and user name")
		assert.Empty(t, invalidArgReason, "nothing to repeat after a usage text that is not printed")
	})

	t.Run("an owner-only config file passes", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{
			DBTarget: config.DBTarget{
				ID:       "orders-primary",
				Host:     "db-prod-01.internal",
				Username: "ycrash_monitor",

				CaptureDuration: twoMinutes(),
			},
		})
		config.GlobalConfig.ConfigPath = configFileWithMode(t, 0o600)

		require.NoError(t, validate())
	})

	t.Run("an application capture's config file keeps whatever mode it has", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(nil)
		config.GlobalConfig.ConfigPath = configFileWithMode(t, 0o644)

		require.NoError(t, validate(), "no postgres block, no check")
	})

	t.Run("sslmode stops the run", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{
			DBTarget: config.DBTarget{
				ID:       "orders-primary",
				Host:     "db-prod-01.internal",
				Username: "ycrash_monitor",

				CaptureDuration: twoMinutes(),
			},
			SSLMode: "verify-full",
		})

		assert.Equal(t, ErrDatabaseConfigRefused, validate(),
			"refused with its tls: form, never read as the unverified default")
	})

	t.Run("verification over plaintext stops the run", func(t *testing.T) {
		verify := true

		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{
			DBTarget: config.DBTarget{
				ID:       "orders-primary",
				Host:     "db-prod-01.internal",
				Username: "ycrash_monitor",

				CaptureDuration: twoMinutes(),
				TLS:             &config.PostgresTLS{Enabled: new(bool), VerifyServerCertificate: &verify},
			},
		})

		assert.Equal(t, ErrDatabaseConfigRefused, validate())
	})
}

func TestValidateDatabaseWindowCeiling(t *testing.T) {
	saved := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = saved })

	logger.Init("", 0, 0, "info")

	sixteenHours := func() *config.DBTarget {
		return &config.DBTarget{
			ID:       "orders-primary",
			Host:     "db-prod-01.internal",
			Username: "ycrash_monitor",

			CaptureDuration: hours(16),
		}
	}

	t.Run("-onlyCapture keeps a postgres window past two hours", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{DBTarget: *sixteenHours()})

		require.NoError(t, validate())
		assert.Equal(t, 16*time.Hour, config.GlobalConfig.Postgres.CaptureDuration.Duration())
	})

	t.Run("-onlyCapture keeps a mysql window past two hours", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(nil)
		config.GlobalConfig.MySQL = &config.MySQL{DBTarget: *sixteenHours()}

		require.NoError(t, validate())
		assert.Equal(t, 16*time.Hour, config.GlobalConfig.MySQL.CaptureDuration.Duration())
	})

	t.Run("-m3 drops -onlyCapture, so the window is clamped to two hours", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{DBTarget: *sixteenHours()})
		config.GlobalConfig.M3 = true
		config.GlobalConfig.M3Frequency = config.Duration(3 * time.Minute)
		config.GlobalConfig.Server = "http://127.0.0.1:18099"
		config.GlobalConfig.ApiKey = "test@00000000-0000-0000-0000-000000000000"

		require.NoError(t, validate())
		assert.False(t, config.GlobalConfig.OnlyCapture)
		assert.Equal(t, config.MaxCaptureDuration, config.GlobalConfig.Postgres.CaptureDuration.Duration())
	})

	t.Run("-m3 refuses a missing captureDuration in terms of the full capture", func(t *testing.T) {
		for name, block := range map[string]func() config.Config{
			"postgres": func() config.Config {
				return onlyCaptureConfig(&config.Postgres{DBTarget: config.DBTarget{
					ID: "orders-primary", Host: "db-prod-01.internal", Username: "ycrash_monitor",
				}})
			},
			"mysql": func() config.Config {
				cfg := onlyCaptureConfig(nil)
				cfg.MySQL = &config.MySQL{DBTarget: config.DBTarget{
					ID: "orders-primary", Host: "db-prod-01.internal", Username: "ycrash_monitor",
				}}

				return cfg
			},
		} {
			t.Run(name, func(t *testing.T) {
				config.GlobalConfig = block()
				config.GlobalConfig.M3 = true
				config.GlobalConfig.M3Frequency = config.Duration(3 * time.Minute)
				config.GlobalConfig.Server = "http://127.0.0.1:18099"
				config.GlobalConfig.ApiKey = "test@00000000-0000-0000-0000-000000000000"
				console := consoleOutput(t)

				assert.Equal(t, ErrDatabaseConfigRefused, validate())
				assert.Contains(t, console.String(),
					"db.captureDuration is required: how long a full capture lasts, for example 2m (at most 2h)")
			})
		}
	})

	t.Run("an uploading run is clamped to two hours", func(t *testing.T) {
		config.GlobalConfig = onlyCaptureConfig(&config.Postgres{DBTarget: *sixteenHours()})
		config.GlobalConfig.OnlyCapture = false
		config.GlobalConfig.Server = "http://127.0.0.1:18099"
		config.GlobalConfig.ApiKey = "test@00000000-0000-0000-0000-000000000000"

		require.NoError(t, validate())
		assert.Equal(t, config.MaxCaptureDuration, config.GlobalConfig.Postgres.CaptureDuration.Duration())
	})
}

func TestValidateDatabaseMonitoringNeedsNoProcessTokens(t *testing.T) {
	saved := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = saved })

	logger.Init("", 0, 0, "info")

	cfg := onlyCaptureConfig(&config.Postgres{DBTarget: config.DBTarget{
		ID: "orders-primary", Host: "db-prod-01.internal", Username: "ycrash_monitor", CaptureDuration: twoMinutes(),
	}})
	cfg.OnlyCapture = false
	cfg.M3 = true
	cfg.M3Frequency = config.Duration(3 * time.Minute)
	cfg.Server = "http://127.0.0.1:18099"
	cfg.ApiKey = "test@00000000-0000-0000-0000-000000000000"
	config.GlobalConfig = cfg

	require.NoError(t, validate(), "-m3 samples the database block's target, so it has no process to match")
}

func TestValidateDatabaseRunSkipsJavaHome(t *testing.T) {
	saved := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = saved })

	logger.Init("", 0, 0, "info")
	t.Setenv("JAVA_HOME", "/usr/lib/jvm/java-11")

	block := func() *config.Postgres {
		return &config.Postgres{DBTarget: config.DBTarget{
			ID: "orders-primary", Host: "db-prod-01.internal", Username: "ycrash_monitor", CaptureDuration: twoMinutes(),
		}}
	}

	t.Run("a database run looks up no JDK", func(t *testing.T) {
		cfg := onlyCaptureConfig(block())
		cfg.JavaHomePath = ""
		config.GlobalConfig = cfg

		require.NoError(t, validate())
		assert.Empty(t, config.GlobalConfig.JavaHomePath, "JAVA_HOME is not read, so nothing warns about it")
	})

	t.Run("with -p the JDK is still looked up", func(t *testing.T) {
		cfg := onlyCaptureConfig(block())
		cfg.JavaHomePath = ""
		cfg.Pid = "4821"
		config.GlobalConfig = cfg

		require.NoError(t, validate(), "agent.Run refuses the combination, not validate")
		assert.Equal(t, "/usr/lib/jvm/java-11", config.GlobalConfig.JavaHomePath)
	})
}

func twoMinutes() *config.Duration {
	window := config.Duration(2 * time.Minute)

	return &window
}

func hours(n int) *config.Duration {
	window := config.Duration(time.Duration(n) * time.Hour)

	return &window
}

// consoleOutput collects what the logger prints until the test ends.
func consoleOutput(t *testing.T) *bytes.Buffer {
	t.Helper()

	var buf bytes.Buffer

	saved := logger.GetLogger()
	console := zerolog.New(zerolog.ConsoleWriter{Out: &buf, NoColor: true})
	logger.SetLogger(&console)
	t.Cleanup(func() { logger.SetLogger(saved) })

	return &buf
}

func configFileWithMode(t *testing.T, mode os.FileMode) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "db.yaml")
	require.NoError(t, os.WriteFile(path, []byte("options:\n"), 0o600))
	require.NoError(t, os.Chmod(path, mode), "explicitly, since WriteFile's mode is masked by the umask")

	return path
}

func TestValidateMySQL(t *testing.T) {
	saved := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = saved })

	logger.Init("", 0, 0, "info")

	cfg := onlyCaptureConfig(nil)
	cfg.MySQL = &config.MySQL{DBTarget: config.DBTarget{
		ID: "orders-primary", Host: " db ", Username: "u", CaptureDuration: twoMinutes(),
	}}
	config.GlobalConfig = cfg

	require.NoError(t, validate())
	assert.Equal(t, "db", config.GlobalConfig.MySQL.Host)
	assert.Equal(t, config.DefaultMySQLPort, config.GlobalConfig.MySQL.Port)

	cfg = onlyCaptureConfig(nil)
	cfg.MySQL = &config.MySQL{DBTarget: config.DBTarget{ID: "x", Host: "db", Username: "u",
		CaptureDuration: twoMinutes(), Explain: "logged"}}
	config.GlobalConfig = cfg
	invalidArgReason = ""

	assert.ErrorIs(t, validate(), ErrDatabaseConfigRefused, "the refusal is printed on its own, without the usage text")
	assert.Empty(t, invalidArgReason, "nothing to repeat after a usage text that is not printed")
}

func TestValidateRefusesAShortOrFractionalM3FrequencyForDatabaseMonitoring(t *testing.T) {
	target := config.DBTarget{
		ID: "orders-primary", Host: "db-prod-01.internal", Username: "ycrash_monitor", CaptureDuration: twoMinutes(),
	}

	t.Run("PostgreSQL", func(t *testing.T) {
		testShortOrFractionalM3Frequency(t, func(cfg *config.Config) { cfg.Postgres = &config.Postgres{DBTarget: target} })
	})
	t.Run("MySQL", func(t *testing.T) {
		testShortOrFractionalM3Frequency(t, func(cfg *config.Config) { cfg.MySQL = &config.MySQL{DBTarget: target} })
	})
}

// testShortOrFractionalM3Frequency checks the two m3Frequency rules for an -m3 run whose
// target setTarget configures.
func testShortOrFractionalM3Frequency(t *testing.T, setTarget func(cfg *config.Config)) {
	saved := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = saved })

	logger.Init("", 0, 0, "info")

	monitoring := func(frequency time.Duration) config.Config {
		cfg := onlyCaptureConfig(nil)
		setTarget(&cfg)
		cfg.OnlyCapture = false
		cfg.M3 = true
		cfg.M3Frequency = config.Duration(frequency)
		cfg.Server = "http://127.0.0.1:18099"
		cfg.ApiKey = "test@00000000-0000-0000-0000-000000000000"

		return cfg
	}

	config.GlobalConfig = monitoring(39 * time.Second)
	invalidArgReason = ""

	assert.Equal(t, ErrInvalidArgumentCantContinue, validate())
	assert.Contains(t, invalidArgReason, "39s is too short an m3Frequency for database monitoring")
	assert.Contains(t, invalidArgReason, "at least 40s")
	assert.Contains(t, invalidArgReason, "m3Frequency: 1m")

	config.GlobalConfig = monitoring(0)
	invalidArgReason = ""

	assert.Equal(t, ErrInvalidArgumentCantContinue, validate())
	assert.Contains(t, invalidArgReason, "0s is too short an m3Frequency for database monitoring")
	assert.NotContains(t, invalidArgReason, "3m", "3m is the default of application monitoring only")

	config.GlobalConfig = monitoring(40 * time.Second)
	assert.NoError(t, validate(), "database monitoring accepts 40s, the shortest period it allows")

	config.GlobalConfig = monitoring(40*time.Second + 500*time.Millisecond)
	invalidArgReason = ""

	assert.Equal(t, ErrInvalidArgumentCantContinue, validate())
	assert.Contains(t, invalidArgReason, "40.5s is not a whole number of seconds")
	assert.Contains(t, invalidArgReason, "m3Frequency: 1m")

	app := monitoring(20*time.Second + 500*time.Millisecond)
	app.Postgres, app.MySQL = nil, nil
	app.ProcessTokens = config.ProcessTokens{"java"}
	config.GlobalConfig = app
	assert.NoError(t, validate(), "application M3 accepts any period above zero, whole seconds or not")
}
