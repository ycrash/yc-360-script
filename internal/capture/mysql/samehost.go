package mysql

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v3/process"

	"yc-agent/internal/capture/dbcore"
)

// Same-host test: a local mysqld or mariadbd whose start matches the server's own,
// worked out from the server's clock. Never a false yes.

// Which test produced a yes.
const (
	hostConfirmedByStartTime = "process_start_time"

	// hostConfirmedByThreadStart: the process predates the server but its threads
	// don't. The Docker entrypoint execs mysqld after init, keeping the shell's
	// start (6.6s earlier on the matrix).
	hostConfirmedByThreadStart = "thread_start_time"

	// hostConfirmedByConfigured is a claim, not a reading.
	hostConfirmedByConfigured = "configured"
)

// Why the verdict is not yes; always set when it isn't.
const (
	hostReasonNoConnection     = "no_connection"
	hostReasonUptimeUnread     = "uptime_unread"
	hostReasonProcessesUnread  = "process_table_unreadable"
	hostReasonContainer        = "container"
	hostReasonNoServerProcess  = "no_server_process"
	hostReasonStartMismatch    = "start_time_mismatch"
	hostReasonForeignProcesses = "foreign_processes_hidden"
	hostReasonProbeTimeout     = dbcore.HostReasonProbeTimeout
)

// Supporting signals, recorded but never deciding: a shared mount or tunnel fakes them.
const (
	evidencePidFile = "pid_file"
	evidenceSocket  = "socket"
	evidenceLogFile = "log_file"
)

// startTolerance covers the whole-second resolution of the server's clock and of
// Uptime.
const startTolerance = 2 * time.Second

// sameHostTimeout bounds the whole check: reading the process table can hang, and M3
// runs the check every cycle.
const sameHostTimeout = 10 * time.Second

// sameHostFactsSQL reads, in one statement, the server's clock and its Uptime, from
// which the test works out when the server started, and the paths that support a
// yes. performance_schema.global_status has Uptime also with performance_schema off,
// and a user with no grants may read it.
const sameHostFactsSQL = `SELECT UNIX_TIMESTAMP(),
       (SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Uptime'),
       @@datadir, @@pid_file, @@socket, @@log_error`

// mariadbSameHostFactsSQL is sameHostFactsSQL for MariaDB, whose
// performance_schema.global_status has no Uptime row.
const mariadbSameHostFactsSQL = `SELECT UNIX_TIMESTAMP(),
       (SELECT VARIABLE_VALUE FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME = 'Uptime'),
       @@datadir, @@pid_file, @@socket, @@log_error`

// sameHostRow is the same-host statement's row, and when it ran by the agent's clock.
type sameHostRow struct {
	serverClock string
	uptime      string
	datadir     string
	pidFile     string
	socket      string
	logError    string

	reads dbcore.Span
}

// readSameHostRow runs the same-host statement for the server's variant.
func readSameHostRow(ctx context.Context, q Querier, s SampleContext, variant string) (sameHostRow, error) {
	query := sameHostFactsSQL
	if variant == VariantMariaDB {
		query = mariadbSameHostFactsSQL
	}

	res, err := read(ctx, q, s, block{query: query})
	row := sameHostRow{reads: res.reads}

	if err != nil {
		return row, err
	}

	if len(res.rows) != 1 || len(res.rows[0]) != 6 {
		return row, errNoRows
	}

	values := res.rows[0]
	row.serverClock, row.uptime, row.datadir = values[0], values[1], values[2]
	row.pidFile, row.socket, row.logError = values[3], values[4], values[5]

	return row, nil
}

// facts is what the test compares with this machine's processes.
func (r sameHostRow) facts() sameHostFacts {
	logPath, _ := resolveErrorLog(r.logError, r.datadir)

	return sameHostFacts{
		serverStart: serverStart(r.serverClock, r.uptime),
		statement:   r.reads.End.Sub(r.reads.Start),
		pidFile:     r.pidFile,
		socket:      r.socket,
		logPath:     logPath,
	}
}

// serverStart is the server's clock less its Uptime, both whole seconds read in one
// statement, so the statement's own time does not move it; zero where either is
// unread.
func serverStart(clock, uptime string) time.Time {
	now, err := strconv.ParseInt(clock, 10, 64)
	if err != nil {
		return time.Time{}
	}

	seconds, err := strconv.ParseInt(uptime, 10, 64)
	if err != nil {
		return time.Time{}
	}

	return time.Unix(now-seconds, 0)
}

