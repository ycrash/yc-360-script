package capture

import (
	"fmt"
	"os"
	"path/filepath"

	"yc-agent/internal/capture/executils"
)

// Custom represents capturing with custom command.
// Deprecated. No longer supported.
type Custom struct {
	Capture
	Index     int
	UrlParams string
	Command   []string
}

// Run runs the capture by calling the specified command in cctx.Dir, so files
// the command writes by relative path land in the capture directory.
// Deprecated. No longer supported.
func (c *Custom) Run(cctx CaptureContext) (result Result, err error) {
	custom, err := os.Create(filepath.Join(cctx.Dir, fmt.Sprintf("custom%d.out", c.Index)))
	if err != nil {
		return
	}
	defer custom.Close()
	c.Cmd, err = executils.CommandStartInBackgroundToWriter(custom, c.Command, executils.DirHooker{Dir: cctx.Dir})
	if err != nil {
		return
	}
	if c.Cmd.IsSkipped() {
		result.Msg = "skipped capturing custom"
		result.Ok = false
		return
	}
	c.Cmd.Wait()
	result.Msg, result.Ok = PostCustomData(c.Endpoint(), c.UrlParams, custom)
	result.Artifacts = newArtifact(custom, c.UrlParams, UploadPolicy{})
	return
}
