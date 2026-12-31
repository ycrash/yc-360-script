//go:build pgintegration

package postgres

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatrixLogHistory(t *testing.T) {
	for _, format := range []logFormat{logFormatStderr, logFormatCSV, logFormatJSON} {
		for _, server := range matrixServers {
			requireMatrixLogDir(t, server)

			t.Run(fmt.Sprintf("%s/pg%d", format, server.major), func(t *testing.T) {
				if format == logFormatJSON && server.major < 15 {
					t.Skip(`jsonlog is PostgreSQL 15+: 14 answers "log format \"jsonlog\" is not supported"`)
				}

				// A zone whose abbreviation names no zone by itself, and which is not UTC.
				settings := []string{"ALTER SYSTEM SET log_timezone = 'America/New_York'"}
				if format != logFormatStderr {
					settings = append(settings, fmt.Sprintf("ALTER SYSTEM SET log_destination = '%s'", format))
				}

				matrixDDL(t, server, "postgres", append(settings, "SELECT pg_reload_conf()")...)

				t.Cleanup(func() {
					matrixDDL(t, server, "postgres", "ALTER SYSTEM RESET log_timezone",
						"ALTER SYSTEM RESET log_destination", "SELECT pg_reload_conf()")
				})

				time.Sleep(2 * time.Second)

				worker := matrixLogConn(t, server, "yc_second")
				run := time.Now().UnixNano()

				before := fmt.Sprintf("yc-360 log history before %d", run)
				require.Error(t, matrixLogExec(t, worker, fmt.Sprintf(`SELECT 1 FROM "%s" WHERE id = 42`, before)))
				matrixLogMarker(t, server)

				// The SQL, bind values and plans the server logs below ERROR.
				logged := fmt.Sprintf("logged value %d", run)
				for _, setting := range []string{"SET log_statement = 'all'", "LOAD 'auto_explain'", "SET auto_explain.log_min_duration = 0"} {
					require.NoError(t, matrixLogExec(t, worker, setting))
				}

				require.NoError(t, matrixLogExec(t, worker, fmt.Sprintf("SELECT '%s' AS logged", logged)))
				matrixExecParams(t, worker, "SELECT $1::text AS bound", logged)
				require.NoError(t, matrixLogExec(t, worker, "RESET ALL"))

				seam := fmt.Sprintf("yc-360 log history seam %d", run)
				require.Error(t, matrixLogExec(t, worker, fmt.Sprintf(`SELECT 1 FROM "%s"`, seam)))

				superuser := matrixSuperuser(t)
				collectors := WithLogHistory([]Collector{NewTimeouts(), NewErrors()}, time.Now())
				history := collectors[0].(*LogHistory)

				ctx, cancel := context.WithTimeout(context.Background(), ModuleDeadline)
				defer cancel()

				conn, err := Connect(ctx, matrixTarget(server, superuser))
				require.NoError(t, err)

				defer func() {
					closeCtx, closeCancel := context.WithTimeout(context.Background(), ConnectTimeout)
					defer closeCancel()

					_ = conn.Close(closeCtx)
				}()

				var buf bytes.Buffer
				require.NoError(t, history.Sample(ctx, conn, &buf, SampleContext{
					At:       time.Now(),
					Index:    1,
					Total:    1,
					Database: "postgres",
					Redact:   func(err error) string { return errorText(err, "") },
				}))

				blocks := parseTextArtifact(t, buf.String())
				require.NotEmpty(t, blocks)

				current := blocks[len(blocks)-1]
				require.Equal(t, string(format), current.fields["log_format"])
				require.Equal(t, LogAccessDirect, current.fields["log_access"])
				require.False(t, current.has("reason"), "%s", current.header)

				var read strings.Builder
				for _, block := range blocks {
					read.WriteString(block.body)
				}

				assert.Contains(t, read.String(), before, "an entry written in EST is placed in the window")
				assert.NotContains(t, read.String(), "WHERE id = 42", "its values are replaced")
				assert.Contains(t, read.String(), "yc-360 log tail marker", "every level is kept")
				assert.NotContains(t, read.String(), logged, "the values logged below ERROR are replaced")
				assert.Contains(t, read.String(), "statement: SELECT '<redacted>' AS logged")
				assert.Regexp(t, `[Pp]arameters: \$1 = '<redacted>'`, read.String())
				assert.Contains(t, read.String(), "Query Text: SELECT $1::text AS bound")

				timeouts := newMatrixTail(t, matrixTarget(server, superuser), collectors[1].(*Timeouts))
				assert.Equal(t, current.fields["to_offset"], timeouts.sample().fields["from_offset"],
					"the log tails begin where the history ended")

				errors := newMatrixTail(t, matrixTarget(server, superuser), collectors[2].(*Errors))
				tailed := errors.sampleText()

				after := fmt.Sprintf("yc-360 log history after %d", run)
				require.Error(t, matrixLogExec(t, worker, fmt.Sprintf(`SELECT 1 FROM "%s"`, after)))
				deadline := time.Now().Add(20 * time.Second)

				for !strings.Contains(tailed, after) {
					require.False(t, time.Now().After(deadline), "the last error never reached the tail: %s", tailed)

					matrixLogMarker(t, server)
					time.Sleep(500 * time.Millisecond)

					tailed += errors.sampleText()
				}

				assert.NotContains(t, tailed, "# engine=", "no header line, only the log's entries")
				assert.NotEqual(t, strings.Contains(read.String(), seam), strings.Contains(tailed, seam),
					"the newest entry when the history read is in one file or the other, not both")
				assert.NotContains(t, tailed, before, "and nothing the history holds is copied again")
			})
		}
	}
}
