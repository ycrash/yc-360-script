//go:build !windows

package capture

import (
	"fmt"
	"os"
	"path/filepath"

	"yc-agent/internal/capture/executils"
)

// CaptureToFile executes the disk metrics collection command and saves output to a file in cctx.Dir.
func (d *Disk) CaptureToFile(cctx CaptureContext) (*os.File, error) {
	file, err := executils.CommandCombinedOutputToFile(filepath.Join(cctx.Dir, outputFile), executils.Disk)
	if err != nil {
		return nil, fmt.Errorf("failed to execute disk command: %w", err)
	}

	return file, nil
}
