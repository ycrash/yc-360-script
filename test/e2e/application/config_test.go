//go:build e2e

package application

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/executils"
	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// onDemandTemplate is the on-demand yc-config.yaml the docs offer for download, byte for
// byte: CRLF line endings, no newline at the end, and {…} placeholders to fill in.
const onDemandTemplate = "version: '1'\r\noptions:\r\n  k: {API_KEY}\r\n  s: {http://MY-YC-SERVER:PORT}\r\n" +
	"  j: {JAVA_HOME}\r\n  a: {APPLICATION_NAME}"

func TestConfigOnDemandFromTheDocsYAML(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	// A key no other test uses, so that finding it in an upload can only mean this one.
	const key = "docs-yaml@00000000-0000-0000-0000-000000000000"

	srv := harness.StartServer(t, dir, fakeserver.Options{APIKey: key})

	config := strings.NewReplacer(
		"{API_KEY}", key,
		"{http://MY-YC-SERVER:PORT}", srv.URL(),
		"{JAVA_HOME}", javaHome,
		"{APPLICATION_NAME}", "DocsApp",
	).Replace(onDemandTemplate) + "\r\n  pingHost: 127.0.0.1\r\n  jfrCaptureDuration: 10s\r\n"
	// Readable by all, as a downloaded file is: only a database block's file must be private.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "yc-config.yaml"), []byte(config), 0o644))

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: []string{
		"-c", "yc-config.yaml", "-p", strconv.Itoa(app.pid),
	}})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	requireJavaCapture(t, srv)
	assert.Equal(t, "DocsApp", meta(harness.Body(t, srv, fakeserver.Receiver, "meta"))["appName"], "meta's appName")

	// With the key in the file, no command line holds it, so neither ps nor the JFR
	// recording's process list carries it to the server.
	for _, r := range srv.Requests() {
		body, err := r.Body()
		require.NoError(t, err)
		assert.NotContains(t, string(body), key, "the key in the body of request %d %s dt=%q", r.Seq, r.Path, r.DT)
	}
}

func TestConfigCommandLineWinsOverTheFileExceptDefaultsAndDurations(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	t.Run("a name and a duration", func(t *testing.T) {
		run := subDir(t, dir, "names")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		writeConfig(t, run, "version: '1'\noptions:\n  a: FromFile\n  jfrCaptureDuration: 20s\n")

		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append([]string{
			"-c", "yc-config.yaml", "-a", "FromCLI",
		}, onDemandArgs(app, srv.URL(), srv.APIKey())...)})

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Equal(t, "FromCLI", meta(harness.Body(t, srv, fakeserver.Receiver, "meta"))["appName"], "meta's appName")
		// The file's 20s wins over -jfrCaptureDuration 10s: a duration flag is bound to the
		// field the file then overwrites, against the docs' "the command line wins".
		assert.Contains(t, res.Console, "jfrCaptureDuration: 20s (set)", "the effective configuration")
		assert.Regexp(t, `JFR recording \S+ started, running for 20s`, res.Console, "the JFR recording's length")
		requireJavaCapture(t, srv)
	})

	t.Run("a value equal to its default", func(t *testing.T) {
		run := subDir(t, dir, "default")
		srv := harness.StartServer(t, run, fakeserver.Options{})
		writeConfig(t, run, "version: '1'\noptions:\n  d: false\n")

		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append([]string{
			"-c", "yc-config.yaml", "-d=true",
		}, onDemandArgs(app, srv.URL(), srv.APIKey())...)})

		assert.Equal(t, 0, res.ExitCode, "exit code")
		// -d=true equals its default, so it is dropped before the file is applied again,
		// and the file's d: false keeps the capture's directory.
		assert.Len(t, captureDirs(t, run), 1, "capture directories kept in %s", run)
		requireJavaCapture(t, srv)
	})
}

func TestConfigVersionPrintsAndExits(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv := harness.StartServer(t, dir, fakeserver.Options{})

	res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: []string{"-version", "-s", srv.URL(), "-k", srv.APIKey()}})

	assert.Equal(t, 0, res.ExitCode, "exit code")
	assert.Contains(t, res.Console, "yc-360 script version: "+executils.SCRIPT_VERSION, "the console")
	assert.Empty(t, srv.Requests(), "requests to the server")
	requireNoCaptureDir(t, dir)
}

