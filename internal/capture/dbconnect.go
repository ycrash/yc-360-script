package capture

import (
	"fmt"

	"yc-agent/internal/capture/dbcore"
	"yc-agent/internal/logger"
)

// logConnectFailures logs each distinct refused connection once: an error when
// none opened, a warning when some did. logRead says the server log's file is read
// without a connection. It reports whether no connection opened and every refusal
// was nothing accepting connections, as a database that is down gives.
func logConnectFailures(engine string, results []dbcore.ArtifactResult, logRead bool,
	describe func(error) dbcore.ConnectFailure,
) (nothingListening bool) {
	type failure struct {
		dbcore.ConnectFailure

		detail string
		files  int
	}

	var failures []*failure

	byDescription := map[dbcore.ConnectFailure]*failure{}

	for _, result := range results {
		if result.Status != dbcore.StatusConnectFailed {
			continue
		}

		described := describe(result.ConnectErr)

		f := byDescription[described]
		if f == nil {
			f = &failure{ConnectFailure: described, detail: result.Err}
			byDescription[described] = f
			failures = append(failures, f)
		}

		f.files++
	}

	failed := 0
	nothingListening = true

	for _, f := range failures {
		failed += f.files

		if !f.NothingListening {
			nothingListening = false
		}
	}

	nothingListening = nothingListening && failed > 0 && failed == len(results)

	captured := " No database data was captured."
	if logRead {
		captured = " Only the server log was read, from its file."
	}

	for _, f := range failures {
		text := f.Summary(engine)

		if failed == len(results) {
			logger.Error().Msg(text + captured + " Details: " + f.detail)

			continue
		}

		logger.Warn().Msg(text + fmt.Sprintf(" %d of %d files were not captured; the rest were. Details: %s",
			f.files, len(results), f.detail))
	}

	return nothingListening
}
