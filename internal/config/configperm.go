package config

// ConfigFileAccessError refuses a database config file that other users can
// access. Its message is the whole explanation and the fix, so nothing else
// needs to be printed with it.
type ConfigFileAccessError struct {
	Msg string
}

func (e *ConfigFileAccessError) Error() string { return e.Msg }