func TestConfigFileMistakesStopTheRun(t *testing.T) {
	t.Parallel()

	// constant is a -c file that holds no server address.
	constant := func(content string) func(*fakeserver.Server) string {
		return func(*fakeserver.Server) string { return content }
	}

	cases := []struct {
		name string
		// file is the -c file's content; nil passes a path that doesn't exist.
		file func(srv *fakeserver.Server) string
		// noServerArgs leaves -s and -k off the command line.
		noServerArgs bool
		want         []string
	}{
		{
			name: "invalid YAML",
			file: constant("version: '1'\noptions:\n  k: [unclosed\n  s: http://x\n"),
			want: []string{"decode config file path yc-config.yaml failed: yaml: line 2: did not find expected ',' or ']'"},
		},
		{
			name: "the template's placeholders left in braces",
			file: constant(onDemandTemplate),
			want: []string{
				"decode config file path yc-config.yaml failed: line 3:",
				"A value like {STRING} is interpreted as a YAML map, not a string. Use quotes",
			},
		},
		{
			name: "a path that does not exist",
			want: []string{"The config file passed with -c can't be read: open yc-config.yaml: no such file or directory"},
		},
		{
			name: "a duration without its unit",
			file: constant("version: '1'\noptions:\n  jfrCaptureDuration: 10\n"),
			want: []string{"invalid duration format '10' at line 3"},
		},
		{
			// The M3 page's sample as printed, with a TAB before its last item.
			name: "the M3 page's sample",
			file: constant("version: '1'\noptions:\n  k: mycompany@aeiou-c3eb-4c9a-8254-f000d07245cc\n" +
				"  s: \"http://ycrash.mycompany:8080/\"\n  j: \"/usr/lib/jvm/java-XX-openjdk-amd64/\"\n" +
				"  processTokens:\n    - buggyApp.jar$myApp1\n  accessLogs:\n    - /var/log/nginx/access.log$myApp1\n" +
				"  accessLogFormats:\n    - \"%h %l %u %t %r %s %b %D$myApp1\"\n  accessLogSources:\n\t- Apache$myApp1\n"),
			want: []string{"yaml: line 13: found character that cannot start any token"},
		},
		{
			// The tdCaptureDuration page's sample, with no space after the colon.
			name: "the tdCaptureDuration page's sample",
			file: constant("options:\n  tdCaptureDuration:10m\n"),
			want: []string{"line 2: cannot unmarshal !!str `tdCaptu...` into config.Options"},
		},
		{
			// The tags page says tags take a list or a comma-separated string.
			name: "tags as a list",
			file: constant("options:\n  tags:\n    - production\n    - team-payment\n"),
			want: []string{"line 3: cannot unmarshal !!seq into string"},
		},
		{
			// The gcCaptureMode page's sample: the option is a switch, not a command.
			name: "the gcCaptureMode page's sample",
			file: constant("options:\n  gcCaptureMode: \"jcmd $pid GC.class_histogram > /tmp/gc_$pid.log && echo /tmp/gc_$pid.log\"\n"),
			want: []string{"line 2: cannot unmarshal !!str `jcmd $p...` into bool"},
		},
		{
			// Keys outside options: are ignored without a word, so the server named there
			// is never used, and the run stops for want of -s.
			name: "s and k outside options",
			file: func(srv *fakeserver.Server) string {
				return "version: '1'\ns: " + srv.URL() + "\nk: " + srv.APIKey() + "\noptions:\n  a: TopLevel\n"
			},
			noServerArgs: true,
			want:         []string{"Usage of ", "The yCrash server URL (-s) is required."},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := harness.TestDir(t)
			srv := harness.StartServer(t, dir, fakeserver.Options{})

			want := tc.want

			if tc.file != nil {
				writeConfig(t, dir, tc.file(srv))
			} else {
				// The agent names the directory as the system gives it, links resolved.
				resolved, err := filepath.EvalSymlinks(dir)
				require.NoError(t, err)

				want = append(want, "A relative path is looked up in "+resolved+".")
			}

			args := []string{"-c", "yc-config.yaml"}
			if !tc.noServerArgs {
				args = append(args, "-s", srv.URL(), "-k", srv.APIKey())
			}

			res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: args})

			assert.Equal(t, 1, res.ExitCode, "exit code")

			for _, w := range want {
				assert.Contains(t, res.Console, w, "the console")
			}

			assert.Empty(t, srv.Requests(), "requests to the server")
			requireNoCaptureDir(t, dir)
		})
	}
}