// sameHostFacts is what the same-host test compares with this machine's processes.
type sameHostFacts struct {
	// serverStart is when the server started, by its own clock; zero where unread.
	serverStart time.Time

	// statement is how long the statement that read serverStart took, by the agent's
	// clock. A server that stalls inside it may read Uptime late, which moves
	// serverStart by as long.
	statement time.Duration

	pidFile string
	socket  string

	// logPath is the error log the server names, resolved; empty where it names no
	// file.
	logPath string
}

var serverProcessNames = []string{"mysqld", "mariadbd"}

// serverProcess is one local process that could be the server.
type serverProcess struct {
	pid     int32
	started time.Time

	// threadsStarted is its earliest non-main thread's start; zero if unknown.
	threadsStarted time.Time
}

// processLister reads the local process table.
type processLister interface {
	serverProcesses(ctx context.Context) (processes []serverProcess, foreignVisible bool, ok bool)
	inContainer() bool
}

type localProcesses struct{}

func (localProcesses) serverProcesses(ctx context.Context) ([]serverProcess, bool, bool) {
	all, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return nil, false, false
	}

	var found []serverProcess

	foreignVisible := false
	self := int32(os.Getpid())

	for _, p := range all {
		if ctx.Err() != nil {
			return nil, false, false
		}

		// Seeing PID 1 means hidepid isn't hiding other users' processes.
		if p.Pid == 1 && p.Pid != self {
			foreignVisible = true
		}

		name, err := p.NameWithContext(ctx)
		if err != nil || !isServerProcessName(name) {
			continue
		}

		created, err := p.CreateTimeWithContext(ctx)
		if err != nil {
			continue
		}

		started := time.UnixMilli(created)

		found = append(found, serverProcess{
			pid:            p.Pid,
			started:        started,
			threadsStarted: firstThreadStart("/proc", p.Pid, started),
		})
	}

	return found, foreignVisible, true
}

// inContainer checks the Docker and Podman marker files.
func (localProcesses) inContainer() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}

	return false
}

func isServerProcessName(name string) bool {
	for _, server := range serverProcessNames {
		if name == server || strings.HasPrefix(name, server+"-") {
			return true
		}
	}

	return false
}

// checkSameHost decides within sameHostTimeout. A check that does not finish by then,
// or before ctx ends, is unknown with probe_timeout, whatever it reached. A nil
// inspect is this machine's process table.
func checkSameHost(ctx context.Context, f sameHostFacts, inspect processLister) dbcore.SameHostAnswer {
	if inspect == nil {
		inspect = localProcesses{}
	}

	ctx, cancel := context.WithTimeout(ctx, sameHostTimeout)
	defer cancel()

	// In a goroutine of its own, so a read that cannot stop does not keep the caller
	// past the limit.
	decided := make(chan dbcore.SameHostAnswer, 1)
	go func() { decided <- decideSameHost(ctx, f, inspect) }()

	select {
	case answer := <-decided:
		if ctx.Err() == nil {
			return answer
		}
	case <-ctx.Done():
	}

	return dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostUnknown, Reason: hostReasonProbeTimeout}
}

// decideSameHost compares the server's start with the local server processes'. A
// missing process is a no only where other users' processes can be seen.
func decideSameHost(ctx context.Context, f sameHostFacts, inspect processLister) dbcore.SameHostAnswer {
	unknown := func(reason string) dbcore.SameHostAnswer {
		return dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostUnknown, Reason: reason}
	}

	switch {
	case f.serverStart.IsZero():
		return unknown(hostReasonUptimeUnread)

	case f.statement > startTolerance:
		return unknown(hostReasonProbeTimeout)
	}

	processes, foreignVisible, ok := inspect.serverProcesses(ctx)

	switch {
	case !ok:
		return unknown(hostReasonProcessesUnread)

	case len(processes) == 0 && inspect.inContainer():
		// The server may be in a sibling container we can't see.
		return unknown(hostReasonContainer)

	case len(processes) == 0 && !foreignVisible:
		return unknown(hostReasonForeignProcesses)

	case len(processes) == 0:
		return dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: hostReasonNoServerProcess}
	}

	for _, p := range processes {
		var by string

		switch {
		case startsTogether(p.started, f.serverStart):
			by = hostConfirmedByStartTime

		case p.started.Before(f.serverStart) && !p.threadsStarted.IsZero() && startsTogether(p.threadsStarted, f.serverStart):
			by = hostConfirmedByThreadStart

		default:
			continue
		}

		return dbcore.SameHostAnswer{
			OnDBHost: dbcore.OnDBHostYes,
			By:       by,
			Evidence: strings.Join(sameHostEvidence(f, p.pid), ","),
		}
	}

	// A local server, but not the connected one.
	return dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: hostReasonStartMismatch}
}

