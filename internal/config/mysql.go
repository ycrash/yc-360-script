package config

import (
	"errors"
	"fmt"
	"slices"
)

// MySQL is a MySQL capture target, a db: entry with engine: mysql. database is
// optional: performance_schema is instance-wide.
type MySQL struct {
	DBTarget `yaml:",inline"`
}

const DefaultMySQLPort = 3306

// mysqlExplainModes is all alone: MySQL has no auto_explain, so no logged tier.
var mysqlExplainModes = []string{ExplainAll}

func (m *MySQL) IsConfigured() bool { return m != nil }

// String redacts the password.
func (m *MySQL) String() string {
	if m == nil {
		return "<nil>"
	}

	return m.targetString()
}

// GoString redacts under %#v (String is skipped); capture.WrapRun logs failing
// tasks via %#v into an uploaded log. Value receiver: reaches non-addressable struct fields.
func (m MySQL) GoString() string {
	return "config.MySQL{" + m.String() + "}"
}

// ExplainMode is all, or ExplainOff for an omitted key.
func (m *MySQL) ExplainMode() string {
	if m == nil {
		return ExplainOff
	}

	return m.DBTarget.ExplainMode()
}

// Validate is ValidateFor a run that uploads.
func (m *MySQL) Validate() (warnings []string, err error) {
	return m.ValidateFor(false)
}

// ValidateFor normalizes the block in place; onlyCapture raises the captureDuration
// ceiling to MaxOnlyCaptureDuration. Not idempotent (destructive defaults, one-shot warnings).
func (m *MySQL) ValidateFor(onlyCapture bool) (warnings []string, err error) {
	return m.validate(onlyCapture, false)
}

// ValidateForMonitoring is ValidateFor for a run under -m3, where captureDuration and frequency
// apply only to the full capture the yCrash server asks for, and -onlyCapture is dropped.
func (m *MySQL) ValidateForMonitoring() (warnings []string, err error) {
	return m.validate(false, true)
}

func (m *MySQL) validate(onlyCapture, monitoring bool) (warnings []string, err error) {
	if m == nil {
		return nil, nil
	}

	m.trim()

	var errs []error

	errs = append(errs, m.expandPassword(dbKey)...)

	if m.isZero() {
		return nil, emptyBlockError(dbKey)
	}

	if m.Port == 0 {
		m.Port = DefaultMySQLPort
	}

	windowWarnings, windowErrs := m.validateWindow(dbKey, "my_sessions.txt, my_lock_waits.txt", onlyCapture, monitoring)
	warnings = append(warnings, windowWarnings...)
	errs = append(errs, windowErrs...)

	errs = append(errs, m.validateIdentity(dbKey)...)

	tlsWarnings, tlsErrs := m.validateTLS(dbKey)
	warnings = append(warnings, tlsWarnings...)
	errs = append(errs, tlsErrs...)

	switch {
	case m.Explain == "":
		// Omitted: off.

	case slices.Contains(explainBooleans, m.Explain):
		errs = append(errs, fmt.Errorf(
			"db.explain is %q - it takes %q; omit the key to capture no plans",
			m.Explain, ExplainAll))

	case m.Explain == ExplainLogged:
		errs = append(errs, fmt.Errorf(
			"db.explain is %q - MySQL has no auto_explain, so the server logs no plans to copy; "+
				"use %q, or omit the key to capture no plans", ExplainLogged, ExplainAll))

	case !slices.Contains(mysqlExplainModes, m.Explain):
		errs = append(errs, fmt.Errorf("db.explain %q is invalid (valid values: %s)",
			m.Explain, ExplainAll))

	case m.Explain == ExplainAll:
		warnings = append(warnings, "db.explain=all - each statement's query_sample_text, with "+
			"the application's real values in it, will be submitted back to the database as "+
			"EXPLAIN FORMAT=JSON statements; the plans written to the bundle have their literal values replaced.")
	}

	if m.AgentOnDBHost {
		warnings = append(warnings, agentOnDBHostWarning(dbKey))
	}

	return warnings, errors.Join(errs...)
}
