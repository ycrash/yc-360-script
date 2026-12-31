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

// BundleFile is the content of the one regular file in an -onlyCapture bundle whose base
// name is name, and fails the test unless there is exactly one.
func BundleFile(t *testing.T, path, name string) []byte {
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

	var found [][]byte

	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			t.Fatalf("reading the bundle %s: %v", path, err)
		}

		if h.Typeflag != tar.TypeReg || filepath.Base(h.Name) != name {
			continue
		}

		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("reading %s from the bundle %s: %v", h.Name, path, err)
		}

		found = append(found, data)
	}

	if len(found) != 1 {
		t.Fatalf("want one %s in the bundle %s, got %d", name, path, len(found))
	}

	return found[0]
}
