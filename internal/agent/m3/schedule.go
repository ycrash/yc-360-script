package m3

import (
	"fmt"
	"time"

	"yc-agent/internal/logger"
)

// lateStartLimit is how late the wait for a scheduled start may end with its cycle
// still run. A wait that ends later means the process could not run in time (a paused
// machine) or the clock moved forward, and that start is skipped.
const lateStartLimit = time.Second

// schedule starts a database installation's cycles on the wall clock: the first at
// the next whole second, each later one a whole number of periods after it. A start
// that passed while the cycle before it ran, or while the process could not run, is
// skipped and counted. Starts only move forward, so a clock moved back never gives a
// later cycle an earlier start.
type schedule struct {
	period time.Duration

	// now and after are the clock and its wait; replaced in tests.
	now   func() time.Time
	after func(time.Duration) <-chan time.Time

	// first is the first cycle's scheduled start.
	first time.Time

	// due is the number of the next scheduled start not yet run or skipped, counted
	// from 0 at first.
	due int
}

func newSchedule(period time.Duration) *schedule {
	return &schedule{period: period, now: time.Now, after: time.After}
}

// next waits for the next cycle's scheduled start and returns it, with the number of
// scheduled starts skipped since the cycle before. It waits at most a period at a
// time, so a clock that moves while it waits is noticed within a period.
func (s *schedule) next() (time.Time, int) {
	now := s.now()
	warned := false

	for {
		// Until a cycle has run, the first start is the next whole second. Truncate
		// drops the monotonic reading, so every comparison with a start reads the wall clock.
		if s.due == 0 {
			s.first = now.Truncate(time.Second)
			if s.first.Before(now) {
				s.first = s.first.Add(time.Second)
			}
		}

		n := s.firstNotBefore(now)
		at := s.first.Add(time.Duration(n) * s.period)

		wait := at.Sub(now)
		if wait > s.period && !warned {
			warned = true
			logger.Warn().Msgf("The clock moved back: the next database cycle waits until %s, %s from now, so that "+
				"no sample is dated before one already sent.", clockTime(at, now), wait.Round(time.Second))
		}

		<-s.after(min(wait, s.period))
		now = s.now()

		// Woken before the start, it waits again; woken more than the limit after it,
		// it skips the starts that passed.
		if late := now.Sub(at); late >= 0 && late <= lateStartLimit {
			skipped := n - s.due
			s.reportSkipped(skipped, s.first.Add(time.Duration(s.due)*s.period), at)
			s.due = n + 1

			return at, skipped
		}
	}
}

// firstNotBefore returns the number of the first scheduled start at or after now,
// and never one already run or skipped.
func (s *schedule) firstNotBefore(now time.Time) int {
	n := s.due

	if elapsed := now.Sub(s.first); elapsed > 0 {
		// The periods since the first start, rounded up.
		periods := int(elapsed / s.period)
		if elapsed%s.period != 0 {
			periods++
		}

		n = max(n, periods)
	}

	return n
}

// reportSkipped warns of the scheduled starts skipped before the cycle starting at
// at, the first of them due at firstDue.
func (s *schedule) reportSkipped(skipped int, firstDue, at time.Time) {
	if skipped == 0 {
		return
	}

	what := fmt.Sprintf("%d database cycles, due from %s to %s", skipped, clockTime(firstDue, at),
		clockTime(firstDue.Add(time.Duration(skipped-1)*s.period), at))
	if skipped == 1 {
		what = "1 database cycle, due at " + clockTime(firstDue, at)
	}

	logger.Warn().Msgf("Skipped %s: the cycle before was still running, the machine was paused, or the clock "+
		"moved forward. If this repeats while the machine runs, raise m3Frequency (now %s). The sample counts "+
		"the skipped cycles in cycles_skipped=.", what, s.period)
}
