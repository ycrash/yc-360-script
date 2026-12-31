package capture

import (
	"fmt"

	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/logger"
)

// logUnreadServerLog says, at a database capture's end, that its log tails never read the
// server's log, and what the capture lacks: a warning with why and the fix where the agent
// may run on the database's machine, a plain line where it does not.
func logUnreadServerLog(logName, lacks, onDBHost string, state dbcore.LogState, sampled bool) {
	if !sampled || state.Read {
		return
	}

	if onDBHost == dbcore.OnDBHostNo {
		logger.Log("The %s was not read, since the agent does not run on the database's machine. %s.", logName, lacks)

		return
	}

	message := fmt.Sprintf("The %s was not read: %s. %s.", logName, state.Why, lacks)
	if state.Fix != "" {
		message += " " + state.Fix
	}

	logger.Warn().Msg(message)
}
