//go:build e2e

package harness

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/fakeserver"
)

// ContainerHostOption is the docker run option that lets yc inside the container reach
// a fake started by StartServerForContainers.
const ContainerHostOption = "--add-host=host.docker.internal:host-gateway"

// StartServer starts the fake yCrash server on this machine's loopback, keeping what it
// receives and its log in dir/ycrash.
func StartServer(t *testing.T, dir string, opts fakeserver.Options) *fakeserver.Server {
	t.Helper()

	opts = withLog(t, dir, opts)

	return fakeserver.Start(t, opts)
}

// StartServerForContainers starts the fake where yc inside a container started with
// ContainerHostOption reaches it, on HostAddress, and returns that URL as the container
// sees it. With opts.TLS it serves HTTPS, its certificate naming host.docker.internal.
func StartServerForContainers(t *testing.T, dir string, opts fakeserver.Options) (*fakeserver.Server, string) {
	t.Helper()

	opts = withLog(t, dir, opts)
	if opts.TLS {
		opts.TLSHosts = append(opts.TLSHosts, containerHostName)
	}

	srv, err := fakeserver.New(opts)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(HostAddress(t), "0"))
	if err != nil {
		t.Fatal(err)
	}

	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, TLSConfig: srv.TLSConfig()}

	go func() {
		serve := func() error { return hs.Serve(ln) }
		if opts.TLS {
			serve = func() error { return hs.ServeTLS(ln, "", "") }
		}

		if err := serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the fake server stopped: %v", err)
		}
	}()

	t.Cleanup(func() { _ = hs.Close() })

	_, port, _ := net.SplitHostPort(ln.Addr().String())

	scheme := "http"
	if opts.TLS {
		scheme = "https"
	}

	return srv, scheme + "://" + containerHostName + ":" + port
}

// containerHostName is the name a container started with ContainerHostOption reaches
// this machine by.
const containerHostName = "host.docker.internal"

func withLog(t *testing.T, dir string, opts fakeserver.Options) fakeserver.Options {
	t.Helper()

	if opts.Dir == "" {
		opts.Dir = filepath.Join(dir, "ycrash")
	}

	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		t.Fatal(err)
	}

	logFile, err := os.Create(filepath.Join(opts.Dir, "fake-server.log"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		logFile.Close()

		if t.Failed() {
			t.Logf("the fake server's log: %s", logFile.Name())
		}
	})

	if opts.Log == nil {
		opts.Log = slog.New(slog.NewTextHandler(logFile, nil))
	}

	return opts
}

// Uploads counts the requests to endpoint by dt.
func Uploads(srv *fakeserver.Server, endpoint fakeserver.Endpoint) map[string]int {
	counts := map[string]int{}

	for _, r := range srv.Requests() {
		if r.Path == string(endpoint) {
			counts[r.DT]++
		}
	}

	return counts
}

// RequestsTo returns the requests to endpoint, in the order they arrived.
func RequestsTo(srv *fakeserver.Server, endpoint fakeserver.Endpoint) []fakeserver.Request {
	var out []fakeserver.Request

	for _, r := range srv.Requests() {
		if r.Path == string(endpoint) {
			out = append(out, r)
		}
	}

	return out
}

// RequireFinLast fails the test unless a capture's one /yc-fin came after every one of
// its uploads, with only agentlog after it. Requests to the M3 endpoints are not a
// capture's and may come at any time.
func RequireFinLast(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	var order []string

	fins := 0

	for _, r := range srv.Requests() {
		switch fakeserver.Endpoint(r.Path) {
		case fakeserver.Fin:
			fins++

			order = append(order, "yc-fin")
		case fakeserver.Receiver, fakeserver.HeapReceiver:
			order = append(order, r.DT)
		}
	}

	if fins != 1 {
		t.Errorf("want one /yc-fin, got %d; the capture's requests: %s", fins, strings.Join(order, " "))

		return
	}

	for i, name := range order {
		if name != "yc-fin" {
			continue
		}

		if after := order[i+1:]; len(after) != 1 || after[0] != "agentlog" {
			t.Errorf("want only agentlog after /yc-fin, got %q; the capture's requests: %s",
				after, strings.Join(order, " "))
		}
	}
}

// RequireEveryRequest fails the test unless every request carried the key and was
// answered with status.
func RequireEveryRequest(t *testing.T, srv *fakeserver.Server, status int) {
	t.Helper()

	for _, r := range srv.Requests() {
		if r.Auth != fakeserver.AuthOK || r.Status != status {
			t.Errorf("request %d %s dt=%q: auth=%s status=%d, want auth=ok status=%d",
				r.Seq, r.Path, r.DT, r.Auth, r.Status, status)
		}
	}
}

// RequireNoViolations fails the test with each violation the fake recorded, one per line.
func RequireNoViolations(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	violations := srv.Violations()
	if len(violations) == 0 {
		return
	}

	lines := make([]string, len(violations))
	for i, v := range violations {
		lines[i] = v.String()
	}

	t.Errorf("the fake server recorded %d violations:\n%s", len(violations), strings.Join(lines, "\n"))
}

// WaitUntil checks cond once a second until it holds, and fails the test after timeout.
func WaitUntil(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}

		time.Sleep(time.Second)
	}
}

// Body is the stored body of the one request to endpoint with dt, and fails the test
// unless there is exactly one.
func Body(t *testing.T, srv *fakeserver.Server, endpoint fakeserver.Endpoint, dt string) []byte {
	t.Helper()

	var found []fakeserver.Request

	for _, r := range RequestsTo(srv, endpoint) {
		if r.DT == dt {
			found = append(found, r)
		}
	}

	if len(found) != 1 {
		t.Fatalf("want one request to %s with dt=%s, got %d", endpoint, dt, len(found))
	}

	body, err := found[0].Body()
	if err != nil {
		t.Fatal(err)
	}

	return body
}
