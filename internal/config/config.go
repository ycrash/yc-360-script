package config

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"yc-agent/internal/capture/runtime"

	"github.com/rs/zerolog"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Version    string
	TimezoneID string // Add TimezoneID field
	Options
}

type Options struct {
	Pid               string   `yaml:"p" usage:"The process ID or unique token of the target, for example: 3121, or 'buggyApp'"`
	ApiKey            string   `yaml:"k" usage:"The API Key that will be used to make API requests, for example: tier1app@12312-12233-1442134-112"`
	Server            string   `yaml:"s" usage:"The server url that will be used to upload data, for example: https://ycrash.companyname.com"`
	AppName           string   `yaml:"a" usage:"The APP Name of the target"`
	HeapDump          bool     `yaml:"hd" usage:"Capture heap dump, default is false"`
	HeapDumpPath      string   `yaml:"hdPath" usage:"The heap dump file to be uploaded while it exists"`
	ThreadDumpPath    string   `yaml:"tdPath" usage:"The thread dump file to be uploaded while it exists"`
	TDCaptureDuration Duration `yaml:"tdCaptureDuration" usage:"Total duration to capture thread dumps (e.g., 10m, 30s)"`
	GCPath            string   `yaml:"gcPath" usage:"The gc log file to be uploaded while it exists"`
	JavaHomePath      string   `yaml:"j" usage:"The java home path to be used. Default will try to use os env 'JAVA_HOME' if 'JAVA_HOME' is not empty, for example: /usr/lib/jvm/java-8-openjdk-amd64"`
	DeferDelete       bool     `yaml:"d" usage:"Delete logs folder created during analyse"`

	ShowVersion bool   `arg:"version" yaml:"-" usage:"Show the version of this program"`
	ConfigPath  string `arg:"c" yaml:"-" usage:"The config file path to load"`

	Commands []Command `yaml:"cmds" usage:"Custom commands to be executed"`

	VerifySSL  bool   `yaml:"verifySSL" usage:"Verifying the server SSL certificate"`
	CACertPath string `yaml:"caCertPath" usage:"The CA Cert Path"`

	M3                   bool          `arg:"m3" usage:"Run in m3 mode, default is false"`
	M3Frequency          Duration      `yaml:"m3Frequency" usage:"Frequency of m3 mode, default is 3 minutes, or 1 minute with a db: target in the configuration file"`
	ProcessTokens        ProcessTokens `yaml:"processTokens" usage:"Process tokens of m3 mode"`
	ExcludeProcessTokens ProcessTokens `yaml:"excludeTokens" usage:"Process exclude tokens of m3 mode"`

	AccessLog string `yaml:"accessLog" usage:"Access log file path which is written by the target application"`

	CaptureCmd string `yaml:"captureCmd" usage:"Capture command line to be executed"`

	Address string `yaml:"address" usage:"Address to serve API service"`
	Port    int    `yaml:"port" usage:"Port to serve API service"`

	GCCaptureCmd string `yaml:"gcCaptureCmd" usage:"GC log capture command line to be executed"`
	TDCaptureCmd string `yaml:"tdCaptureCmd" usage:"Thread dump capture command line to be executed"`
	HDCaptureCmd string `yaml:"hdCaptureCmd" usage:"Heap dump capture command line to be executed"`

	OnlyCapture  bool `yaml:"onlyCapture" usage:"Only capture all the artifacts and generate a zst file, default is false"`
	MinimalTouch bool `yaml:"minimalTouch" usage:"Enable minimal-touch mode: skip CPU-intensive operations"`

	JFREnabled         bool     `yaml:"jfrEnabled" usage:"Capture a JFR (Java Flight Recorder) recording alongside other artifacts, default is true"`
	JFRCaptureDuration Duration `yaml:"jfrCaptureDuration" usage:"Total duration to capture the JFR recording (e.g., 60s, 2m). Default is 60 seconds."`
	JFRSettings        string   `yaml:"jfrSettings" usage:"JFR settings for the recording: default, profile, or the path to a .jfc file. Default is the JDK's default settings. A file that can't be used is logged as an error and the JDK's default settings are used instead"`

	ExcludeSensitiveData bool `yaml:"excludeSensitiveData" usage:"Keep the target's environment variables and system properties out of the JFR recording by turning off the jdk.InitialEnvironmentVariable and jdk.InitialSystemProperty events when the recording starts. Only these two JFR events are affected. Default is false"`

	PingHost string `yaml:"pingHost" usage:"Host to ping six times, recorded in ping.out"`
	Tags     string `yaml:"tags" usage:"Comma delimited strings as tags to transmit to server"`

	GCCaptureMode   bool   `yaml:"gcCaptureMode" usage:"Run in GC Capture mode"`
	TDCaptureMode   bool   `yaml:"tdCaptureMode" usage:"Run in Thread Dump Capture mode"`
	HDCaptureMode   bool   `yaml:"hdCaptureMode" usage:"Run in Heap Dump Capture mode"`
	JCmdCaptureMode string `yaml:"jCmdCaptureMode" usage:"Run in JCmd Capture mode"`
	VMStatMode      bool   `yaml:"vmstatMode" usage:"Run in vmstat mode"`
	TopMode         bool   `yaml:"topMode" usage:"Run in top mode"`

	LogFilePath     string `yaml:"logFilePath" usage:"Path to save the log file"`
	LogFileMaxSize  int64  `yaml:"logFileMaxSize" usage:"Max size of the log files"`
	LogFileMaxCount uint   `yaml:"logFileMaxCount" usage:"Max count of the log files"`
	LogLevel        string `yaml:"logLevel" usage:"Log level: trace, debug, info, warn, error, fatal, panic, disable."`

	AppLog          string  `yaml:"appLog" usage:"The target application’s log file path"`
	AppLogs         AppLogs `yaml:"appLogs" usage:"The target application’s log file paths"`
	AppLogLineCount int     `yaml:"appLogLineCount" usage:"Number of last lines from the log file should be uploaded. Set to -1 to upload all lines, 0 to skip log transmission"`

	StoragePath string `yaml:"storagePath" usage:"The storage path to save the captured files"`

	Kubernetes bool `yaml:"kubernetes" usage:"pass true for Kubernetes field"`

	HealthChecks  HealthChecks `yaml:"healthChecks"`
	BoomiUser     string       `yaml:"boomiUser" usage:"username for Boomi account"`
	BoomiPassword string       `yaml:"boomiPassword" usage:"password for Boomi account"`
	Boomi         bool         `yaml:"boomi" usage:"pass true for Boomi field to capture boomi detail"`
	BoomiUrl      string       `yaml:"boomiUrl" usage:"url for Boomi server"`
	BoomiAcctId   string       `yaml:"boomiAcctId" usage:"account id for Boomi server"`
	Period        uint         `yaml:"period" usage:"time frame in hours to fetch Boomi execution records"`
	AtomId        string       `yaml:"atomId" usage:"boomi atom id to filter the atom"`

	// Extended Data
	EdScript     string `yaml:"edScript" usage:"Extended Data: Path to a custom script that collects extended diagnostics data"`
	EdDataFolder string `yaml:"edDataFolder" usage:"Extended Data: Directory path where artifacts generated by (-edScript) will be stored and collected."`

	CmdTimeout        Duration `yaml:"cmdTimeout" usage:"Command execution timeout duration (e.g., 1m, 30s). Default is 60 seconds."`
	HttpClientTimeout Duration `yaml:"httpClientTimeout" usage:"HTTP client timeout for API requests (e.g., 1m, 30s). Default is 60 seconds."`

	// Access log
	AccessLogs       AccessLogs       `yaml:"accessLogs" usage:"Access log file paths"`
	AccessLogFormats AccessLogFormats `yaml:"accessLogFormats" usage:"Access log formats corresponding to access log files"`

	AccessLogSources AccessLogSources `yaml:"accessLogSources" usage:"Access log sources corresponding to access log files"`

	// Dotnet runtime support
	AppRuntime     string `yaml:"appRuntime" usage:"Override target application runtime: java, dotnet, or nodejs. Default is auto-detect"`
	DotnetToolPath string `yaml:"dotnetToolPath" usage:"Optional path to the .NET tool executable. If empty, yc will look for yc-dot-net-x86.exe and yc-dot-net-x64.exe next to the yc binary"`
	GcDuration     uint   `yaml:"gcDuration" usage:"duration for .Net GC capture in seconds"`

	// Node.js runtime support
	NodejsCaptureMode        string   `yaml:"nodejsCaptureMode" usage:"Node.js capture mode: hook (default, via yc360-node-hook.js) or signal (fallback, native --report-on-signal)"`
	NodejsReportSignal       string   `yaml:"nodejsReportSignal" usage:"Node.js signal-mode: signal to trigger a diagnostic report; must match the target's --report-on-signal (default SIGUSR2). SIGUSR1 is refused."`
	NodejsHeapdumpSignal     string   `yaml:"nodejsHeapdumpSignal" usage:"Node.js signal-mode: signal to trigger a heap snapshot; must match the target's --heapsnapshot-signal. SIGUSR1 is refused."`
	NodejsRuntimeDir         string   `yaml:"nodejsRuntimeDir" usage:"Node.js hook runtime directory (registration/token/socket files). Default: <tmpdir>/yc360/node or $YC360_NODE_RUNTIME_DIR"`
	NodejsHookPath           string   `yaml:"nodejsHookPath" usage:"Path to the yc360-node-hook.js file, used only for actionable messaging when no hook is found"`
	NodejsGCCaptureDuration  Duration `yaml:"nodejsGCCaptureDuration" usage:"Node.js on-demand dumpGC window when continuous --trace-gc is not configured (e.g. 30s). Capped at 60s."`
	NodejsGCLogPath          string   `yaml:"nodejsGCLogPath" usage:"Path to the file the target Node.js process's stdout is redirected to (where --trace-gc writes). Overrides auto-discovery, which has no implementation on Windows; required there for GC log capture to work at all."`
	NodejsCPUProfileDuration Duration `yaml:"nodejsCPUProfileDuration" usage:"Node.js hook-mode V8 CPU profile window (1s-300s, default 30s)."`
	NodejsCPUProfile         bool     `yaml:"nodejsCPUProfile" usage:"Capture the Node.js main-thread V8 CPU profile. Default true. Turn off with -nodejsCPUProfile=false. Skipped when -minimalTouch is set."`
	NodejsWorkerCPUProfile   bool     `yaml:"nodejsWorkerCPUProfile" usage:"Enable per-worker_threads V8 CPU profiles (dt=nodewcpu). Default false — off in all modes including M3 incident FullCapture; set true to capture. Skipped when -minimalTouch is set."`
	NodejsWorkerProfileCount int      `yaml:"nodejsWorkerProfileCount" usage:"Node.js hook-mode: max worker_threads isolates to CPU-profile when -nodejsWorkerCPUProfile is set (1-100, default 10). Hottest workers first."`
	NodejsDiagnosticWindow   Duration `yaml:"nodejsDiagnosticWindow" usage:"Node.js hook-mode Diagnostic Report capture window (1s-300s, default 30s)."`
	NodejsMemoryProfile      bool     `yaml:"nodejsMemoryProfile" usage:"Capture the Node.js Memory Profile (dt=nodehp): which functions allocated the memory that is still alive, sampled over -nodejsDiagnosticWindow, without a heap dump. Default true. Turn off with -nodejsMemoryProfile=false. Skipped when -minimalTouch is set. When the window ends V8 runs one full garbage collection on the application's main thread; the pause grows with the live heap (about 0.1s at 80MB, about 1s at 1GB, occasionally several seconds)."`
	NodejsPromiseStacks      bool     `yaml:"nodejsPromiseStacks" usage:"Record where promises that stay pending were created. Default true. Turn off with -nodejsPromiseStacks=false. Skipped when -minimalTouch is set. The pending-promise count is always captured."`

	// Postgres and MySQL are the db: block's one target, whichever its engine: names;
	// decodeDB fills them, so they are no keys of their own.
	Postgres *Postgres `yaml:"-"`
	MySQL    *MySQL    `yaml:"-"`
}

