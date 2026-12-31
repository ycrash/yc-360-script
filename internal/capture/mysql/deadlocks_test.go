package mysql

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// A deadlock at log_error_verbosity=2: no note before it.
const verbosity2Report = `TRANSACTION 2575, ACTIVE 3 sec starting index read
mysql tables in use 1, locked 1
LOCK WAIT 3 lock struct(s), heap size 1128, 2 row lock(s), undo log entries 1
MySQL thread id 169, OS thread handle 2814, query id 318 127.0.0.1 root updating
UPDATE yc_app.orders SET status='a' WHERE id=2
RECORD LOCKS space id 2 page no 6 n bits 464 index PRIMARY of table ` + "`yc_app`.`orders`" + ` trx id 2575 lock_mode X
Record lock, heap no 2 PHYSICAL RECORD: n_fields 5; compact format; info bits 0
 4: len 1; hex 61; asc a;;

TRANSACTION 2576, ACTIVE 2 sec starting index read
MySQL thread id 171, OS thread handle 2815, query id 321 127.0.0.1 root updating
UPDATE yc_app.orders SET status='b' WHERE id=1
`

// The same at log_error_verbosity=3: notes frame it.
const verbosity3Report = `2026-10-27T13:29:48.410257Z 0 [Note] [MY-012468] [InnoDB] Transactions deadlock detected, dumping detailed information.
2026-10-27T13:29:48.411828Z 0 [Note] [MY-012469] [InnoDB]  *** (1) TRANSACTION:
TRANSACTION 2582, ACTIVE 3 sec starting index read
MySQL thread id 793, OS thread handle 2814, query id 1586 127.0.0.1 root updating
UPDATE yc_app.orders SET status='a' WHERE id=2
2026-10-27T13:29:48.440892Z 0 [Note] [MY-012469] [InnoDB] *** WE ROLL BACK TRANSACTION (1)
`

const unrelatedEntry = "2026-10-27T13:30:00.000000Z 12 [Warning] [MY-013360] [Server] Plugin sha256_password reported: deprecated\n"

// The report mysqld writes when it crashes, after its first line, with test values in its
// statement. It writes the statement on one line, each line break as a space.
const crashReportBody = `Most likely, you have hit a bug, but this error can also be caused by malfunctioning hardware.
Thread pointer: 0x7fff7400bd90
/usr/sbin/mysqld(handle_fatal_signal+0x32b) [0x5555566e469b]

Trying to get some variables.
Some pointers may be invalid and cause the dump to abort.
Query (7fff74038c48): UPDATE yc_app.notes SET body = 'crash-test-value'  WHERE id = 4532015112830366
Connection ID (thread ID): 15
Status: NOT_KILLED

The manual page at http://dev.mysql.com/doc/mysql/en/crashing.html contains
information that should help you find out what is causing the crash.
`

const restartEntry = "2026-12-11T12:53:56.187828Z 0 [System] [MY-010116] [Server] /usr/sbin/mysqld (mysqld 8.0.27) starting as process 1\n"

var crashReportTexts = []string{"crash-test-value", "4532015112830366", "Query ("}

func deadlockLog(t *testing.T) (string, *fakeQuerier) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "error.log")
	require.NoError(t, os.WriteFile(path, []byte(unrelatedEntry), 0o600))

	q := (&fakeQuerier{}).on("SHOW GLOBAL VARIABLES", fakeResult{
		columns: []string{"Variable_name", "Value"},
		rows:    [][]any{{"log_error", path}, {"datadir", "/var/lib/mysql/"}, {"innodb_print_all_deadlocks", "ON"}, {"log_error_verbosity", "2"}},
	})

	return path, q
}

func readAppended(t *testing.T, text string) string {
	t.Helper()

	path, q := deadlockLog(t)
	d := &Deadlocks{Interval: time.Minute}

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 2)))

	appendLog(t, path, text)
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(2, 2)))

	return out.String()
}

