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

// OnDBHostByConfigured is agent_on_db_host_by= where agentOnDbHost, not a reading,
// answered yes.
const OnDBHostByConfigured = "configured"

// agentCPUInterval is the window agent_cpu_pct is measured over. A figure since the
// process started would flatten to nothing on an agent that runs for weeks.
const agentCPUInterval = 200 * time.Millisecond

// SameHostAnswer is the same-host check's answer, under the keys the full capture
// writes it with.
type SameHostAnswer struct {
	// OnDBHost is OnDBHostYes, OnDBHostNo or OnDBHostUnknown.
	OnDBHost string

	// By is the test that answered yes; empty otherwise.
	By string

	// Evidence lists the supporting signals seen, comma-separated.
	Evidence string

	// Reason says why the answer is not yes; empty when it is.
	Reason string
}

func (a SameHostAnswer) measured() bool {
	return a.OnDBHost == OnDBHostYes || a.OnDBHost == OnDBHostNo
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
// host, and the deep capture. It needs no connection; its answer decides host data.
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

	measured bool

	// answer is the last Read's answer, and contradicted whether a measured no
	// overrode DeclaredOnDBHost in it.
	answer       SameHostAnswer
	contradicted bool
}

// Info implements SampleBlock.
func (b *SameHostBlock[Q, E]) Info() BlockInfo { return BlockInfo{Source: agentSource} }

// Read checks whether the agent is on the database's host and writes the block.
// Where the check's statement failed, the block says so and is still written.
func (b *SameHostBlock[Q, E]) Read(ctx context.Context, c Cycle[Q, E], body io.Writer) (SampleHeader, error) {
	header := SampleHeader{Status: StatusOK}
	answer := SameHostAnswer{OnDBHost: OnDBHostUnknown, Reason: HostReasonNoConnection}

	if c.Connected() && !c.Lost() {
		check := b.CheckSameHost(ctx, c)
		answer, header.Reads = check.Answer, check.Reads

		if check.Err != nil {
			header.Status = cmp.Or(check.Status, StatusError)
			header.Fields = []HeaderField{{"error", c.Sample.ErrorText(check.Err)}}
		}
	}

	if answer.measured() {
		b.measured = true
	} else if b.DeclaredOnDBHost && !b.measured {
		answer.OnDBHost, answer.By, answer.Reason = OnDBHostYes, OnDBHostByConfigured, ""
	}

	b.answer = answer
	b.contradicted = b.DeclaredOnDBHost && answer.OnDBHost == OnDBHostNo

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

	return append(fields,
		Field{"deep_capture_running", "false"},
		Field{"deep_capture_started", ""},
	)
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
