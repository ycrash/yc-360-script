package dbcore

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"time"
)

// sampleScope is scope= on an M3 sample's lines: what it reads is the whole server's.
const sampleScope = "cluster"

// maxDeadlineMargin is the most time a cycle's deadline leaves before its period
// ends: 10 seconds for a read already running to end at its time limit, and 5 for
// closing the file, the upload and the m3-fin request.
const maxDeadlineMargin = 15 * time.Second

// DeadlineMargin returns how long before its period ends a cycle stops starting
// reads: maxDeadlineMargin, or a quarter of the period where that is less.
func DeadlineMargin(period time.Duration) time.Duration {
	return min(maxDeadlineMargin, period/4)
}

// SampleBlock is one block of an M3 sample: a read of the database, or something the
// agent knows without one.
type SampleBlock[Q, E any] interface {
	Info() BlockInfo

	// Read writes the block's body to body and returns its sample line, whose source=
	// is Info's. A read that failed is a block whose status says so. An error means the
	// body could not be written: the block is then written with status=ERROR, the
	// error and no body, and the cycle goes on.
	Read(ctx context.Context, c Cycle[Q, E], body io.Writer) (SampleHeader, error)
}

// ConditionalBlock is a block that belongs in some samples only, such as a read that
// applies to a standby.
type ConditionalBlock[Q, E any] interface {
	SampleBlock[Q, E]

	// Applies reports whether the block belongs in the cycle's sample, asked at its
	// turn. A block that does not is neither read nor listed in blocks_not_read=.
	Applies(c Cycle[Q, E]) bool
}

// ConditionalReadBlock is a block that reads the held connection in some cycles only,
// and in the others writes what it already has, such as a reason= in place of a read.
type ConditionalReadBlock[Q, E any] interface {
	SampleBlock[Q, E]

	// NeedsConnection reports whether the block reads the held connection in the
	// cycle, asked at its turn in place of BlockInfo.NeedsConnection.
	NeedsConnection(c Cycle[Q, E]) bool
}

// BackgroundBlock is a block with work that runs concurrently with the reads, such as
// the health check's connections of its own. The sampler starts the work as the cycle
// starts, before the held connection is opened. Read, called in block order, does not
// wait for it; the sampler calls Finish once every block has been read, also for a block left
// out of the file, so that no cycle's work outlives it.
type BackgroundBlock[Q, E any] interface {
	SampleBlock[Q, E]

	// Start starts the work of the cycle scheduled for at, whose deadline is deadline;
	// m is the cycle's monitor. dialed is closed once the cycle holds its connection or
	// has failed to open one: at once where it already held one. Once ctx ends, the
	// work starts nothing new.
	Start(ctx context.Context, m *Monitor[Q, E], at, deadline time.Time, dialed <-chan struct{})

	// Finish waits for the work Start began to end. It returns the block's sample line,
	// completed from the one Read returned, and writes the rest of the block's body to
	// body, after what Read wrote. An error means the body could not be written, as
	// for Read.
	Finish(header SampleHeader, body io.Writer) (SampleHeader, error)
}

// UploadListener is a block that must know whether the server received the sample it
// was read into, such as one that sends a text until the server has it.
type UploadListener interface {
	// Uploaded is told how that sample's upload was answered, while it is the
	// sampler's latest: ok when the server answered 200. run is the sample's run
	// state, nil once the run has ended.
	Uploaded(run *RunState, ok bool)
}

// LogBlock is a block that reads the server's log, and says after each Read what it
// found.
type LogBlock interface {
	LogState() LogState
}

// LogState is what a block found of the server's log: whether it read the log and,
// where it did not, why and what would let it, in words for the console.
type LogState struct {
	// Read reports whether the log was read.
	Read bool

	// Path is the log file read, or the one that could not be opened; empty where none
	// was named.
	Path string

	// Why says why the log was not read, and Fix what would let it be read; both empty
	// where it was read, and Fix empty where there is nothing to suggest.
	Why, Fix string
}

// BlockInfo is what a cycle knows of a block before reading it.
type BlockInfo struct {
	// Source is source= on the block's sample line, and its name in blocks_not_read=.
	Source string

	// Format is format= on the block's capture line; FormatCSV when empty.
	Format string

	// NeedsConnection marks a read of the held connection. It is not made in a cycle
	// that could not connect, and once the connection is lost, the deadline reached
	// or the cycle cancelled it is listed in blocks_not_read= instead.
	NeedsConnection bool

	// NotCounted marks a read that does not count towards samples_written, since it
	// reads nothing of the database's state.
	NotCounted bool
}

