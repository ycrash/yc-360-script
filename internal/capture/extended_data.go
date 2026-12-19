package capture

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"yc-agent/internal/capture/executils"
	"yc-agent/internal/config"
	"yc-agent/internal/logger"
)

// DefaultScriptTimeout is the default timeout for script execution
const DefaultScriptTimeout = 5 * time.Minute

// ExtendedData handles the execution of a custom script and collection of its output artifacts.
type ExtendedData struct {
	Capture
	Script     string        // Path to the custom script
	DataFolder string        // Path to the folder where script artifacts are stored
	Timeout    time.Duration // Timeout for script execution, defaults to DefaultScriptTimeout
}

// dataFolder is the folder the script's files are read from. A relative DataFolder names
// one in cctx.Dir, the directory the script runs in.
func (ed *ExtendedData) dataFolder(cctx CaptureContext) string {
	// TODO: check on Windows: a folder rooted without a drive (\ed) or with a drive and no
	// root (D:ed) is not IsAbs, so it is joined to cctx.Dir; absJavaHome (internal/cli) keeps both.
	if cctx.Dir == "" || filepath.IsAbs(ed.DataFolder) {
		return ed.DataFolder
	}

	return filepath.Join(cctx.Dir, ed.DataFolder)
}

// Run executes the custom script and uploads all files from the data folder
// to the specified endpoint.
func (ed *ExtendedData) Run(cctx CaptureContext) (Result, error) {
	// Ensure the data folder exists
	if err := os.MkdirAll(ed.dataFolder(cctx), 0755); err != nil {
		errMsg := fmt.Sprintf("ExtendedData: failed to create data folder %s: %v", ed.DataFolder, err)
		logger.Log("%s", errMsg)
		return Result{Msg: errMsg, Ok: false}, err
	}

	// Execute the custom script with timeout
	if err := ed.executeScript(cctx); err != nil {
		errMsg := fmt.Sprintf("ExtendedData: error while executing custom script: %v", err)
		logger.Log("%s", errMsg)
		return Result{Msg: errMsg, Ok: false}, err
	}

	// Copy files from data folder to cctx.Dir with "ed-" prefix
	err := ed.captureEdFiles(cctx)
	if err != nil {
		errMsg := fmt.Sprintf("ExtendedData: failed to capture files: %v", err)
		logger.Log("%s", errMsg)
		return Result{Msg: errMsg, Ok: false}, err
	}

	// Upload the captured files
	return ed.uploadCapturedFiles(cctx)
}

// executeScript runs the custom script with a timeout, in cctx.Dir
func (ed *ExtendedData) executeScript(cctx CaptureContext) error {
	logger.Log("ExtendedData: executing custom script: %s", ed.Script)

	// Create a temporary file for script output
	logFile, err := os.Create(filepath.Join(ed.dataFolder(cctx), "script_execution.log"))
	if err != nil {
		return fmt.Errorf("ExtendedData: failed to create script log file: %w", err)
	}
	defer logFile.Close()

	// Start the script
	cmd, err := executils.CommandStartInBackgroundToWriter(logFile, []string{ed.Script}, executils.DirHooker{Dir: cctx.Dir})
	if err != nil {
		return fmt.Errorf("ExtendedData: failed to start custom script: %w", err)
	}
	ed.Cmd = cmd

	if cmd.IsSkipped() {
		logger.Log("ExtendedData: custom script execution was skipped")
		return nil
	}

	// Set default timeout if not specified
	if ed.Timeout == 0 {
		ed.Timeout = DefaultScriptTimeout
	}

	// Set up a timeout channel
	timeout := time.After(ed.Timeout)
	cmdWaitCh := make(chan error, 1)

	// Wait for the command in a goroutine
	go func() {
		cmdWaitCh <- cmd.Wait()
	}()

	// Wait for either completion or timeout
	select {
	case err := <-cmdWaitCh:
		if err != nil {
			return fmt.Errorf("ExtendedData: custom script failed: %w", err)
		}
		if cmd.ExitCode() != 0 {
			return fmt.Errorf("ExtendedData: custom script exited with non-zero code: %d", cmd.ExitCode())
		}
		logger.Log("ExtendedData: custom script completed successfully")
	case <-timeout:
		logger.Log("ExtendedData: custom script timed out after %v, terminating", ed.Timeout)
		if err := cmd.Kill(); err != nil {
			logger.Log("ExtendedData: failed to kill timed out script: %v", err)
		}
		return fmt.Errorf("ExtendedData: custom script execution timed out after %v", ed.Timeout)
	}

	return nil
}

