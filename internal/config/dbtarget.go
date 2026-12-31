package config

import (
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DBTarget is what every database block shares: target, credentials, TLS and the
// window. Engines embed it inline.
type DBTarget struct {
	// ID names the target; every sample block carries it as target_id=. Required.
	ID string `yaml:"id"`

	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Database string `yaml:"database"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`

	// TLS: nil is encrypted, unverified; Validate fills it in.
	TLS *TargetTLS `yaml:"tls"`

	// CaptureDuration is how long to capture. Required.
	CaptureDuration *Duration `yaml:"captureDuration"`

	// Frequency is the periodic cadence and the source of the three speeds. nil
	// takes the default; 0s is an error.
	Frequency *Duration `yaml:"frequency"`

	// Explain selects the plan-capture tiers; empty captures no plans.
	Explain string `yaml:"explain"`

	// AgentOnDBHost declares this is the database's machine, for when the probe
	// cannot run (database down). A measurement always wins.
	AgentOnDBHost bool `yaml:"agentOnDbHost"`
}

// TargetTLS is the tls: block.
type TargetTLS struct {
	// Enabled: nil (key omitted) is true. false connects in plaintext.
	Enabled *bool `yaml:"enabled"`

	// VerifyServerCertificate checks chain and name. nil is false.
	VerifyServerCertificate *bool `yaml:"verifyServerCertificate"`

	// CAFile is the trust root when verifying; empty is the system store.
	CAFile string `yaml:"caFile"`

	// ServerName is the certificate's expected name (and SNI); empty is host.
	ServerName string `yaml:"serverName"`
}

const (
	// MaxCaptureDuration caps captureDuration.
	MaxCaptureDuration = 2 * time.Hour

	// MaxOnlyCaptureDuration caps captureDuration under -onlyCapture outside M3: the
	// run saves locally and no server trigger starts it, so a long test capture fits.
	MaxOnlyCaptureDuration = 24 * time.Hour

	// DefaultFrequency is 5m.
	DefaultFrequency = 5 * time.Minute

	// MaxFastFrequency caps the fast speed (session and lock state).
	MaxFastFrequency = 15 * time.Second

	// MinExpensiveFrequency floors the expensive speed (whole-table reads, settings).
	MinExpensiveFrequency = 5 * time.Minute

	// MinFrequency floors frequency at each engine's statement timeout (pinned by a
	// test in internal/capture), so a maxed-out sample cannot outrun the next tick.
	MinFrequency = 5 * time.Second

	// MinDatabaseM3Frequency is the shortest m3Frequency under -m3 with a db: target, so that
	// a read still running late in a cycle, which may take 10s, ends before the next cycle starts.
	MinDatabaseM3Frequency = 40 * time.Second

	// DefaultDatabaseM3Frequency is m3Frequency with a db: target when neither the file nor
	// the command line sets it: the shortest whole minute that fits a cycle on the
	// database's host, where top alone takes 40s.
	DefaultDatabaseM3Frequency = time.Minute

	// ExplainLogged captures only plans the server logged; nothing is submitted.
	ExplainLogged = "logged"

	// ExplainAll adds the estimated tiers, which submit EXPLAIN statements.
	ExplainAll = "all"

	// ExplainOff is what an omitted key reports; it is not an accepted input.
	ExplainOff = "off"
)

// FastFrequency is the fast speed for a frequency: at most 15s.
func FastFrequency(frequency time.Duration) time.Duration {
	return min(frequency, MaxFastFrequency)
}

// ExpensiveFrequency is the expensive speed for a frequency: at least 5m.
func ExpensiveFrequency(frequency time.Duration) time.Duration {
	return max(frequency, MinExpensiveFrequency)
}

// explainBooleans get an error saying to delete the line instead.
var explainBooleans = []string{"true", "false", "on", "off", "yes", "no"}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// TLSEnabled and TLSVerified read the block with its defaults.
func (t *DBTarget) TLSEnabled() bool {
	return t.TLS == nil || t.TLS.Enabled == nil || *t.TLS.Enabled
}

func (t *DBTarget) TLSVerified() bool {
	return t.TLSEnabled() && t.TLS != nil && t.TLS.VerifyServerCertificate != nil && *t.TLS.VerifyServerCertificate
}

// ExplainMode is the plan-capture intent, ExplainOff for an omitted key.
func (t *DBTarget) ExplainMode() string {
	if t == nil || t.Explain == "" {
		return ExplainOff
	}

	return t.Explain
}

// unknownKeys refuses keys no field of typ takes, recursing into structs and <<
// merges; owner names what takes typ's keys, as in "a postgres target" or "tls:".
// Decoding drops unknown keys silently, so a misspelled verifyServerCertificate
// would run unverified.
func unknownKeys(path, owner string, node *yaml.Node, typ reflect.Type) []error {
	node = unaliased(node)
	if node.Kind != yaml.MappingNode {
		return nil
	}

	names, fields := yamlFields(typ)

	var errs []error

	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]

		if key.Value == "<<" && key.ShortTag() == "!!merge" {
			merged := []*yaml.Node{value}
			if list := unaliased(value); list.Kind == yaml.SequenceNode {
				merged = list.Content
			}

			for _, m := range merged {
				errs = append(errs, unknownKeys(path, owner, m, typ)...)
			}

			continue
		}

		field, ok := fields[key.Value]
		if !ok {
			errs = append(errs, fmt.Errorf("%s.%s (line %d) is not a key %s takes - its keys are %s",
				path, key.Value, key.Line, owner, strings.Join(names, ", ")))

			continue
		}

		if field.Kind() == reflect.Struct {
			errs = append(errs, unknownKeys(path+"."+key.Value, key.Value+":", value, field)...)
		}
	}

	return errs
}