// Sampler writes one target's M3 sample, a file per cycle.
type Sampler[Q, E any] struct {
	Monitor *Monitor[Q, E]

	// Source is source= on the file's opening and closing lines.
	Source string

	// Version is v= on every line of the file; DefaultArtifactVersion when zero. Each
	// engine's sample has its own.
	Version int

	// Interval is the cycles' period, interval= on the opening line.
	Interval time.Duration

	// Blocks are read in this order and written in the file in the same order.
	Blocks []SampleBlock[Q, E]

	// Now is the clock a cycle's deadline is checked against; nil reads time.Now.
	// Replaced in tests.
	Now func() time.Time

	// latest is the last sample taken, the only one whose upload's answer reaches
	// the blocks.
	latest sampleKey
}

// sampleKey identifies a sample: its run and its sample_id.
type sampleKey struct {
	captureID string
	sampleID  int
}

// SampleResult is how a cycle's sample came out.
type SampleResult struct {
	CycleResult

	// CaptureID names the cycle's run, whose RunState an upload's answer goes to.
	CaptureID string

	// Report is the console message for a refused connection, set only when the
	// refusal is new.
	Report *ConnectReport

	// Failure explains a refused connection in every cycle that has one, whether or
	// not it is new.
	Failure ConnectFailure

	// SameHost is the same-host block's answer, as the sample writes it.
	SameHost SameHostAnswer

	// DeclarationContradicted reports that agentOnDbHost is set and the cycle's
	// same-host check measured no.
	DeclarationContradicted bool

	// Log is what the sample's log block found; nil where the cycle read none.
	Log *LogState

	// listeners are the blocks read into the sample that are told how its upload
	// was answered.
	listeners []UploadListener

	sample sampleKey
}

// OnDBHost reports whether the agent runs on the database's host: the cycle sends
// host data only where it does.
func (r SampleResult) OnDBHost() bool { return r.SameHost.OnDBHost == OnDBHostYes }

// blocksRead is what reading a cycle's blocks found.
type blocksRead struct {
	// outputs holds each block's output at the block's place in Blocks; nil for a block
	// left out of the file.
	outputs []*blockOutput

	// notRead are the blocks not read because the connection was lost, the deadline
	// reached or the cycle cancelled before them.
	notRead []string

	// stoppedBy is the status that names what kept the first of notRead from
	// starting where the connection was not lost: StatusDeadlineExceeded where the
	// deadline had passed, StatusCancelled otherwise.
	stoppedBy string

	// readSucceeded reports whether a read of the database came back OK.
	readSucceeded bool

	sameHost     SameHostAnswer
	contradicted bool
	log          *LogState

	listeners []UploadListener
}

// blockOutput is one block as read in the cycle, written in the file once every block
// has been read and the work running concurrently with the reads has ended.
type blockOutput struct {
	info   BlockInfo
	header SampleHeader
	body   bytes.Buffer

	// readFailed reports whether Read returned an error, which the block's line says
	// in place of anything Finish would add.
	readFailed bool
}

// Sample runs the cycle scheduled for at, with skipped cycles since the one before,
// and writes its file to w: an opening line, each block's capture line, sample line
// and body, and a closing line that says how the cycle ended. No read of the database
// starts after the cycle's deadline, or after ctx ends, which cancels the cycle. A
// statement already running is not stopped: statements run on a context that ctx's
// end does not reach, since a driver may close a connection whose statement's context
// ends.
// onSameHostAnswer, unless nil, is called with the same-host block's answer as soon
// as the block has it, before the reads after it, so that host data can be collected
// concurrently with them.
// The file is written once the reads and the work running concurrently with them
// have ended. It is rendered in memory and written to w in one call. An error means
// it could not be written, and w may hold part of it.
func (s *Sampler[Q, E]) Sample(ctx context.Context, at time.Time, skipped int, w io.Writer,
	onSameHostAnswer func(SameHostAnswer),
) (SampleResult, error) {
	skipped = max(skipped, 0)
	deadline := s.deadline(at)
	statementCtx := context.WithoutCancel(ctx)

	dialed := make(chan struct{})

	for _, block := range s.Blocks {
		if background, ok := block.(BackgroundBlock[Q, E]); ok {
			background.Start(ctx, s.Monitor, at, deadline, dialed)
		}
	}

	cycle := s.Monitor.Begin(statementCtx, at, skipped, func() { close(dialed) })
	cycle.deadline, cycle.now, cycle.cancelled = deadline, s.now, ctx.Done()

	read := s.readBlocks(statementCtx, cycle, onSameHostAnswer)

	cycleResult := s.Monitor.End(cycle, read.readSucceeded)

	s.finishBackground(cycle, read.outputs)

	// End finds a refused or lost connection whenever it happened, and that names the
	// cycle. Otherwise reads not started were stopped by the deadline or by
	// cancellation, and a cancellation at any point before the file is written still
	// names the cycle, even where every read had run.
	if cycleResult.Status != StatusConnectFailed && cycleResult.Status != StatusConnectionLost {
		switch {
		case len(read.notRead) > 0:
			cycleResult.Status = read.stoppedBy
		case ctx.Err() != nil:
			cycleResult.Status = StatusCancelled
		}
	}

	if readsStopped(cycleResult.Status) {
		cycleResult.BlocksNotRead = read.notRead
	}

	result := SampleResult{
		CycleResult:             cycleResult,
		CaptureID:               cycle.Sample.CaptureID,
		Report:                  cycle.Report,
		Failure:                 cycle.Failure,
		SameHost:                read.sameHost,
		DeclarationContradicted: read.contradicted,
		Log:                     read.log,
		listeners:               read.listeners,
		sample:                  sampleKey{cycle.Sample.CaptureID, cycle.Sample.Index},
	}

	s.latest = result.sample

	var file bytes.Buffer

	if err := s.writeOpening(&file, cycle); err != nil {
		return result, err
	}

	for _, output := range read.outputs {
		if output == nil {
			continue
		}

		if err := s.writeBlock(&file, cycle, output); err != nil {
			return result, err
		}
	}

	if err := s.writeClosing(&file, cycle, cycleResult, skipped); err != nil {
		return result, err
	}

	_, err := w.Write(file.Bytes())

	return result, err
}

