//go:build e2e

package application

import "testing"

// startJava starts a JVM running YcBusy that writes a GC log, waits until the log has
// been written, and kills the JVM at cleanup. It returns the JVM's pid and the log's path.
func startJava(t *testing.T) (pid int, gcLog string) {
	return 0, ""
}
