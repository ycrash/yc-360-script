//go:build e2e

package deployment

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// apiPort is where the agent's API listens in its container.
const apiPort = "9080"

// action posts body to an /action URL and decodes the reply, or returns an error when
// no JSON reply comes.
func action(url string, body any) (map[string]any, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: harness.RunTimeout}

	resp, err := client.Post(url, "application/json", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var reply map[string]any

	return reply, json.NewDecoder(resp.Body).Decode(&reply)
}

func TestDeploymentAPIHighCPUAndMemoryActionsPickTheOnlyJVM(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	srv, url := harness.StartServerForContainers(t, dir, fakeserver.Options{})

	// The container's only processes are YcBusy and the agent: on a machine, the actions
	// below would pick whichever process ranks first, and jattach would signal it.
	jvm := startJava(t, dir, javaOptions{image: jdk17, docker: []string{"-p", "127.0.0.1::" + apiPort}})
	agent := harness.StartInContainer(t, jvm.Name, harness.Command{Bin: yc, Dir: runDir(t, dir, "agent"), Args: []string{
		"-port", apiPort, "-address", "0.0.0.0", "-j", javaHome, "-jfrCaptureDuration", "10s",
		"-pingHost", "127.0.0.1", "-k", srv.APIKey(), "-s", url,
	}})

	published, err := exec.Command("docker", "port", jvm.Name, apiPort+"/tcp").Output()
	require.NoError(t, err, "the API's published port")

	actionURL := "http://" + strings.Fields(string(published))[0] + "/action"

	// Docker accepts a connection before the agent listens, so wait for a reply.
	harness.WaitUntil(t, time.Minute, "the API's first reply", func() bool {
		_, err := action(actionURL, map[string]any{"key": "not-the-key"})
		return err == nil
	})

	replies := map[string]map[string]any{}

	for _, id := range []string{"PROCESS_HIGH_CPU", "PROCESS_HIGH_MEMORY", "PROCESS_UNKNOWN"} {
		reply, err := action(actionURL, map[string]any{"key": srv.APIKey(), "actions": []string{"capture " + id}, "waitFor": true})
		require.NoError(t, err, "the reply to capture %s", id)
		assert.Equal(t, float64(0), reply["Code"], "the reply to capture %s, with Msg %q", id, reply["Msg"])

		replies[id] = reply
	}

	agent.Stop(t, syscall.SIGTERM)

	// PROCESS_UNKNOWN picks the top CPU and the top memory process, the same JVM, and
	// captures it twice; its reply keeps one result per pid.
	var pids []string

	for _, r := range harness.RequestsTo(srv, fakeserver.Receiver) {
		if r.DT == "meta" {
			body, err := r.Body()
			require.NoError(t, err)

			pids = append(pids, metaValue(body, "processId"))
		}
	}

	pid := strconv.Itoa(jvm.pid)
	assert.Equal(t, []string{pid, pid, pid, pid}, pids, "the captures' processId, in order")
	assert.Len(t, replies["PROCESS_UNKNOWN"]["DashboardReportURLs"], 1, "the report URLs in PROCESS_UNKNOWN's reply")
	harness.RequireNoViolations(t, srv)
}
