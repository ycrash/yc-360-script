package m3

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeClock is a wall clock that moves only when a wait ends. Each wait ends late by
// the next entry of late, early where it is negative (a clock moved back), and on
// time once late runs out.
type fakeClock struct {
	t     *testing.T
	now   time.Time
	late  []time.Duration
	waits []time.Duration
}

// maxWaits fails a test whose schedule waits without end, rather than letting it hang.
const maxWaits = 100

func (c *fakeClock) after(d time.Duration) <-chan time.Time {
	c.waits = append(c.waits, d)
	if len(c.waits) > maxWaits {
		c.t.Fatalf("the schedule waited %d times: %v", len(c.waits), c.waits[:10])
	}

	c.now = c.now.Add(max(d, 0))

	if len(c.late) > 0 {
		c.now = c.now.Add(c.late[0])
		c.late = c.late[1:]
	}

	ready := make(chan time.Time, 1)
	ready <- c.now

	return ready
}

// advance moves the clock by d, as a cycle's length or, negative, a clock moved back.
func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }

// waitedSince returns the waits after the first i, and their sum.
func (c *fakeClock) waitedSince(i int) ([]time.Duration, time.Duration) {
	var total time.Duration
	for _, d := range c.waits[i:] {
		total += d
	}

	return c.waits[i:], total
}

func newTestSchedule(c *fakeClock) *schedule {
	s := newSchedule(time.Minute)
	s.now = func() time.Time { return c.now }
	s.after = c.after

	return s
}

// processStart is when the agent starts, 400 ms past a whole second.
var processStart = time.Date(2026, 12, 4, 9, 12, 0, 400_000_000, time.UTC)

func firstCycle(t *testing.T, s *schedule) time.Time {
	t.Helper()

	at, skipped := s.next()
	require.Equal(t, time.Date(2026, 12, 4, 9, 12, 1, 0, time.UTC), at, "the first cycle starts at the next whole second")
	require.Zero(t, skipped)

	return at
}

func TestScheduleStartsEachCycleAWholePeriodAfterTheFirst(t *testing.T) {
	clock := &fakeClock{t: t, now: processStart}
	s := newTestSchedule(clock)

	first := firstCycle(t, s)
	assert.Equal(t, []time.Duration{600 * time.Millisecond}, clock.waits)

	for n, length := range []time.Duration{40 * time.Second, 3 * time.Second, 59 * time.Second} {
		clock.advance(length)

		at, skipped := s.next()
		assert.Equal(t, first.Add(time.Duration(n+1)*time.Minute), at, "however long the cycle before ran")
		assert.Zero(t, skipped)
		assert.Equal(t, time.Minute-length, clock.waits[n+1])
	}
}

func TestScheduleSkipsTheStartsACycleRanPast(t *testing.T) {
	for _, tt := range []struct {
		name        string
		length      time.Duration
		wantSkipped int
	}{
		{"by a millisecond", time.Minute + time.Millisecond, 1},
		{"by more than a period", 2*time.Minute + 5*time.Second, 2},
		{"to the next start exactly", time.Minute, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clock := &fakeClock{t: t, now: processStart}
			s := newTestSchedule(clock)

			first := firstCycle(t, s)
			clock.advance(tt.length)

			at, skipped := s.next()
			assert.Equal(t, first.Add(time.Duration(tt.wantSkipped+1)*time.Minute), at, "the next start not yet passed")
			assert.Equal(t, tt.wantSkipped, skipped)
		})
	}
}

func TestScheduleSkipsTheStartsThatPassedDuringAWait(t *testing.T) {
	for _, tt := range []struct {
		name        string
		late        time.Duration
		wantSkipped int
	}{
		{"a wait that ends a few milliseconds late runs its start", 3 * time.Millisecond, 0},
		{"a wait that ends a second late runs its start", time.Second, 0},
		{"a pause past the limit", 3 * time.Second, 1},
		{"a pause of several periods", 3*time.Minute + 10*time.Second, 4},
		{"a clock moved forward an hour", time.Hour, 60},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clock := &fakeClock{t: t, now: processStart}
			s := newTestSchedule(clock)

			first := firstCycle(t, s)
			clock.advance(10 * time.Second)
			clock.late = []time.Duration{tt.late}

			at, skipped := s.next()
			assert.Equal(t, first.Add(time.Duration(tt.wantSkipped+1)*time.Minute), at)
			assert.Equal(t, tt.wantSkipped, skipped)
			assert.False(t, clock.now.Before(at), "never returns before its start")
			assert.LessOrEqual(t, clock.now.Sub(at), lateStartLimit, "nor more than the limit after it")

			clock.advance(10 * time.Second)

			next, skipped := s.next()
			assert.Equal(t, at.Add(time.Minute), next, "the starts go on from the first")
			assert.Zero(t, skipped)
		})
	}
}

