package postgres

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Shared engine for pg_deadlocks.txt/pg_timeouts.txt/pg_checkpoint_log.txt/pg_errors.txt; only the matcher differs. Body is raw bytes, not per-row.
// log_line_prefix may start with '#' and csvlog DETAIL fields hold real newlines, so no scan finds a terminator — bytes= marks the end.
const (
	// DefaultLogTailInterval is the poll cadence. Log is append-only (rotation renames, not truncates) so polling loses nothing, unlike pg_stat_activity's missed-sample loss.
	// 10s, not 60s: bounds how much evidence a cancelled window loses.
	DefaultLogTailInterval = 10 * time.Second

	// LogDrainBudget bounds WriteClosing's drain, checked between reads since os.File.Read takes no context (a hung read can still exceed it).
	// Four Closing implementations add up to 4x this beyond moduleDeadline, though pg_explain.txt's fires only where the closing sample never ran.
	LogDrainBudget = 5 * time.Second

	// MaxScanBytes is the per-sample read cap. Beyond it the tail seeks to EOF and records scan_truncated=true skipped_bytes=<n> instead of matched=0.
	// A deadlock may have occurred in the skipped gap.
	MaxScanBytes = 16 << 20

	// MaxArtifactBytes bounds everything this collector writes (headers + bodies) across all samples and the drain.
	// The window's own preamble/closing block are separate.
	MaxArtifactBytes = 32 << 20

	// MaxEventBytes bounds one copied event, truncation mark counted inside the cap.
	// Byte-based, not truncateRunes: that rewrites invalid UTF-8 to U+FFFD and counts runes against a byte cap.
	MaxEventBytes = 256 << 10

	// MaxEventLines caps an event with no provable end, so it can't swallow the rest
	// of the file into one block.
	MaxEventLines = 200
)

// eventTruncationMark is counted inside MaxEventBytes rather than added to it.
const eventTruncationMark = "..."

// headFingerprint is bytes kept from offset 0 to detect a file truncated and regrown
// past the saved offset — invisible to a size check alone.
const headFingerprint = 64

// logFormat identifies which of PostgreSQL's three log encodings the body uses.
type logFormat string

const (
	logFormatJSON   logFormat = "jsonlog"
	logFormatCSV    logFormat = "csvlog"
	logFormatStderr logFormat = "stderr"
)

// logFormatPreference is most-structured first: SQLSTATE beats a translatable message, one line beats a record spanning physical lines.
// jsonlog requires PostgreSQL 15+; destinations are read from the server, not assumed.
var logFormatPreference = []logFormat{logFormatJSON, logFormatCSV, logFormatStderr}

// reason* explain why there is no log to read; never paired with matched=, so
// absence never renders as a measured 0.
const (
	// reasonCollectorOff: logging_collector is off, so the server writes no file.
	reasonCollectorOff = "collector_off"

	// reasonUnresolved: no route produced a path.
	reasonUnresolved = "unresolved"

	// reasonUnreadable: a path was found but this process cannot open it — the
	// default outcome on a default install, where log files are 0600 owned by postgres.
	reasonUnreadable = "unreadable"

	// reasonSettingsUnread: resolution could not run at all - the settings read
	// failed and no route answered.
	reasonSettingsUnread = "settings_unread"
)

// How the source was found, written into every block as log_resolved_by= so a
// guess is never read as a fact.
const (
	resolvedByCurrentLogfiles = "current_logfiles"
	resolvedByFunction        = "pg_current_logfile"
	resolvedByGlob            = "glob"
)

// matchedBy is how events were recognised; on stderr always message, unless by level.
// SQLSTATE-via-%e was dropped: the one path where a match could succeed while the boundary rule ran blind.
const (
	matchedBySQLState = "sqlstate"
	matchedByMessage  = "message"
	matchedBySeverity = "severity"
)

// logSettings holds what log resolution needs, read on the tail's first sample.
// data_directory/log_directory/log_filename are superuser-only GUCs; pg_settings returns NULL (not an error) for them to a lesser role, hence reason=unresolved not a failure.
type logSettings struct {
	dataDirectory    string
	logDirectory     string
	logFilename      string
	loggingCollector string
	logDestination   string

	// logLinePrefix is the stderr format's line prefix template. pg_explain.txt reads
	// it for %Q, the one place a stderr entry carries a query identifier; the other
	// tails ignore it.
	logLinePrefix string

	// lcMessages is the language the server writes its messages in, which decides
	// whether the full capture's message rules apply, and lcMessagesSource where it
	// was set (pg_settings.source).
	lcMessages       string
	lcMessagesSource string

	// logTimezone is the zone the server writes entries' times in.
	logTimezone string

	// serverAddr is host(inet_server_addr()); empty means a unix socket, which is
	// itself proof the server is this host.
	serverAddr string

	// currentLogfileDenied and currentLogfileFormatDenied are true when this role
	// may not execute pg_current_logfile() or pg_current_logfile(text). The function
	// route then skips the call, since each refusal is an ERROR in the server's own
	// log. False when the check did not run, so the call is tried.
	currentLogfileDenied       bool
	currentLogfileFormatDenied bool

	// read is false when the statement behind these failed, which is the
	// difference between reason=unresolved and reason=settings_unread.
	read bool
}

// collectorOff reports whether the settings read say the server writes no log file.
func (s logSettings) collectorOff() bool {
	return s.read && strings.EqualFold(s.loggingCollector, "off")
}

// english reports whether these settings say the server writes its messages in
// English. Settings not read say nothing, so they count as another language.
func (s logSettings) english() bool {
	return s.read && englishLanguage(s.lcMessages, s.lcMessagesSource)
}

// sessionEnglish reports whether the session that read these settings gets its own
// errors in English, wherever its lc_messages was set.
func (s logSettings) sessionEnglish() bool {
	return s.read && englishLocale(s.lcMessages)
}

// functionDenied is whether the function route's call would be refused: the form
// taking a format when log_destination names one this agent reads, the no-argument
// form otherwise.
func (s logSettings) functionDenied() bool {
	if len(destinationFormats(s.logDestination)) > 0 {
		return s.currentLogfileFormatDenied
	}

	return s.currentLogfileDenied
}

// logSettingsSQL: scalar subqueries over pg_settings, not SHOW/current_setting() —
// those raise for a name this role can't see, where pg_settings returns NULL instead.
const logSettingsSQL = `SELECT
    (SELECT setting FROM pg_catalog.pg_settings WHERE name = 'data_directory'),
    (SELECT setting FROM pg_catalog.pg_settings WHERE name = 'log_directory'),
    (SELECT setting FROM pg_catalog.pg_settings WHERE name = 'log_filename'),
    (SELECT setting FROM pg_catalog.pg_settings WHERE name = 'logging_collector'),
    (SELECT setting FROM pg_catalog.pg_settings WHERE name = 'log_destination'),
    (SELECT setting FROM pg_catalog.pg_settings WHERE name = 'log_line_prefix'),
    (SELECT setting FROM pg_catalog.pg_settings WHERE name = 'lc_messages'),
    (SELECT source FROM pg_catalog.pg_settings WHERE name = 'lc_messages'),
    (SELECT setting FROM pg_catalog.pg_settings WHERE name = 'log_timezone'),
    host(inet_server_addr()),
    has_function_privilege('pg_catalog.pg_current_logfile()', 'EXECUTE'),
    has_function_privilege('pg_catalog.pg_current_logfile(text)', 'EXECUTE')`

// logLocationFormatSQL always names a format: the no-arg pg_current_logfile()
// prefers stderr first, the inverse of the matcher's preference order.
const logLocationFormatSQL = `SELECT pg_current_logfile($1)`

func readLogSettings(ctx context.Context, q Querier) (logSettings, error) {
	ctx, cancel := statementContext(ctx)
	defer cancel()

	var dataDirectory, logDirectory, logFilename, loggingCollector, logDestination,
		logLinePrefix, lcMessages, lcMessagesSource, logTimezone, serverAddr *string

	var currentLogfile, currentLogfileFormat *bool

	err := q.QueryRow(ctx, logSettingsSQL).Scan(
		&dataDirectory, &logDirectory, &logFilename, &loggingCollector, &logDestination,
		&logLinePrefix, &lcMessages, &lcMessagesSource, &logTimezone, &serverAddr, &currentLogfile,
		&currentLogfileFormat)
	if err != nil {
		return logSettings{}, err
	}

	return logSettings{
		dataDirectory:              text(dataDirectory),
		logDirectory:               text(logDirectory),
		logFilename:                text(logFilename),
		loggingCollector:           text(loggingCollector),
		logDestination:             text(logDestination),
		logLinePrefix:              text(logLinePrefix),
		lcMessages:                 text(lcMessages),
		lcMessagesSource:           text(lcMessagesSource),
		logTimezone:                text(logTimezone),
		serverAddr:                 text(serverAddr),
		currentLogfileDenied:       isFalse(currentLogfile),
		currentLogfileFormatDenied: isFalse(currentLogfileFormat),
		read:                       true,
	}, nil
}

