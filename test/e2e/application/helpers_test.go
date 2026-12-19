//go:build e2e

package application

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// requireStartupAttendanceFirst fails the test unless the first request was the startup
// /yc-attendance, which says m3=true only under -m3. M3 and API modes send a daily one
// later, so it is the first, not the only one.
func requireStartupAttendanceFirst(t *testing.T, srv *fakeserver.Server, m3 bool) {
	t.Helper()

	requests := srv.Requests()
	require.NotEmpty(t, requests, "requests to the server")

	first := requests[0]
	require.Equal(t, string(fakeserver.Attendance), first.Path, "the first request")
	assert.Equal(t, "startup", first.Query.Get("type"), "the first attendance's type")

	if m3 {
		assert.Equal(t, "true", first.Query.Get("m3"), "the first attendance's m3")
	} else {
		assert.False(t, first.Query.Has("m3"), "the first attendance carries no m3")
	}
}

// requireJavaCapture fails the test unless srv received one Java capture: every artifact
// once, /yc-fin after them, each request answered 200, and no violation.
func requireJavaCapture(t *testing.T, srv *fakeserver.Server) {
	t.Helper()

	assert.Equal(t, javaUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	harness.RequireFinLast(t, srv)
	harness.RequireEveryRequest(t, srv, 200)
	harness.RequireNoViolations(t, srv)
}

// subDir creates dir/name, for a second agent in one test: each agent writes its
// console.log and command.txt in its own directory.
func subDir(t *testing.T, dir, name string) string {
	t.Helper()

	sub := filepath.Join(dir, name)
	require.NoError(t, os.Mkdir(sub, 0o700))

	return sub
}

// writeConfig writes a -c file in dir, readable by its owner only, and returns its path.
func writeConfig(t *testing.T, dir, content string) string {
	t.Helper()

	path := filepath.Join(dir, "yc-config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

// captureDirs lists the capture directories, yc-*/, in dir.
func captureDirs(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := filepath.Glob(filepath.Join(dir, "yc-*"))
	require.NoError(t, err)

	var dirs []string

	for _, entry := range entries {
		if info, err := os.Stat(entry); err == nil && info.IsDir() {
			dirs = append(dirs, entry)
		}
	}

	return dirs
}

// requireNoCaptureDir fails the test if a capture directory, yc-*/, was left in dir.
func requireNoCaptureDir(t *testing.T, dir string) {
	t.Helper()

	assert.Empty(t, captureDirs(t, dir), "capture directories left in %s", dir)
}

// testFiles matches what a test itself keeps in the agent's directory: the agent's
// console and command, the fake's files, the JVM's directory and -c files.
var testFiles = regexp.MustCompile(`^(console\.log|command\.txt|ycrash|java-.+|m3\.yaml|yc-config\.yaml)$`)

// captureDirName matches the name of a capture directory, yc-<ts>.
var captureDirName = regexp.MustCompile(`^yc-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}$`)

// requireNothingElseIn fails the test if the agent left anything in dir besides the
// test's own files and the names kept matches.
func requireNothingElseIn(t *testing.T, dir string, kept ...*regexp.Regexp) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	var left []string

	for _, e := range entries {
		name := e.Name()
		if !testFiles.MatchString(name) && !slices.ContainsFunc(kept, func(re *regexp.Regexp) bool { return re.MatchString(name) }) {
			left = append(left, name)
		}
	}

	assert.Empty(t, left, "what the agent left in %s", dir)
}

// waitForListen waits until something accepts TCP connections on addr.
func waitForListen(t *testing.T, addr string) {
	t.Helper()

	harness.WaitUntil(t, 30*time.Second, "the agent's API to listen on "+addr, func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			conn.Close()
		}

		return err == nil
	})
}

// meta reads a meta-info.txt body, one key=value per line.
func meta(body []byte) map[string]string {
	values := map[string]string{}

	for line := range strings.SplitSeq(string(body), "\n") {
		if key, value, ok := strings.Cut(strings.TrimRight(line, "\r"), "="); ok {
			values[key] = value
		}
	}

	return values
}