// yamlFields are the keys a struct takes, as yaml.v3 names them, with their types.
func yamlFields(typ reflect.Type) ([]string, map[string]reflect.Type) {
	var names []string

	fields := map[string]reflect.Type{}

	var walk func(reflect.Type)

	walk = func(typ reflect.Type) {
		for i := range typ.NumField() {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}

			name, flags, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			if name == "-" {
				continue
			}

			fieldType := f.Type
			if fieldType.Kind() == reflect.Pointer {
				fieldType = fieldType.Elem()
			}

			if slices.Contains(strings.Split(flags, ","), "inline") {
				walk(fieldType)

				continue
			}

			if name == "" {
				name = strings.ToLower(f.Name)
			}

			names = append(names, name)
			fields[name] = fieldType
		}
	}

	walk(typ)

	return names, fields
}

// unaliased is the node an alias stands for, or node itself.
func unaliased(node *yaml.Node) *yaml.Node {
	for node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}

	return node
}

// targetString is the block's fields for String, password redacted.
func (t *DBTarget) targetString() string {
	password := `""`
	if t.Password != "" {
		password = "<redacted>"
	}

	// Non-nil after Validate; this covers a block rendered before it.
	window := "(unset, required)"
	if t.CaptureDuration != nil {
		window = t.CaptureDuration.String()
	}

	frequency := fmt.Sprintf("(unset, defaults to %s)", DefaultFrequency)
	if t.Frequency != nil {
		frequency = t.Frequency.String()
	}

	caFile, serverName := "", ""
	if t.TLS != nil {
		caFile, serverName = t.TLS.CAFile, t.TLS.ServerName
	}

	return fmt.Sprintf(
		"id=%q host=%q port=%d database=%q username=%q password=%s "+
			"tls.enabled=%t tls.verifyServerCertificate=%t tls.caFile=%q tls.serverName=%q "+
			"captureDuration=%s frequency=%s explain=%s agentOnDbHost=%t",
		t.ID, t.Host, t.Port, t.Database, t.Username, password,
		t.TLSEnabled(), t.TLSVerified(), caFile, serverName,
		window, frequency, t.ExplainMode(), t.AgentOnDBHost,
	)
}

