package config

import "testing"

func TestIsValidAppRuntimeNodejs(t *testing.T) {
	for _, v := range []string{"nodejs", "NodeJS", " nodejs ", "java", "dotnet", ""} {
		if !IsValidAppRuntime(v) {
			t.Errorf("IsValidAppRuntime(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"node", "python", "go", "dotnet-core"} {
		if IsValidAppRuntime(v) {
			t.Errorf("IsValidAppRuntime(%q) = true, want false", v)
		}
	}
}

func TestNodejsDefaults(t *testing.T) {
	c := defaultConfig()
	if c.NodejsCaptureMode != "hook" {
		t.Errorf("default NodejsCaptureMode = %q, want hook", c.NodejsCaptureMode)
	}
	if c.NodejsReportSignal != "SIGUSR2" {
		t.Errorf("default NodejsReportSignal = %q, want SIGUSR2", c.NodejsReportSignal)
	}
	if c.NodejsGCCaptureDuration.Duration().Seconds() != 30 {
		t.Errorf("default NodejsGCCaptureDuration = %v, want 30s", c.NodejsGCCaptureDuration)
	}
	if c.NodejsCPUProfileDuration.Duration().Seconds() != 30 {
		t.Errorf("default NodejsCPUProfileDuration = %v, want 30s", c.NodejsCPUProfileDuration)
	}
	if !c.NodejsCPUProfile {
		t.Errorf("default NodejsCPUProfile = false, want true")
	}
	if c.NodejsWorkerCPUProfile {
		t.Errorf("default NodejsWorkerCPUProfile = true, want false")
	}
	if !c.NodejsPromiseStacks {
		t.Errorf("default NodejsPromiseStacks = false, want true")
	}
	if c.NodejsWorkerProfileCount != 10 {
		t.Errorf("default NodejsWorkerProfileCount = %d, want 10", c.NodejsWorkerProfileCount)
	}
	if c.NodejsDiagnosticWindow.Duration().Seconds() != 30 {
		t.Errorf("default NodejsDiagnosticWindow = %v, want 30s", c.NodejsDiagnosticWindow)
	}
	// Memory Profile ends with a full GC. It is on by default and turned off
	// with -nodejsMemoryProfile=false or -minimalTouch.
	if !c.NodejsMemoryProfile {
		t.Errorf("default NodejsMemoryProfile = false, want true")
	}
}

// Steps:
//  1. Parse a command line that does not mention the profile flags.
//  2. Parse a command line that turns each one off with =false.
//  3. Parse -minimalTouch with the flags left at their defaults.
//
// Expected output:
//   - The three captures stay on when the flags are omitted.
//   - =false turns each stored flag off.
//   - -minimalTouch leaves the stored flags on and the enabled helpers return false.
func TestNodejsMemoryProfileFlag(t *testing.T) {
	saved := GlobalConfig
	t.Cleanup(func() { GlobalConfig = saved })

	GlobalConfig = defaultConfig()
	if err := ParseFlags([]string{"yc", "-nodejsCaptureMode=hook"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	if !GlobalConfig.NodejsMemoryProfile || !NodeMemoryProfileEnabled() {
		t.Errorf("Memory Profile should stay on when the flag is omitted")
	}
	if !GlobalConfig.NodejsCPUProfile || !NodeCPUProfileEnabled() {
		t.Errorf("CPU Profile should stay on when the flag is omitted")
	}
	if !GlobalConfig.NodejsPromiseStacks || !NodePromiseStacksEnabled() {
		t.Errorf("promise stacks should stay on when the flag is omitted")
	}

	GlobalConfig = defaultConfig()
	if err := ParseFlags([]string{"yc", "-nodejsMemoryProfile=false", "-nodejsCPUProfile=false", "-nodejsPromiseStacks=false"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	if GlobalConfig.NodejsMemoryProfile || NodeMemoryProfileEnabled() {
		t.Errorf("Memory Profile still enabled after -nodejsMemoryProfile=false")
	}
	if GlobalConfig.NodejsCPUProfile || NodeCPUProfileEnabled() {
		t.Errorf("CPU Profile still enabled after -nodejsCPUProfile=false")
	}
	if GlobalConfig.NodejsPromiseStacks || NodePromiseStacksEnabled() {
		t.Errorf("promise stacks still enabled after -nodejsPromiseStacks=false")
	}

	GlobalConfig = defaultConfig()
	if err := ParseFlags([]string{"yc", "-minimalTouch", "-nodejsWorkerCPUProfile"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	if !GlobalConfig.NodejsCPUProfile || !GlobalConfig.NodejsMemoryProfile || !GlobalConfig.NodejsPromiseStacks {
		t.Errorf("minimalTouch should not clear the stored flags")
	}
	if !GlobalConfig.NodejsWorkerCPUProfile {
		t.Errorf("worker CPU flag should be true when passed")
	}
	if NodeCPUProfileEnabled() || NodeMemoryProfileEnabled() || NodePromiseStacksEnabled() || NodeWorkerCPUProfileEnabled() {
		t.Errorf("minimalTouch should turn off CPU profile, Memory Profile, promise stacks, and worker CPU profiles")
	}
}

func TestNodejsFlagParsing(t *testing.T) {
	saved := GlobalConfig
	t.Cleanup(func() { GlobalConfig = saved })
	GlobalConfig = defaultConfig()

	if err := ParseFlags([]string{"yc", "-nodejsCaptureMode=signal", "-nodejsCPUProfileDuration=45s", "-nodejsWorkerCPUProfile", "-nodejsWorkerProfileCount=25", "-nodejsReportSignal=SIGQUIT"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	if GlobalConfig.NodejsCaptureMode != "signal" {
		t.Errorf("NodejsCaptureMode = %q, want signal", GlobalConfig.NodejsCaptureMode)
	}
	if GlobalConfig.NodejsCPUProfileDuration.Duration().Seconds() != 45 {
		t.Errorf("NodejsCPUProfileDuration = %v, want 45s", GlobalConfig.NodejsCPUProfileDuration)
	}
	if !GlobalConfig.NodejsWorkerCPUProfile {
		t.Errorf("NodejsWorkerCPUProfile = false, want true")
	}
	if GlobalConfig.NodejsWorkerProfileCount != 25 {
		t.Errorf("NodejsWorkerProfileCount = %d, want 25", GlobalConfig.NodejsWorkerProfileCount)
	}
	if GlobalConfig.NodejsReportSignal != "SIGQUIT" {
		t.Errorf("NodejsReportSignal = %q, want SIGQUIT", GlobalConfig.NodejsReportSignal)
	}
}

func TestGetConfiguredAppRuntimeNodejs(t *testing.T) {
	saved := GlobalConfig
	t.Cleanup(func() { GlobalConfig = saved })
	GlobalConfig.AppRuntime = "NodeJS"
	if got := GetConfiguredAppRuntime(); got != "nodejs" {
		t.Errorf("GetConfiguredAppRuntime() = %q, want nodejs", got)
	}
	// With an explicit override, GetAppRuntime returns it without process inspection.
	if got := GetAppRuntime(0); got != "nodejs" {
		t.Errorf("GetAppRuntime with override = %q, want nodejs", got)
	}
}
