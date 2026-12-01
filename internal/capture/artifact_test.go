package capture

import (
	"os"
	"path/filepath"
	"testing"

	"yc-agent/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireArtifact asserts that res reports exactly one artifact with the given
// data type, params and upload policy, and returns it.
func requireArtifact(t *testing.T, res Result, dataType string, params map[string]string, policy UploadPolicy) Artifact {
	t.Helper()
	require.Len(t, res.Artifacts, 1, "result should report one artifact")
	a := res.Artifacts[0]
	assert.Equal(t, dataType, a.DataType, "DataType")
	assert.Equal(t, params, a.Params, "Params")
	assert.Equal(t, policy, a.Upload, "Upload")
	assert.True(t, filepath.IsAbs(a.Path), "Path should be absolute, got %q", a.Path)
	return a
}

func TestNewArtifactAt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	require.NoError(t, os.WriteFile(path, []byte("hello"), 0o600))

	tests := []struct {
		name       string
		query      string
		wantDT     string
		wantParams map[string]string
	}{
		{name: "dt only", query: "dt=dmesg", wantDT: "dmesg"},
		{
			name:       "dt with params",
			query:      "dt=applog&logName=app.log&pid=42",
			wantDT:     "applog",
			wantParams: map[string]string{"logName": "app.log", "pid": "42"},
		},
		{
			name:       "values are kept raw",
			query:      "dt=ed&fileName=a b%20c.txt&content-encoding=gz",
			wantDT:     "ed",
			wantParams: map[string]string{"fileName": "a b%20c.txt", "content-encoding": "gz"},
		},
		{
			name:       "value containing =",
			query:      "dt=x&k=a=b",
			wantDT:     "x",
			wantParams: map[string]string{"k": "a=b"},
		},
		{name: "empty pairs ignored", query: "dt=ps&&", wantDT: "ps"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := UploadPolicy{TailLines: 5000}
			a := newArtifactAt(path, tt.query, policy)
			assert.Equal(t, path, a.Path)
			assert.Equal(t, tt.wantDT, a.DataType)
			assert.Equal(t, tt.wantParams, a.Params)
			assert.Equal(t, policy, a.Upload)
			assert.Equal(t, int64(5), a.Bytes)
		})
	}
}

func TestNewArtifactRelativePathIsAbsolute(t *testing.T) {
	dir := t.TempDir()
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	defer os.Chdir(wd)

	f, err := os.Create("dmesg.out")
	require.NoError(t, err)
	defer f.Close()

	got := newArtifact(f, "dt=dmesg", UploadPolicy{})
	require.Len(t, got, 1)
	wantDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	gotDir, err := filepath.EvalSymlinks(filepath.Dir(got[0].Path))
	require.NoError(t, err)
	assert.Equal(t, wantDir, gotDir)
	assert.Equal(t, "dmesg.out", filepath.Base(got[0].Path))
}

func TestNewArtifactNilFile(t *testing.T) {
	assert.Nil(t, newArtifact(nil, "dt=gc", UploadPolicy{}))
}

func TestUploadBoomiDetailsReportsTailArtifact(t *testing.T) {
	prev := config.GlobalConfig.OnlyCapture
	config.GlobalConfig.OnlyCapture = true
	defer func() { config.GlobalConfig.OnlyCapture = prev }()

	f, err := os.Create(filepath.Join(t.TempDir(), "boomi.out"))
	require.NoError(t, err)
	defer f.Close()
	_, err = f.WriteString("record\n")
	require.NoError(t, err)

	res := uploadBoomiDetailsToServer("http://unused?k=v", f, "boomi")
	requireArtifact(t, res, "boomi", nil, UploadPolicy{TailLines: 5000})
}

func TestHeapUploadAlreadyCompressedReportsArtifact(t *testing.T) {
	prev := config.GlobalConfig.OnlyCapture
	config.GlobalConfig.OnlyCapture = true
	defer func() { config.GlobalConfig.OnlyCapture = prev }()

	f, err := os.Create(filepath.Join(t.TempDir(), "heap_dump.out"))
	require.NoError(t, err)
	defer f.Close()

	hd := NewHeapDump("", 0, "", false)
	res := hd.UploadCapturedFileAlreadyCompressed(f, "gz")
	requireArtifact(t, res, "hd", map[string]string{"Content-Encoding": "gz"}, UploadPolicy{NoTimeout: true})
}