// trim normalizes the free-text fields in place; never the password.
func (t *DBTarget) trim() {
	t.ID = strings.TrimSpace(t.ID)
	t.Host = strings.TrimSpace(t.Host)
	t.Database = strings.TrimSpace(t.Database)
	t.Username = strings.TrimSpace(t.Username)

	if t.TLS != nil {
		t.TLS.CAFile = strings.TrimSpace(t.TLS.CAFile)
		t.TLS.ServerName = strings.TrimSpace(t.TLS.ServerName)
	}
	t.Explain = strings.ToLower(strings.TrimSpace(t.Explain))
}

// isZero reports whether the block names no target (window fields ignored).
func (t *DBTarget) isZero() bool {
	return t.ID == "" &&
		t.Host == "" &&
		t.Port == 0 &&
		t.Database == "" &&
		t.Username == "" &&
		t.Password == "" &&
		t.TLS == nil
}

// emptyBlockError is the error for an entry naming no target.
func emptyBlockError(key string) error {
	return fmt.Errorf("%s: names no target - its entry takes id, host, port, database, username, "+
		"password, tls, captureDuration, frequency, explain and agentOnDbHost beside engine", key)
}

// captureDurationCeiling is the longest window the run's mode allows.
func captureDurationCeiling(onlyCapture bool) time.Duration {
	if onlyCapture {
		return MaxOnlyCaptureDuration
	}

	return MaxCaptureDuration
}

// captureDurationLimit states the ceiling in a refusal, naming the longer one only where
// -onlyCapture can still raise it: not under -m3, which drops -onlyCapture.
func captureDurationLimit(onlyCapture, monitoring bool) string {
	switch {
	case onlyCapture:
		return fmt.Sprintf("at most %s with -onlyCapture", ShortDuration(MaxOnlyCaptureDuration))

	case monitoring:
		return fmt.Sprintf("at most %s", ShortDuration(MaxCaptureDuration))
	}

	return fmt.Sprintf("at most %s, or %s with -onlyCapture",
		ShortDuration(MaxCaptureDuration), ShortDuration(MaxOnlyCaptureDuration))
}

// ShortDuration writes a duration as the docs do, 2h and 5m rather than 2h0m0s and 5m0s.
func ShortDuration(d time.Duration) string {
	s := d.String()

	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}

	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}

	return s
}