func TestConfigAgentLogGoesToLogFilePath(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	app := startJava(t, dir)

	logArgs := []string{"-logLevel", "debug", "-logFileMaxSize", "4000", "-logFileMaxCount", "2"}

	t.Run("an absolute path", func(t *testing.T) {
		run := subDir(t, dir, "absolute")
		logs := subDir(t, dir, "logs")
		srv := harness.StartServer(t, run, fakeserver.Options{})

		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(append([]string{
			"-logFilePath", filepath.Join(logs, "agent.log"),
		}, logArgs...), onDemandArgs(app, srv.URL(), srv.APIKey())...)})

		assert.Equal(t, 0, res.ExitCode, "exit code")
		requireJavaCapture(t, srv)

		// The file is named after the day, agent.log.<YYYYMMDD>, and its rotations add .1,
		// .2 and so on, the oldest deleted; there is no agent.log itself. The debug lines
		// went into files rotated away, so only agentlog shows them.
		files := logFiles(t, logs)
		assert.NoFileExists(t, filepath.Join(logs, "agent.log"), "a file named as -logFilePath")
		assert.NotEmpty(t, rotatedLogFiles(files), "rotated log files in %v", files)
		assert.LessOrEqual(t, len(files), 3, "log files kept: %v", files)
		assert.Contains(t, readAll(t, files), "yc-360 script is shutting down", "the run's last line in the log files")

		// The log file takes the console's place, all but the result the server sent.
		assert.NotContains(t, res.Console, "Effective configuration", "the console")
		assert.Contains(t, res.Console, srv.URL()+"/report", "the report URL on the console")
		assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "agentlog")), " DBG ", "debug lines in agentlog")
	})

	t.Run("a relative path", func(t *testing.T) {
		run := subDir(t, dir, "relative")
		srv := harness.StartServer(t, run, fakeserver.Options{})

		res := harness.Run(t, harness.Command{Bin: yc, Dir: run, Args: append(append([]string{
			"-logFilePath", "agent.log",
		}, logArgs...), onDemandArgs(app, srv.URL(), srv.APIKey())...)})

		assert.Equal(t, 0, res.ExitCode, "exit code")

		// The file is opened in the run's directory, but the agent looks for it again from
		// the capture's directory it has moved into, so it grows past its size until the
		// capture ends and the agent moves back.
		var largest int64

		for _, f := range logFiles(t, run) {
			info, err := os.Stat(f)
			require.NoError(t, err)

			if !rotatedLog.MatchString(f) {
				largest = max(largest, info.Size())
			}
		}

		assert.Greater(t, largest, int64(4000), "the size of the day's log file, agent.log.<YYYYMMDD>")
	})
}

// logFiles lists the agent's log files, agent.log.*, in dir.
func logFiles(t *testing.T, dir string) []string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(dir, "agent.log.*"))
	require.NoError(t, err)

	return files
}

// rotatedLog matches a log file rotated for its size: agent.log.<YYYYMMDD>.<n>.
var rotatedLog = regexp.MustCompile(`agent\.log\.\d{8}\.\d+$`)

func rotatedLogFiles(files []string) []string {
	var rotated []string

	for _, f := range files {
		if rotatedLog.MatchString(f) {
			rotated = append(rotated, f)
		}
	}

	return rotated
}

// readAll is the files' contents, one after another.
func readAll(t *testing.T, files []string) string {
	t.Helper()

	var b strings.Builder

	for _, f := range files {
		data, err := os.ReadFile(f)
		require.NoError(t, err)
		b.Write(data)
	}

	return b.String()
}

func TestConfigCommandLineMistakesStopTheRun(t *testing.T) {
	t.Parallel()

	// A token that matches no process: the -p the docs' examples pass a pid to is never
	// read, and if it were, nothing would be attached to.
	const noProcess = "yc-e2e-matches-no-process"

	cases := []struct {
		name string
		args func(srv *fakeserver.Server) []string
		want []string
	}{
		{
			name: "no server",
			args: func(*fakeserver.Server) []string { return []string{"-j", javaHome} },
			want: []string{"Usage of ", "The yCrash server URL (-s) is required.", "or add -onlyCapture"},
		},
		{
			name: "no key",
			args: func(srv *fakeserver.Server) []string { return []string{"-j", javaHome, "-s", srv.URL()} },
			want: []string{"Usage of ", "The yCrash API key (-k) is required.", "or add -onlyCapture"},
		},
		{
			name: "an option misspelt",
			args: func(srv *fakeserver.Server) []string {
				return []string{"-jfrCaptureDuraton", "10s", "-s", srv.URL(), "-k", srv.APIKey()}
			},
			want: []string{"-jfrCaptureDuraton is not a yc-360 script argument. Check the spelling."},
		},
		{
			// The excludeSensitiveData page's form: a switch takes =true, so true is a stray
			// word and every argument after it is ignored. The message repeats them, -k's
			// key included.
			name: "a switch with its value after a space",
			args: func(srv *fakeserver.Server) []string {
				return []string{"-excludeSensitiveData", "true", "-p", noProcess, "-s", srv.URL(), "-k", srv.APIKey()}
			},
			want: []string{`"true" is not an argument or the value of one, so the yc-360 script stopped reading arguments there and would ignore: -p ` +
				noProcess + " -s ", "-k " + fakeserver.DefaultAPIKey + ". Write -excludeSensitiveData=true instead of -excludeSensitiveData true."},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := harness.TestDir(t)
			srv := harness.StartServer(t, dir, fakeserver.Options{})

			res := harness.Run(t, harness.Command{Bin: yc, Dir: dir, Args: tc.args(srv)})

			assert.Equal(t, 1, res.ExitCode, "exit code")

			for _, want := range tc.want {
				assert.Contains(t, res.Console, want, "the console")
			}

			assert.Empty(t, srv.Requests(), "requests to the server")
			requireNoCaptureDir(t, dir)
		})
	}
}
