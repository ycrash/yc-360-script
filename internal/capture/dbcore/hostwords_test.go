package dbcore

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func testReasons(reason string) HostReason {
	switch reason {
	case "container":
		return HostReason{Why: "the agent runs in a container", Step: "Run the agent with --pid=host."}
	case "pid_absent":
		return HostReason{Why: "no process of it was found here"}
	case "postmaster_start_time":
		return HostReason{Why: "matched the server's start time with a process here"}
	case "probe_timeout":
		return HostReason{Why: "the check did not finish within 10s"}
	}

	return HostReason{}
}

var (
	cycleWording = HostWording{
		Data:          "host data (top, df)",
		Sent:          "sent each cycle",
		NotSent:       "not sent",
		CouldNotCheck: "This cycle could not check which machine runs the database.",
		LastFound:     "The last check found",
	}
	captureWording = HostWording{
		Data:          "host data",
		Sent:          "captured over the 2m window",
		NotSent:       "not captured",
		CouldNotCheck: "The agent could not check during this capture which machine runs the database.",
		LastFound:     "The monitoring cycles last found",
	}
)

func TestHostLineWordsEachAnswerTheSameInACycleAndInACapture(t *testing.T) {
	tests := []struct {
		name                           string
		answer                         SameHostAnswer
		contradicted, nothingListening bool
		cycle, capture                 string
		warn                           bool
		silent                         bool
	}{
		{
			name:    "measured yes",
			answer:  SameHostAnswer{OnDBHost: OnDBHostYes, By: "postmaster_start_time"},
			cycle:   "This machine runs the database (matched the server's start time with a process here), so host data (top, df) is sent each cycle.",
			capture: "This machine runs the database (matched the server's start time with a process here), so host data is captured over the 2m window.",
		},
		{
			name:    "declared yes",
			answer:  SameHostAnswer{OnDBHost: OnDBHostYes, By: OnDBHostByConfigured},
			cycle:   "agentOnDbHost: true is set and the check could not answer, so host data (top, df) is sent each cycle as declared.",
			capture: "agentOnDbHost: true is set and the check could not answer, so host data is captured over the 2m window as declared.",
		},
		{
			name:    "carried yes",
			answer:  SameHostAnswer{OnDBHost: OnDBHostYes, By: OnDBHostByCarried},
			cycle:   "This cycle could not check which machine runs the database. The last check found that it is this machine, so host data (top, df) is sent each cycle.",
			capture: "The agent could not check during this capture which machine runs the database. The monitoring cycles last found that it is this machine, so host data is captured over the 2m window.",
		},
		{
			name:    "carried no",
			answer:  SameHostAnswer{OnDBHost: OnDBHostNo, By: OnDBHostByCarried, Reason: "probe_timeout"},
			cycle:   "This cycle could not check which machine runs the database. The last check found that it is another machine, so host data (top, df) is not sent.",
			capture: "The agent could not check during this capture which machine runs the database. The monitoring cycles last found that it is another machine, so host data is not captured.",
		},
		{
			name:    "measured no",
			answer:  SameHostAnswer{OnDBHost: OnDBHostNo, Reason: "pid_absent"},
			cycle:   "This machine does not run the database, so host data (top, df) is not sent.",
			capture: "This machine does not run the database, so host data is not captured.",
		},
		{
			name:         "measured no overriding agentOnDbHost",
			answer:       SameHostAnswer{OnDBHost: OnDBHostNo, Reason: "pid_absent"},
			contradicted: true,
			warn:         true,
			cycle:        "agentOnDbHost: true in the db: block is overridden: the database does not run on this machine (no process of it was found here). Host data (top, df) is not sent.",
			capture:      "agentOnDbHost: true in the db: block is overridden: the database does not run on this machine (no process of it was found here). Host data is not captured.",
		},
		{
			name:    "unknown with a step",
			answer:  SameHostAnswer{OnDBHost: OnDBHostUnknown, Reason: "container"},
			warn:    true,
			cycle:   "Could not tell whether this machine runs the database: the agent runs in a container. Run the agent with --pid=host. Host data (top, df) is not sent.",
			capture: "Could not tell whether this machine runs the database: the agent runs in a container. Run the agent with --pid=host. Host data is not captured.",
		},
		{
			name:    "unknown with no step",
			answer:  SameHostAnswer{OnDBHost: OnDBHostUnknown, Reason: "probe_timeout"},
			cycle:   "Could not tell whether this machine runs the database: the check did not finish within 10s. Host data (top, df) is not sent.",
			capture: "Could not tell whether this machine runs the database: the check did not finish within 10s. Host data is not captured.",
		},
		{
			name:    "unknown for a reason with no words",
			answer:  SameHostAnswer{OnDBHost: OnDBHostUnknown, Reason: "other"},
			cycle:   "Could not tell whether this machine runs the database. Host data (top, df) is not sent.",
			capture: "Could not tell whether this machine runs the database. Host data is not captured.",
		},
		{
			name:   "no connection, the connection error said it",
			answer: SameHostAnswer{OnDBHost: OnDBHostUnknown, Reason: HostReasonNoConnection},
			silent: true,
		},
		{
			name:             "no connection to a database that may be down",
			answer:           SameHostAnswer{OnDBHost: OnDBHostUnknown, Reason: HostReasonNoConnection},
			nothingListening: true,
			cycle:            "If the database is down and runs on this machine, set agentOnDbHost: true in the db: block to capture host data anyway.",
			capture:          "If the database is down and runs on this machine, set agentOnDbHost: true in the db: block to capture host data anyway.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for wording, want := range map[*HostWording]string{&cycleWording: tt.cycle, &captureWording: tt.capture} {
				line, warn, ok := wording.HostLine(tt.answer, tt.contradicted, tt.nothingListening, testReasons)

				assert.Equal(t, !tt.silent, ok)
				assert.Equal(t, want, line)
				assert.Equal(t, tt.warn, warn)
				assert.NotContains(t, line, "reason=")
				assert.NotContains(t, line, "agent_on_db_host")
			}
		})
	}
}

func TestShortDurationDropsZeroUnits(t *testing.T) {
	for in, want := range map[time.Duration]string{
		2 * time.Minute:                    "2m",
		10 * time.Minute:                   "10m",
		time.Hour:                          "1h",
		90 * time.Second:                   "1m30s",
		time.Hour + 30*time.Second:         "1h0m30s",
		45 * time.Second:                   "45s",
		2*time.Hour + 5*time.Minute:        "2h5m",
		24 * time.Hour:                     "24h",
		time.Minute + 500*time.Millisecond: "1m0.5s",
	} {
		assert.Equal(t, want, ShortDuration(in), in.String())
	}
}
