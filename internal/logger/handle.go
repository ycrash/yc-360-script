package logger

import "github.com/rs/zerolog"

// Logger is a logger that can be handed to code in place of the package-level
// functions, so a caller can scope or redirect that code's logs.
//
// The zero value logs through the global logger at the time of each call, so
// code given an unset Logger behaves exactly like code calling logger.Log and
// friends, including while StartWritingToFile tees the global logger.
type Logger struct {
	l *zerolog.Logger
}

// New returns a Logger that writes through l, for example a child of the
// global logger with extra fields: New(With().Str("task", "dmesg").Logger()).
func New(l zerolog.Logger) Logger {
	return Logger{l: &l}
}

func (lg Logger) target() *zerolog.Logger {
	if lg.l == nil {
		return GetLogger()
	}
	return lg.l
}

// Log logs a formatted message at info level, like the package-level Log.
func (lg Logger) Log(format string, values ...interface{}) {
	lg.target().Info().Msgf(format, values...)
}

// Debug starts a new message with debug level.
func (lg Logger) Debug() *zerolog.Event {
	return lg.target().Debug()
}

// Info starts a new message with info level.
func (lg Logger) Info() *zerolog.Event {
	return lg.target().Info()
}

// Warn starts a new message with warn level.
func (lg Logger) Warn() *zerolog.Event {
	return lg.target().Warn()
}

// Error starts a new message with error level.
func (lg Logger) Error() *zerolog.Event {
	return lg.target().Error()
}
