package dbcore

import (
	"cmp"
	"context"
	"io"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/shirou/gopsutil/v3/load"
	"github.com/shirou/gopsutil/v3/process"
)

// agentSource is SameHostBlock's source=.
const agentSource = "agent"

// HostReasonNoConnection is agent_on_db_host_reason= where there was no connection
// to check against.
const HostReasonNoConnection = "no_connection"

// HostReasonProbeTimeout is agent_on_db_host_reason= where the check did not finish
// within its time limit.
const HostReasonProbeTimeout = "probe_timeout"

// OnDBHostByConfigured is agent_on_db_host_by= where agentOnDbHost, not a reading,
// answered yes.
const OnDBHostByConfigured = "configured"

// OnDBHostByCarried is agent_on_db_host_by= where a check reached no answer and the
// yes or no the M3 cycles last measured in this process is written in its place.
const OnDBHostByCarried = "carried"

// agentCPUInterval is the window agent_cpu_pct is measured over. A figure since the
// process started would flatten to nothing on an agent that runs for weeks.
const agentCPUInterval = 200 * time.Millisecond

// SameHostAnswer is the same-host check's answer, under the keys the full capture
// writes it with.
type SameHostAnswer struct {
	// OnDBHost is OnDBHostYes, OnDBHostNo or OnDBHostUnknown.
	OnDBHost string

	// By is the test that answered yes, OnDBHostByConfigured, or OnDBHostByCarried for
	// a carried yes or no; empty otherwise.
	By string

	// Evidence lists the supporting signals seen, comma-separated.
	Evidence string

	// Reason says why the answer is not yes; empty when it is.
	Reason string
}

// Measured reports whether a is a yes or a no.
func (a SameHostAnswer) Measured() bool {
	return a.OnDBHost == OnDBHostYes || a.OnDBHost == OnDBHostNo
}

// Carried returns the answer written where a check reached none: a's yes or no and
// reason, by=carried, and no evidence, since that check saw none.
func (a SameHostAnswer) Carried() SameHostAnswer {
	return SameHostAnswer{OnDBHost: a.OnDBHost, By: OnDBHostByCarried, Reason: a.Reason}
}

// SameHostCheck is one cycle's same-host check over the held connection.
type SameHostCheck struct {
	Answer SameHostAnswer

	// Reads is the span of the statement that read the connection's facts.
	Reads Span

	// Err is why that statement failed, and Status its status=, TIMEOUT or ERROR;
	// ERROR when empty. The answer then has no backend to look for.
	Err    error
	Status string
}

// SameHostBlock is the sample's agent block: the runner, whether it is the database's
// host, and the full capture running concurrently with the cycles. It needs no
// connection; its answer decides host data.
// Where the cycle's check reached no answer, because there was no connection to check
// over, its statement failed or it ran out of time, the last yes or no measured in
// this process is carried.
type SameHostBlock[Q, E any] struct {
	// Runner names the machine the agent runs on.
	Runner string

	// DeclaredOnDBHost is the target's agentOnDbHost: yes where the check did not
	// decide, until a yes or a no has been measured in this process.
	DeclaredOnDBHost bool

	// CheckSameHost runs the engine's check over the cycle's connection. It is
	// called only in a cycle that holds a connection it has not lost, whether or not
	// the deadline has passed or the cycle was cancelled: its answer decides whether
	// the cycle sends host data.
	CheckSameHost func(ctx context.Context, c Cycle[Q, E]) SameHostCheck

	// RunnerHealth returns runner_load1 and agent_cpu_pct; nil reads them from this
	// machine. Replaced in tests.
	RunnerHealth func() (load1, agentCPUPercent string)

	// FullCaptureStarted returns when the full capture running concurrently with the
	// cycles started, zero while none runs; nil where none can run.
	FullCaptureStarted func() time.Time

	// lastMeasured is the last yes or no measured in this process; its OnDBHost is
	// empty until one has been.
	lastMeasured SameHostAnswer

	// answer is the last Read's answer, and contradicted whether a no measured in
	// that cycle overrode DeclaredOnDBHost.
	answer       SameHostAnswer
	contradicted bool
}

// Info implements SampleBlock.
func (b *SameHostBlock[Q, E]) Info() BlockInfo { return BlockInfo{Source: agentSource} }