const (
	DefaultDotnetToolName = "yc-dot-net.exe" // legacy, no-arch-specific
	DotnetToolNameX86     = "yc-dot-net-x86.exe"
	DotnetToolNameX64     = "yc-dot-net-x64.exe"
)

type Command struct {
	UrlParams UrlParams `yaml:"urlParams" usage:"[DEPRECATED] This option is no longer in use."`
	Cmd       Cmd       `yaml:"cmd" usage:"[DEPRECATED] This option is no longer in use."`
}

// Healthcheck
type HealthCheck struct {
	Endpoint    string `yaml:"endpoint"`
	HTTPBody    string `yaml:"httpBody"`
	TimeoutSecs int    `yaml:"timeoutSecs"`
}
type HealthChecks map[string]HealthCheck

// UrlParams
type UrlParams string
type UrlParamsSlice []UrlParams

func (u *UrlParamsSlice) String() string {
	return fmt.Sprintf("%v", *u)
}

func (u *UrlParamsSlice) Set(p string) error {
	*u = append(*u, UrlParams(p))
	return nil
}

// Cmd
type Cmd string
type CmdSlice []Cmd

func (c *CmdSlice) String() string {
	return fmt.Sprintf("%v", *c)
}

func (c *CmdSlice) Set(cmd string) error {
	*c = append(*c, Cmd(cmd))
	return nil
}

