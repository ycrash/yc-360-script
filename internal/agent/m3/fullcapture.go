package m3

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"yc-agent/internal/agent/common"
	"yc-agent/internal/agent/ondemand"
	"yc-agent/internal/config"
	"yc-agent/internal/logger"
)

// processFinResponse runs the full capture a capture-db naming this database asks
// for, in dir, and logs and ignores every other action; arrived is when the reply came.
func (d *database) processFinResponse(dir string, resp []byte, arrived time.Time) error {
	reply, err := readM3FinResponse(resp)
	if err != nil {
		return fmt.Errorf("reading the m3-fin reply: %w", err)
	}

	incident, asked := d.fullCaptureAsked(reply, arrived)
	if !asked {
		return nil
	}

	if d.stopped() {
		logger.Log("The server asked for a full capture of the database %s; it is not started, since the "+
			"agent is stopping.", d.targetID)

		return nil
	}

	local, _ := common.InAgentTimeZone(incident)
	logger.Log("The server asked for a full capture of the database %s, for the incident at %s. Starting it; "+
		"the next sample is taken once it ends.", d.targetID, local.Format(common.TimestampLayout))

	ondemand.ProcessDatabase(incident, config.GlobalConfig.HeapDump, withConfiguredTags(reply.Tags),
		ondemand.CaptureOptions{Dir: dir})

	return nil
}

// fullCaptureAsked reports whether the reply has a capture-db naming this database,
// and the incident time of the first; it logs every other action.
func (d *database) fullCaptureAsked(reply *M3FinResponse, arrived time.Time) (incident time.Time, asked bool) {
	for i, action := range reply.Actions {
		id, isCaptureDB := parseCaptureDB(action)
		_, isPIDCapture := parsePIDCapture(action)

		switch {
		case isCaptureDB && id == d.targetID && !asked:
			incident, asked = incidentTime(reply.Timestamps, i, arrived), true

		case isCaptureDB && id == d.targetID:
			logger.Warn().Msgf("Ignored the server's action %q: the same reply already asked for this capture.", action)

		case isCaptureDB:
			logger.Warn().Msgf("Ignored the server's action %q: it names another database; this installation "+
				"monitors %s.", action, d.targetID)

		case isPIDCapture:
			logger.Warn().Msgf("Ignored the server's action %q: this installation monitors the database %s, "+
				"and a process is captured by its application's own installation.", action, d.targetID)

		default:
			logger.Warn().Msgf("Ignored the server's action %q: this installation acts only on capture-db %s.",
				action, d.targetID)
		}
	}

	return incident, asked
}

// parseCaptureDB returns the id a capture-db <id> action names.
func parseCaptureDB(action string) (id string, ok bool) {
	fields := strings.Split(action, " ")
	if len(fields) != 2 || fields[0] != "capture-db" || fields[1] == "" {
		return "", false
	}

	return fields[1], true
}

// parsePIDCapture returns the PID a capture <pid> action names.
func parsePIDCapture(action string) (pid int, ok bool) {
	fields := strings.Split(action, " ")
	if len(fields) != 2 || fields[0] != "capture" {
		return 0, false
	}

	pid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}

	return pid, true
}

// incidentTime reads the entry of timestamps at position i, written as the agent writes
// ts=; an entry that is missing, empty or cannot be read gives arrived.
func incidentTime(timestamps []string, i int, arrived time.Time) time.Time {
	if i >= len(timestamps) || timestamps[i] == "" {
		return arrived
	}

	at, err := common.ParseAgentTimestamp(timestamps[i])
	if err != nil {
		logger.Warn().Msgf("Could not read the time %q the server gave for its capture-db action; the capture is "+
			"dated when the action arrived.", timestamps[i])

		return arrived
	}

	return at
}
