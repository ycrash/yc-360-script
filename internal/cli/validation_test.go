package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"yc-agent/internal/config"
	"yc-agent/internal/logger"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidate(t *testing.T) {
	// Save original config and restore after tests
	originalConfig := config.GlobalConfig
	defer func() {
		config.GlobalConfig = originalConfig
	}()

	// Initialize logger for tests (required since validate() calls logger)
	logger.Init("", 0, 0, "info")

	t.Run("missing server URL when not onlyCapture", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:  false,
				Server:       "",
				ApiKey:       "test-api-key",
				JavaHomePath: "/usr/lib/jvm/java-11",
			},
		}

		invalidArgReason = ""
		err := validate()
		assert.Equal(t, ErrInvalidArgumentCantContinue, err)
		// The reason is kept so Run can repeat it after the usage text.
		assert.Contains(t, invalidArgReason, "(-s) is required")
		assert.Contains(t, invalidArgReason, "-onlyCapture")
		assert.Contains(t, invalidArgReason, ".zst file")
	})

	t.Run("missing API key when not onlyCapture", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:  false,
				Server:       "https://ycrash.example.com",
				ApiKey:       "",
				JavaHomePath: "/usr/lib/jvm/java-11",
			},
		}

		invalidArgReason = ""
		err := validate()
		assert.Equal(t, ErrInvalidArgumentCantContinue, err)
		assert.Contains(t, invalidArgReason, "(-k) is required")
		assert.Contains(t, invalidArgReason, ".zst file")
	})

	t.Run("onlyCapture mode ignores server and API key", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:  true,
				Server:       "",
				ApiKey:       "",
				JavaHomePath: "/usr/lib/jvm/java-11",
			},
		}

		err := validate()
		assert.NoError(t, err)
	})

	t.Run("missing JAVA_HOME warns only", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:  true,
				JavaHomePath: "",
			},
		}
		// Ensure JAVA_HOME env var is not set
		os.Unsetenv("JAVA_HOME")

		err := validate()
		assert.NoError(t, err)
	})

	t.Run("JAVA_HOME from environment variable", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:  true,
				JavaHomePath: "",
				Server:       "https://ycrash.example.com",
				ApiKey:       "test-key",
			},
		}
		// Set JAVA_HOME env var
		os.Setenv("JAVA_HOME", "/usr/lib/jvm/java-11")
		defer os.Unsetenv("JAVA_HOME")

		err := validate()
		assert.NoError(t, err)
		assert.Equal(t, "/usr/lib/jvm/java-11", config.GlobalConfig.JavaHomePath)
	})

	t.Run("dotnet appRuntime skips JAVA_HOME lookup", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:  true,
				AppRuntime:   "dotnet",
				JavaHomePath: "",
			},
		}
		os.Unsetenv("JAVA_HOME")

		err := validate()
		assert.NoError(t, err)
		assert.Empty(t, config.GlobalConfig.JavaHomePath)
	})

	t.Run("invalid appRuntime", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture: true,
				AppRuntime:  "python",
			},
		}

		err := validate()
		assert.Equal(t, ErrInvalidArgumentCantContinue, err)
	})

	t.Run("m3 mode disables onlyCapture", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				M3:            true,
				OnlyCapture:   true,
				ProcessTokens: config.ProcessTokens{"java"},
				M3Frequency:   config.Duration(3 * time.Minute),
				Server:        "https://ycrash.example.com",
				ApiKey:        "test-api-key",
				JavaHomePath:  "/usr/lib/jvm/java-11",
			},
		}

		err := validate()
		assert.NoError(t, err)
		assert.False(t, config.GlobalConfig.OnlyCapture, "expected onlyCapture to be disabled in m3 mode")
	})

	t.Run("m3 mode with onlyCapture still needs server URL", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				M3:            true,
				OnlyCapture:   true,
				ProcessTokens: config.ProcessTokens{"java"},
				M3Frequency:   config.Duration(3 * time.Minute),
				ApiKey:        "test-api-key",
				JavaHomePath:  "/usr/lib/jvm/java-11",
			},
		}

		invalidArgReason = ""
		err := validate()
		assert.Equal(t, ErrInvalidArgumentCantContinue, err)
		assert.Contains(t, invalidArgReason, "(-s) is required")
	})

	t.Run("m3 mode without processTokens", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				M3:           true,
				Server:       "https://ycrash.example.com",
				ApiKey:       "test-api-key",
				JavaHomePath: "/usr/lib/jvm/java-11",
			},
		}

		invalidArgReason = ""
		err := validate()
		assert.Equal(t, ErrInvalidArgumentCantContinue, err)
		assert.Contains(t, invalidArgReason, "M3 mode needs at least one process token")
		assert.Contains(t, invalidArgReason, "-processTokens")
	})

	t.Run("m3 mode rejects blank tokens and frequency", func(t *testing.T) {
		base := func() config.Config {
			return config.Config{Options: config.Options{
				M3:            true,
				ProcessTokens: config.ProcessTokens{"buggyApp.jar$myApp"},
				M3Frequency:   config.Duration(3 * time.Minute),
				Server:        "https://ycrash.example.com",
				ApiKey:        "test-api-key",
				JavaHomePath:  "/usr/lib/jvm/java-11",
			}}
		}

		config.GlobalConfig = base()
		assert.NoError(t, validate(), "a valid M3 configuration")

		cases := []struct {
			name, want string
			edit       func(*config.Options)
		}{
			{"empty token", "would match every process", func(o *config.Options) { o.ProcessTokens = config.ProcessTokens{"java", ""} }},
			{"spaces-only token", "would match every process", func(o *config.Options) { o.ProcessTokens = config.ProcessTokens{"  "} }},
			{"app name only", "would match every process", func(o *config.Options) { o.ProcessTokens = config.ProcessTokens{"$myApp"} }},
			{"empty exclude token", "would exclude every process", func(o *config.Options) { o.ExcludeProcessTokens = config.ProcessTokens{""} }},
			{"zero frequency", "not a valid m3Frequency", func(o *config.Options) { o.M3Frequency = 0 }},
			{"negative frequency", "not a valid m3Frequency", func(o *config.Options) { o.M3Frequency = config.Duration(-time.Minute) }},
		}
		for _, c := range cases {
			config.GlobalConfig = base()
			c.edit(&config.GlobalConfig.Options)
			invalidArgReason = ""
			assert.Equal(t, ErrInvalidArgumentCantContinue, validate(), c.name)
			assert.Contains(t, invalidArgReason, c.want, c.name)
		}
	})

	t.Run("m3 mode with -p leaves the error to the mode check", func(t *testing.T) {
		// agent.Run reports "OnDemand and M3 mode can not run together", which
		// is the real problem; the processTokens error would hide it.
		config.GlobalConfig = config.Config{
			Options: config.Options{
				M3:           true,
				Pid:          "1234",
				OnlyCapture:  true,
				JavaHomePath: "/usr/lib/jvm/java-11",
			},
		}

		err := validate()
		assert.NoError(t, err)
	})

	t.Run("warning for processTokens without m3 mode", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				M3:            false,
				ProcessTokens: config.ProcessTokens{"buggyApp", "anotherApp"},
				OnlyCapture:   true,
				JavaHomePath:  "/usr/lib/jvm/java-11",
			},
		}

		// This should log a warning but not return an error
		err := validate()
		assert.NoError(t, err)
	})

	t.Run("invalid appLogLineCount negative value", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:     true,
				JavaHomePath:    "/usr/lib/jvm/java-11",
				AppLogLineCount: -5, // Invalid: less than -1
			},
		}

		err := validate()
		assert.Equal(t, ErrInvalidArgumentCantContinue, err)
	})

	t.Run("valid appLogLineCount values", func(t *testing.T) {
		validCounts := []int{-1, 0, 100, 1000}

		for _, count := range validCounts {
			t.Run(filepath.Join("appLogLineCount", string(rune(count))), func(t *testing.T) {
				config.GlobalConfig = config.Config{
					Options: config.Options{
						OnlyCapture:     true,
						JavaHomePath:    "/usr/lib/jvm/java-11",
						AppLogLineCount: count,
					},
				}

				err := validate()
				assert.NoError(t, err, "expected no error for appLogLineCount=%d", count)
			})
		}
	})

	t.Run("edDataFolder cannot be current directory", func(t *testing.T) {
		currentDir, err := os.Getwd()
		require.NoError(t, err, "failed to get current directory")

		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:  true,
				JavaHomePath: "/usr/lib/jvm/java-11",
				EdDataFolder: currentDir,
			},
		}

		err = validate()
		assert.Equal(t, ErrInvalidArgumentCantContinue, err)
	})

	t.Run("edDataFolder with relative path resolution", func(t *testing.T) {
		currentDir, err := os.Getwd()
		require.NoError(t, err, "failed to get current directory")

		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:  true,
				JavaHomePath: "/usr/lib/jvm/java-11",
				EdDataFolder: ".", // Current directory via relative path
			},
		}

		err = validate()
		assert.Equal(t, ErrInvalidArgumentCantContinue, err)

		// Test with valid relative path
		config.GlobalConfig.EdDataFolder = filepath.Join(currentDir, "..", "test-folder")
		err = validate()
		assert.NoError(t, err)
	})

	t.Run("edScript relative to the starting directory", func(t *testing.T) {
		currentDir, err := os.Getwd()
		require.NoError(t, err)

		for script, want := range map[string]string{
			"./ed.sh":                          filepath.Join(currentDir, "ed.sh"),
			"scripts/ed.sh":                    filepath.Join(currentDir, "scripts", "ed.sh"),
			filepath.Join(currentDir, "ed.sh"): filepath.Join(currentDir, "ed.sh"),
			"collect-ed-data":                  "collect-ed-data",
		} {
			config.GlobalConfig = config.Config{
				Options: config.Options{
					OnlyCapture:  true,
					JavaHomePath: "/usr/lib/jvm/java-11",
					EdScript:     script,
				},
			}

			require.NoError(t, validate())
			assert.Equal(t, want, config.GlobalConfig.EdScript, "the -edScript %q is run as", script)
		}
	})

	t.Run("valid configuration", func(t *testing.T) {
		config.GlobalConfig = config.Config{
			Options: config.Options{
				OnlyCapture:     false,
				Server:          "https://ycrash.example.com",
				ApiKey:          "test-api-key@12345",
				JavaHomePath:    "/usr/lib/jvm/java-11",
				AppLogLineCount: 100,
			},
		}

		err := validate()
		assert.NoError(t, err)
	})
}
