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
	describe func(error) dbcore.ConnectFailure, detail func(error) string,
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
			if result.ConnectErr != nil {
				f.detail = detail(result.ConnectErr)
			}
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

		again := ""
		if f.TryAgainLater {
			again = " Run the capture again once the database is up."
		}

		if failed == len(results) {
			// A stop is the user's own doing, not a failure.
			if f.Stopped {
				logger.Warn().Msg(text + captured + again + " Details: " + f.detail)
			} else {
				logger.Error().Msg(text + captured + again + " Details: " + f.detail)
			}

			continue
		}

		logger.Warn().Msg(text + fmt.Sprintf(" %d of %d files were not captured; the rest were.%s Details: %s",
			f.files, len(results), again, f.detail))
	}

	return nothingListening
}