type CommandsFlagSetPair struct {
	UrlParamsSlice
	CmdSlice
}

// ProcessToken
type ProcessToken string
type ProcessTokens []ProcessToken

func (p *ProcessTokens) String() string {
	return fmt.Sprintf("%v", *p)
}

func (p *ProcessTokens) Set(s string) error {
	*p = append(*p, ProcessToken(s))
	return nil
}

// AppLog
type AppLog string
type AppLogs []AppLog

func (p *AppLogs) String() string {
	return fmt.Sprintf("%v", *p)
}

func (p *AppLogs) Set(s string) error {
	*p = append(*p, AppLog(s))
	return nil
}

// Duration wraps time.Duration to provide better YAML unmarshaling with user-friendly error messages
type Duration time.Duration

// UnmarshalYAML takes the node rather than a value so the error can say where the bad
// value sits: a file carries several duration keys and the decoder does not name the key.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}

	duration, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration format '%s' at line %d: %w (expected format like '1m', '30s', '1h30m')",
			s, value.Line, err)
	}

	*d = Duration(duration)
	return nil
}

// Set implements flag.Value interface for better CLI error messages
func (d *Duration) Set(s string) error {
	duration, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration format '%s': %w (expected format like '1m', '30s', '1h30m')", s, err)
	}
	*d = Duration(duration)
	return nil
}