func startsTogether(a, b time.Time) bool {
	gap := a.Sub(b)

	return gap >= -startTolerance && gap <= startTolerance
}

// userHZ is USER_HZ, the tick unit of /proc/<pid>/stat start times.
const userHZ = 100

// firstThreadStart is when pid's earliest non-main thread began, relative to
// started. Zero without /proc or other threads.
func firstThreadStart(proc string, pid int32, started time.Time) time.Time {
	id := strconv.Itoa(int(pid))

	own, ok := startTicks(filepath.Join(proc, id, "stat"))
	if !ok {
		return time.Time{}
	}

	tasks, err := os.ReadDir(filepath.Join(proc, id, "task"))
	if err != nil {
		return time.Time{}
	}

	first := uint64(math.MaxUint64)

	for _, task := range tasks {
		if task.Name() == id {
			continue
		}

		if ticks, ok := startTicks(filepath.Join(proc, id, "task", task.Name(), "stat")); ok {
			first = min(first, ticks)
		}
	}

	if first == math.MaxUint64 || first < own {
		return time.Time{}
	}

	return started.Add(time.Duration(first-own) * time.Second / userHZ)
}

// startTicks is a stat file's starttime (field 22), parsed past the command's
// last ')' since the command may contain spaces and parentheses.
func startTicks(statFile string) (uint64, bool) {
	content, err := os.ReadFile(statFile)
	if err != nil {
		return 0, false
	}

	end := strings.LastIndexByte(string(content), ')')
	if end < 0 {
		return 0, false
	}

	// Fields from the third (state) on.
	fields := strings.Fields(string(content[end+1:]))
	if len(fields) < 20 {
		return 0, false
	}

	ticks, err := strconv.ParseUint(fields[19], 10, 64)

	return ticks, err == nil
}

// sameHostEvidence lists the supporting signals present.
func sameHostEvidence(f sameHostFacts, pid int32) []string {
	var evidence []string

	if content, err := os.ReadFile(f.pidFile); err == nil && strings.TrimSpace(string(content)) == strconv.Itoa(int(pid)) {
		evidence = append(evidence, evidencePidFile)
	}

	if info, err := os.Stat(f.socket); err == nil && info.Mode()&os.ModeSocket != 0 {
		evidence = append(evidence, evidenceSocket)
	}

	if f.logPath != "" && openable(f.logPath) == nil {
		evidence = append(evidence, evidenceLogFile)
	}

	return evidence
}

// HostCaptureHint maps a reason host data is not sent to the deployment change that
// would let it be, or to a plain statement where nothing can.
func HostCaptureHint(reason string) string {
	switch reason {
	case hostReasonContainer:
		return "the agent runs in a container and cannot see the database's processes; " +
			"if they share a kernel, run the agent with --pid=host"

	case hostReasonForeignProcesses:
		return "/proc is mounted with hidepid, so other users' processes, the database's among them, are " +
			"invisible to this user; run the agent as the mysql OS user"

	case hostReasonProcessesUnread:
		return "this machine's process table could not be read; run the agent as a user that can read it"

	case hostReasonUptimeUnread:
		return "the database's Uptime was not read, so there was no start time to compare with this machine's processes"

	case hostReasonProbeTimeout:
		return "the check did not finish within " + sameHostTimeout.String() + ", or the statement it reads took " +
			"longer than " + startTolerance.String() + ": reading this machine's process table took too long, the " +
			"database was slow to answer, or the capture stopped while it ran"

	case hostReasonNoConnection:
		return "the agent could not connect to the database to check (see the connection error above); if the " +
			"database is down and runs on this machine, set agentOnDbHost: true in the db: block to capture host data anyway"

	case hostReasonNoServerProcess, hostReasonStartMismatch:
		return "the database runs on another machine"
	}

	return ""
}

// HostCaptureHintSomeConnected is HostCaptureHint for a run where other connections
// opened, so the database is up and only the check's own failed.
func HostCaptureHintSomeConnected(reason string) string {
	if reason != hostReasonNoConnection {
		return HostCaptureHint(reason)
	}

	return "the connection this check runs on failed, though others opened (see the warning above); run the " +
		"capture again once it can connect, or, if the database runs on this machine, set agentOnDbHost: true " +
		"in the db: block to capture host data anyway"
}
