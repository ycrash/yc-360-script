//go:build e2e

package harness

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
)

// An M3 sample opens and closes with a line of its own, the only lines that start with
// "# engine="; between them each block has a capture line and a sample line.

// Samples returns the M3 samples uploaded as dt that the server has received, oldest first.
func Samples(srv *fakeserver.Server, dt string) []fakeserver.Request {
	var out []fakeserver.Request

	for _, r := range RequestsTo(srv, fakeserver.M3Receiver) {
		if r.DT == dt {
			out = append(out, r)
		}
	}

	return out
}

// RequestBody returns what the server received in a request.
func RequestBody(t *testing.T, r fakeserver.Request) string {
	t.Helper()

	body, err := r.Body()
	require.NoError(t, err)

	return string(body)
}

// SampleStatus returns the status= on an M3 sample's closing line.
func SampleStatus(sample string) string {
	if m := statusValue.FindStringSubmatch(ClosingLine(sample)); m != nil {
		return m[1]
	}

	return ""
}

var statusValue = regexp.MustCompile(`\bstatus=(\S+)`)

// ClosingLine returns an M3 sample's closing line, which says how its cycle ended.
func ClosingLine(sample string) string {
	var closing string

	for line := range strings.Lines(sample) {
		if strings.HasPrefix(line, "# engine=") && !strings.Contains(line, " status=started ") {
			closing = line
		}
	}

	return closing
}

// ScheduledStart returns when the cycle that sent an M3 sample was scheduled to start: the
// ts= of the sample's opening line.
func ScheduledStart(t *testing.T, sample string) time.Time {
	t.Helper()

	for line := range strings.Lines(sample) {
		if strings.HasPrefix(line, "# engine=") && strings.Contains(line, " status=started ") {
			at, err := time.Parse(time.RFC3339Nano, HeaderValue(line, "ts"))
			require.NoError(t, err, "the opening line's ts: %s", line)

			return at
		}
	}

	t.Fatalf("no opening line in the sample:\n%s", sample)

	return time.Time{}
}

// SampleIDs returns the capture_id and sample_id an M3 sample's blocks carry: one
// capture_id per connection, and the sample's number on it, counted from 1.
func SampleIDs(sample string) (captureID, sampleID string) {
	for line := range strings.Lines(sample) {
		if captureID == "" && strings.HasPrefix(line, "# capture_id=") {
			captureID = HeaderValue(line, "capture_id")
		}

		if sampleID == "" && strings.HasPrefix(line, "# sample_id=") {
			sampleID = HeaderValue(line, "sample_id")
		}
	}

	return captureID, sampleID
}

// HeaderValue returns the unquoted value of key on a header line.
func HeaderValue(line, key string) string {
	for field := range strings.FieldsSeq(line) {
		if value, ok := strings.CutPrefix(field, key+"="); ok {
			return value
		}
	}

	return ""
}

// NoCyclesSkipped finds cycles_skipped=0 on a closing line.
var NoCyclesSkipped = regexp.MustCompile(`\bcycles_skipped=0\b`)

// Block returns an M3 sample's block read from source: its sample line and its rows.
func Block(sample, source string) string {
	var b strings.Builder

	in := false

	for line := range strings.Lines(sample) {
		if strings.HasPrefix(line, "# ") {
			in = strings.HasPrefix(line, "# sample_id=") && strings.Contains(line, " source="+source+" ")
		}

		if in {
			b.WriteString(line)
		}
	}

	return b.String()
}