// Duration converts back to time.Duration when needed
func (d Duration) Duration() time.Duration {
	return time.Duration(d)
}

// String returns the string representation of the duration
func (d Duration) String() string {
	return time.Duration(d).String()
}

type AccessLogPath string
type AccessLogs []AccessLogPath

type AccessLogFormat string
type AccessLogFormats []AccessLogFormat

type AccessLogSource string
type AccessLogSources []AccessLogSource

// flag.Value for AccessLogs
func (a *AccessLogs) String() string {
	return fmt.Sprintf("%v", *a)
}

func (a *AccessLogs) Set(s string) error {
	*a = append(*a, AccessLogPath(s))
	return nil
}

// flag.Value for AccessLogFormats
func (f *AccessLogFormats) String() string {
	return fmt.Sprintf("%v", *f)
}

func (f *AccessLogFormats) Set(s string) error {
	*f = append(*f, AccessLogFormat(s))
	return nil
}

// flag.Value for AccessLogSources
func (s *AccessLogSources) String() string {
	return fmt.Sprintf("%v", *s)
}

func (s *AccessLogSources) Set(v string) error {
	*s = append(*s, AccessLogSource(v))
	return nil
}

func defaultConfig() Config {
	return Config{
		Options: Options{
			VerifySSL:          true,
			M3Frequency:        Duration(3 * time.Minute),
			Address:            "localhost",
			Port:               -1,
			LogFileMaxCount:    7,
			LogFileMaxSize:     512 * 1024 * 1024,
			LogLevel:           zerolog.InfoLevel.String(),
			PingHost:           "google.com",
			DeferDelete:        true,
			AppLogLineCount:    100000,
			TDCaptureDuration:  Duration(0 * time.Second), // Setting here 0 seconds as default since handling it in jstack.go
			JFREnabled:         true,
			JFRCaptureDuration: Duration(60 * time.Second),
			CmdTimeout:         Duration(60 * time.Second),
			HttpClientTimeout:  Duration(60 * time.Second),
			AppRuntime:         "",
			DotnetToolPath:     "", // Empty string, will auto-discover during validation

			NodejsCaptureMode:        "hook",
			NodejsReportSignal:       "SIGUSR2",
			NodejsHeapdumpSignal:     "SIGUSR2",
			NodejsRuntimeDir:         "", // Empty falls through to $YC360_NODE_RUNTIME_DIR, then <tmpdir>/yc360/node
			NodejsHookPath:           "",
			NodejsGCCaptureDuration:  Duration(30 * time.Second),
			NodejsGCLogPath:          "", // Empty falls through to platform auto-discovery (resolveNodeStdoutFile)
			NodejsCPUProfileDuration: Duration(30 * time.Second),
			NodejsCPUProfile:         true,
			NodejsWorkerCPUProfile:   false,
			NodejsWorkerProfileCount: 10,
			NodejsDiagnosticWindow:   Duration(30 * time.Second),
			NodejsMemoryProfile:      true,
			NodejsPromiseStacks:      true,
		},
	}
}