// validateWindow checks and clamps captureDuration and frequency; onlyCapture raises the
// ceiling. monitoring is a run under -m3, where both keys apply only to the full capture
// the yCrash server asks for.
func (t *DBTarget) validateWindow(key, fastFiles string, onlyCapture, monitoring bool) (warnings []string, errs []error) {
	ceiling := captureDurationCeiling(onlyCapture)

	// Over-ceiling clamps and warns (partial intent); missing or non-positive is rejected outright.
	switch {
	case t.CaptureDuration == nil && monitoring:
		errs = append(errs, fmt.Errorf(
			"%s.captureDuration is required: how long a full capture lasts, for example 2m (%s)",
			key, captureDurationLimit(onlyCapture, monitoring)))

	case t.CaptureDuration == nil:
		errs = append(errs, fmt.Errorf(
			"%s.captureDuration is required: how long to capture, for example 2m (%s)",
			key, captureDurationLimit(onlyCapture, monitoring)))

	case t.CaptureDuration.Duration() <= 0:
		errs = append(errs, fmt.Errorf(
			"%s.captureDuration is %s - it must be positive (%s)",
			key, ShortDuration(t.CaptureDuration.Duration()), captureDurationLimit(onlyCapture, monitoring)))

	case t.CaptureDuration.Duration() > ceiling && onlyCapture:
		warnings = append(warnings, fmt.Sprintf(
			"%s.captureDuration %s exceeds the %s maximum for -onlyCapture - capturing for %s instead. "+
				"The window is a load commitment against a shared database.",
			key, ShortDuration(t.CaptureDuration.Duration()), ShortDuration(ceiling), ShortDuration(ceiling)))

		t.CaptureDuration = newDuration(ceiling)

	case t.CaptureDuration.Duration() > ceiling && monitoring:
		warnings = append(warnings, fmt.Sprintf(
			"%s.captureDuration %s exceeds the %s maximum - a full capture will last %s instead. "+
				"The window is a load commitment against a shared database.",
			key, ShortDuration(t.CaptureDuration.Duration()), ShortDuration(ceiling), ShortDuration(ceiling)))

		t.CaptureDuration = newDuration(ceiling)

	case t.CaptureDuration.Duration() > ceiling:
		warnings = append(warnings, fmt.Sprintf(
			"%s.captureDuration %s exceeds the %s maximum - capturing for %s instead. "+
				"The window is a load commitment against a shared database. "+
				"A run with -onlyCapture, outside M3 mode, may capture for up to %s.",
			key, ShortDuration(t.CaptureDuration.Duration()), ShortDuration(ceiling), ShortDuration(ceiling),
			ShortDuration(MaxOnlyCaptureDuration)))

		t.CaptureDuration = newDuration(ceiling)
	}

	// Under-floor clamps and warns, as the ceiling does above; non-positive is rejected.
	frequencyDefaulted := false

	switch {
	case t.Frequency == nil:
		t.Frequency = newDuration(DefaultFrequency)
		frequencyDefaulted = true

	case t.Frequency.Duration() <= 0:
		errs = append(errs, fmt.Errorf(
			"%s.frequency is %s - it must be positive (omit the key for the %s default)",
			key, ShortDuration(t.Frequency.Duration()), ShortDuration(DefaultFrequency)))

	case t.Frequency.Duration() < MinFrequency:
		sampling := "sampling"
		if monitoring {
			sampling = "a full capture will sample"
		}

		warnings = append(warnings, fmt.Sprintf(
			"%s.frequency %s is below the %s minimum - %s every %s instead. "+
				"A sample's statements are bounded at %s, so a faster cadence would let one slow "+
				"sample outrun the tick behind it.",
			key, ShortDuration(t.Frequency.Duration()), ShortDuration(MinFrequency), sampling,
			ShortDuration(MinFrequency), ShortDuration(MinFrequency)))

		t.Frequency = newDuration(MinFrequency)
	}

	// Warn: a short window at the default frequency would be two samples of most files.
	if t.CaptureDuration != nil && t.Frequency.Duration() > 0 && t.CaptureDuration.Duration() > 0 &&
		t.Frequency.Duration() >= t.CaptureDuration.Duration() {
		warnings = append(warnings, t.bookendWarning(key, fastFiles, frequencyDefaulted, monitoring))
	}

	return warnings, errs
}

// bookendWarning names the files left with only opening and closing samples.
func (t *DBTarget) bookendWarning(key, fastFiles string, frequencyDefaulted, monitoring bool) string {
	window := t.CaptureDuration.Duration()
	fast := FastFrequency(t.Frequency.Duration())

	consequence := "normal-speed and expensive-speed files will produce only the opening and " +
		"closing samples, no samples in between"
	if monitoring {
		consequence = "a full capture, started when the yCrash server asks for one, will then " +
			"produce only the opening and closing samples of the normal-speed and expensive-speed " +
			"files, none in between"
	}

	if fast < window {
		consequence += fmt.Sprintf("; fast-speed files (%s) are unaffected, "+
			"sampled every %s", fastFiles, ShortDuration(fast))
	}

	if monitoring {
		consequence = strings.ToUpper(consequence[:1]) + consequence[1:]
	}

	separator := " - "
	if monitoring {
		separator = ". "
	}

	if frequencyDefaulted {
		return fmt.Sprintf("%s.frequency is unset and defaults to %s, which meets or exceeds "+
			"%s.captureDuration (%s)%s%s. Set %s.frequency (for example 30s) to sample "+
			"the normal-speed files within the window.",
			key, ShortDuration(DefaultFrequency), key, ShortDuration(t.CaptureDuration.Duration()),
			separator, consequence, key)
	}

	return fmt.Sprintf("%s.frequency (%s) meets or exceeds %s.captureDuration (%s)%s%s.",
		key, ShortDuration(t.Frequency.Duration()), key, ShortDuration(t.CaptureDuration.Duration()),
		separator, consequence)
}