func appendLog(t *testing.T, path, text string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)

	_, err = f.WriteString(text)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestDeadlocksReadsTheWindowsReportsInBothShapes(t *testing.T) {
	path, q := deadlockLog(t)
	d := &Deadlocks{Interval: time.Minute}

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 3)))
	assert.Contains(t, out.String(), "innodb_print_all_deadlocks=ON log_error_verbosity=2 log_path="+path+" log_access=direct "+
		"from_offset=106 to_offset=106 matched=0", "opened at its end: what was logged before the window is not read")

	appendLog(t, path, verbosity2Report+unrelatedEntry)
	out.Reset()

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(2, 3)))
	assert.Contains(t, out.String(), "matched=1 redacted=5")
	assert.Contains(t, out.String(), "UPDATE yc_app.orders SET status='<redacted>' WHERE id=<redacted>\n")
	assert.Contains(t, out.String(), " 4: len 1; hex <redacted>; asc <redacted>;;\n")
	assert.Contains(t, out.String(), "TRANSACTION 2576, ACTIVE 2 sec", "both transactions are one report")
	assert.NotContains(t, out.String(), "sha256_password", "only the report is copied")

	appendLog(t, path, verbosity3Report)
	out.Reset()

	require.NoError(t, d.WriteClosing(&out, testSample(3, 3)))
	assert.Contains(t, out.String(), "drain=true")
	assert.Contains(t, out.String(), "matched=1")
	assert.Contains(t, out.String(), "[MY-012468] [InnoDB] Transactions deadlock detected")
	assert.Contains(t, out.String(), "WE ROLL BACK TRANSACTION (1)")
}

func TestDeadlocksFollowsARotatedLog(t *testing.T) {
	path, q := deadlockLog(t)
	d := &Deadlocks{Interval: time.Minute}

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 3)))

	// Old file's last report, then a new file, as FLUSH ERROR LOGS after a rename leaves it.
	appendLog(t, path, verbosity2Report)
	require.NoError(t, os.Rename(path, path+".1"))
	require.NoError(t, os.WriteFile(path, []byte(verbosity3Report), 0o600))

	out.Reset()
	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(2, 3)))

	assert.Contains(t, out.String(), "rotated=true")
	assert.Contains(t, out.String(), "matched=2")
	assert.Contains(t, out.String(), "TRANSACTION 2575")
	assert.Contains(t, out.String(), "TRANSACTION 2582")
}

func TestDeadlocksEndTheReportInARecordedLogAtTheCrashReport(t *testing.T) {
	recorded, err := os.ReadFile("testdata/logshapes/8.0.27-deadlock-then-crash.log")
	require.NoError(t, err)

	report := " 4: len 8; hex <redacted>; asc <redacted>;;\n\nTRANSACTION 1818, ACTIVE 4 sec"
	lastField := " 4: len 8; hex <redacted>; asc <redacted>;;\n"

	check := func(t *testing.T, out string) {
		t.Helper()
		assert.Contains(t, out, "matched=1 redacted=24 ")
		assert.Contains(t, out, "UPDATE rev.acct SET v = <redacted> WHERE id = <redacted>\n")
		assert.Contains(t, out, report)
		assert.True(t, strings.HasSuffix(out, lastField), "the report ends at its last record field, before the crash report")

		for _, text := range []string{"mysqld got signal", "Query (", "handle_fatal_signal", "rev-crash-quoted", "4532015112830366", "778899"} {
			assert.NotContains(t, out, text)
		}
	}

	t.Run("in one read", func(t *testing.T) {
		check(t, readAppended(t, string(recorded)))
	})

	t.Run("in the closing read", func(t *testing.T) {
		path, q := deadlockLog(t)
		d := &Deadlocks{Interval: time.Minute}

		var out bytes.Buffer

		require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 2)))

		appendLog(t, path, string(recorded))
		out.Reset()

		require.NoError(t, d.WriteClosing(&out, testSample(2, 2)))
		assert.Contains(t, out.String(), "drain=true")
		check(t, out.String())
	})

	t.Run("in two reads split at the crash report", func(t *testing.T) {
		path, q := deadlockLog(t)
		d := &Deadlocks{Interval: time.Minute}
		split := bytes.Index(recorded, []byte("12:53:47 UTC - mysqld got signal 11 ;"))
		require.Positive(t, split)

		var out bytes.Buffer

		require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 3)))

		appendLog(t, path, string(recorded[:split]))
		out.Reset()

		require.NoError(t, d.Sample(context.Background(), q, &out, testSample(2, 3)))
		check(t, out.String())

		appendLog(t, path, string(recorded[split:]))
		out.Reset()

		require.NoError(t, d.Sample(context.Background(), q, &out, testSample(3, 3)))
		assert.Contains(t, out.String(), "matched=0 redacted=0 bytes=0 ", "a read that ends at a line's end ends the report")
	})
}

