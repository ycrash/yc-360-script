//go:build e2e

package application

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// smallHeapDump stands for a heap dump a user saved: an HPROF header and no records. The
// agent sends it without reading it.
var smallHeapDump = []byte("JAVA PROFILE 1.0.2\x00\x00\x00\x00\x08yc-e2e heap dump!!")

func TestHeapDumpAndGCSamplingSkippedUnderMinimalTouch(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	// No GC log, so that the GC capture falls through to the samplers minimalTouch skips.
	app := startJavaWith(t, dir, javaOptions{gcFlags: []string{}})
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()),
		"-hd", "-minimalTouch")})
	require.Equal(t, 0, res.ExitCode, "yc's exit code")

	for _, line := range []string{
		"MinimalTouch mode: skipping jstat GC capture (60-second sampling)",
		fmt.Sprintf("MinimalTouch mode: skipping jattach GC capture for pid %d", app.pid),
		"WARNING: no -gcPath is passed and failed to capture gc log",
		"MinimalTouch mode: skipping hdsub (CPU-intensive)",
		"MinimalTouch mode: skipping heap dump capture (overriding -hd flag)",
		"MinimalTouch mode: skipping JFR capture",
	} {
		assert.Contains(t, res.Console, line, "yc's console")
	}

	want := javaUploads()
	for _, dt := range []string{"gc", "jfr", "hdsub"} {
		delete(want, dt)
	}

	assert.Equal(t, want, harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
	assert.Empty(t, harness.RequestsTo(srv, fakeserver.HeapReceiver), "requests to /yc-receiver-heap")
	harness.RequireFinLast(t, srv)
	harness.RequireNoViolations(t, srv)
}

func TestHeapDumpGivenByPathOrCommand(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	given := filepath.Join(dir, "small.hprof")
	require.NoError(t, os.WriteFile(given, smallHeapDump, 0o600))

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, err := w.Write(smallHeapDump)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	givenGz := filepath.Join(dir, "small.hprof.gz")
	require.NoError(t, os.WriteFile(givenGz, gz.Bytes(), 0o600))

	// heapDump runs the agent once against the JVM with args, and returns its requests to
	// /yc-receiver-heap and its console.
	heapDump := func(t *testing.T, name string, args ...string) ([]fakeserver.Request, string) {
		t.Helper()

		run := subDir(t, dir, name)
		srv := harness.StartServer(t, run, fakeserver.Options{})
		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(onDemandArgs(app, srv.URL(), srv.APIKey()), args...)})
		require.Equal(t, 0, res.ExitCode, "yc's exit code")
		harness.RequireNoViolations(t, srv)

		return harness.RequestsTo(srv, fakeserver.HeapReceiver), res.Console
	}

	// sent is the body of the one heap dump upload, which carries dt=hd and encoding.
	sent := func(t *testing.T, heap []fakeserver.Request, encoding string) []byte {
		t.Helper()

		require.Len(t, heap, 1, "requests to /yc-receiver-heap")
		assert.Equal(t, "hd", heap[0].DT, "the heap dump's dt")
		assert.Equal(t, encoding, heap[0].Query.Get("Content-Encoding"), "the heap dump's compression")

		body, err := heap[0].Body()
		require.NoError(t, err)

		return body
	}

	unpack := func(t *testing.T, body []byte) []byte {
		t.Helper()

		r, err := zstd.NewReader(nil)
		require.NoError(t, err)
		defer r.Close()

		out, err := r.DecodeAll(body, nil)
		require.NoError(t, err, "unpacking the heap dump")

		return out
	}

	// One run at a time against the one JVM.
	t.Run("an absolute -hdPath", func(t *testing.T) {
		heap, _ := heapDump(t, "path", "-hdPath", given)
		assert.Equal(t, smallHeapDump, unpack(t, sent(t, heap, "zst")), "the heap dump, unpacked")
	})

	t.Run("a gzipped -hdPath", func(t *testing.T) {
		heap, _ := heapDump(t, "gz", "-hdPath", givenGz)
		assert.Equal(t, gz.Bytes(), sent(t, heap, "gz"), "the heap dump as sent")
	})

	t.Run("-hdCaptureCmd without -hd", func(t *testing.T) {
		script := writeScript(t, subDir(t, dir, "command-script"), "find-hd.sh", "echo "+given+"\n")

		heap, _ := heapDump(t, "command", "-hdCaptureCmd", script)
		assert.Equal(t, smallHeapDump, unpack(t, sent(t, heap, "zst")), "the heap dump, unpacked")
	})

	t.Run("a relative -hdPath", func(t *testing.T) {
		run := subDir(t, dir, "relative-file")
		require.NoError(t, os.WriteFile(filepath.Join(run, "small.hprof"), smallHeapDump, 0o600))

		heap, console := heapDump(t, "relative", "-hdPath", "small.hprof")
		assert.Empty(t, heap, "requests to /yc-receiver-heap")
		// The path is read from the capture's directory, then from the JVM's root.
		assert.Regexp(t, `open (/proc/`+strconv.Itoa(app.pid)+`/root/)?small\.hprof: no such file or directory`, console, "yc's console")
	})

	t.Run("-hdPath with -minimalTouch", func(t *testing.T) {
		heap, _ := heapDump(t, "minimal", "-hdPath", given, "-minimalTouch")
		assert.Equal(t, smallHeapDump, unpack(t, sent(t, heap, "zst")), "the heap dump, unpacked")
	})
}