// MaxTargetIDLength caps a target's id.
const MaxTargetIDLength = 64

// targetIDError refuses an id outside ASCII letters, digits, '-', '_' and '.', or one that
// starts with anything but a letter or a digit, so it goes into upload parameters and block
// headers as written, with nothing escaped or cut.
func targetIDError(key, id string) error {
	for i, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.':
			if i == 0 {
				return fmt.Errorf("%s.id %q starts with %q - an id starts with a letter or a digit, "+
					"for example orders-primary", key, id, r)
			}
		default:
			return fmt.Errorf("%s.id %q contains %q - an id takes only letters, digits, -, _ and ., "+
				"for example orders-primary", key, id, r)
		}
	}

	if len(id) > MaxTargetIDLength {
		return fmt.Errorf("%s.id is %d characters long - at most %d are allowed", key, len(id), MaxTargetIDLength)
	}

	return nil
}

// validateIdentity requires the target's name, address and user, and a port in range.
func (t *DBTarget) validateIdentity(key string) (errs []error) {
	if t.ID == "" {
		errs = append(errs, fmt.Errorf("%s.id is required: a name for this database, "+
			"for example orders-primary (it identifies this database in yCrash)", key))
	} else if err := targetIDError(key, t.ID); err != nil {
		errs = append(errs, err)
	}
	if t.Host == "" {
		errs = append(errs, fmt.Errorf("%s.host is required: the database server's host name or address", key))
	}
	if t.Username == "" {
		errs = append(errs, fmt.Errorf("%s.username is required: the database user to connect as", key))
	}

	if t.Port < 1 || t.Port > 65535 {
		errs = append(errs, fmt.Errorf("%s.port %d is out of range (1-65535)", key, t.Port))
	}

	return errs
}

// validateTLS fills in defaults and refuses contradictory combinations.
func (t *DBTarget) validateTLS(key string) (warnings []string, errs []error) {
	if t.TLS == nil {
		t.TLS = &TargetTLS{}
	}

	enabled, verified := t.TLSEnabled(), t.TLSVerified()
	verifyAsked := t.TLS.VerifyServerCertificate != nil && *t.TLS.VerifyServerCertificate

	switch {
	case !enabled && verifyAsked:
		errs = append(errs, fmt.Errorf("%s.tls.verifyServerCertificate is true but "+
			"tls.enabled is false - a certificate can only be checked over TLS", key))

	case !enabled && t.TLS.CAFile != "" && t.TLS.ServerName != "":
		errs = append(errs, fmt.Errorf("%s.tls.caFile and tls.serverName have no effect "+
			"when tls.enabled is false - remove them, or enable TLS", key))

	case !enabled && t.TLS.CAFile != "":
		errs = append(errs, fmt.Errorf("%s.tls.caFile has no effect "+
			"when tls.enabled is false - remove it, or enable TLS", key))

	case !enabled && t.TLS.ServerName != "":
		errs = append(errs, fmt.Errorf("%s.tls.serverName has no effect "+
			"when tls.enabled is false - remove it, or enable TLS", key))

	case !enabled:
		warnings = append(warnings, key+".tls.enabled=false - the connection will not be "+
			"encrypted; credentials and captured query text would cross the network in plaintext.")

	case !verified && t.TLS.CAFile != "":
		errs = append(errs, fmt.Errorf("%s.tls.caFile is set but "+
			"tls.verifyServerCertificate is not true - the CA is used only to verify the server's "+
			"certificate; set verifyServerCertificate: true, or remove caFile", key))
	}

	// Read now, so a bad file fails validation rather than the capture window. A relative
	// path is made absolute against the directory the agent starts in.
	if verified && t.TLS.CAFile != "" {
		caFile, err := checkCAFile(t.TLS.CAFile)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s.tls.caFile: %w", key, err))
		}

		t.TLS.CAFile = caFile
	}

	t.TLS.Enabled = &enabled
	t.TLS.VerifyServerCertificate = &verified

	return warnings, errs
}