var GlobalConfig = defaultConfig()

// NodeCPUProfileEnabled reports whether the main-thread CPU profile should be
// captured. The flag defaults to true. -minimalTouch turns it off.
func NodeCPUProfileEnabled() bool {
	return GlobalConfig.NodejsCPUProfile && !GlobalConfig.MinimalTouch
}

// NodeMemoryProfileEnabled reports whether the Memory Profile should be
// captured. The flag defaults to true. -minimalTouch turns it off.
func NodeMemoryProfileEnabled() bool {
	return GlobalConfig.NodejsMemoryProfile && !GlobalConfig.MinimalTouch
}

// NodePromiseStacksEnabled reports whether pending-promise creation sites
// should be recorded. The count itself is always captured. -minimalTouch
// turns the stacks off.
func NodePromiseStacksEnabled() bool {
	return GlobalConfig.NodejsPromiseStacks && !GlobalConfig.MinimalTouch
}

// NodeWorkerCPUProfileEnabled reports whether per-worker CPU profiles should
// be captured. The flag defaults to false. -minimalTouch turns them off.
func NodeWorkerCPUProfileEnabled() bool {
	return GlobalConfig.NodejsWorkerCPUProfile && !GlobalConfig.MinimalTouch
}

// configFriendlyError maps a YAML error substring to a user-friendly hint.
type configFriendlyError struct {
	substring string
	hint      string
}

var knownConfigErrors = []configFriendlyError{
	{
		substring: "cannot unmarshal !!map into string",
		hint:      "string value is required, but a map was found. A value like {STRING} is interpreted as a YAML map, not a string. Use quotes (e.g. '{STRING}')",
	},
}

var yamlLineRe = regexp.MustCompile(`line (\d+):`)

func wrapConfigDecodeError(configPath string, err error) error {
	msg := err.Error()
	for _, known := range knownConfigErrors {
		if strings.Contains(msg, known.substring) {
			lineInfo := ""
			if m := yamlLineRe.FindStringSubmatch(msg); m != nil {
				lineInfo = fmt.Sprintf("line %s:", m[1])
			}
			return fmt.Errorf("decode config file path %s failed: %s %s\nOriginal error: %w", configPath, lineInfo, known.hint, err)
		}
	}
	return fmt.Errorf("decode config file path %s failed: %w", configPath, err)
}

func ParseFlags(args []string) error {
	if len(args) < 2 {
		return nil
	}
	flagSet, result := registerFlags(args[0])
	if err := parseArgs(flagSet, args[1:]); err != nil {
		return err
	}

	defer func() {
		if len(GlobalConfig.Server) > 2 && strings.HasSuffix(GlobalConfig.Server, "/") {
			GlobalConfig.Server = GlobalConfig.Server[:len(GlobalConfig.Server)-1]
		}
	}()

	err := copyFlagsValue(&GlobalConfig.Options, result)
	if err != nil {
		return err
	}

	if GlobalConfig.ConfigPath == "" {
		return nil
	}

	file, err := os.Open(GlobalConfig.ConfigPath)
	if err != nil {
		return configFileError(GlobalConfig.ConfigPath, err)
	}
	// Closed once read: M3 and API mode run for days, and on Windows an open
	// handle stops the file from being deleted or replaced meanwhile.
	defer file.Close()
	var doc yaml.Node
	if err = yaml.NewDecoder(file).Decode(&doc); err != nil {
		return wrapConfigDecodeError(GlobalConfig.ConfigPath, err)
	}

	// Set before the file is decoded, so that an m3Frequency the file sets replaces it.
	if hasDBBlock(&doc) && !flagPassed(flagSet, "m3Frequency") {
		GlobalConfig.M3Frequency = Duration(DefaultDatabaseM3Frequency)
	}

	if err = decodeConfigFile(GlobalConfig.ConfigPath, &doc, &GlobalConfig); err != nil {
		return err
	}

	return copyFlagsValue(&GlobalConfig.Options, result)
}

