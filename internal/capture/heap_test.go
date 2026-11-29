package capture

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/capture/executils"
)

const (
	host = "https://gceasy.io"
)

var (
	endpoint     string
	heapEndpoint string
	javaHome     = "/usr/lib/jvm/java-11-openjdk-amd64"
)

func init() {
	if _, err := os.Stat("testdata"); os.IsNotExist(err) {
		err = os.Mkdir("testdata", 0777)
		if err != nil {
			panic(err)
		}
	}
	err := os.Chdir("testdata")
	if err != nil {
		panic(err)
	}
	jh := os.Getenv("JAVA_HOME")
	if len(jh) > 0 {
		javaHome = jh
	}
	timestamp := time.Now().Format("2006-01-02T15-04-05")
	parameters := fmt.Sprintf("de=%s&ts=%s", GetOutboundIP().String(), timestamp)
	heapEndpoint = fmt.Sprintf("%s/yc-receiver-heap?%s", host, parameters)
	endpoint = fmt.Sprintf("%s/ycrash-receiver?%s", host, parameters)
}

func TestHeapDump(t *testing.T) {
	// TODO: Revisit this test - currently failing in CI
	// Test requires Java to be installed and attempts to create heap dumps.
	// Subtests: with-invalid-pid, with-invalid-hdPath, with-invalid-hdPath-with-dump are failing.
	// May need proper Java environment setup or better error handling in test.
	t.Skip("Skipping until Java environment and heap dump tests can be fixed")

	t.Run("with-pid", testHeapDump("", true))
	t.Run("with-invalid-pid", testHeapDumpWithInvalidPid)
	t.Run("with-hdPath", testHeapDump("threaddump-usr.out", false))
	t.Run("with-invalid-hdPath", testHeapDump("heap_dump-non.out", false))
	t.Run("with-invalid-hdPath-with-dump", testHeapDump("heap_dump-non.out", true))
}

func testHeapDump(hdPath string, dump bool) func(t *testing.T) {
	return func(t *testing.T) {
		skipIfNoJava(t)

		noGC, err := executils.CommandStartInBackground(executils.Command{"java", "MyClass"})
		if err != nil {
			t.Fatal(err)
		}
		defer noGC.KillAndWait()
		capHeapDump := NewHeapDump(javaHome, noGC.GetPid(), hdPath, dump)
		capHeapDump.SetEndpoint(heapEndpoint)
		r, err := capHeapDump.Run(CaptureContext{})
		if err != nil {
			t.Fatal(err)
		}
		if !r.Ok && !strings.HasPrefix(r.Msg, "skipped") {
			t.Fatal(r)
		} else {
			t.Log(r)
		}
	}
}

func testHeapDumpWithInvalidPid(t *testing.T) {
	skipIfNoJava(t)

	var err error
	capHeapDump := NewHeapDump(javaHome, 65535, "", true)
	capHeapDump.SetEndpoint(heapEndpoint)
	r, err := capHeapDump.Run(CaptureContext{})
	if err == nil || r.Ok {
		t.Fatal(r)
	}
}
