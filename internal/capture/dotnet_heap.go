package capture

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

const dotnetHeapOutputPath = "heap_stats_%d.json"

// const dotnetHeapOutputPath = "hdsub.out"

// DotnetHeap captures .NET heap statistics.
type DotnetHeap struct {
	Capture
	Pid int
}

// Run implements the capture by creating the output file, capturing heap statistics,
// and then uploading the captured file.
func (d *DotnetHeap) Run(cctx CaptureContext) (Result, error) {
	// Check that the process exists
	if !IsProcessExists(d.Pid) {
		return Result{}, fmt.Errorf("process %d does not exist", d.Pid)
	}

	capturedFile, err := d.CaptureToFile(cctx)
	if err != nil {
		return Result{Msg: err.Error(), Ok: false}, err
	}
	defer capturedFile.Close()

	return d.UploadCapturedFile(capturedFile), nil
}

// CaptureToFile captures the heap statistics to a file in cctx.Dir and returns it.
func (d *DotnetHeap) CaptureToFile(cctx CaptureContext) (*os.File, error) {
	// The .NET tool writes the file, so it is given an absolute directory.
	workDir, err := filepath.Abs(cctx.Dir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the capture directory: %w", err)
	}

	// Build command arguments: -hd <pid> <output_path>
	args := []string{
		"-hd",
		strconv.Itoa(d.Pid),
		workDir,
	}

	// Execute the dotnet tool and capture output
	file, err := executeDotnetTool(d.Pid, args, filepath.Join(workDir, fmt.Sprintf(dotnetHeapOutputPath, d.Pid)))
	if err != nil {
		return nil, fmt.Errorf("failed to capture .NET heap statistics: %w", err)
	}

	return file, nil
}

// UploadCapturedFile sends the file data to the endpoint using the service key "hdsub".
func (d *DotnetHeap) UploadCapturedFile(file *os.File) Result {
	msg, ok := PostData(d.Endpoint(), "hdsub", file)
	return Result{
		Msg:       msg,
		Ok:        ok,
		Artifacts: newArtifact(file, "dt=hdsub", UploadPolicy{}),
	}
}
