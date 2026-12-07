//go:build e2e

package harness

import (
	"archive/tar"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// BundleFiles lists the base names of the regular files in an -onlyCapture bundle, a
// tar archive compressed with zstd, and logs them.
func BundleFiles(t *testing.T, path string) []string {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	zr, err := zstd.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()

	var names []string

	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			t.Fatalf("reading the bundle %s: %v", path, err)
		}

		if h.Typeflag == tar.TypeReg {
			names = append(names, filepath.Base(h.Name))
		}
	}

	sort.Strings(names)
	t.Logf("the bundle holds: %s", strings.Join(names, " "))

	return names
}

// OneBundle is the one bundle, yc-*.zst, an -onlyCapture run left in dir, and fails the
// test unless there is exactly one and no capture directory is left beside it.
func OneBundle(t *testing.T, dir string) string {
	t.Helper()

	entries, err := filepath.Glob(filepath.Join(dir, "yc-*"))
	if err != nil {
		t.Fatal(err)
	}

	var bundles []string

	for _, entry := range entries {
		info, err := os.Stat(entry)
		if err != nil {
			t.Fatal(err)
		}

		switch {
		case info.IsDir():
			t.Errorf("the capture's directory %s was left beside the bundle", entry)
		case strings.HasSuffix(entry, ".zst"):
			bundles = append(bundles, entry)
		}
	}

	if len(bundles) != 1 {
		t.Fatalf("want one yc-*.zst in %s, got %d", dir, len(bundles))
	}

	return bundles[0]
}