func TestScheduleMovesTheFirstStartWhenItsWaitEndsLate(t *testing.T) {
	clock := &fakeClock{t: t, now: processStart, late: []time.Duration{3*time.Second + 200*time.Millisecond}}
	s := newTestSchedule(clock)

	at, skipped := s.next()
	assert.Equal(t, time.Date(2026, 12, 4, 9, 12, 5, 0, time.UTC), at, "the next whole second after the wait")
	assert.Zero(t, skipped, "no cycle came before it")

	clock.advance(10 * time.Second)

	next, _ := s.next()
	assert.Equal(t, at.Add(time.Minute), next)
}

func TestScheduleWaitsOnWhenTheClockMovesBack(t *testing.T) {
	logs := captureLogEntries(t)

	clock := &fakeClock{t: t, now: processStart}
	s := newTestSchedule(clock)

	first := firstCycle(t, s)
	clock.advance(10 * time.Second)
	clock.late = []time.Duration{-5 * time.Minute}

	at, skipped := s.next()
	assert.Equal(t, first.Add(time.Minute), at, "no later cycle has an earlier start")
	assert.Zero(t, skipped)

	waits, total := clock.waitedSince(1)
	assert.Equal(t, 50*time.Second+5*time.Minute, total, "the wait goes on until the wall clock reaches the start")
	for _, d := range waits {
		assert.LessOrEqual(t, d, time.Minute, "at most a period at a time")
	}

	waitsUntil := time.Date(2026, 12, 4, 9, 13, 1, 0, time.UTC).Local().Format("15:04:05")
	assert.Equal(t, []string{"warn: The clock moved back: the next database cycle waits until " + waitsUntil + ", " +
		"5m0s from now, so that no sample is dated before one already sent."}, messagesContaining(logs(), "clock moved back"))
}

func TestScheduleSaysWhenEachSkippedCycleWasDue(t *testing.T) {
	logs := captureLogEntries(t)

	clock := &fakeClock{t: t, now: processStart}
	s := newTestSchedule(clock)

	first := firstCycle(t, s)
	clock.advance(10 * time.Second)
	clock.late = []time.Duration{3*time.Minute + 10*time.Second}

	s.next()

	from := first.Add(time.Minute).Local().Format("15:04:05")
	to := first.Add(4 * time.Minute).Local().Format("15:04:05")
	assert.Equal(t, []string{"warn: Skipped 4 database cycles, due from " + from + " to " + to + ": the cycle before " +
		"was still running, the machine was paused, or the clock moved forward. If this repeats while the machine " +
		"runs, raise m3Frequency (now 1m0s). The sample counts the skipped cycles in cycles_skipped=."},
		messagesContaining(logs(), "Skipped"))
}

func TestScheduleDoesNotWarnOfAWaitWithinAPeriod(t *testing.T) {
	logs := captureLogEntries(t)

	clock := &fakeClock{t: t, now: processStart}
	s := newTestSchedule(clock)

	firstCycle(t, s)
	clock.advance(10 * time.Second)
	clock.late = []time.Duration{-5 * time.Second}

	s.next()
	assert.Empty(t, logs(), "a small step back only lengthens the wait")
}

func TestScheduleNoticesWithinAPeriodWhenTheClockMovesForwardAgain(t *testing.T) {
	clock := &fakeClock{t: t, now: processStart}
	s := newTestSchedule(clock)

	first := firstCycle(t, s)
	clock.advance(10 * time.Second)
	clock.late = []time.Duration{-7 * time.Hour, 0, 7 * time.Hour}

	at, skipped := s.next()
	assert.Equal(t, first.Add(3*time.Minute), at, "the first start after the clock moved forward again")
	assert.Equal(t, 2, skipped, "the starts that passed while it waited")
	assert.Len(t, clock.waits, 5, "two waits of a period before the clock moved forward again, not one of seven hours")
}

func TestScheduleNeverRepeatsAStartWhenTheClockMovesBackDuringACycle(t *testing.T) {
	for _, tt := range []struct {
		name     string
		cycles   int
		stepBack time.Duration
	}{
		{"to before the first start", 1, 10 * time.Minute},
		{"to between the first and the second start", 2, 50 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clock := &fakeClock{t: t, now: processStart}
			s := newTestSchedule(clock)

			first := firstCycle(t, s)
			last := first
			for range tt.cycles - 1 {
				clock.advance(10 * time.Second)
				last, _ = s.next()
			}

			clock.advance(-tt.stepBack)

			at, skipped := s.next()
			assert.Equal(t, last.Add(time.Minute), at, "the start after the last one run")
			assert.Zero(t, skipped)
		})
	}
}
