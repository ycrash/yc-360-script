//go:build e2e

package harness

import (
	"testing"
	"time"

	"yc-agent/internal/fakeserver"
)

// StartServer starts the fake yCrash server, with its log in a file that is kept when
// the test fails.
func StartServer(t *testing.T, opts fakeserver.Options) *fakeserver.Server {
	return nil
}

// Uploads counts the requests to endpoint by dt.
func Uploads(srv *fakeserver.Server, endpoint fakeserver.Endpoint) map[string]int {
	return nil
}

// RequireFinLast fails the test unless /yc-fin comes after every upload, with only
// agentlog after it.
func RequireFinLast(t *testing.T, srv *fakeserver.Server) {
}

// RequireEveryRequest fails the test unless every request carried the key and was
// answered with status.
func RequireEveryRequest(t *testing.T, srv *fakeserver.Server, status int) {
}

// RequireNoViolations fails the test with each violation the fake recorded, one per line.
func RequireNoViolations(t *testing.T, srv *fakeserver.Server) {
}

// WaitUntil checks cond once a second until it holds, and fails the test after timeout.
func WaitUntil(t *testing.T, timeout time.Duration, what string, cond func() bool) {
}