// isFalse is a privilege check's refusal: NULL is not one.
func isFalse(v *bool) bool { return v != nil && !*v }

// logSource is the resolved file (path, format, how found).
// Success is cached; failure is retried each sample, so a transient failure costs one block, not the run.
type logSource struct {
	// path is absolute and in this process's namespace; raw is what the winning
	// route named, which may be relative to the data directory.
	path string
	raw  string

	format     logFormat
	resolvedBy string

	// route is the route that found a file taken from the M3 cycles; empty where
	// resolvedBy names the route.
	route string

	// available is every destination the cluster writes, so a bundle says what
	// it could have read as well as what it did.
	available []logFormat

	// reason is why there is no readable source. Never written beside matched=.
	reason string

	// err is the last route's SQL error, already redacted (not necessarily the
	// only failure).
	err string

	// functionSkipped: the function route was not called, since this role may not
	// execute pg_current_logfile.
	functionSkipped bool

	// settingsHidden: no route found the log, and this role may not read data_directory
	// or log_directory, which say where it is.
	settingsHidden bool

	// missing: the file named, which could not be read, does not exist on this machine.
	missing bool
}

// rotationRoute is the route a rotation is checked through: the one that found the file.
func (s logSource) rotationRoute() string { return cmp.Or(s.route, s.resolvedBy) }

func (s logSource) formatNames() string {
	names := make([]string, len(s.available))
	for i, f := range s.available {
		names[i] = string(f)
	}

	return strings.Join(names, ",")
}

// logAccess reports the result of the open test; logAccessReason says why it is
// not direct. Unknown means the test could not run at all — not a denial, which
// maps to none with its own reason.
func (s logSource) logAccess() string {
	switch s.reason {
	case "":
		return LogAccessDirect

	case reasonSettingsUnread:
		return LogAccessUnknown
	}

	return LogAccessNone
}

// logAccessReason is empty exactly when logAccess is direct: a reason is mandatory
// whenever the fact is not the decided one.
func (s logSource) logAccessReason() string { return s.reason }

// matchedBy is how this tail's events were recognised: by message on stderr,
// where no code is available, and wherever the matcher's every code is paired
// with its message - a LOG line's 00000 names nothing, so the message decided.
func (t *logTail) matchedBy() string {
	if len(t.match.severity) > 0 {
		return matchedBySeverity
	}

	if t.source.format == logFormatStderr || t.match.messageDecides() {
		return matchedByMessage
	}

	return matchedBySQLState
}

// Three routes in order. pg_current_logfile() is denied to pg_monitor on PG14-16 (EXECUTE grant landed in 17); current_logfiles needs only data_directory.
// Not redundant: a hardened deployment can expose log_directory but not data_directory, where only the function route finds the current file.
// A nil q has no connection, so the function route is not taken.
func resolveLogSource(ctx context.Context, q Querier, s logSettings, redact func(error) string) logSource {
	var src logSource

	// No route needed: collector off means there is no file.
	if s.collectorOff() {
		src.reason = reasonCollectorOff
		return src
	}

	if raw, format, available, ok := resolveFromCurrentLogfiles(s); ok {
		src.raw, src.format, src.available, src.resolvedBy = raw, format, available, resolvedByCurrentLogfiles
		return finishLogSource(src, s)
	}

	// Without a connection there is no server to ask.
	if q != nil {
		src.functionSkipped = s.functionDenied()

		raw, format, available, err, ok := resolveFromFunction(ctx, q, s)
		if err != nil && redact != nil {
			src.err = redact(err)
		}
		if ok {
			src.raw, src.format, src.available, src.resolvedBy = raw, format, available, resolvedByFunction

			// Relative path with no data_directory to resolve against: the route didn't
			// conclude, but raw is kept as what the server said.
			if resolved := finishLogSource(src, s); resolved.path != "" {
				return resolved
			}

			src.resolvedBy = ""
			src.format = ""
		}
	}

	if raw, format, available, ok := resolveFromGlob(s); ok {
		src.raw, src.format, src.available, src.resolvedBy = raw, format, available, resolvedByGlob
		return finishLogSource(src, s)
	}

	// No route succeeds for a bare LOGIN role on any supported version (all three
	// GUCs are superuser-only, the function needs EXECUTE) — this is where that lands.
	src.reason = reasonUnresolved
	if !s.read {
		src.reason = reasonSettingsUnread
	}

	src.settingsHidden = s.read && (s.dataDirectory == "" || s.logDirectory == "")

	return src
}

// finishLogSource resolves the route's raw answer to a path and tests only that the file opens, not directory listing.
// A hardened 0711 dir may deny listing while the file inside still opens; glob is the one route needing directory read.
func finishLogSource(src logSource, s logSettings) logSource {
	resolved, ok := resolveLogfile(src.raw, s.dataDirectory)
	if !ok {
		return src
	}

	src.path = resolved

	if !isReadable(resolved) {
		src.reason = reasonUnreadable

		_, err := os.Stat(resolved)
		src.missing = errors.Is(err, fs.ErrNotExist)
	}

	return src
}

// resolveFromCurrentLogfiles reads PostgreSQL's <data_directory>/current_logfiles: one line per destination, "<format> <path>" relative to the data directory.
// Re-read every sample (how rotation is noticed); a malformed line is skipped, not fatal.
func resolveFromCurrentLogfiles(s logSettings) (raw string, format logFormat, available []logFormat, ok bool) {
	if s.dataDirectory == "" {
		return "", "", nil, false
	}

	content, err := os.ReadFile(filepath.Join(s.dataDirectory, "current_logfiles"))
	if err != nil {
		return "", "", nil, false
	}

	paths := map[logFormat]string{}

	for line := range strings.SplitSeq(string(content), "\n") {
		name, path, found := strings.Cut(strings.TrimSpace(line), " ")
		if !found {
			continue
		}

		f := logFormat(name)
		if !slices.Contains(logFormatPreference, f) {
			continue
		}

		paths[f] = strings.TrimSpace(path)
	}

	for _, f := range logFormatPreference {
		if _, held := paths[f]; held {
			available = append(available, f)
		}
	}

	if len(available) == 0 {
		return "", "", nil, false
	}

	return paths[available[0]], available[0], available, true
}

// resolveFromFunction asks pg_current_logfile per destination in preference order,
// falling back to the no-arg form only when log_destination lists nothing usable.
// A role that may not execute the form needed calls nothing.
func resolveFromFunction(ctx context.Context, q Querier, s logSettings) (
	raw string, format logFormat, available []logFormat, err error, ok bool,
) {
	if s.functionDenied() {
		return "", "", nil, nil, false
	}

	available = destinationFormats(s.logDestination)

	for _, f := range available {
		path, callErr := currentLogfile(ctx, q, string(f))
		if callErr != nil {
			err = callErr
			continue
		}

		if path != "" {
			return path, f, available, err, true
		}
	}

	if len(available) > 0 {
		return "", "", available, err, false
	}

	path, callErr := currentLogfile(ctx, q, "")
	if callErr != nil {
		return "", "", nil, callErr, false
	}

	if path == "" {
		return "", "", nil, err, false
	}

	format = formatFromExtension(path)

	return path, format, []logFormat{format}, err, true
}

func currentLogfile(ctx context.Context, q Querier, format string) (string, error) {
	ctx, cancel := statementContext(ctx)
	defer cancel()

	var logfile *string

	if format == "" {
		if err := q.QueryRow(ctx, logLocationSQL).Scan(&logfile); err != nil {
			return "", err
		}

		return text(logfile), nil
	}

	if err := q.QueryRow(ctx, logLocationFormatSQL, format).Scan(&logfile); err != nil {
		return "", err
	}

	return text(logfile), nil
}

// resolveFromGlob composes log_directory + log_filename (may carry strftime escapes, e.g. %Y-%m-%d_%H%M%S) and takes the newest match — a guess at the rotation.
// Extension substituted first: log_filename names only the stderr file; PostgreSQL swaps trailing .log for .csv/.json (or appends), else glob tails the wrong file on a csvlog-only cluster.
// The one route needing directory read (listing); others only traverse.
func resolveFromGlob(s logSettings) (raw string, format logFormat, available []logFormat, ok bool) {
	if s.logFilename == "" {
		return "", "", nil, false
	}

	dir := s.logDirectory
	if dir == "" {
		return "", "", nil, false
	}

	if !isAbsolutePath(dir) {
		if s.dataDirectory == "" {
			return "", "", nil, false
		}

		dir = filepath.Join(s.dataDirectory, dir)
	}

	available = destinationFormats(s.logDestination)
	if len(available) == 0 {
		available = logFormatPreference
	}

	for _, f := range available {
		pattern := filepath.Join(dir, globPattern(substituteExtension(s.logFilename, f)))

		if newest, found := newestMatch(pattern); found {
			return newest, f, available, true
		}
	}

	return "", "", available, false
}