// flagPassed reports whether the command line set the flag name.
func flagPassed(flagSet *flag.FlagSet, name string) bool {
	passed := false
	flagSet.Visit(func(f *flag.Flag) { passed = passed || f.Name == name })

	return passed
}

func copyFlagsValue(dst interface{}, src map[int]interface{}) (err error) {
	value := reflect.ValueOf(dst).Elem()
	typ := value.Type()
	numField := value.NumField()
	for i := 0; i < numField; i++ {
		s, ok := src[i]
		if !ok {
			continue
		}
		if x, ok := s.(*CommandsFlagSetPair); ok {
			if len(x.UrlParamsSlice) != len(x.CmdSlice) {
				return &ArgError{Msg: fmt.Sprintf("-urlParams and -cmd must be passed in pairs, but %d -urlParams and %d -cmd were passed. Both options are deprecated and no longer used, so remove them.",
					len(x.UrlParamsSlice), len(x.CmdSlice))}
			}
			cmds := make([]Command, len(x.UrlParamsSlice))
			for i, params := range x.UrlParamsSlice {
				cmds[i] = Command{
					UrlParams: params,
					Cmd:       x.CmdSlice[i],
				}
			}
			fieldValue := value.Field(i)
			fieldValue.Set(reflect.ValueOf(cmds))
			continue
		}
		var x reflect.Value
		fieldValue := value.Field(i)
		name := typ.Field(i).Name
		fieldType := typ.Field(i)

		if name == "VerifySSL" {
			bs := *(s).(*string)
			b, err := strconv.ParseBool(strings.ToLower(bs))
			if err != nil {
				return &ArgError{Msg: fmt.Sprintf("The -verifySSL value %q is not valid: it must be true or false, for example -verifySSL false.", bs)}
			}
			x = reflect.ValueOf(b)
		} else if fieldType.Type == reflect.TypeOf(Duration(0)) {
			durationPtr := s.(*Duration)
			x = reflect.ValueOf(*durationPtr)
		} else {
			x = reflect.ValueOf(s).Elem()
		}
		if reflect.DeepEqual(x.Interface(), fieldValue.Interface()) {
			delete(src, i)
			continue
		}
		fieldValue.Set(x)
	}
	return
}