// actionReply is an /action reply: its HTTP status, its headers and its JSON body.
type actionReply struct {
	Status int
	Header http.Header
	Body   map[string]any
}

// action posts body as JSON to an agent's /action URL, with headers, and decodes the
// reply as a map, so that a test sees the keys exactly as a script reading it would.
func action(t *testing.T, url string, body any, headers map[string]string) actionReply {
	t.Helper()

	data, err := json.Marshal(body)
	require.NoError(t, err)

	return rawAction(t, http.MethodPost, url, data, headers)
}

// rawAction sends body as it is to an agent's /action URL, with method and headers, and
// decodes the reply as action does.
func rawAction(t *testing.T, method, url string, body []byte, headers map[string]string) actionReply {
	t.Helper()

	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	require.NoError(t, err)

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := &http.Client{Timeout: harness.RunTimeout}

	resp, err := client.Do(req)
	require.NoError(t, err, "%s %s", method, url)
	defer resp.Body.Close()

	reply := actionReply{Status: resp.StatusCode, Header: resp.Header}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&reply.Body), "decoding the /action reply")

	return reply
}

// keys lists a map's keys.
func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	return out
}

// captureRequests are one capture's requests to /ycrash-receiver, /yc-receiver-heap and
// /yc-fin, which all carry its ts=.
type captureRequests struct {
	ts       string
	requests []fakeserver.Request
}

// captures groups srv's capture requests by ts=, in the order each capture's first
// request arrived.
func captures(srv *fakeserver.Server) []captureRequests {
	var out []captureRequests

	index := map[string]int{}

	for _, r := range srv.Requests() {
		switch fakeserver.Endpoint(r.Path) {
		case fakeserver.Receiver, fakeserver.HeapReceiver, fakeserver.Fin:
		default:
			continue
		}

		ts := r.Query.Get("ts")

		i, ok := index[ts]
		if !ok {
			i = len(out)
			index[ts] = i
			out = append(out, captureRequests{ts: ts})
		}

		out[i].requests = append(out[i].requests, r)
	}

	return out
}

// uploads counts the capture's uploads to /ycrash-receiver by dt.
func (c captureRequests) uploads() map[string]int {
	counts := map[string]int{}

	for _, r := range c.requests {
		if r.Path == string(fakeserver.Receiver) {
			counts[r.DT]++
		}
	}

	return counts
}

// find is the capture's one request to endpoint with dt, and fails the test unless
// there is exactly one.
func (c captureRequests) find(t *testing.T, endpoint fakeserver.Endpoint, dt string) fakeserver.Request {
	t.Helper()

	var found []fakeserver.Request

	for _, r := range c.requests {
		if r.Path == string(endpoint) && r.DT == dt {
			found = append(found, r)
		}
	}

	require.Len(t, found, 1, "the capture ts=%s's requests to %s with dt=%q", c.ts, endpoint, dt)

	return found[0]
}

// body is the stored body of the capture's one upload with dt.
func (c captureRequests) body(t *testing.T, dt string) []byte {
	t.Helper()

	body, err := c.find(t, fakeserver.Receiver, dt).Body()
	require.NoError(t, err)

	return body
}

// appLogs are the bodies of srv's applog uploads by logName, and fail the test if a
// name arrives twice.
func appLogs(t *testing.T, srv *fakeserver.Server) map[string][]byte {
	t.Helper()

	logs := map[string][]byte{}

	for _, r := range harness.RequestsTo(srv, fakeserver.Receiver) {
		if r.DT != "applog" {
			continue
		}

		name := r.Query.Get("logName")
		require.NotContains(t, logs, name, "applog uploads named %s", name)

		body, err := r.Body()
		require.NoError(t, err)

		logs[name] = body
	}

	return logs
}

// writeScript writes an executable shell script named name into dir, and returns its path.
func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700))

	return path
}
