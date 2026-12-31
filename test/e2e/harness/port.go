//go:build e2e

package harness

import (
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

// FreePort picks from these ports, below the ports a kernel gives a listener on port 0
// or an outgoing connection (from 32768 on Linux, from 49152 on macOS and Windows).
const (
	firstFreePort = 20000
	endFreePort   = 32768
)

var (
	givenPortsMu sync.Mutex
	givenPorts   = map[int]bool{}
)

// FreePort is a TCP port on this machine's loopback that nothing listened on a moment
// ago, for yc or a container to listen on, or for a test that needs nothing there. It
// is never one it gave before in this test binary, and no server started on port 0
// can take it before yc or the container listens on it.
func FreePort(t *testing.T) int {
	t.Helper()

	givenPortsMu.Lock()
	defer givenPortsMu.Unlock()

	for range 100 {
		port := firstFreePort + rand.IntN(endFreePort-firstFreePort)
		if givenPorts[port] || !portFree(port) {
			continue
		}

		givenPorts[port] = true

		return port
	}

	t.Fatalf("no free port between %d and %d", firstFreePort, endFreePort-1)

	return 0
}

// portFree reports whether port can be bound on the loopback and takes no connection
// there: on macOS a loopback bind succeeds beside a listener on every address.
func portFree(port int) bool {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	ln.Close()

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		conn.Close()

		return false
	}

	return true
}