func registerFlags(flagSetName string) (*flag.FlagSet, map[int]interface{}) {
	// ContinueOnError: ParseFlags turns parse errors into clear messages
	// (see parseArgs) instead of the flag package printing and exiting.
	flagSet := flag.NewFlagSet(flagSetName, flag.ContinueOnError)

	result := make(map[int]interface{})
	value := reflect.ValueOf(&GlobalConfig.Options).Elem()
	typ := value.Type()
	for i := 0; i < typ.NumField(); i++ {
		field := value.Field(i)
		fieldType := typ.Field(i)
		name, ok := fieldType.Tag.Lookup("yaml")
		if !ok || name == "-" {
			name, ok = fieldType.Tag.Lookup("arg")
			if !ok {
				continue
			}
		}
		usage := fieldType.Tag.Get("usage")
		if fieldType.Name == "VerifySSL" {
			result[i] = flagSet.String(name, strconv.FormatBool(field.Bool()), usage)
			continue
		}
		switch field.Interface().(type) {
		case ProcessTokens:
			var tokens ProcessTokens
			flagSet.Var(&tokens, name, usage)
			result[i] = &tokens
			continue
		case AppLogs:
			var appLogs AppLogs
			flagSet.Var(&appLogs, name, usage)
			result[i] = &appLogs
			continue
		case AccessLogs:
			var accessLogs AccessLogs
			flagSet.Var(&accessLogs, name, usage)
			result[i] = &accessLogs
			continue
		case AccessLogFormats:
			var formats AccessLogFormats
			flagSet.Var(&formats, name, usage)
			result[i] = &formats
			continue
		case AccessLogSources:
			var sources AccessLogSources
			flagSet.Var(&sources, name, usage)
			result[i] = &sources
			continue
		case Duration:
			durationPtr := field.Addr().Interface().(*Duration)
			flagSet.Var(durationPtr, name, usage)
			result[i] = durationPtr
			continue
		case HealthChecks:
			// Ignore this due to nested structure, we don't support this via CLI for now.
			continue
		}
		switch fieldType.Type.Kind() {
		case reflect.Uint:
			result[i] = flagSet.Uint(name, uint(field.Uint()), usage)
		case reflect.Int:
			result[i] = flagSet.Int(name, int(field.Int()), usage)
		case reflect.Int64:
			result[i] = flagSet.Int64(name, field.Int(), usage)
		case reflect.String:
			result[i] = flagSet.String(name, field.String(), usage)
		case reflect.Bool:
			result[i] = flagSet.Bool(name, field.Bool(), usage)
		case reflect.Slice:
			if fieldType.Type.AssignableTo(reflect.TypeOf([]Command{})) {
				tp := reflect.TypeOf(Command{})
				pair := &CommandsFlagSetPair{}
				ft := tp.Field(0)
				name, ok := ft.Tag.Lookup("yaml")
				if !ok {
					panic(fmt.Sprintf("failed to lookup tag 'yaml' for %s in %s", tp.Field(0).Type, tp))
				}
				usage := ft.Tag.Get("usage")
				flagSet.Var(&pair.UrlParamsSlice, name, usage)
				ft = tp.Field(1)
				name, ok = ft.Tag.Lookup("yaml")
				if !ok {
					panic(fmt.Sprintf("failed to lookup tag 'yaml' for %s in %s", tp.Field(1).Type, tp))
				}
				usage = ft.Tag.Get("usage")
				flagSet.Var(&pair.CmdSlice, name, usage)

				result[i] = pair
			}
		default:
			panic(fmt.Sprintf("not supported type %s of field %s", fieldType.Type.Kind().String(), fieldType.Name))
		}
	}

	// Flags are registered with current values as defaults (that is how YAML
	// values survive the second CLI pass), so the help text - printed by
	// ShowUsage or by the flag package itself on a bad flag - would show
	// secrets such as the -k API key. Redact them just before printing.
	flagSet.Usage = func() {
		RedactUsageDefaults(flagSet)
		// m3Frequency's text names both its defaults. The flag package adds no
		// "(default ...)" of its own after a flag whose default is the zero value.
		flagSet.Lookup("m3Frequency").DefValue = Duration(0).String()
		fmt.Fprintf(flagSet.Output(), "Usage of %s:\n", flagSet.Name())
		flagSet.PrintDefaults()
	}
	return flagSet, result
}

func ShowUsage() {
	flagSet, _ := registerFlags(os.Args[0])
	flagSet.Usage()
}

// sensitiveFlags lists flag names (yaml/arg tag) whose values must be redacted
var sensitiveFlags = map[string]bool{
	"k":             true,
	"boomiPassword": true,
}

// EffectiveFlags returns a single-line, comma-delimited listing of every flag
// and its effective value (CLI + YAML + defaults merged), each formatted as
// "<name>: <value> (default|set)".
func EffectiveFlags() string {
	defCfg := defaultConfig().Options
	if GlobalConfig.DBTargetConfigured() {
		defCfg.M3Frequency = Duration(DefaultDatabaseM3Frequency)
	}
	curElem := reflect.ValueOf(&GlobalConfig.Options).Elem()
	defElem := reflect.ValueOf(&defCfg).Elem()
	typ := curElem.Type()
	var entries []string
	for i := 0; i < typ.NumField(); i++ {
		fieldType := typ.Field(i)
		name, ok := fieldType.Tag.Lookup("yaml")
		if !ok || name == "-" {
			if name, ok = fieldType.Tag.Lookup("arg"); !ok {
				continue
			}
		}

		// Skip nested structures not expressible as a single flag value.
		switch curElem.Field(i).Interface().(type) {
		case HealthChecks, []Command:
			continue
		}

		origin := "set"
		if reflect.DeepEqual(curElem.Field(i).Interface(), defElem.Field(i).Interface()) {
			origin = "default"
		}
		entries = append(entries, fmt.Sprintf("%s: %s (%s)", name, formatFlagValue(name, curElem.Field(i)), origin))
	}

	if target := GlobalConfig.dbTargetString(); target != "" {
		entries = append(entries, fmt.Sprintf("%s: %s (set)", dbKey, target))
	}

	return strings.Join(entries, ", ")
}