// Uploaded tells the blocks read into result's sample how its upload was answered:
// ok when the server answered 200. An answer for an older sample is dropped, since
// the blocks now hold a later sample's state.
func (s *Sampler[Q, E]) Uploaded(result SampleResult, ok bool) {
	if result.sample != s.latest {
		return
	}

	run := s.Monitor.RunState(result.CaptureID)

	for _, listener := range result.listeners {
		listener.Uploaded(run, ok)
	}
}

// Close ends the run, closing the held connection. It must not be called while a
// cycle runs.
func (s *Sampler[Q, E]) Close() { s.Monitor.Close() }

func (s *Sampler[Q, E]) writeOpening(w io.Writer, cycle Cycle[Q, E]) error {
	schedule := Periodic(s.Interval)

	fields := append(s.Monitor.Engine.location(cycle.Sample),
		HeaderField{"status", "started"},
		HeaderField{"schedule", schedule.Name()},
		HeaderField{"interval", schedule.IntervalText()},
		HeaderField{"samples_expected", "1"},
	)

	artifact := s.artifact(FormatCSV)

	return WriteBlockHeader(w, s.Monitor.Engine.Name, artifact.Name, artifact.FormatVersion(), artifact.Scope,
		artifact.BodyFormat(), fields, cycle.Sample.At)
}

// deadline returns when the cycle scheduled for at stops starting reads: its period,
// less DeadlineMargin, after at. It is counted on the monotonic clock from now, so a
// change of the system clock during the cycle does not move it.
func (s *Sampler[Q, E]) deadline(at time.Time) time.Time {
	now := s.now()

	return now.Add(at.Add(s.Interval - DeadlineMargin(s.Interval)).Sub(now))
}

func (s *Sampler[Q, E]) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}

	return time.Now()
}

// readBlocks reads the blocks in order, and passes the same-host block's answer to
// onSameHostAnswer, unless nil. A block that needs the connection is left out when the cycle
// could not connect, and listed in notRead once the connection is lost, the deadline
// reached or the cycle cancelled.
func (s *Sampler[Q, E]) readBlocks(ctx context.Context, cycle Cycle[Q, E],
	onSameHostAnswer func(SameHostAnswer),
) blocksRead {
	read := blocksRead{outputs: make([]*blockOutput, len(s.Blocks))}

	for i, block := range s.Blocks {
		info := block.Info()

		if conditional, ok := block.(ConditionalBlock[Q, E]); ok && !conditional.Applies(cycle) {
			continue
		}

		needsConnection := info.NeedsConnection
		if conditional, ok := block.(ConditionalReadBlock[Q, E]); ok {
			needsConnection = conditional.NeedsConnection(cycle)
		}

		if needsConnection {
			if !cycle.Connected() {
				continue
			}

			if cycle.Lost() || cycle.DeadlineExceeded() || cycle.Cancelled() {
				if len(read.notRead) == 0 {
					read.stoppedBy = stoppedBy(cycle)
				}

				read.notRead = append(read.notRead, info.Source)

				continue
			}
		}

		output := &blockOutput{info: info}

		header, readErr := block.Read(ctx, cycle, &output.body)
		if readErr != nil {
			header = failedHeader(header.Reads, cycle.Sample.ErrorText(readErr))
			output.body.Reset()
			output.readFailed = true
		}

		output.header = header

		if needsConnection && !info.NotCounted && header.Status == StatusOK && !header.Refused {
			read.readSucceeded = true
		}

		if sameHost, ok := block.(*SameHostBlock[Q, E]); ok {
			read.sameHost, read.contradicted = sameHost.answer, sameHost.contradicted

			if onSameHostAnswer != nil {
				onSameHostAnswer(sameHost.answer)
			}
		}

		if logReader, ok := block.(LogBlock); ok && readErr == nil {
			state := logReader.LogState()
			read.log = &state
		}

		// A block whose body was dropped sent nothing, so it is not told of the upload.
		if listener, ok := block.(UploadListener); ok && readErr == nil {
			read.listeners = append(read.listeners, listener)
		}

		read.outputs[i] = output
	}

	return read
}