// captureEdFiles copies files from the data folder to cctx.Dir with "ed-" prefix
func (ed *ExtendedData) captureEdFiles(cctx CaptureContext) error {
	folder := ed.dataFolder(cctx)

	entries, err := os.ReadDir(folder)
	if err != nil {
		return fmt.Errorf("ExtendedData: failed to read data folder: %w", err)
	}

	if len(entries) == 0 {
		logger.Log("ExtendedData: no files found in data folder %s", ed.DataFolder)
		return nil
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue // Skip directories
		}

		fileName := entry.Name()
		filePath := filepath.Join(folder, fileName)

		// Create a new filename with "ed-" prefix
		newFileName := filepath.Join(cctx.Dir, "ed-"+fileName)

		// Copy the file to the capture directory
		err := ed.copyFile(filePath, newFileName)
		if err != nil {
			logger.Log("ExtendedData: failed to copy file %s to %s: %v", filePath, newFileName, err)
		}
	}

	return nil
}

// copyFile copies a file from source to destination
func (ed *ExtendedData) copyFile(src, dst string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("ExtendedData: failed to open source file: %w", err)
	}
	defer srcFile.Close()

	dstFile, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("ExtendedData: failed to create destination file: %w", err)
	}
	defer dstFile.Close()

	_, err = io.Copy(dstFile, srcFile)
	if err != nil {
		return fmt.Errorf("ExtendedData: failed to copy content: %w", err)
	}

	return nil
}

// uploadCapturedFiles uploads files with "ed-" prefix from cctx.Dir
func (ed *ExtendedData) uploadCapturedFiles(cctx CaptureContext) (Result, error) {
	dir := cctx.Dir
	if dir == "" {
		dir = "." // the working directory
	}

	// Get capture directory entries
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Result{
			Msg: fmt.Sprintf("ExtendedData: failed to read capture directory: %v", err),
			Ok:  false,
		}, err
	}

	successCount := 0
	failCount := 0
	uploadMsgs := []string{}
	var artifacts []Artifact

	// Filter files with "ed-" prefix
	for _, entry := range entries {
		if entry.IsDir() {
			continue // Skip directories
		}

		fileName := entry.Name()

		// Only process files with "ed-" prefix
		if !strings.HasPrefix(fileName, "ed-") {
			continue
		}

		filePath := filepath.Join(dir, fileName)
		file, err := os.Open(filePath)
		if err != nil {
			logger.Log("ExtendedData: failed to open file %s: %v", filePath, err)
			failCount++
			continue
		}

		fileExt := filepath.Ext(fileName)
		fileExt = strings.TrimPrefix(fileExt, ".") // Remove leading dot from extension
		isCompressed := isCompressedFileExt(fileExt)

		// Build custom post data for extended data
		data := "ed&fileName=" + fileName
		if isCompressed {
			data += "&content-encoding=" + fileExt
		}

		msg, ok := PostData(ed.Endpoint(), data, file)
		artifacts = append(artifacts, newArtifactAt(filePath, "dt="+data, UploadPolicy{}))
		uploadMsgs = append(uploadMsgs, msg)
		file.Close()

		if ok {
			successCount++
		} else {
			failCount++
		}
	}

	if config.GlobalConfig.OnlyCapture {
		return Result{
			Msg:       fmt.Sprintf("captured %d files, uploaded 0, because of running in Only Capture mode.\n", successCount+failCount),
			Ok:        true,
			Artifacts: artifacts,
		}, nil
	}

	if failCount > 0 {
		return Result{
			Msg:       fmt.Sprintf("captured %d files, uploaded %d: \n%s", successCount+failCount, successCount, strings.Join(uploadMsgs, "\n")),
			Ok:        successCount > 0, // Consider partial success if at least one file was uploaded
			Artifacts: artifacts,
		}, nil
	}

	if successCount == 0 {
		return Result{
			Msg: "no files with 'ed-' prefix found for upload",
			Ok:  true,
		}, nil
	}

	return Result{
		Msg:       fmt.Sprintf("successfully uploaded %d files: \n%s", successCount, strings.Join(uploadMsgs, "\n")),
		Ok:        true,
		Artifacts: artifacts,
	}, nil
}
