package mysql

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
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

// sameHostFactsSQL reads the server's clock and Uptime, and the paths that support a
// yes. A user with no grants may read Uptime here, with performance_schema off too.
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

// readSameHostRow runs the same-host statement for the server's variant. The row's
// reads span is set whether or not the statement fails.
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
		pidFile:     r.pidFile,
		socket:      r.socket,
		logPath:     logPath,
	}
}

// serverStart is the server's clock less its Uptime, both taken when the server began
// the statement, so a slow statement does not move it; zero where either is unread.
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

	// ticks is its start in clock ticks since boot, from /proc; zero if unknown.
	ticks uint64

	// threadsStarted is its earliest non-main thread's start; zero if unknown.
	threadsStarted time.Time
}

// sameHostMatch is a yes the test measured: the server's start by its own clock, and the
// local process it matched, by its pid and its start in ticks since boot. The zero value
// is no match.
type sameHostMatch struct {
	serverStart time.Time
	pid         int32
	ticks       uint64
	by          string
}

// matches reports whether p is the process m matched and the server still has the start it
// had. The ticks do not move with the wall clock, as the start /proc gives by the clock does.
func (m sameHostMatch) matches(p serverProcess, f sameHostFacts) bool {
	return m.by != "" && m.ticks != 0 && p.pid == m.pid && p.ticks == m.ticks && startsTogether(f.serverStart, m.serverStart)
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
		ticks, _ := startTicks(filepath.Join("/proc", strconv.Itoa(int(p.Pid)), "stat"))

		found = append(found, serverProcess{
			pid:            p.Pid,
			started:        started,
			ticks:          ticks,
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

// sameHostChecker runs one same-host check at a time, so a process read that never
// returns holds one goroutine, not one more each cycle.
type sameHostChecker struct {
	// inspect is the process table to check; nil is this machine's.
	inspect processLister

	running atomic.Bool

	// matched is the last yes a check measured, which later checks find again without
	// comparing times; nil before one.
	matched atomic.Pointer[sameHostMatch]
}

// lastMatch returns the last yes a check measured; the zero value before one.
func (c *sameHostChecker) lastMatch() sameHostMatch {
	if m := c.matched.Load(); m != nil {
		return *m
	}

	return sameHostMatch{}
}

// remember records m for later checks, unless it is no match.
func (c *sameHostChecker) remember(m sameHostMatch) {
	if m.by != "" {
		c.matched.Store(&m)
	}
}

// check decides within sameHostTimeout and before ctx ends, else answers probe_timeout,
// as it does at once while the check before it still runs.
func (c *sameHostChecker) check(ctx context.Context, f sameHostFacts) dbcore.SameHostAnswer {
	timedOut := dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostUnknown, Reason: hostReasonProbeTimeout}

	if !c.running.CompareAndSwap(false, true) {
		return timedOut
	}

	inspect := c.inspect
	if inspect == nil {
		inspect = localProcesses{}
	}

	ctx, cancel := context.WithTimeout(ctx, sameHostTimeout)
	defer cancel()

	// In a goroutine of its own, so a read that cannot stop does not keep the caller
	// past the limit.
	decided := make(chan dbcore.SameHostAnswer, 1)
	// Released before the answer is sent, so a check the caller starts next is not refused.
	go func() {
		answer, match := decideSameHost(ctx, f, inspect, c.lastMatch())
		c.remember(match)
		c.running.Store(false)
		decided <- answer
	}()

	select {
	case answer := <-decided:
		return answer
	case <-ctx.Done():
		return timedOut
	}
}

// decideSameHost compares the server's start with the local server processes', and
// returns the match behind a yes. A process before matched finds its yes again by the same
// test. A missing process is a no only where other users' processes can be seen.
func decideSameHost(ctx context.Context, f sameHostFacts, inspect processLister,
	before sameHostMatch,
) (dbcore.SameHostAnswer, sameHostMatch) {
	unknown := func(reason string) (dbcore.SameHostAnswer, sameHostMatch) {
		return dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostUnknown, Reason: reason}, sameHostMatch{}
	}

	if f.serverStart.IsZero() {
		return unknown(hostReasonUptimeUnread)
	}

	processes, foreignVisible, ok := inspect.serverProcesses(ctx)

	switch {
	case ctx.Err() != nil:
		// A read cut short, or finished too late, says nothing about this machine.
		return unknown(hostReasonProbeTimeout)

	case !ok:
		return unknown(hostReasonProcessesUnread)

	case len(processes) == 0 && inspect.inContainer():
		// The server may be in a sibling container we can't see.
		return unknown(hostReasonContainer)

	case len(processes) == 0 && !foreignVisible:
		return unknown(hostReasonForeignProcesses)

	case len(processes) == 0:
		return dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: hostReasonNoServerProcess}, sameHostMatch{}
	}

	for _, p := range processes {
		by := matchedBy(p, f, before)
		if by == "" {
			continue
		}

		answer := dbcore.SameHostAnswer{
			OnDBHost: dbcore.OnDBHostYes,
			By:       by,
			Evidence: strings.Join(sameHostEvidence(f, p.pid), ","),
		}

		return answer, sameHostMatch{serverStart: f.serverStart, pid: p.pid, ticks: p.ticks, by: by}
	}

	// A local server, but not the connected one.
	return dbcore.SameHostAnswer{OnDBHost: dbcore.OnDBHostNo, Reason: hostReasonStartMismatch}, sameHostMatch{}
}

// matchedBy returns the test by which p is the connected server, or "" where none finds
// it. On Linux the start /proc gives by the clock moves with corrections of the wall clock,
// so a process before matched is found again by its pid and ticks, not by comparing times.
func matchedBy(p serverProcess, f sameHostFacts, before sameHostMatch) string {
	switch {
	case before.matches(p, f):
		return before.by

	case startsTogether(p.started, f.serverStart):
		return hostConfirmedByStartTime

	case p.started.Before(f.serverStart) && !p.threadsStarted.IsZero() && startsTogether(p.threadsStarted, f.serverStart):
		return hostConfirmedByThreadStart
	}

	return ""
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
		return "the check did not finish within " + sameHostTimeout.String() + ": reading this machine's " +
			"process table took too long, or the capture stopped while it ran"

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