func TestDeadlocksEndAReportAtACrashReport(t *testing.T) {
	for _, tt := range []struct {
		name, report, firstLine, want string
	}{
		{"an undated first line at verbosity 2", verbosity2Report, "12:53:47 UTC - mysqld got signal 11 ;", "TRANSACTION 2576, ACTIVE 2 sec"},
		{"an undated first line at verbosity 3", verbosity3Report, "12:53:47 UTC - mysqld got signal 11 ;", "WE ROLL BACK TRANSACTION (1)"},
		{"a dated first line", verbosity2Report, "2026-12-11T12:53:47Z UTC - mysqld got signal 11 ;", "TRANSACTION 2576, ACTIVE 2 sec"},
		{"a Windows exception", verbosity2Report, "12:53:47 UTC - mysqld got exception 0xc0000005 ;", "TRANSACTION 2576, ACTIVE 2 sec"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := readAppended(t, tt.report+tt.firstLine+"\n"+crashReportBody+restartEntry)
			assert.Contains(t, out, "matched=1 ")
			assert.Contains(t, out, tt.want)

			for _, text := range crashReportTexts {
				assert.NotContains(t, out, text)
			}
		})
	}
}

func TestDeadlocksEndAReportAtTheStatementACrashReportQuotes(t *testing.T) {
	for _, tt := range []struct {
		name, log string
	}{
		{
			"a deadlock's first note logged inside the crash report",
			"12:53:47 UTC - mysqld got signal 11 ;\n" +
				"2026-12-11T12:53:47.100000Z 0 [Note] [MY-012468] [InnoDB] Transactions deadlock detected, dumping detailed information.\n" +
				crashReportBody + restartEntry,
		},
		{
			"the crash report's first line written inside a line of the report",
			"TRANSACTION 2575, ACTIVE 3 sec starting index read\n" +
				"Record lock, heap no 2 PHYSICAL RECORD: n_fields 5; compact format; info bits 0\n" +
				" 4: len 1; hex 61; asc a;;12:53:47 UTC - mysqld got signal 11 ;\n" +
				crashReportBody + restartEntry,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := readAppended(t, tt.log)
			assert.Contains(t, out, "matched=1 ")

			for _, text := range crashReportTexts {
				assert.NotContains(t, out, text)
			}
		})
	}
}

func TestDeadlocksNamesTheFallbackWhereTheLogCannotBeRead(t *testing.T) {
	q := (&fakeQuerier{}).on("SHOW GLOBAL VARIABLES", fakeResult{
		columns: []string{"Variable_name", "Value"},
		rows:    [][]any{{"log_error", "stderr"}, {"innodb_print_all_deadlocks", "OFF"}, {"log_error_verbosity", "2"}},
	})

	d := &Deadlocks{Interval: time.Minute}

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 2)))
	assert.Contains(t, out.String(), `innodb_print_all_deadlocks=OFF log_error_verbosity=2 log_path= log_access=none reason=stderr `+
		`fallback="my_buffer_pool.txt:LATEST DETECTED DEADLOCK" bytes=0`)

	out.Reset()
	require.NoError(t, d.WriteClosing(&out, testSample(2, 2)))
	assert.Empty(t, out.String())
}