// stoppedBy returns the status that names what keeps the cycle's next read from
// starting, where its connection is not lost. Where the deadline has passed it names
// the cycle even if it was cancelled first, during the read before: the deadline
// alone would have kept the read from starting, and it says the database was slow.
func stoppedBy[Q, E any](cycle Cycle[Q, E]) string {
	if cycle.DeadlineExceeded() {
		return StatusDeadlineExceeded
	}

	return StatusCancelled
}

// finishBackground waits for the work each background block started this cycle, and
// completes the block's output with it. A block left out of the file, or whose Read
// failed, keeps what it has: its work is still waited for, and what Finish adds dropped.
func (s *Sampler[Q, E]) finishBackground(cycle Cycle[Q, E], outputs []*blockOutput) {
	for i, block := range s.Blocks {
		background, ok := block.(BackgroundBlock[Q, E])
		if !ok {
			continue
		}

		output := outputs[i]
		if output == nil || output.readFailed {
			_, _ = background.Finish(SampleHeader{}, io.Discard)

			continue
		}

		header, err := background.Finish(output.header, &output.body)
		if err != nil {
			header = failedHeader(header.Reads, cycle.Sample.ErrorText(err))
			output.body.Reset()
		}

		output.header = header
	}
}

// failedHeader is the sample line of a block whose body could not be written: its
// times, status ERROR and the error's text.
func failedHeader(reads Span, errorText string) SampleHeader {
	return SampleHeader{
		Reads:  reads,
		Status: StatusError,
		Fields: []HeaderField{{"error", errorText}},
	}
}

// writeBlock writes a block's capture line, sample line and body.
func (s *Sampler[Q, E]) writeBlock(w io.Writer, cycle Cycle[Q, E], output *blockOutput) error {
	header := output.header
	header.Source = output.info.Source

	if err := WriteSampleHeader(w, s.Monitor.Engine.Name, s.Monitor.Engine.location(cycle.Sample),
		s.artifact(output.info.Format), cycle.Sample, header); err != nil {
		return err
	}

	_, err := w.Write(output.body.Bytes())

	return err
}

// writeClosing writes the closing line, timed when the blocks have ended. A key that
// says why the cycle stopped is written only for the status it explains.
func (s *Sampler[Q, E]) writeClosing(w io.Writer, cycle Cycle[Q, E], result CycleResult, skipped int) error {
	fields := append(s.Monitor.Engine.location(cycle.Sample),
		HeaderField{"status", result.Status},
		HeaderField{"samples_expected", "1"},
		HeaderField{"samples_written", strconv.Itoa(result.SamplesWritten)},
		HeaderField{"cycles_skipped", strconv.Itoa(skipped)},
	)

	if result.Status == StatusConnectFailed {
		fields = append(fields, HeaderField{"connect_error", result.ConnectError})
	}

	if result.ConnectMessage != "" {
		fields = append(fields, HeaderField{"connect_message", result.ConnectMessage})
	}

	if result.Status == StatusConnectionLost {
		fields = append(fields, HeaderField{"connection_error", result.ConnectionError})
	}

	if readsStopped(result.Status) {
		fields = append(fields, HeaderField{"blocks_not_read", strings.Join(result.BlocksNotRead, ",")})
	}

	artifact := s.artifact(FormatCSV)

	return WriteBlockHeader(w, s.Monitor.Engine.Name, artifact.Name, artifact.FormatVersion(), artifact.Scope,
		artifact.BodyFormat(), fields, cycle.Sample.Now())
}

// readsStopped reports whether status says the cycle stopped before all its reads
// had run, so that its closing line lists the ones it did not make.
func readsStopped(status string) bool {
	return status == StatusConnectionLost || status == StatusDeadlineExceeded || status == StatusCancelled
}

// artifact describes the sample to the header writers, for a block of the given
// format.
func (s *Sampler[Q, E]) artifact(format string) Artifact {
	return Artifact{Name: s.Source, Scope: sampleScope, Format: format, Version: s.Version}
}