// EffectiveConfigMessage is the log message listing every flag's effective value.
func EffectiveConfigMessage() string {
	return "Effective configuration ((default)=matches built-in default, (set)=differs from default):\n" + EffectiveFlags()
}

func formatFlagValue(name string, field reflect.Value) string {
	if sensitiveFlags[name] {
		if field.Kind() == reflect.String && field.String() == "" {
			return ""
		}
		return "<redacted>"
	}
	return fmt.Sprintf("%v", field.Interface())
}

func NormalizeAppRuntime(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func IsValidAppRuntime(value string) bool {
	switch NormalizeAppRuntime(value) {
	case "", "java", "dotnet", "nodejs":
		return true
	default:
		return false
	}
}

func GetConfiguredAppRuntime() string {
	return NormalizeAppRuntime(GlobalConfig.AppRuntime)
}

func DotnetToolNameForArch(arch string) string {
	switch arch {
	case "x86":
		return DotnetToolNameX86
	default:
		return DotnetToolNameX64
	}
}

// ResolveDotnetToolOverride resolves the user-supplied executable exactly as an executable path/name
// (absolute path, relative path, or PATH lookup).
func ResolveDotnetToolOverride() (string, error) {
	configured := strings.TrimSpace(GlobalConfig.DotnetToolPath)
	if configured == "" {
		return "", fmt.Errorf("-dotnetToolPath is not set")
	}
	resolved, err := exec.LookPath(configured)
	if err != nil {
		return "", fmt.Errorf(".NET tool specified by -dotnetToolPath %q not found: %w", configured, err)
	}
	return resolved, nil
}

// ValidateDotnetToolOverride verifies the user-supplied dotnet tool is resolvable.
func ValidateDotnetToolOverride() error {
	_, err := ResolveDotnetToolOverride()
	return err
}

// ValidateDotnetToolInstall validates the installation of dotnet tools, both archs.
// Pass if both arch-specific tools are present.
// Fail if none found, Warn if one arch-specific tool is missing.
func ValidateDotnetToolInstall() (warnings []string, err error) {
	_, x86Found := FindDotnetToolNearYcOrPath(DotnetToolNameX86)
	_, x64Found := FindDotnetToolNearYcOrPath(DotnetToolNameX64)

	switch {
	case !x86Found && !x64Found:
		return nil, fmt.Errorf(
			"no .NET tool binaries found (%s, %s) next to the yc executable or on PATH",
			DotnetToolNameX86, DotnetToolNameX64,
		)
	case !x86Found:
		return []string{
			fmt.Sprintf("%s not found - captures of x86 .NET targets will fail", DotnetToolNameX86),
		}, nil
	case !x64Found:
		return []string{
			fmt.Sprintf("%s not found - captures of x64 .NET targets will fail", DotnetToolNameX64),
		}, nil
	}
	return nil, nil
}

// FindDotnetToolNearYcOrPath looks for a dotnet tool binary next to the yc executable
// first, then on PATH.
func FindDotnetToolNearYcOrPath(toolName string) (string, bool) {
	if exePath, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exePath), toolName)
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate, true
		}
	}
	if resolved, err := exec.LookPath(toolName); err == nil {
		return resolved, true
	}
	return "", false
}

// GetAppRuntime returns the detected runtime type for the given process.
// Returns the configured override when present.
// Otherwise returns "dotnet" if a .NET runtime is detected (Windows module
// inspection), "nodejs" if the executable looks like Node.js, and "java" as
// the default fallback.
func GetAppRuntime(pid int) string {
	if appRuntime := GetConfiguredAppRuntime(); appRuntime != "" {
		return appRuntime
	}

	// .NET detection (Windows-only module inspection; nil elsewhere).
	if runtimeInfo, err := runtime.DetectRuntime(pid); err == nil && runtimeInfo != nil {
		if runtimeInfo.Runtime == runtime.RuntimeDotNet {
			return "dotnet"
		}
		if runtimeInfo.Runtime == runtime.RuntimeJava {
			return "java"
		}
	}

	if runtime.IsNodeProcess(pid) {
		return "nodejs"
	}

	return "java"
}
