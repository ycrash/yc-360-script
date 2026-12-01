package capture

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

type recordingTask struct {
	Capture
	got CaptureContext
}

func (r *recordingTask) Run(cctx CaptureContext) (Result, error) {
	r.got = cctx
	return Result{Ok: true, Msg: "done"}, nil
}

func TestWrapRunPassesCaptureContext(t *testing.T) {
	task := &recordingTask{}
	cctx := CaptureContext{Dir: t.TempDir()}

	result := <-GoCapture("http://127.0.0.1:0/ycrash-receiver?de=test", WrapRun(cctx, task))

	assert.Equal(t, cctx, task.got)
	assert.Equal(t, Result{Ok: true, Msg: "done"}, result)
	assert.Equal(t, "http://127.0.0.1:0/ycrash-receiver?de=test", task.Endpoint())
}
