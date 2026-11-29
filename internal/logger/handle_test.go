package logger

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestLoggerZeroValueUsesGlobalLogger(t *testing.T) {
	saved := GetLogger()
	t.Cleanup(func() { SetLogger(saved) })

	var global bytes.Buffer
	gl := zerolog.New(&global)
	SetLogger(&gl)

	var lg Logger
	lg.Log("hello %s", "global")

	if !strings.Contains(global.String(), "hello global") {
		t.Fatalf("zero Logger did not write through the global logger; got %q", global.String())
	}
}

func TestLoggerNewWritesToItsOwnLogger(t *testing.T) {
	saved := GetLogger()
	t.Cleanup(func() { SetLogger(saved) })

	var global, own bytes.Buffer
	gl := zerolog.New(&global)
	SetLogger(&gl)

	lg := New(zerolog.New(&own).With().Str("task", "dmesg").Logger())
	lg.Warn().Msg("scoped")

	if global.Len() != 0 {
		t.Errorf("New Logger wrote to the global logger: %q", global.String())
	}
	if got := own.String(); !strings.Contains(got, "scoped") || !strings.Contains(got, `"task":"dmesg"`) {
		t.Errorf("New Logger output = %q, want the message with the task field", got)
	}
}