func newestMatch(pattern string) (string, bool) {
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return "", false
	}

	type candidate struct {
		path string
		at   time.Time
	}

	var candidates []candidate
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil {
			continue
		}

		candidates = append(candidates, candidate{path: match, at: info.ModTime()})
	}

	if len(candidates) == 0 {
		return "", false
	}

	// Name is the tie-break: same-tick mtimes would otherwise resolve differently
	// between samples, read as a spurious rotation.
	slices.SortFunc(candidates, func(a, b candidate) int {
		if order := b.at.Compare(a.at); order != 0 {
			return order
		}

		return cmp.Compare(a.path, b.path)
	})

	return candidates[0].path, true
}

// globPattern replaces strftime escapes with '*' (collapsed) — the guess is exactly
// which rotation this matches.
func globPattern(filename string) string {
	var out strings.Builder

	for i := 0; i < len(filename); i++ {
		if filename[i] != '%' || i+1 >= len(filename) {
			// Escape glob metacharacters so a customer's log_filename can't silently
			// widen the pattern.
			if strings.ContainsRune(`*?[]\`, rune(filename[i])) {
				out.WriteByte('\\')
			}

			out.WriteByte(filename[i])

			continue
		}

		i++

		if !strings.HasSuffix(out.String(), "*") {
			out.WriteByte('*')
		}
	}

	return out.String()
}

// substituteExtension is PostgreSQL's own rule for the non-stderr destinations:
// a trailing .log is replaced, anything else is appended to.
func substituteExtension(filename string, format logFormat) string {
	var extension string

	switch format {
	case logFormatCSV:
		extension = ".csv"
	case logFormatJSON:
		extension = ".json"
	default:
		return filename
	}

	return strings.TrimSuffix(filename, ".log") + extension
}

func formatFromExtension(path string) logFormat {
	switch filepath.Ext(path) {
	case ".csv":
		return logFormatCSV
	case ".json":
		return logFormatJSON
	}

	return logFormatStderr
}

// destinationFormats narrows log_destination to formats this agent reads, in
// preference order; syslog/eventlog are dropped, not mapped.
func destinationFormats(logDestination string) []logFormat {
	var formats []logFormat

	for _, f := range logFormatPreference {
		for name := range strings.SplitSeq(logDestination, ",") {
			if logFormat(strings.TrimSpace(name)) == f {
				formats = append(formats, f)
				break
			}
		}
	}

	return formats
}

// eventMatch distinguishes the two artifacts: SQLSTATE match is exact and locale/version-independent.
// stderr matches on message text, which lc_messages translates — a known blind spot, not a workaround.
type eventMatch struct {
	sqlstate []string
	message  []string

	// paired lists codes ambiguous by SQLSTATE alone, matched on code+message when both are available.
	// 57014 (query_canceled) fires for both client cancel and pg_cancel_backend(); 55P03 (lock_not_available) fires for FOR UPDATE NOWAIT with no timeout.
	// On a non-English cluster these under-match rather than mis-attribute.
	paired []string

	// messageSuffix additionally requires the message's *first line* to end with one of these.
	// auto_explain and log_min_duration_statement both open "duration: <n> ms ", so only what follows tells a plan from a slow-query transcript.
	messageSuffix []string

	// messageContains is the other way past that requirement: a first line carrying one
	// of these is accepted too. pg_explain.txt's tail takes auto_explain's "plan:" entries
	// by suffix and log_min_duration_statement's "execute" records by this.
	messageContains []string

	// severity matches on the entry's level in place of its code and message: every
	// entry at one of these, less any a matcher in exclude takes. Each excluded matcher
	// is run as its own tail runs it, so no entry is copied by both tails.
	severity []string
	exclude  []eventMatch

	// every takes each entry, whatever its level, translated levels included.
	every bool
}

// messageDecides is true when no code alone can match: every SQLSTATE the
// matcher accepts is paired with its message, which is the shape a LOG-severity
// event has - 00000 is every LOG line's code.
func (m eventMatch) messageDecides() bool {
	if len(m.sqlstate) == 0 {
		return true
	}

	return !slices.ContainsFunc(m.sqlstate, func(code string) bool {
		return !slices.Contains(m.paired, code)
	})
}

func (m eventMatch) matches(sqlstate, message string) bool {
	if !slices.Contains(m.sqlstate, sqlstate) {
		return false
	}

	if !slices.Contains(m.paired, sqlstate) {
		return true
	}

	return m.matchesMessage(message)
}

// matchesRecord is the csvlog and jsonlog test, where a record carries its level and code.
func (m eventMatch) matchesRecord(severity, sqlstate, message string) bool {
	if m.every {
		return true
	}

	if len(m.severity) == 0 {
		return m.matches(sqlstate, message)
	}

	return slices.Contains(m.severity, severity) &&
		!slices.ContainsFunc(m.exclude, func(x eventMatch) bool { return x.matchesRecord(severity, sqlstate, message) })
}

// matchesStderr is the stderr test, where a line carries its level but no code.
func (m eventMatch) matchesStderr(severity, message string) bool {
	if m.every {
		return true
	}

	if len(m.severity) == 0 {
		return m.matchesMessage(message)
	}

	return slices.Contains(m.severity, severity) &&
		!slices.ContainsFunc(m.exclude, func(x eventMatch) bool { return x.matchesStderr(severity, message) })
}

func (m eventMatch) matchesMessage(s string) bool {
	if !slices.ContainsFunc(m.message, func(want string) bool { return strings.HasPrefix(s, want) }) {
		return false
	}

	if len(m.messageSuffix) == 0 && len(m.messageContains) == 0 {
		return true
	}

	// First line only: csvlog and jsonlog deliver the whole multi-line message here,
	// and every line after the first belongs to the plan body, not the predicate.
	first := s
	if at := strings.IndexAny(first, "\r\n"); at >= 0 {
		first = first[:at]
	}

	first = strings.TrimRight(first, " \t")

	return slices.ContainsFunc(m.messageSuffix, func(want string) bool {
		return strings.HasSuffix(first, want)
	}) || slices.ContainsFunc(m.messageContains, func(want string) bool {
		return strings.Contains(first, want)
	})
}

// severityKeywords open an entry, secondaryKeywords continue one. Both are English-only by design.
// PostgreSQL translates them (postgres:18: German ERROR->FEHLER, STATEMENT:->ANWEISUNG:; Russian translates all eight).
// Keeping English means a translated cluster fails the message match first, yielding clean matched=0 rather than a mis-bounded event.
var severityKeywords = []string{"DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "LOG", "FATAL", "PANIC"}

var secondaryKeywords = []string{"DETAIL", "HINT", "QUERY", "CONTEXT", "STATEMENT", "LOCATION"}

// keywordAt matches "KEYWORD:" and returns the rest with leading whitespace trimmed.
// PostgreSQL emits two spaces after the colon (confirmed in its translation catalogues); matching any run avoids matching nothing on real servers.
func keywordAt(s string, keywords []string) (rest string, ok bool) {
	for _, keyword := range keywords {
		if len(s) <= len(keyword) || s[len(keyword)] != ':' || s[:len(keyword)] != keyword {
			continue
		}

		return strings.TrimLeft(s[len(keyword)+1:], " \t"), true
	}

	return "", false
}

// keywordIndex finds the earliest keyword match by position, not list order — callers compare severity vs. secondary positions, only comparable that way.
// Bias is toward over-copying: an under-copied event loses evidence permanently.
func keywordIndex(line string, keywords []string) int {
	at := -1

	for _, keyword := range keywords {
		if i := strings.Index(line, keyword+":"); i >= 0 && (at < 0 || i < at) {
			at = i
		}
	}

	return at
}

// eventRedaction is what a log tail replaces in each matched event before writing it.
type eventRedaction interface {
	// endedEvent returns event, read in format and left by the tail as end says, with
	// its values replaced, and how many it replaced.
	endedEvent(event []byte, format logFormat, end eventEnd) ([]byte, int)
}

// logTail is stateful across samples: file handle, offset, and a partial event
// held over from one Sample call to the next.
type logTail struct {
	// name is the artifact's source=, and scope is its scope=.
	name  string
	scope string

	match eventMatch

	// redaction is what is replaced in each event before it is written; nil copies
	// events verbatim.
	redaction eventRedaction

	// firstLines writes a matched stderr entry's first line as soon as that line is
	// whole, in place of the whole entry once the next one shows where it ended.
	firstLines bool

	// monitoringUser is the role whose csvlog and jsonlog records are left out before
	// they are counted, and counted on their own; empty leaves out none.
	monitoringUser string

	// maxLines is the most events one read writes; the others are counted. 0 is no limit.
	maxLines int

	// rereadSettings reads the settings at every read that has a connection, in place
	// of keeping the first ones read. A read that fails, or has no connection, keeps
	// the last ones read.
	rereadSettings bool

	// noHeaders writes each block's body without its header line, so the file holds
	// only the log's entries.
	noHeaders bool

	// summary adds up every block written, for a file with no header line to say it.
	summary TailSummary

	settings     logSettings
	haveSettings bool

	// knownSettings and knownFile are what the M3 cycles last read, used only by a tail
	// without a connection: the settings until it has some, the file at its first open.
	knownSettings logSettings
	knownFile     logSource

	// start, unless nil, is where pg_log_history.txt ended, at which the tail's first
	// open of that file begins in place of the file's end.
	start *logStart

	// tried is whether the tail has tried to open its source before, so that a first
	// open after that says the interval before it was never read.
	tried bool

	source logSource

	// file != nil means resolved. A resolve/open failure retries next sample, so a
	// log file that becomes readable mid-window is picked up.
	file *os.File

	// offset is the read position in file. head is its first bytes at open,
	// re-verified each sample.
	offset int64
	head   []byte

	// lostPath/lostOffset remember a dropped handle (only rotation into an unreadable target causes this); lostPath == "" iff no handle has ever been held.
	// Any future code path that closes the handle mid-run must set both, or the next open will seek past missed bytes.
	lostPath   string
	lostOffset int64

	// pending holds a trailing incomplete unit (a read can end mid-line, or mid-record in csvlog where a quoted DETAIL field spans lines).
	// pendingIsEvent marks a matched stderr event whose end isn't provable yet — completed and copied on a later sample.
	pending        []byte
	pendingIsEvent bool

	// midLine: the read position is inside a line whose start was never read or was
	// given up, so the rest of it is dropped rather than read as a line of its own.
	midLine bool

	// entry is the stderr entry the read position is in, as far as the tail knows it.
	entry stderrPosition

	// written counts everything this collector puts in the file, headers
	// included, against MaxArtifactBytes.
	written int64
	full    bool

	// announced is whether a block has already carried the source's identity.
	// log_path= is ~90 bytes and the file is otherwise a few hundred.
	announced bool
}

func newLogTail(name string, match eventMatch) logTail {
	return logTail{name: name, scope: "cluster", match: match}
}

// setLastKnown gives the tail the log settings and the file the M3 cycles last read.
func (t *logTail) setLastKnown(k LastKnown) {
	t.knownSettings, t.knownFile = k.logSettings, k.logFile
}

// readsWithoutConnection reports whether the tail has log settings to read the log by
// without a connection.
func (t *logTail) readsWithoutConnection() bool { return t.knownSettings.read }

// openAt has the tail's first open of start's file begin where start says.
func (t *logTail) openAt(start *logStart) { t.start = start }

// logStart is where pg_log_history.txt ended in path, the file it read last, in format.
// path is empty until the history has read.
type logStart struct {
	path   string
	format logFormat
	offset int64
}

// openAtHistory opens the file pg_log_history.txt read, where it ended, in place of
// source's, which a rotation since may have replaced; the rotation check then moves on.
func (t *logTail) openAtHistory(source logSource) (logSource, bool) {
	if t.start == nil || t.start.path == "" || t.lostPath != "" || source.reason != "" {
		return source, false
	}

	historyFile := source
	historyFile.path, historyFile.format = t.start.path, t.start.format

	if err := t.open(historyFile, openAtHistoryEnd); err != nil {
		return source, false
	}

	return historyFile, true
}

// consumed excludes carried bytes, which belong to whichever block finally writes
// them — keeping from_offset/to_offset free of gaps and double-counting.
func (t *logTail) consumed() int64 { return t.offset - int64(len(t.pending)) }

// newRead starts a read at the current position, with the tail's rules for writing
// what it matches.
func (t *logTail) newRead() *tailRead {
	return &tailRead{
		from:           t.consumed(),
		redaction:      t.readRedaction(),
		firstLines:     t.firstLines,
		monitoringUser: t.monitoringUser,
		maxLines:       t.maxLines,
	}
}

// readRedaction is the tail's redaction for one read: the full capture's rules, in
// the language the settings last read give.
func (t *logTail) readRedaction() eventRedaction {
	if rules, ok := t.redaction.(*logRedaction); ok {
		return rules.inLanguage(t.settings)
	}

	return t.redaction
}

// tailRead is one sample's worth of reading, and every header key that is a
// statement about it rather than about the source.
type tailRead struct {
	from int64
	to   int64

	// events are the matched events, each newline-terminated. Kept apart rather than
	// concatenated so a caller can attribute one at a time.
	events  [][]byte
	matched int

	rotated      bool
	previousPath string
	previousTo   int64

	// resolvedLate: from_offset is where coverage begins, not where the prior block ended — first resolution happened after sample 1.
	// t0..here was never read, unrecoverable since the file's size at t0 isn't knowable after the fact.
	resolvedLate bool

	truncated     bool
	scanTruncated bool
	skipped       int64

	carryDropped    bool
	eventsTruncated int
	partial         bool

	// redaction is the tail's, applied to each event before the byte cap, so a long
	// statement's replacement does not leave its tail cut short; redacted counts what it
	// replaced.
	redaction eventRedaction
	redacted  int

	// firstLines, monitoringUser and maxLines are the tail's. monitoringUserLines
	// counts the monitoring user's records left out, written the events written, and
	// dropped the matched events maxLines left out.
	firstLines          bool
	monitoringUser      string
	maxLines            int
	monitoringUserLines int
	written             int
	dropped             int

	// maxEventLines cuts a stderr entry at that many lines; 0 is MaxEventLines.
	maxEventLines int

	// entry is where the stderr matcher stands, carried from one read to the next.
	entry stderrPosition
}

func (r *tailRead) body() []byte { return bytes.Join(r.events, nil) }

func (r *tailRead) eventLineLimit() int { return cmp.Or(r.maxEventLines, MaxEventLines) }

// sample always writes exactly one block, even when there's nothing to read — a
// missing sample= would be an unexplained gap in the sequence.
func (t *logTail) sample(ctx context.Context, q Querier, w io.Writer, sc SampleContext) error {
	read, ok, _ := t.readSample(ctx, q, sc.ErrorText)
	if !ok {
		return t.writeReasonBlock(w, sc)
	}

	return t.writeReadBlock(w, sc, read, false)
}

// readSample is one scheduled sample's reading without its block: resolve, read, follow a
// rotation. A held event stays held for the next sample. False when there is no source
// open to read, and t.source says why. q is nil where there is no connection to ask: the
// settings last read then hold, and the routes that need the server are not taken. The
// error is why the settings could not be read; errorText renders every error the
// source records.
func (t *logTail) readSample(ctx context.Context, q Querier, errorText func(error) string) (*tailRead, bool, error) {
	resolvedLate, settingsErr := t.resolveOnce(ctx, q, errorText)

	if t.file == nil {
		return nil, false, settingsErr
	}

	read := t.newRead()
	read.resolvedLate = resolvedLate

	t.readOpenFile(read, time.Time{})
	t.followRotation(ctx, q, read)

	// With its collector off the server writes no file: what the open one held has
	// been read, and the next read says why there is nothing more.
	if t.rereadSettings && t.settings.collectorOff() {
		t.flushPending(read)
		t.closeFile()
	}

	read.to = t.consumed()

	return read, true, settingsErr
}

// resolveOnce resolves and opens the source the first time it can and is a no-op after;
// a failure retries next call, so a log that becomes readable mid-window is still picked
// up. It reports whether that first open landed after the tail's first try, which makes
// from_offset a coverage start rather than a continuation, and why the settings could
// not be read.
func (t *logTail) resolveOnce(ctx context.Context, q Querier, errorText func(error) string) (
	resolvedLate bool, settingsErr error,
) {
	settingsErr = t.readSettings(ctx, q)

	if t.file != nil {
		return false, settingsErr
	}

	tried := t.tried
	t.tried = true

	// Without a connection, the M3 cycles' file is tried once, where it can be read,
	// before the routes.
	source := t.knownFile
	t.knownFile = logSource{}

	if q != nil || source.path == "" || !isReadable(source.path) {
		source = resolveLogSource(ctx, q, t.settings, errorText)
	}

	// Settings-read failure wins over a route's error: it's the root cause, and
	// reporting a route's denial would misdirect the operator toward a grant issue.
	if settingsErr != nil {
		source.err = errorText(settingsErr)
	}

	if opened, ok := t.openAtHistory(source); ok {
		source = opened
	} else if source.reason == "" {
		from := t.openFrom(source)

		if err := t.open(source, from); err != nil {
			source.reason = reasonUnreadable
		} else {
			resolvedLate = from == openAtEOF && tried
		}
	}

	// The history's end is where the first file opened begins, never a later one.
	if t.file != nil {
		t.start = nil
	}

	t.source = source
	t.announced = false

	return resolvedLate, settingsErr
}

// openAtEnd resolves and opens the log at its current end, writing nothing: the setup
// half for a collector that reads events back rather than transcribing them. Reports
// whether a handle was obtained; when false, t.source carries the reason= and
// log_access= the caller states instead of a count.
func (t *logTail) openAtEnd(ctx context.Context, q Querier, sc SampleContext) bool {
	t.resolveOnce(ctx, q, sc.ErrorText)

	return t.file != nil
}

// readEvents is sample()'s counterpart for a collector that attributes events rather than
// transcribing them: the matched events come back one slice each, leaving rendering, caps
// and counters to the caller. A pending event that ends at a line's end comes back with
// read.partial set. What the read ended inside, a line or a csvlog record the server is
// still writing, is kept for the next read, as sample() keeps it. A nil q skips
// rotation-following: after cancellation there is no connection left to ask.
func (t *logTail) readEvents(ctx context.Context, q Querier, deadline time.Time) ([][]byte, *tailRead) {
	read := t.newRead()

	if t.file == nil {
		return nil, read
	}

	t.readOpenFile(read, deadline)

	if q != nil {
		t.followRotation(ctx, q, read)
	}

	// Flushing a line the server is still writing would return part of it, and the next
	// read would skip the rest of it and lose the entry it starts.
	if t.pendingIsEvent && bytes.HasSuffix(t.pending, []byte("\n")) {
		t.flushPending(read)
	}

	read.to = t.consumed()

	return read.events, read
}

// readLastEvents is readEvents for the tail's last read, and closes the file. A pending
// event comes back with its whole lines, and a line the server was still writing is left
// out with carry_dropped=true.
func (t *logTail) readLastEvents(ctx context.Context, q Querier, deadline time.Time) ([][]byte, *tailRead) {
	defer t.closeFile()

	_, read := t.readEvents(ctx, q, deadline)

	if t.pendingIsEvent {
		whole := bytes.LastIndexByte(t.pending, '\n') + 1
		read.carryDropped = whole < len(t.pending)
		t.pending = t.pending[:whole]
	}

	t.flushPending(read)

	read.to = t.consumed()

	return read.events, read
}

// writeClosing drains whatever grew after the last sample; otherwise the window's final interval goes unread under status=complete.
// Needs no connection or context — must still run after cancellation — so it never re-resolves; a rotation between the last sample and close leaves the new file unread (named residual).
// Closes the handle: the collector's last call.
func (t *logTail) writeClosing(w io.Writer, sc SampleContext) error {
	read, ok := t.readDrain()
	if !ok {
		// Never resolved, as with a refused connection and no log settings: the
		// artifact keeps its preamble-plus-closing-block shape.
		return nil
	}

	return t.writeReadBlock(w, sc, read, true)
}

// readDrain is the closing read without its block, the held event flushed and the handle
// closed. False when there was no handle to drain.
func (t *logTail) readDrain() (*tailRead, bool) {
	if t.file == nil {
		return nil, false
	}

	defer t.closeFile()

	read := t.newRead()

	t.readOpenFile(read, time.Now().Add(LogDrainBudget))
	t.flushPending(read)

	read.to = t.consumed()

	return read, true
}

// writeBlock renders header+body into one buffer and issues a single Write.
// A failure mid-write would otherwise leave a bytes= promising content that never landed, making every later block unparseable.
func (t *logTail) writeBlock(w io.Writer, fields []headerField, body []byte, at time.Time) error {
	var block bytes.Buffer

	if !t.noHeaders {
		if err := writeBlockHeaderFormat(&block, t.name, t.scope, formatText, fields, at); err != nil {
			return err
		}
	}

	block.Write(body)

	t.written += int64(block.Len())
	if t.written >= MaxArtifactBytes {
		t.full = true
	}

	_, err := w.Write(block.Bytes())

	return err
}

// writeReasonBlock deliberately omits matched=: matched=0 beside a
// reason would let a receiver sum/average/render it as a real zero measurement.
func (t *logTail) writeReasonBlock(w io.Writer, sc SampleContext) error {
	source := t.source

	fields := []headerField{
		{"db", sc.Database},
		{"dbid", sc.Engine.DBID},
		{"sample", strconv.Itoa(sc.Index)},
		{"reason", source.reason},
		{"log_access", source.logAccess()},
	}

	if source.resolvedBy != "" {
		fields = append(fields, headerField{"log_resolved_by", source.resolvedBy})
	}

	if source.path != "" {
		fields = append(fields, headerField{"log_path", source.path})
	}

	if source.reason == reasonUnreadable {
		fields = append(fields, headerField{"log_readable", "false"})
	}

	if source.err != "" {
		fields = append(fields, headerField{"error", source.err})
	}

	t.summary.UnreadSamples++
	t.summary.NotRead = source.reason
	t.summary.NotReadPath = source.path
	t.summary.SettingsHidden = source.settingsHidden
	t.summary.unread = source.unreadState()

	// bytes=0, not omitted: absent bytes= is the window's own preamble/closing-block
	// signature.
	fields = append(fields, headerField{"bytes", "0"})

	return t.writeBlock(w, fields, nil, sc.At)
}

// writeReadBlock: every conditional field is omitted by default and only appears
// when it changed (e.g. log_path=, ~90 bytes, is announced once, not every block).
func (t *logTail) writeReadBlock(w io.Writer, sc SampleContext, read *tailRead, drain bool) error {
	fields := []headerField{
		{"db", sc.Database},
		{"dbid", sc.Engine.DBID},
	}

	// drain=true rather than a sample number: keeps samples_written honest against
	// the schedule.
	if drain {
		fields = append(fields, headerField{"drain", "true"})
	} else {
		fields = append(fields, headerField{"sample", strconv.Itoa(sc.Index)})
	}

	fields = append(fields, headerField{"log_format", string(t.source.format)})

	if !t.announced {
		fields = append(fields, headerField{"log_formats", t.source.formatNames()})
	}

	if !t.announced || read.rotated {
		fields = append(fields, headerField{"log_path", t.source.path})
	}

	if read.rotated {
		fields = append(fields, headerField{"log_path_previous", read.previousPath})
	}

	fields = append(fields, headerField{"log_resolved_by", t.source.resolvedBy})

	if !t.announced {
		fields = append(fields, headerField{"log_access", t.source.logAccess()})
	}

	if !drain {
		fields = append(fields, headerField{"matched_by", t.matchedBy()})
	}

	fields = append(fields,
		headerField{"from_offset", strconv.FormatInt(read.from, 10)},
		headerField{"to_offset", strconv.FormatInt(read.to, 10)},
	)

	fields = append(fields, readStateFields(read)...)

	if t.full {
		fields = append(fields, headerField{"artifact_full", "true"})
	}

	body := read.body()

	fields = append(fields, headerField{"matched", strconv.Itoa(read.matched)})

	if t.redaction != nil {
		fields = append(fields, headerField{"redacted", strconv.Itoa(read.redacted)})
	}

	fields = append(fields, headerField{"bytes", strconv.Itoa(len(body))})

	t.announced = true

	t.summary.Read = true
	t.summary.Entries += read.matched
	t.summary.SkippedBytes += read.skipped
	t.summary.EntriesCut += read.eventsTruncated

	if read.truncated {
		t.summary.Truncations++
	}

	if read.carryDropped {
		t.summary.LinesDropped++
	}

	return t.writeBlock(w, fields, body, sc.At)
}

// readStateFields is everything a read says about itself rather than about the source.
// Shared with readEvents' callers: dropping them reports a read that overran MaxScanBytes
// - and therefore returned nothing - as an ordinary empty one.
func readStateFields(read *tailRead) []headerField {
	var fields []headerField

	if read.resolvedLate {
		fields = append(fields, headerField{"resolved_late", "true"})
	}

	if read.rotated {
		// rotated=true signals from/to_offset are in the new file; previous_to_offset
		// gives the superseded file's own end.
		fields = append(fields,
			headerField{"rotated", "true"},
			headerField{"previous_to_offset", strconv.FormatInt(read.previousTo, 10)},
		)
	}

	if read.truncated {
		fields = append(fields, headerField{"file_truncated", "true"})

		// Same rebase as rotation; only emitted if rotation didn't already state it.
		if !read.rotated {
			fields = append(fields,
				headerField{"previous_to_offset", strconv.FormatInt(read.previousTo, 10)})
		}
	}

	if read.scanTruncated {
		fields = append(fields,
			headerField{"scan_truncated", "true"},
			headerField{"skipped_bytes", strconv.FormatInt(read.skipped, 10)},
		)
	}

	if read.carryDropped {
		fields = append(fields, headerField{"carry_dropped", "true"})
	}

	if read.eventsTruncated > 0 {
		fields = append(fields, headerField{"events_truncated", strconv.Itoa(read.eventsTruncated)})
	}

	if read.partial {
		fields = append(fields, headerField{"partial_event", "true"})
	}

	return fields
}

// readSettings caches success only; a failure leaves settings.read false, which
// separates reason=unresolved from reason=settings_unread. With no connection to read
// them over, the settings last read are kept, or where none were, the M3 cycles' are used.
func (t *logTail) readSettings(ctx context.Context, q Querier) error {
	if q == nil && !t.haveSettings && t.knownSettings.read {
		t.settings, t.haveSettings = t.knownSettings, true
	}

	if q == nil || (t.haveSettings && !t.rereadSettings) {
		return nil
	}

	settings, err := readLogSettings(ctx, q)
	if err != nil {
		return err
	}

	t.settings = settings
	t.haveSettings = true

	return nil
}

// openFrom is where a newly opened file is read from.
type openFrom int

const (
	// openAtEOF: first open of the run — seeks to EOF since events before t0 are
	// out of scope.
	openAtEOF openFrom = iota

	// openAtStart: a rotation target created during the window — read from 0, or
	// the gap between rotation and open is lost.
	openAtStart

	// openAtResume is the same file the tail already had a handle on and lost,
	// which continues where it left off: neither re-read nor skipped.
	openAtResume

	// openAtHistoryEnd: first open of the file pg_log_history.txt read last, where it
	// ended, so that no entry is in neither file nor in both.
	openAtHistoryEnd
)

func (t *logTail) openFrom(source logSource) openFrom {
	switch t.lostPath {
	case "":
		return openAtEOF

	case source.path:
		return openAtResume
	}

	return openAtStart
}

func (t *logTail) open(source logSource, from openFrom) error {
	file, err := os.Open(source.path)
	if err != nil {
		return err
	}

	t.file = file
	t.offset = 0
	t.head = nil
	t.pending = nil
	t.pendingIsEvent = false

	switch from {
	case openAtStart:
		// offset already 0: this file is entirely the window's.

	case openAtResume:
		t.offset = t.lostOffset

	case openAtHistoryEnd:
		t.offset = t.start.offset

	default:
		// Seeks to EOF: see openAtEOF.
		if info, err := file.Stat(); err == nil {
			t.offset = info.Size()
		}
	}

	t.lostPath, t.lostOffset = "", 0

	t.head = t.readHead()
	t.findPosition(source.format)

	return nil
}

// positionLookBack is how far before the read position the tail looks for the entry it is in.
const positionLookBack = 64 << 10

// findPosition reads the lines before the read position: whether it is inside one, and,
// in stderr, which entry it is in. A file opens between entries.
func (t *logTail) findPosition(format logFormat) {
	t.midLine, t.entry = false, stderrPosition{known: t.offset == 0}

	if t.offset == 0 {
		return
	}

	before := make([]byte, min(t.offset, positionLookBack))

	n, _ := t.file.ReadAt(before, t.offset-int64(len(before)))
	if n < len(before) {
		return
	}

	t.midLine = before[n-1] != '\n'

	if format != logFormatStderr {
		return
	}

	// The look-back opens the file, or else inside a line, which says nothing.
	at := stderrPosition{known: int64(n) == t.offset}

	if !at.known {
		start := bytes.IndexByte(before, '\n')
		if start < 0 {
			return
		}

		before = before[start+1:]
	}

	for len(before) > 0 {
		line, rest, whole := bytes.Cut(before, []byte("\n"))
		if !whole {
			at = at.after(string(line))

			break
		}

		if entry, opens := openStderrEntry(string(line), at); opens {
			at = stderrPosition{prefix: entry.prefix, known: true}
		}

		before = rest
	}

	t.entry = at
}

func (t *logTail) closeFile() {
	if t.file == nil {
		return
	}

	t.file.Close()
	t.file = nil
}

func (t *logTail) readHead() []byte {
	head := make([]byte, headFingerprint)

	n, err := t.file.ReadAt(head, 0)
	if n == 0 && err != nil && !errors.Is(err, io.EOF) {
		return nil
	}

	return head[:n]
}

// followRotation re-checks via whichever route resolved the source (route-agnostic) and switches within the sample.
// pg_rotate_logfile() leaves the old file neither truncated nor removed, so drain-then-switch is exact.
// One rotation per interval is lossless; a second skips the middle file for routes 1/2 (name only the current file) — glob doesn't have this gap.
func (t *logTail) followRotation(ctx context.Context, q Querier, read *tailRead) {
	path, format, ok := recheckLogSource(ctx, q, t.settings, t.source)
	if !ok || path == t.source.path {
		return
	}

	superseded := t.source

	// Flush before closing: previous_to_offset must reflect where the superseded
	// file was actually left, including any held event.
	t.flushPending(read)
	supersededTo := t.consumed()

	t.closeFile()

	rotated := t.source
	rotated.path = path
	rotated.format = format

	// Always openAtStart here: EOF-seek is only for t0, not every file the window sees.
	if err := t.open(rotated, openAtStart); err != nil {
		// Not adopted: this block stays a measurement of the drained file; the next sample re-resolves and reports reason=unreadable.
		// Position remembered so a target that becomes readable later resumes here instead of opening at its own EOF, which would skip everything written meanwhile under a fake matched=0.
		t.lostPath, t.lostOffset = superseded.path, t.offset
		t.source = superseded

		return
	}

	t.source = rotated

	read.rotated = true
	read.previousPath = superseded.path
	read.previousTo = supersededTo
	read.from = 0

	t.readOpenFile(read, time.Time{})
}

// recheckLogSource asks one route - the one that answered - where the current
// file is now. With a nil q the function route cannot be asked.
func recheckLogSource(ctx context.Context, q Querier, s logSettings, source logSource) (string, logFormat, bool) {
	switch source.rotationRoute() {
	case resolvedByCurrentLogfiles:
		raw, format, _, ok := resolveFromCurrentLogfiles(s)
		if !ok {
			return "", "", false
		}

		path, ok := resolveLogfile(raw, s.dataDirectory)

		return path, format, ok

	case resolvedByFunction:
		if q == nil {
			return "", "", false
		}

		raw, format, _, _, ok := resolveFromFunction(ctx, q, s)
		if !ok {
			return "", "", false
		}

		path, ok := resolveLogfile(raw, s.dataDirectory)

		return path, format, ok

	case resolvedByGlob:
		raw, format, _, ok := resolveFromGlob(s)
		if !ok {
			return "", "", false
		}

		return raw, format, true
	}

	return "", "", false
}

// logReadChunk bounds a single Read so LogDrainBudget can be checked between reads.
const logReadChunk = 1 << 20

// readOpenFile reads to the size the handle had when this sample looked, matching as it goes.
// deadline is zero for a scheduled sample (bounded by the window), set for the drain (bounded by nothing else).
func (t *logTail) readOpenFile(read *tailRead, deadline time.Time) {
	if t.file == nil {
		return
	}

	defer t.writePendingFirstLine(read)

	info, err := t.file.Stat()
	if err != nil {
		return
	}

	size := info.Size()

	t.checkTruncation(read, size)

	if size <= t.offset {
		return
	}

	if size-t.offset > MaxScanBytes {
		// Seeks to present: skipped_bytes= signals a possible missed event, distinct
		// from matched=0.
		t.flushPending(read)

		read.scanTruncated = true
		read.skipped += size - t.offset
		t.offset = size
		t.findPosition(t.source.format)

		return
	}

	for t.offset < size {
		if !deadline.IsZero() && time.Now().After(deadline) {
			return
		}

		chunk := make([]byte, min(size-t.offset, logReadChunk))

		n, err := t.file.ReadAt(chunk, t.offset)
		if n > 0 {
			t.offset += int64(n)
			t.consume(read, chunk[:n])
		}

		if err != nil {
			return
		}
	}
}

// checkTruncation catches log_truncate_on_rotation rewriting the file in place.
// Size shrinking catches the ordinary case; the head fingerprint catches truncate-then-regrow past the saved offset, which a size check alone reads as normal growth.
func (t *logTail) checkTruncation(read *tailRead, size int64) {
	head := t.readHead()

	truncated := size < t.offset || (len(t.head) > 0 && !bytes.HasPrefix(head, t.head))
	if !truncated {
		if len(head) > len(t.head) {
			t.head = head
		}

		return
	}

	t.flushPending(read)

	// Same rebase as rotation: from_offset would otherwise point at bytes that no
	// longer exist, making to_offset - from_offset negative.
	read.previousTo = t.offset
	read.from = 0

	t.offset = 0
	t.head = head
	t.midLine, t.entry = false, stderrPosition{known: true}
	read.truncated = true
}

// flushPending ends the pending run at a gap/close. A held event is written with partial_event=true ("end unproven", not "bytes missing").
// A held incomplete unit is dropped: appending post-gap bytes would weld two unrelated pieces into one fake event.
func (t *logTail) flushPending(read *tailRead) {
	t.writePendingFirstLine(read)

	if len(t.pending) == 0 {
		t.pendingIsEvent = false
		return
	}

	if t.pendingIsEvent {
		// Held mid-line, the event is cut; held at a line's end, only its end is unproven.
		end := endUnproven
		if t.pending[len(t.pending)-1] != '\n' {
			end = endCut
		}

		written := read.written

		read.events = appendEvent(read.events, t.pending, t.source.format, read, end)
		read.matched++

		// An event the read's line cap left out is not in the block to be marked.
		if read.written > written {
			read.partial = true
		}
	} else {
		read.carryDropped = true
	}

	// The rest of a line cut here belongs to what was just written or dropped.
	if cut := t.pending[bytes.LastIndexByte(t.pending, '\n')+1:]; len(cut) > 0 {
		t.midLine = true
		t.entry = t.entry.after(string(cut))
	}

	t.pending = nil
	t.pendingIsEvent = false
}

// consume runs the matcher over the pending bytes plus the new ones.
func (t *logTail) consume(read *tailRead, chunk []byte) {
	if t.full {
		// At cap: offsets still advance so the file stays honest about what was
		// skipped; the pending run ends here like any other gap.
		if len(t.pending) > 0 {
			read.carryDropped = true
		}

		t.pending = nil
		t.pendingIsEvent = false

		return
	}

	if t.midLine {
		end := bytes.IndexByte(chunk, '\n')
		if end < 0 {
			return
		}

		chunk = chunk[end+1:]
		t.midLine = false
	}

	data := chunk
	if len(t.pending) > 0 {
		data = append(bytes.Clone(t.pending), chunk...)
	}

	read.entry = t.entry

	events, pending, pendingIsEvent, matched := matchEvents(data, t.source.format, t.match, read)

	t.entry = read.entry

	read.events = append(read.events, events...)
	read.matched += matched

	t.pending = pending
	t.pendingIsEvent = pendingIsEvent

	// Caps how long an incomplete event can hold the window open.
	if len(t.pending) > MaxEventBytes {
		t.flushPending(read)
	}
}

// matchEvents dispatches to the format-specific matcher.
func matchEvents(data []byte, format logFormat, m eventMatch, read *tailRead) (
	events [][]byte, pending []byte, pendingIsEvent bool, matched int,
) {
	switch format {
	case logFormatCSV:
		return matchCSVLog(data, m, read)

	case logFormatJSON:
		return matchJSONLog(data, m, read)
	}

	if read.firstLines {
		return matchStderrFirstLines(data, m, read)
	}

	return matchStderr(data, m, read)
}

// matchStderr's boundary rule: an entry is its first line plus every following TAB-continued or secondary-field line, stopping at the first that's neither.
// Continuation lines are TAB-prefixed regardless of log_line_prefix (measured); the report continues past DETAIL into HINT/CONTEXT/STATEMENT, the two lines a DBA reads first.
// Every entry's bounds are followed, the ones the matcher doesn't take included, so a line is only ever read as part of the entry it belongs to.
func matchStderr(data []byte, m eventMatch, read *tailRead) (
	events [][]byte, pending []byte, pendingIsEvent bool, matched int,
) {
	var (
		inEvent    bool
		eventStart int
		eventLines int
	)

	pos := 0

	for pos < len(data) {
		next := bytes.IndexByte(data[pos:], '\n')
		if next < 0 {
			break
		}

		lineStart, lineEnd := pos, pos+next+1
		line := string(data[lineStart : lineEnd-1])
		pos = lineEnd

		entry, opens := openStderrEntry(line, read.entry)
		if !opens {
			if !inEvent {
				continue
			}

			eventLines++

			if eventLines >= read.eventLineLimit() || lineEnd-eventStart >= MaxEventBytes {
				events = appendEvent(events, data[eventStart:lineEnd], logFormatStderr, read, endCut)
				matched++
				inEvent = false
			}

			continue
		}

		if inEvent {
			events = appendEvent(events, data[eventStart:lineStart], logFormatStderr, read, endWhole)
			matched++
			inEvent = false
		}

		read.entry = stderrPosition{prefix: entry.prefix, known: true}

		if m.matchesStderr(entry.severity, entry.message) {
			inEvent, eventStart, eventLines = true, lineStart, 1
		}
	}

	if inEvent {
		return events, bytes.Clone(data[eventStart:]), true, matched
	}

	return events, bytes.Clone(data[pos:]), false, matched
}

// matchStderrFirstLines is matchStderr writing a matched entry's first line as soon as the
// next line shows whether the entry's message goes on past it: cut where it does. Every
// entry is still followed to its end, so no line is read as an entry of its own. A
// matched first line the data ends after is returned as the pending event, with what
// follows it, for the next chunk or the end of the read (writePendingFirstLine) to decide.
func matchStderrFirstLines(data []byte, m eventMatch, read *tailRead) (
	events [][]byte, pending []byte, pendingIsEvent bool, matched int,
) {
	// firstLine is a matched first line waiting for the next line to say whether its
	// message goes on, and firstLineStart where it starts in data.
	var (
		firstLine      []byte
		firstLineStart int
	)

	pos := 0

	for pos < len(data) {
		next := bytes.IndexByte(data[pos:], '\n')
		if next < 0 {
			break
		}

		lineStart, lineEnd := pos, pos+next+1
		line := string(data[lineStart : lineEnd-1])
		pos = lineEnd

		entry, opens := openStderrEntry(line, read.entry)

		if firstLine != nil {
			end := endWhole
			if _, _, _, field := stderrFieldLine(line, read.entry.prefix); !opens && !field {
				end = endCut
			}

			events = appendEvent(events, firstLine, logFormatStderr, read, end)
			matched++
			firstLine = nil
		}

		if !opens {
			continue
		}

		read.entry = stderrPosition{prefix: entry.prefix, known: true}

		if m.matchesStderr(entry.severity, entry.message) {
			firstLine, firstLineStart = data[lineStart:lineEnd], lineStart
		}
	}

	if firstLine != nil {
		return events, bytes.Clone(data[firstLineStart:]), true, matched
	}

	rest := data[pos:]
	entry, opens := openStderrEntry(string(rest), read.entry)

	return events, bytes.Clone(rest), opens && m.matchesStderr(entry.severity, entry.message), matched
}

// writePendingFirstLine writes the matched first line the first-line matcher returned at
// the end of what was read: cut where what follows it begins with a TAB, its end
// unproven otherwise. What follows it, an unfinished line, stays pending.
func (t *logTail) writePendingFirstLine(read *tailRead) {
	if !t.firstLines || !t.pendingIsEvent {
		return
	}

	end := bytes.IndexByte(t.pending, '\n')
	if end < 0 {
		return
	}

	line, rest := t.pending[:end+1], t.pending[end+1:]

	lineEnd := endUnproven
	if bytes.HasPrefix(rest, []byte("\t")) {
		lineEnd = endCut
	}

	read.events = appendEvent(read.events, line, logFormatStderr, read, lineEnd)
	read.matched++

	entry, opens := openStderrEntry(string(rest), t.entry)

	t.pending = bytes.Clone(rest)
	t.pendingIsEvent = opens && t.match.matchesStderr(entry.severity, entry.message)
}

// stderrPosition is where a tail stands in a stderr log: the expanded log_line_prefix of
// the entry its last line belongs to, and whether it knows that entry at all. It does not
// right after opening in the middle of a file whose earlier lines told it nothing.
type stderrPosition struct {
	prefix string
	known  bool
}

// stderrEntry is an entry's first line as read: the prefix before its level, the level,
// and the message after it.
type stderrEntry struct {
	prefix, severity, message string
}

// openStderrEntry reads line as an entry's first line, false when it continues the entry
// at. A continuing line is TAB-indented, or carries its entry's prefix and then a field's
// keyword: a level's keyword in a statement, or a field's keyword in another session's
// prefix (%a, %u and %d are the client's text), changes neither.
func openStderrEntry(line string, at stderrPosition) (stderrEntry, bool) {
	if strings.HasPrefix(line, "\t") {
		return stderrEntry{}, false
	}

	if n := prefixLength(line, at.prefix); at.known && n >= 0 {
		rest := line[n:]

		if _, ok := keywordAt(rest, secondaryKeywords); ok {
			return stderrEntry{}, false
		}

		for _, keyword := range severityKeywords {
			if message, ok := keywordAt(rest, []string{keyword}); ok {
				return stderrEntry{prefix: line[:n], severity: keyword, message: message}, true
			}
		}
	}

	level, severity, message := stderrSeverity(line)
	if level < 0 {
		return stderrEntry{}, false
	}

	// A field's keyword first: the field of an entry that opened before the tail's first
	// line, unless the tail knows the entry it is in, which this line then does not carry.
	if field := keywordIndex(line, secondaryKeywords); field >= 0 && field < level && !at.known {
		return stderrEntry{}, false
	}

	return stderrEntry{prefix: line[:level], severity: severity, message: message}, true
}

// after is the position once line, a line the tail gives up before its end, is passed:
// unknown when the part read does not say whether it opens an entry or continues this one.
func (at stderrPosition) after(line string) stderrPosition {
	if entry, opens := openStderrEntry(line, at); opens {
		return stderrPosition{prefix: entry.prefix, known: true}
	}

	if strings.HasPrefix(line, "\t") {
		return at
	}

	if n := prefixLength(line, at.prefix); at.known && n >= 0 {
		if _, ok := keywordAt(line[n:], secondaryKeywords); ok {
			return at
		}
	}

	return stderrPosition{}
}

// prefixLength is how much of line is prefix, a run of digits equal to any other: %l
// numbers each line of an entry apart. -1 when line does not open with prefix.
func prefixLength(line, prefix string) int {
	i, j := 0, 0

	for j < len(prefix) {
		if i >= len(line) {
			return -1
		}

		if isDigit(prefix[j]) && isDigit(line[i]) {
			for j < len(prefix) && isDigit(prefix[j]) {
				j++
			}

			for i < len(line) && isDigit(line[i]) {
				i++
			}

			continue
		}

		if line[i] != prefix[j] {
			return -1
		}

		i++
		j++
	}

	return i
}

// stderrSeverity finds the earliest severity keyword in a line and returns where it
// starts - everything before it is the expanded log_line_prefix - the keyword, and
// the message after it. -1 when the line opens no entry.
func stderrSeverity(line string) (at int, severity, message string) {
	at = -1

	for _, keyword := range severityKeywords {
		i := strings.Index(line, keyword+":")
		if i < 0 || (at >= 0 && i >= at) {
			continue
		}

		rest, found := keywordAt(line[i:], severityKeywords)
		if !found {
			continue
		}

		at, severity, message = i, keyword, rest
	}

	return at, severity, message
}

// csvlog column indices, stable across PG 14-18 (26 columns; the two added in 14 are the last two).
// FieldsPerRecord = -1 tolerates a version that appends more; a short record is treated as a corrupt tail, not a panic.
const (
	csvTimeIndex          = 0
	csvUserIndex          = 1
	csvDatabaseIndex      = 2
	csvSeverityIndex      = 11
	csvStateIndex         = 12
	csvMessageIndex       = 13
	csvDetailIndex        = 14
	csvHintIndex          = 15
	csvInternalQueryIndex = 16
	csvContextIndex       = 18
	csvStatementIndex     = 19
	csvApplicationIndex   = 22
	csvBackendTypeIndex   = 23

	// csvQueryIDIndex is the 26th column, added in 14 with leader_pid before it.
	csvQueryIDIndex = 25
)

// matchCSVLog reads records, not lines (a deadlock's quoted DETAIL field spans several physical lines with real newlines).
// Matches are copied as original bytes via InputOffset, never re-encoded by encoding/csv, whose quoting rules aren't the server's.
// matchCSVLog matches the csvlog records in data. Bytes that do not parse, such as the
// rest of a record whose start was never read, are skipped with carry_dropped=true up to
// the next line that starts a record; with none after them, they may be a record the
// server is still writing, and are returned as pending.
func matchCSVLog(data []byte, m eventMatch, read *tailRead) (
	events [][]byte, pending []byte, pendingIsEvent bool, matched int,
) {
	complete := completeLines(data)

	match := func(record []string, raw []byte) {
		if len(record) <= csvMessageIndex ||
			!m.matchesRecord(record[csvSeverityIndex], record[csvStateIndex], record[csvMessageIndex]) {
			return
		}

		if read.isMonitoringUser(record[csvUserIndex]) {
			read.monitoringUserLines++
			return
		}

		events = appendEvent(events, raw, logFormatCSV, read, endWhole)
		matched++
	}

	for from := 0; ; {
		unparsed := eachCSVRecord(complete, from, match)
		if unparsed < 0 {
			return events, bytes.Clone(data[len(complete):]), false, matched
		}

		next := nextRecordStart(data, unparsed)
		if next < 0 {
			return events, bytes.Clone(data[unparsed:]), false, matched
		}

		read.carryDropped = true

		if next >= len(complete) {
			return events, bytes.Clone(data[next:]), false, matched
		}

		from = next
	}
}

// eachCSVRecord calls f with each record of complete from offset from and the bytes it was
// read from, up to the first that does not parse, whose offset it returns; -1 where every
// one does. The record is reused, so f must not keep it.
func eachCSVRecord(complete []byte, from int, f func(record []string, raw []byte)) int {
	reader := csv.NewReader(bytes.NewReader(complete[from:]))
	reader.FieldsPerRecord = -1
	reader.ReuseRecord = true

	for {
		start := from + int(reader.InputOffset())

		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return -1
		}

		if err != nil {
			return start
		}

		f(record, complete[start:from+int(reader.InputOffset())])
	}
}

// jsonEntry: jsonlog is one line per event, the only format with no boundary problem.
type jsonEntry struct {
	ErrorSeverity string `json:"error_severity"`

	// StateCode is absent from the line when the code is 00000 - every LOG entry -
	// where csvlog writes the column; matchJSONLog supplies it.
	StateCode string `json:"state_code"`
	Message   string `json:"message"`
	Detail    string `json:"detail"`

	// QueryID is a JSON number in the file; zero is what the server writes when none
	// was computed.
	QueryID int64 `json:"query_id"`

	// User is absent from a record no session's role wrote.
	User string `json:"user"`
}

func matchJSONLog(data []byte, m eventMatch, read *tailRead) (
	events [][]byte, pending []byte, pendingIsEvent bool, matched int,
) {
	pos := 0

	for pos < len(data) {
		next := bytes.IndexByte(data[pos:], '\n')
		if next < 0 {
			break
		}

		lineStart, lineEnd := pos, pos+next+1
		pos = lineEnd

		var entry jsonEntry
		if err := json.Unmarshal(data[lineStart:lineEnd-1], &entry); err != nil {
			continue
		}

		// The writer omits state_code when the code is successful completion
		// (measured on 15 through 18: no LOG line carries the key), so an absent code
		// is 00000 here as it is in csvlog's column. Without this a matcher that pairs
		// 00000 with its message - the explain and checkpoint tails - never fires on
		// jsonlog.
		if entry.StateCode == "" {
			entry.StateCode = "00000"
		}

		if m.matchesRecord(entry.ErrorSeverity, entry.StateCode, entry.Message) {
			if read.isMonitoringUser(entry.User) {
				read.monitoringUserLines++
				continue
			}

			events = appendEvent(events, data[lineStart:lineEnd], logFormatJSON, read, endWhole)
			matched++
		}
	}

	return events, bytes.Clone(data[pos:]), false, matched
}

// isMonitoringUser reports whether a record of user is the monitoring user's, which the
// read leaves out and counts on its own.
func (r *tailRead) isMonitoringUser(user string) bool {
	return r.monitoringUser != "" && user == r.monitoringUser
}

// completeLines is data up to its last line break, which keeps a record-oriented matcher
// from parsing bytes the server has not finished writing.
func completeLines(data []byte) []byte {
	return data[:bytes.LastIndexByte(data, '\n')+1]
}

// appendEvent redacts, then truncates in bytes, never runes: SQL_ASCII log bytes must pass through unencoded.
// Trailing newline is for readability/grep only — bytes= is the actual parsing contract.
// The event is copied, never aliased: readEvents' caller keeps it past the read.
// cut says the tail ended the event at a cap, so its last field has no end.
// An event past the read's maxLines is counted as dropped and not written.
func appendEvent(events [][]byte, event []byte, format logFormat, read *tailRead, end eventEnd) [][]byte {
	if read.maxLines > 0 && read.written >= read.maxLines {
		read.dropped++

		return events
	}

	read.written++

	if read.redaction != nil {
		var redacted int

		event, redacted = read.redaction.endedEvent(event, format, end)
		read.redacted += redacted
	}

	if len(event) > MaxEventBytes {
		read.eventsTruncated++

		truncated := make([]byte, 0, MaxEventBytes)
		truncated = append(truncated, event[:MaxEventBytes-len(eventTruncationMark)]...)
		truncated = append(truncated, eventTruncationMark...)

		event = truncated
	}

	owned := make([]byte, 0, len(event)+1)
	owned = append(owned, event...)

	if len(owned) > 0 && owned[len(owned)-1] != '\n' {
		owned = append(owned, '\n')
	}

	return append(events, owned)
}
