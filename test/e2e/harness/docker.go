//go:build e2e

package harness

import "testing"

// Container is a Docker container a test started. It is removed at cleanup.
type Container struct {
	Name string
}

// StartContainer runs image as a container named after the test, with the given
// docker run options and command.
func StartContainer(t *testing.T, image string, options []string, command ...string) *Container {
	return &Container{}
}

// HostPort returns the port on this machine that the container's port is published on.
func (c *Container) HostPort(t *testing.T, containerPort int) int {
	return 0
}

// Stop stops the container and keeps it, so that it can be started again.
func (c *Container) Stop(t *testing.T) {
}

// Start starts a stopped container again.
func (c *Container) Start(t *testing.T) {
}

// Exec runs a command inside the container and returns its output.
func (c *Container) Exec(t *testing.T, command ...string) string {
	return ""
}
