//go:build e2e

package harness

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Build builds cmd/yc for this machine into dir, with flags added to go build, and
// returns the binary's path.
func Build(dir string, flags ...string) (string, error) {
	root, err := ModuleRoot()
	if err != nil {
		return "", err
	}

	bin := filepath.Join(dir, "yc")
	args := append([]string{"build", "-buildvcs=false"}, flags...)
	args = append(args, "-o", bin, "./cmd/yc")

	cmd := exec.Command("go", args...)
	cmd.Dir = root

	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build ./cmd/yc: %w\n%s", err, out)
	}

	return bin, nil
}

// BuildForContainer builds cmd/yc for Linux in the golang Alpine image for the
// container's architecture, as Dockerfile.base.alpine does, and returns the binary's
// path. procps links ncurses and the C library statically there, so the binary runs on
// any Linux, a Debian database image's included. The source is mounted rather than
// copied, and the build cache kept in a Docker volume, so a rebuild is quick.
func BuildForContainer(dir, arch string) (string, error) {
	root, err := ModuleRoot()
	if err != nil {
		return "", err
	}

	goVersion, err := goVersion(root)
	if err != nil {
		return "", err
	}

	modCache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMODCACHE: %w", err)
	}

	out := filepath.Join(dir, "linux-"+arch)
	if err := os.MkdirAll(out, 0o755); err != nil {
		return "", err
	}

	cmd := exec.Command("docker", "run", "--rm",
		"--platform", "linux/"+arch,
		"-v", root+":/src:ro",
		"-v", strings.TrimSpace(string(modCache))+":/go/pkg/mod",
		"-v", "yc-e2e-go-build-"+arch+":/root/.cache/go-build",
		"-v", out+":/out",
		"-w", "/src",
		"golang:"+goVersion+"-alpine",
		"sh", "-c", "apk add --no-cache gcc musl-dev ncurses-dev ncurses-static git >/dev/null && "+
			"go build -buildvcs=false -ldflags='-s -w' -o /out/yc ./cmd/yc")

	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building cmd/yc for linux/%s: %w\n%s", arch, err, output)
	}

	return filepath.Join(out, "yc"), nil
}

// ModuleRoot is the directory of the module's go.mod.
func ModuleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMOD: %w", err)
	}

	gomod := strings.TrimSpace(string(out))
	if gomod == "" || gomod == os.DevNull {
		return "", errors.New("not inside the module")
	}

	return filepath.Dir(gomod), nil
}

// goVersion is the go directive of go.mod, which names the build image's tag.
func goVersion(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}

	for _, line := range bytes.Split(data, []byte("\n")) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(string(line)), "go "); ok {
			return strings.TrimSpace(v), nil
		}
	}

	return "", errors.New("go.mod has no go directive")
}
