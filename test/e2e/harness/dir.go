//go:build e2e

package harness

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var unsafeInName = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// TestDir is a new directory for one test's files: the agent's run, what the fake
// received, the server's logs. It is removed when the test passes and kept, with its
// path logged, when the test fails, unlike t.TempDir.
func TestDir(t *testing.T) string {
	t.Helper()

	base := filepath.Join(os.TempDir(), "yc-e2e")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}

	dir, err := os.MkdirTemp(base, unsafeInName.ReplaceAllString(t.Name(), "_")+"-")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the test's files are kept in %s", dir)

			return
		}

		_ = os.RemoveAll(dir)
	})

	return dir
}