func TestErrorLogStateSaysWhatTheDeadlockTailFoundOfTheLog(t *testing.T) {
	path, q := deadlockLog(t)

	d := &Deadlocks{Interval: time.Minute}
	collectors := []Collector{&BufferPool{}, d}

	_, sampled := ErrorLogState(collectors)
	assert.False(t, sampled, "a tail that never sampled")

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 2)))

	state, sampled := ErrorLogState(collectors)
	assert.True(t, sampled)
	assert.Equal(t, dbcore.LogState{Read: true, Path: path}, state)

	_, sampled = ErrorLogState([]Collector{&BufferPool{}})
	assert.False(t, sampled, "no deadlock tail")
}

func TestErrorLogStateSaysWhyTheLogWasNotRead(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "error.log")

	for _, tc := range []struct {
		name     string
		logError string
		want     dbcore.LogState
	}{
		{"stderr", "stderr", unreadLogState(logReasonStderr, "", "")},
		{"no such file", missing, unreadLogState(logReasonUnreadable, missing, logOpenNotFound)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := (&fakeQuerier{}).on("SHOW GLOBAL VARIABLES", fakeResult{
				columns: []string{"Variable_name", "Value"},
				rows:    [][]any{{"log_error", tc.logError}, {"datadir", "/var/lib/mysql/"}},
			})

			d := &Deadlocks{Interval: time.Minute}

			var out bytes.Buffer

			require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 2)))

			state, sampled := ErrorLogState([]Collector{d})
			assert.True(t, sampled)
			assert.Equal(t, tc.want, state)
		})
	}

	d := &Deadlocks{Interval: time.Minute}

	var out bytes.Buffer

	refused := (&fakeQuerier{}).on("SHOW GLOBAL VARIABLES", fakeResult{err: errors.New("Error 1227: Access denied")})
	require.NoError(t, d.Sample(context.Background(), refused, &out, testSample(1, 2)))

	state, _ := ErrorLogState([]Collector{d})
	assert.Equal(t, unreadLogState(logReasonSettingsUnread, "", ""), state, "the settings could not be read")
}

func TestDeadlocksNamesTheFallbackWhileTheServerLogsNoReports(t *testing.T) {
	path, _ := deadlockLog(t)

	q := (&fakeQuerier{}).on("SHOW GLOBAL VARIABLES", fakeResult{
		columns: []string{"Variable_name", "Value"},
		rows:    [][]any{{"log_error", path}, {"datadir", "/var/lib/mysql/"}, {"innodb_print_all_deadlocks", "OFF"}, {"log_error_verbosity", "3"}},
	})

	d := &Deadlocks{Interval: time.Minute}

	var out bytes.Buffer

	require.NoError(t, d.Sample(context.Background(), q, &out, testSample(1, 2)))
	assert.Contains(t, out.String(), `innodb_print_all_deadlocks=OFF log_error_verbosity=3 fallback="my_buffer_pool.txt:LATEST DETECTED DEADLOCK" `+
		`log_path=`+path+` log_access=direct`)

	appendLog(t, path, verbosity3Report)
	out.Reset()

	require.NoError(t, d.WriteClosing(&out, testSample(2, 2)))
	assert.Contains(t, out.String(), "matched=1", "the log is still read: the setting can be turned on mid-window")
	assert.Contains(t, out.String(), `fallback="my_buffer_pool.txt:LATEST DETECTED DEADLOCK"`)
}

func TestDeadlocksAreReadAtTheLogTailCadence(t *testing.T) {
	for _, collector := range Collectors(NewMetadata(Target{}, "test", time.Now(), ""), "", 15*time.Second,
		5*time.Minute, 15*time.Minute) {
		if deadlocks, ok := collector.(*Deadlocks); ok {
			assert.Equal(t, LogTailInterval, deadlocks.Artifact().Schedule.Offsets(time.Minute)[1],
				"a tail read at the normal speed takes at most MaxScanBytes every five minutes")

			return
		}
	}

	t.Fatal("no my_deadlocks collector")
}