// LastMeasured returns the last yes or no measured in this process; its OnDBHost is
// empty until one has been. Call it between cycles.
func (b *SameHostBlock[Q, E]) LastMeasured() SameHostAnswer { return b.lastMeasured }

// Read checks whether the agent is on the database's host and writes the block.
// Where the check's statement failed, the block says so and is still written.
func (b *SameHostBlock[Q, E]) Read(ctx context.Context, c Cycle[Q, E], body io.Writer) (SampleHeader, error) {
	header := SampleHeader{Status: StatusOK}
	answer := SameHostAnswer{OnDBHost: OnDBHostUnknown, Reason: HostReasonNoConnection}
	checkAnswered := false

	if c.Connected() && !c.Lost() {
		check := b.CheckSameHost(ctx, c)
		answer, header.Reads = check.Answer, check.Reads
		checkAnswered = check.Err == nil && answer.Reason != HostReasonProbeTimeout

		if check.Err != nil {
			header.Status = cmp.Or(check.Status, StatusError)
			header.Fields = []HeaderField{{"error", c.Sample.ErrorText(check.Err)}}
		}
	}

	switch {
	case answer.Measured():
		b.lastMeasured = answer
	case !checkAnswered && b.lastMeasured.Measured():
		answer = b.lastMeasured.Carried()
	case b.DeclaredOnDBHost && !b.lastMeasured.Measured():
		answer.OnDBHost, answer.By, answer.Reason = OnDBHostYes, OnDBHostByConfigured, ""
	}

	b.answer = answer
	b.contradicted = b.DeclaredOnDBHost && answer.OnDBHost == OnDBHostNo && answer.By != OnDBHostByCarried

	fields := b.fields(answer)
	header.Rows = len(fields)

	return header, WriteKeyValueBody(body, fields)
}

// fields are the block's rows. The runner's own load and CPU are written only where
// host data is not sent.
func (b *SameHostBlock[Q, E]) fields(answer SameHostAnswer) []Field {
	onDBHost := answer.OnDBHost == OnDBHostYes

	hostArtifacts := HostArtifactsSkipped
	if onDBHost {
		hostArtifacts = HostArtifactsCaptured
	}

	fields := []Field{
		{"runner", b.Runner},
		{"agent_on_db_host", answer.OnDBHost},
		{"agent_on_db_host_by", answer.By},
		{"agent_on_db_host_evidence", answer.Evidence},
		{"agent_on_db_host_reason", answer.Reason},
		{"host_artifacts", hostArtifacts},
		{"host_metrics_available", strconv.FormatBool(onDBHost)},
	}

	if !onDBHost {
		load1, cpu := b.runnerHealth()
		fields = append(fields, Field{"runner_load1", load1}, Field{"agent_cpu_pct", cpu})
	}

	started := b.fullCaptureStarted()

	return append(fields,
		Field{"deep_capture_running", strconv.FormatBool(!started.IsZero())},
		Field{"deep_capture_started", ClockRead(started)},
	)
}

func (b *SameHostBlock[Q, E]) fullCaptureStarted() time.Time {
	if b.FullCaptureStarted == nil {
		return time.Time{}
	}

	return b.FullCaptureStarted()
}

func (b *SameHostBlock[Q, E]) runnerHealth() (string, string) {
	if b.RunnerHealth != nil {
		return b.RunnerHealth()
	}

	return RunnerHealth()
}

// RunnerHealth returns the machine's one-minute load average and the agent's own
// CPU use, each empty where it cannot be read.
func RunnerHealth() (load1, agentCPUPercent string) {
	// Windows has no load average; gopsutil's emulation would be another measurement.
	if runtime.GOOS != "windows" {
		if avg, err := load.Avg(); err == nil && avg != nil {
			load1 = strconv.FormatFloat(avg.Load1, 'f', 2, 64)
		}
	}

	self, err := process.NewProcess(int32(os.Getpid()))
	if err != nil {
		return load1, ""
	}

	pct, err := self.Percent(agentCPUInterval)
	if err != nil {
		return load1, ""
	}

	return load1, strconv.FormatFloat(pct, 'f', 1, 64)
}
