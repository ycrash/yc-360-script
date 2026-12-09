//go:build e2e

package deployment

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestDeploymentJREOnly(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)

	// No -j: the image sets JAVA_HOME, to a JRE with no jcmd, jstack or jstat.
	t.Run("with a GC log", func(t *testing.T) {
		jvm := startJava(t, dir, javaOptions{image: jre17})
		srv, url := harness.StartServerForContainers(t, runDir(t, dir, "log-server"), fakeserver.Options{})
		res := runAgent(t, jvm.Name, runDir(t, dir, "log"), "", agentArgs(strconv.Itoa(jvm.pid), url, srv.APIKey())...)
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// jattach stands in for the JDK's tools.
		assert.Equal(t, uploads(ubuntuJDK...), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
		requireContents(t, srv, jvm, jvm.gcLog)
		assert.Contains(t, res.Console, "/bin/jcmd: no such file or directory", "yc's console")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("without a GC log", func(t *testing.T) {
		jvm := startJava(t, dir, javaOptions{image: jre17, gcFlags: []string{}})
		srv, url := harness.StartServerForContainers(t, runDir(t, dir, "nolog-server"), fakeserver.Options{})
		res := runAgent(t, jvm.Name, runDir(t, dir, "nolog"), "", agentArgs(strconv.Itoa(jvm.pid), url, srv.APIKey())...)
		require.Equal(t, 0, res.ExitCode, "yc's exit code")

		// No jstat, and jattach's GC.class_stats is gone from JDK 15: no GC data at all.
		assert.Equal(t, uploads(without(ubuntuJDK, "gc")...), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
		requireContents(t, srv, jvm, "")
		harness.RequireNoViolations(t, srv)
	})
}

func TestDeploymentJDKVersions(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)

	cases := []struct {
		name    string
		image   string
		gcFlags []string
		// gcLog is the file the agent reads, in the JVM's directory, /app.
		gcLog string
	}{
		// The GC FAQ's JDK 8 forms.
		{"8 with -Xloggc", jdk8, []string{"-XX:+PrintGCDetails", "-Xloggc:gc.log"}, "/app/gc.log"},
		{"8 with a rotating -Xloggc", jdk8, []string{
			"-Xloggc:gc.log", "-XX:+PrintGCDetails", "-XX:+UseGCLogFileRotation", "-XX:NumberOfGCLogFiles=3", "-XX:GCLogFileSize=64k",
		}, "/app/gc.log.0.current"},
		{"17", jdk17, nil, "/app/gc.log"},
		{"21", jdk21, nil, "/app/gc.log"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jvm := startJava(t, dir, javaOptions{image: tc.image, gcFlags: tc.gcFlags})
			srv, url := harness.StartServerForContainers(t, runDir(t, dir, jvm.Name+"-server"), fakeserver.Options{})
			res := runAgent(t, jvm.Name, runDir(t, dir, jvm.Name), "", append(agentArgs(strconv.Itoa(jvm.pid), url, srv.APIKey()), "-j", javaHome)...)
			require.Equal(t, 0, res.ExitCode, "yc's exit code")

			rotating := tc.gcLog == "/app/gc.log.0.current"

			// Under rotation the current file is also sent as an application log: the GC log
			// is left out of discovery by the name gc.log, which does not exist.
			want := uploads(ubuntuJDK...)
			if rotating {
				want["applog"] = 1
			}

			assert.Equal(t, want, harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
			requireContents(t, srv, jvm, tc.gcLog)

			if !rotating {
				return
			}

			// The current file is found by its time.
			assert.Contains(t, res.Console, "Found rotating logs: gcPath is updated from /app/gc.log to /app/gc.log.0.current", "yc's console")

			for _, r := range harness.RequestsTo(srv, fakeserver.Receiver) {
				if r.DT == "applog" && r.Query.Get("logName") == "gc.log.0.current" {
					body, err := r.Body()
					require.NoError(t, err)
					assert.True(t, bytes.HasPrefix(readFile(t, jvm.Container, tc.gcLog), body), "the applog upload is the start of the GC log")

					return
				}
			}

			t.Errorf("no applog upload of gc.log.0.current; uploads by dt: %v", harness.Uploads(srv, fakeserver.Receiver))
		})
	}
}
