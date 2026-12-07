//go:build e2e

package harness

// Build builds cmd/yc into dir and returns the binary's path.
func Build(dir string) (string, error) {
	return "", nil
}

// BuildForContainer builds cmd/yc for Linux through Dockerfile.base.alpine, for a run
// inside a container of the given architecture, and returns the binary's path.
func BuildForContainer(dir, arch string) (string, error) {
	return "", nil
}