// checkCAFile is path made absolute, after reading it as PEM certificates.
func checkCAFile(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path, err
	}

	pem, err := os.ReadFile(abs)
	if err != nil {
		return abs, err
	}

	if !x509.NewCertPool().AppendCertsFromPEM(pem) {
		return abs, fmt.Errorf("%s holds no PEM certificate", abs)
	}

	return abs, nil
}

// agentOnDBHostWarning is said whenever the declaration is made.
func agentOnDBHostWarning(key string) string {
	return key + ".agentOnDbHost=true - this machine's process list, " +
		"connection table, kernel messages and kernel settings will be captured and filed " +
		"under the database whenever the run cannot establish for itself that this machine is the database's " +
		"machine. A run that establishes it is not still skips them."
}

// PasswordVariableError is a ${NAME} reference in a database password whose
// variable is not set, or is set to nothing.
type PasswordVariableError struct {
	// Key is the block's key, as in db.password.
	Key  string
	Name string
	// Empty is a variable set to nothing; otherwise the variable is not set at all.
	Empty bool
	// References is the password as written when it is made of ${NAME}
	// references alone, and so safe to print; empty when part of it is typed in
	// the file.
	References string
}

func (e *PasswordVariableError) Error() string {
	if e.Empty {
		return fmt.Sprintf("%s.password references ${%s}, which is set but empty", e.Key, e.Name)
	}

	return fmt.Sprintf("%s.password references ${%s}, which is not set in the environment of the yc process "+
		"(for a service, the environment its unit or wrapper sets, not your shell's)", e.Key, e.Name)
}

// expandPassword resolves ${NAME} in the password from the environment. Each
// reference it cannot fill in is a *PasswordVariableError.
func (t *DBTarget) expandPassword(key string) []error {
	if t.Password == "" {
		return nil
	}

	var errs []error

	references := ""
	if envRef.ReplaceAllString(t.Password, "") == "" {
		references = t.Password
	}

	reported := map[string]bool{}

	t.Password = envRef.ReplaceAllStringFunc(t.Password, func(ref string) string {
		name := ref[2 : len(ref)-1]

		value, ok := os.LookupEnv(name)
		if ok && value != "" {
			return value
		}

		if !reported[name] {
			reported[name] = true
			errs = append(errs, &PasswordVariableError{Key: key, Name: name, Empty: ok, References: references})
		}

		return ref
	})

	return errs
}

func newDuration(d time.Duration) *Duration {
	wrapped := Duration(d)
	return &wrapped
}

// mappingEntry is the key and value of name in a mapping, << merges included; nil for a
// node that is not a mapping or has no such key.
func mappingEntry(node *yaml.Node, name string) (key, value *yaml.Node) {
	if node == nil {
		return nil, nil
	}

	node = unaliased(node)
	if node.Kind != yaml.MappingNode {
		return nil, nil
	}

	var merged []*yaml.Node

	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]

		switch {
		case k.Value == "<<" && k.ShortTag() == "!!merge":
			if list := unaliased(v); list.Kind == yaml.SequenceNode {
				merged = append(merged, list.Content...)
			} else {
				merged = append(merged, v)
			}

		case k.Value == name:
			return k, v
		}
	}

	for _, m := range merged {
		if k, v := mappingEntry(m, name); k != nil {
			return k, v
		}
	}

	return nil, nil
}
