package mysql

import "regexp"

// logPrefix opens a MySQL 8 error-log entry:
//
//	2026-10-27T13:06:05.623849Z 0 [System] [MY-010931] [Server] message
//
// InnoDB monitor and deadlock dumps bypass the sink, so an unprefixed line
// continues the previous entry.
var logPrefix = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2}) `)

// logEntry captures an entry's priority and error code.
var logEntry = regexp.MustCompile(`^\S+ \d+ \[(\w+)\] \[(MY-\d+)\]`)

// crashReportStart opens the report mysqld writes when it crashes. Its time has no date
// up to 8.0.30, and on Windows it names an exception code instead of a signal.
var crashReportStart = regexp.MustCompile(
	`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z|\d{2}:\d{2}:\d{2}) UTC - mysqld got (signal \d+|exception 0x[0-9a-fA-F]+) ;`)

// startsCrashReport reports the first line of a crash report.
func startsCrashReport(line string) bool { return crashReportStart.MatchString(line) }

// hasLogPrefix reports a line that opens a logged entry.
func hasLogPrefix(line string) bool { return logPrefix.MatchString(line) }

// entryCode returns an entry's code (MY-012468) and priority (Note); empty for a raw line.
func entryCode(line string) (code, priority string) {
	m := logEntry.FindStringSubmatch(line)
	if m == nil {
		return "", ""
	}

	return m[2], m[1]
}
