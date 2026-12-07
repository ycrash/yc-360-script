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

// BuildForContainer builds cmd/yc for Linux through Dockerfile.base.alpine, for a run
// inside a container of the given architecture, and returns the binary's path. The
// image links procps' ncurses statically, which top needs.
func BuildForContainer(dir, arch string) (string, error) {
	root, err := ModuleRoot()
	if err != nil {
		return "", err
	}

	goVersion, err := goVersion(root)
	if err != nil {
		return "", err
	}

	out := filepath.Join(dir, "linux-"+arch)
	cmd := exec.Command("docker", "build", "--quiet",
		"--platform", "linux/"+arch,
		"--build-arg", "GO_VERSION="+goVersion,
		"-f", filepath.Join(root, "Dockerfile.base.alpine"),
		"--target", "export",
		"-o", out,
		root)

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
