//go:build e2e

package postgres

import (
	"testing"

	"yc-agent/test/e2e/harness"
)

// database is a PostgreSQL container started for one test, with the monitoring role
// its configs name.
type database struct {
	container *harness.Container
	port      int
}

// databaseOptions says how a test's PostgreSQL is started.
type databaseOptions struct {
	// Image is the PostgreSQL image. Every test uses the same version.
	Image string
	// ServerOptions are added to the server's command line, such as -c logging_collector=on.
	ServerOptions []string
}

// startDatabase starts PostgreSQL in a container, waits until it answers, and creates
// the monitoring role.
func startDatabase(t *testing.T, opts databaseOptions) *database {
	return nil
}

// config writes a config file naming d into dir, readable by its owner alone, with the
// extra lines under options:, and returns its path.
func (d *database) config(t *testing.T, dir string, extra ...string) string {
	return ""
}

// exec runs a statement as the superuser.
func (d *database) exec(t *testing.T, statement string) {
}
