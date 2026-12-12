//go:build e2e

package postgres

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

// The console's record of whether a database capture's files reached the server.
const (
	databaseSent    = "POSTGRES CAPTURE\nIs transmission completed: true"
	databaseNotSent = "POSTGRES CAPTURE\nIs transmission completed: false"
)

func TestOnDemandUploadFaultsAreReported(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	db := startDatabase(t, dir, databaseOptions{})

	// capture runs a 10s capture from another machine against a fake started with opts,
	// with args added to the command line, and returns how it ended and the fake.
	capture := func(t *testing.T, opts fakeserver.Options, key string, args ...string) (harness.Result, *fakeserver.Server) {
		t.Helper()

		dir := harness.TestDir(t)
		srv, server := harness.StartServerForContainers(t, dir, opts)
		config := db.config(t, dir, target{where: fromAnotherMachine, configFile: configFile{captureDuration: "10s"}})

		if key == "" {
			key = srv.APIKey()
		}

		res := startAgentOnAnotherMachine(t, dir, passwordEnv, append(captureArgs(config, server, key), args...)).
			Wait(t, harness.RunTimeout)

		// The agent exits 0 whatever the server answered.
		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.NotContains(t, res.Console, "panic:", "the console")
		assert.NotContains(t, res.Console, monitorPassword, "the console")

		return res, srv
	}

	t.Run("a key the server does not accept", func(t *testing.T) {
		t.Parallel()

		res, srv := capture(t, serverOptions(), "someone-else@00000000-0000-0000-0000-000000000000")

		assert.Contains(t, res.Console, databaseNotSent, "the console")
		assert.NotContains(t, res.Console, databaseSent, "the console")
		assert.Contains(t, res.Console, "status code 401", "the console")

		requests := srv.Requests()
		assert.NotEmpty(t, requests, "requests to the server")

		for _, r := range requests {
			assert.Equal(t, http.StatusUnauthorized, r.Status, "request %d %s dt=%q", r.Seq, r.Path, r.DT)
		}

		for _, v := range srv.Violations() {
			assert.Equal(t, fakeserver.RuleAuth, v.Rule, "violation %s", v)
		}
	})

	t.Run("every upload failing", func(t *testing.T) {
		t.Parallel()

		opts := serverOptions()
		opts.Replies = map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.Receiver: {{Status: http.StatusInternalServerError}}}
		res, srv := capture(t, opts, "")

		assert.Contains(t, res.Console, databaseNotSent, "the console")
		assert.Contains(t, res.Console, "status code 500", "the console")

		uploads := harness.RequestsTo(srv, fakeserver.Receiver)
		assert.NotEmpty(t, uploads, "uploads to /ycrash-receiver")

		for _, r := range uploads {
			assert.Equal(t, http.StatusInternalServerError, r.Status, "upload %d dt=%q", r.Seq, r.DT)
		}

		assert.Len(t, harness.RequestsTo(srv, fakeserver.Fin), 1, "requests to /yc-fin")
		harness.RequireNoViolations(t, srv)
	})

	t.Run("the closing call dropped", func(t *testing.T) {
		t.Parallel()

		opts := serverOptions()
		opts.Replies = map[fakeserver.Endpoint][]fakeserver.Reply{fakeserver.Fin: {{Drop: true}}}
		res, srv := capture(t, opts, "")

		assert.Contains(t, res.Console, databaseSent, "the console")
		assert.Contains(t, res.Console, "post yc-fin err ", "the console")
		assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

		for _, r := range harness.RequestsTo(srv, fakeserver.Receiver) {
			assert.Equal(t, http.StatusOK, r.Status, "upload %d dt=%q", r.Seq, r.DT)
		}

		harness.RequireNoViolations(t, srv)
	})

	t.Run("HTTPS, with the authority that signed the server's certificate", func(t *testing.T) {
		t.Parallel()

		opts := serverOptions()
		opts.TLS = true
		// The fake writes its authority's certificate into the run's directory.
		res, srv := capture(t, opts, "", "-caCertPath", harness.ContainerRunDir+"/ycrash/ca.pem")

		assert.Contains(t, res.Console, databaseSent, "the console")
		assert.NotContains(t, res.Console, "x509:", "the console")
		assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")
		harness.RequireFinLast(t, srv)
		harness.RequireEveryRequest(t, srv, http.StatusOK)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("HTTPS, without the authority", func(t *testing.T) {
		t.Parallel()

		opts := serverOptions()
		opts.TLS = true
		res, srv := capture(t, opts, "")

		assert.Contains(t, res.Console, databaseNotSent, "the console")
		assert.Contains(t, res.Console, "x509: certificate signed by unknown authority", "the console")
		assert.Empty(t, srv.Requests(), "requests that reached the server")
	})
}
