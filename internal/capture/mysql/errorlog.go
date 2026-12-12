package mysql

import (
	"errors"
	"io"
	"os"
	"regexp"
)

// logFirstBytes is how many of the log's first bytes a tail keeps: a file truncated and
// grown back past the tail's position has other first bytes, which its size alone does
// not show.
const logFirstBytes = 64

// logPrefix opens a MySQL 8 error-log entry:
//
//	2026-10-27T13:06:05.623849Z 0 [System] [MY-010931] [Server] message
//
// InnoDB monitor and deadlock dumps bypass the sink, so an unprefixed line
// continues the previous entry.
var logPrefix = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2}) `)

// logEntry captures an entry's priority and error code.
var logEntry = regexp.MustCompile(`^\S+ \d+ \[(\w+)\] \[(MY-\d+)\]`)

// crashReportStart matches the first line of the report mysqld writes when it crashes. Its
// timestamp has no date up to 8.0.30, and on Windows it names an exception code, not a signal.
var crashReportStart = regexp.MustCompile(
	`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z|\d{2}:\d{2}:\d{2}) UTC - mysqld got (signal \d+|exception 0x[0-9a-fA-F]+) ;`)

// crashReportQuery matches the crash report's line that holds the statement that crashed.
var crashReportQuery = regexp.MustCompile(`^Query \((0x)?[0-9a-fA-F]+\): `)

// isCrashReportStart reports whether line is the first line of a crash report.
func isCrashReportStart(line string) bool { return crashReportStart.MatchString(line) }

// isCrashReportQuery reports whether line holds the statement a crash report quotes.
func isCrashReportQuery(line string) bool { return crashReportQuery.MatchString(line) }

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

// firstBytes returns f's first bytes, at most logFirstBytes and none past size, and those
// it read before an error.
func firstBytes(f *os.File, size int64) ([]byte, error) {
	first := make([]byte, min(size, logFirstBytes))

	n, err := f.ReadAt(first, 0)
	if errors.Is(err, io.EOF) {
		err = nil
	}

	return first[:n], err
}
