package capture

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/fakeserver"

	"github.com/stretchr/testify/assert"
)

// edReceiver starts the fake server for one test's uploads; the test fails if an
// upload breaks the server's checks.
func edReceiver(t *testing.T) *fakeserver.Server {
	t.Helper()

	srv := fakeserver.Start(t, fakeserver.Options{})
	useFakeServer(t, srv)
	t.Cleanup(func() { assert.Empty(t, srv.Violations()) })

	return srv
}

// createTestScript creates a cross-platform test script
// scriptRunTimeout is generous: a one-line script once took over 3s to start under load.
const scriptRunTimeout = 30 * time.Second

func createTestScript(t *testing.T, outputFile string) string {
	scriptDir, err := os.MkdirTemp("", "extended-script-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(scriptDir) })

	var scriptContent string
	var scriptFile string

	if runtime.GOOS == "windows" {
		scriptContent = fmt.Sprintf("@echo off\r\necho test-data > \"%s\"\r\n", outputFile)
		scriptFile = filepath.Join(scriptDir, "test-script.bat")
	} else {
		scriptContent = fmt.Sprintf("#!/bin/sh\necho test-data > \"%s\"\n", outputFile)
		scriptFile = filepath.Join(scriptDir, "test-script.sh")
	}

	err = os.WriteFile(scriptFile, []byte(scriptContent), 0777)
	if err != nil {
		t.Fatalf("Failed to write script: %v", err)
	}

	absScriptFile, err := filepath.Abs(scriptFile)
	if err != nil {
		t.Fatalf("Failed to get absolute path of script: %v", err)
	}

	return absScriptFile
}

// createLongRunningScript creates a script that runs for a specified duration
func createLongRunningScript(t *testing.T, duration time.Duration) (string, string) {
	scriptDir, err := os.MkdirTemp("", "extended-script-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(scriptDir) })

	var scriptContent string
	var scriptFile string

	if runtime.GOOS == "windows" {
		scriptContent = fmt.Sprintf("@echo off\r\ntimeout /t %d /nobreak\r\n", int(duration.Seconds()))
		scriptFile = filepath.Join(scriptDir, "test-script.bat")
	} else {
		scriptContent = fmt.Sprintf("#!/bin/sh\nsleep %d\n", int(duration.Seconds()))
		scriptFile = filepath.Join(scriptDir, "test-script.sh")
	}

	err = os.WriteFile(scriptFile, []byte(scriptContent), 0777)
	if err != nil {
		t.Fatalf("Failed to write script: %v", err)
	}

	absScriptFile, err := filepath.Abs(scriptFile)
	if err != nil {
		t.Fatalf("Failed to get absolute path of script: %v", err)
	}

	return absScriptFile, scriptDir
}

// pass a valid ed script and ed data folder
// then upload file and returns result OK
func TestExtendedData_Run_Success(t *testing.T) {
	t.Chdir(t.TempDir())

	// Step 1: Create a temporary test directory
	testDir, err := os.MkdirTemp("", "extended-batch-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(testDir)

	// Step 2: Define paths
	outputFile := filepath.Join(testDir, "output.log")

	// Step 3: Create test script
	absScriptFile := createTestScript(t, outputFile)

	// Step 4: Create the ExtendedData struct
	ed := &ExtendedData{
		Script:     absScriptFile,
		DataFolder: testDir,
		Timeout:    scriptRunTimeout,
	}

	srv := edReceiver(t)
	ed.SetEndpoint(srv.URLFor(fakeserver.Receiver))

	// Step 5: Run the script
	outDir := t.TempDir()
	result, err := ed.Run(CaptureContext{Dir: outDir})
	if err != nil {
		logPath := filepath.Join(testDir, "script_execution.log")
		if logContent, readErr := os.ReadFile(logPath); readErr == nil {
			t.Logf("📄 script_execution.log:\n%s", string(logContent))
		}
		t.Fatalf("Run failed: %v", err)
	}
	if !result.Ok {
		t.Fatalf("Run not OK: %s", result.Msg)
	}
	if len(result.Artifacts) == 0 {
		t.Errorf("expected one artifact per uploaded ed- file, got none")
	}
	for _, a := range result.Artifacts {
		if a.DataType != "ed" || !strings.HasPrefix(a.Params["fileName"], "ed-") || filepath.Dir(a.Path) != outDir {
			t.Errorf("unexpected extended-data artifact, want ed- files in %s: %+v", outDir, a)
		}
	}

	// Step 6: Check if output file was created
	if _, err := os.Stat(outputFile); err != nil {
		t.Errorf("Expected output file not created: %v", err)
	}

	// Step 7: Check the server received it under dt=ed
	var uploaded []byte
	for _, r := range srv.Requests() {
		if r.DT == "ed" && r.Query.Get("fileName") == "ed-output.log" {
			uploaded, err = r.Body()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if !strings.HasPrefix(string(uploaded), "test-data") {
		t.Errorf("ed-output.log uploaded as %q, want the script's output", uploaded)
	}
}

// sets a timeout and the test case checks whether the
// timeout is happening
func TestExtendedData_Run_ScriptTimeout(t *testing.T) {
	// Step 1: Create a temporary test directory
	testDir, err := os.MkdirTemp("", "extended-batch-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(testDir)

	// Step 2: Create a long-running script (5 seconds)
	absScriptFile, _ := createLongRunningScript(t, 5*time.Second)

	// Step 3: Create the ExtendedData struct with very short timeout
	ed := &ExtendedData{
		Script:     absScriptFile,
		DataFolder: testDir,
		Timeout:    100 * time.Millisecond, // Very short timeout
	}

	// Step 4: Run the script and expect timeout
	_, err = ed.Run(CaptureContext{})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expected timeout error, got: %v", err)
	}
}

// the following test checks whether already existing file is not
// deleted after the extended data is run
func TestExtendedData_Run_FolderDeleting(t *testing.T) {
	t.Chdir(t.TempDir())

	// Step 1: Create a temporary test directory
	testDir, err := os.MkdirTemp("", "extended-batch-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(testDir)

	// Step 1.1: Create hello.txt inside testDir
	helloFilePath := filepath.Join(testDir, "hello.txt")
	err = os.WriteFile(helloFilePath, []byte("Hello, world!"), 0666)
	if err != nil {
		t.Fatalf("Failed to create hello.txt: %v", err)
	}

	// Step 2: Define paths
	outputFile := filepath.Join(testDir, "output.log")

	// Step 3: Create test script
	absScriptFile := createTestScript(t, outputFile)

	// Step 4: Create the ExtendedData struct
	ed := &ExtendedData{
		Script:     absScriptFile,
		DataFolder: testDir,
		Timeout:    scriptRunTimeout,
	}

	srv := edReceiver(t)
	ed.SetEndpoint(srv.URLFor(fakeserver.Receiver))

	// Step 5: Run the script
	ed.Run(CaptureContext{})

	// Step 6: Assert hello.txt still exists
	if _, err := os.Stat(helloFilePath); os.IsNotExist(err) {
		t.Errorf("hello.txt was expected to exist, but it does not")
	}
}

// given the script folder same as extended data folder
func TestExtendedData_Run_ScriptFolderSameAsDataFolder(t *testing.T) {
	t.Chdir(t.TempDir())

	// Step 1: Create a temporary test directory
	testDir, err := os.MkdirTemp("", "extended-batch-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(testDir)

	// Step 2: Define paths
	outputFile := filepath.Join(testDir, "output.log")

	// Step 3: Create test script
	absScriptFile := createTestScript(t, outputFile)

	// Step 4: Create the ExtendedData struct
	ed := &ExtendedData{
		Script:     absScriptFile,
		DataFolder: testDir,
		Timeout:    scriptRunTimeout,
	}

	srv := edReceiver(t)
	ed.SetEndpoint(srv.URLFor(fakeserver.Receiver))

	// Step 5: Run the script
	result, _ := ed.Run(CaptureContext{})
	if !result.Ok {
		t.Fatalf("Run not OK: %s", result.Msg)
	}
}

// pass empty data folder and valid ed script
func TestExtendedData_Run_EmptyDataFolder(t *testing.T) {
	testDir := "" // given empty folder

	// Step 1: Create test script
	tempOutputFile := filepath.Join(os.TempDir(), "output.log")
	absScriptFile := createTestScript(t, tempOutputFile)

	// Step 2: Create the ExtendedData struct
	ed := &ExtendedData{
		Script:     absScriptFile,
		DataFolder: testDir,
		Timeout:    scriptRunTimeout,
	}

	// Step 3: Run the script
	result, err := ed.Run(CaptureContext{})
	fmt.Printf("result msg->%s", result.Msg)

	if result.Ok {
		t.Fatalf("Run should not be OK: %s", result.Msg)
	}
	if !strings.Contains(result.Msg, "ExtendedData: failed to create data folder") {
		t.Errorf("expected data folder creation error, got: %v", err)
	}
}

// given empty script and valid data folder
func TestExtendedData_Run_EmptyScript(t *testing.T) {
	// Step 1: Create a temporary test directory
	testDir, err := os.MkdirTemp("", "extended-batch-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(testDir)

	// Step 2: Create the ExtendedData struct with empty script
	ed := &ExtendedData{
		Script:     "",
		DataFolder: testDir,
		Timeout:    scriptRunTimeout,
	}

	// Step 3: Run the script
	result, err := ed.Run(CaptureContext{})
	if result.Ok {
		t.Fatalf("Run should not be OK: %s", result.Msg)
	}
	if !strings.Contains(result.Msg, "ExtendedData: error while executing custom script:") {
		t.Errorf("expected custom script error, got: %v", err)
	}
}

// given data folder as relative path
// should generate the output file
func TestExtendedData_Run_RelativePath(t *testing.T) {
	t.Chdir(t.TempDir())

	// Step 1: Create a temporary test directory
	testDir, err := os.MkdirTemp("", "extended-batch-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(testDir)

	// Step 2: Define paths
	outputFile := filepath.Join(testDir, "output.log")

	// Step 3: Create test script
	absScriptFile := createTestScript(t, outputFile)

	// Step 4: Create the ExtendedData struct
	ed := &ExtendedData{
		Script:     absScriptFile,
		DataFolder: testDir,
		Timeout:    scriptRunTimeout,
	}

	srv := edReceiver(t)
	ed.SetEndpoint(srv.URLFor(fakeserver.Receiver))

	// Step 5: Run the script
	result, err := ed.Run(CaptureContext{})
	if err != nil {
		logPath := filepath.Join(testDir, "script_execution.log")
		if logContent, readErr := os.ReadFile(logPath); readErr == nil {
			t.Logf("📄 script_execution.log:\n%s", string(logContent))
		}
		t.Fatalf("Run failed: %v", err)
	}
	if !result.Ok {
		t.Fatalf("Run not OK: %s", result.Msg)
	}

	// Step 6: Check if output file was created
	if _, err := os.Stat(outputFile); err != nil {
		t.Errorf("Expected output file not created: %v", err)
	}
}

func TestExtendedData_Run_RelativeDataFolderIsInTheCaptureDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script is a shell script")
	}

	cwd := t.TempDir()
	t.Chdir(cwd)

	script := filepath.Join(t.TempDir(), "ed.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nmkdir -p out\necho data > out/data.txt\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	ed := &ExtendedData{Script: script, DataFolder: "out", Timeout: scriptRunTimeout}

	srv := edReceiver(t)
	ed.SetEndpoint(srv.URLFor(fakeserver.Receiver))

	dir := t.TempDir()
	result, err := ed.Run(CaptureContext{Dir: dir})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	assert.True(t, result.Ok, result.Msg)
	assert.FileExists(t, filepath.Join(dir, "ed-data.txt"), "the file the script wrote in the capture's directory")
	assert.NoDirExists(t, filepath.Join(cwd, "out"), "a folder in the agent's working directory")
}
