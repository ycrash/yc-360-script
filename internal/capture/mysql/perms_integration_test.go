//go:build mysqlintegration

package mysql

import (
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// my84-perms keeps its error log in the data directory, 0640, server-owned:
//
//	docker compose -f compose.mysql.yaml --profile perms up -d --wait my84-perms
//
// scripts/mysql-perms-check.sh runs TestPermsBesideTheServer in a container sharing
// its network and data directory as another uid, with and without its process table.

// Set by the script to shared-pid or own-pid.
const permsContainer = "YC_MY_PERMS_CONTAINER"

func TestPermsFromTheHostTheLogIsNotThere(t *testing.T) {
	if os.Getenv(permsContainer) != "" {
		t.Skip("runs on the host")
	}

	server := matrixServer{service: "my84-perms", port: 13386, variant: VariantMySQL}

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", server.port), time.Second)
	if err != nil {
		t.Skip("the perms profile is not up")
	}

	conn.Close()

	files, _ := runMatrixWindow(t, matrixTarget(server, matrixRoles[0]), nil)
	metadata := files["my_metadata.txt"]

	assert.Contains(t, metadata, "\nlog_error_resolved,/var/lib/mysql/error.log\n")
	assert.Contains(t, metadata, "\nlog_access,none\n")
	assert.Contains(t, metadata, "\nlog_access_reason,unreadable\n")
	assert.Contains(t, metadata, "\nlog_open_error,not_found\n", "the server's path, absent from the agent's namespace")
}

func TestPermsBesideTheServer(t *testing.T) {
	mode := os.Getenv(permsContainer)
	if mode == "" {
		t.Skip("runs beside my84-perms: scripts/mysql-perms-check.sh")
	}

	server := matrixServer{service: "my84-perms", port: 3306, variant: VariantMySQL}
	db := rootDB(t, server)

	files, results := runMatrixWindow(t, matrixTarget(server, matrixRoles[0]), func() { forceDeadlock(t, db) })

	for _, result := range results {
		assert.Equal(t, StatusComplete, result.Status, "%s: %s", result.Artifact.FileName, result.Err)
	}

	metadata := files["my_metadata.txt"]

	assert.Contains(t, metadata, "\nlog_error_resolved,/var/lib/mysql/error.log\n")
	assert.Contains(t, metadata, "\nlog_access,none\n")
	assert.Contains(t, metadata, "\nlog_access_reason,unreadable\n")
	assert.Contains(t, metadata, "\nlog_open_error,permission_denied\n", "the file is there, 0640, and not ours")

	deadlocks := files["my_deadlocks.txt"]

	assert.Contains(t, deadlocks, " reason=log_unreadable ")
	assert.Contains(t, deadlocks, ` fallback="my_buffer_pool.txt:LATEST DETECTED DEADLOCK" `)
	assert.NotContains(t, deadlocks, " matched=", "nothing was read, so there is no count")

	bufferPool := files["my_buffer_pool.txt"]

	assert.Contains(t, bufferPool, "LATEST DETECTED DEADLOCK", "the fallback holds the deadlock the log could not give")
	assert.NotContains(t, bufferPool, "'dl'")
	assert.NotContains(t, bufferPool, "asc dl;")

	sampler := NewSampler(matrixTarget(server, matrixRoles[0]), SamplerOptions{Interval: time.Minute})
	t.Cleanup(sampler.Monitor.Close)

	cycle := sampleMatrix(t, sampler)

	switch mode {
	case "shared-pid":
		for name, file := range map[string]string{"my_metadata.txt": metadata, M3FileName: cycle} {
			assert.Contains(t, file, "\nagent_on_db_host,yes\n", name)
			assert.Regexp(t, "\nagent_on_db_host_by,("+hostConfirmedByThreadStart+"|"+hostConfirmedByStartTime+")\n", file, name)
			assert.Contains(t, file, "\nhost_artifacts,captured\n", name)
		}

	case "own-pid":
		for name, file := range map[string]string{"my_metadata.txt": metadata, M3FileName: cycle} {
			assert.Contains(t, file, "\nagent_on_db_host,unknown\n", name)
			assert.Contains(t, file, "\nagent_on_db_host_reason,"+hostReasonContainer+"\n",
				"%s: the agent's container hides the processes beside it", name)
		}

	default:
		t.Fatalf("%s=%q: shared-pid or own-pid", permsContainer, mode)
	}
}
