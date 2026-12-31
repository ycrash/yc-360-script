//go:build e2e

package postgres

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/fakeserver"
	"yc-agent/test/e2e/harness"
)

func TestOnDemandTLSBlockEncryptsAndChecksAsConfigured(t *testing.T) {
	t.Parallel()

	dir := harness.TestDir(t)
	// The server logs each connection, with whether it was encrypted.
	db := startDatabase(t, dir, databaseOptions{ServerOptions: []string{"-c", "log_connections=on"}})
	// The cases that read the server's log of their own connections each connect to a
	// database of their own, as the cases run at once.
	db.exec(t, "CREATE DATABASE yc_tls_default")
	db.exec(t, "CREATE DATABASE yc_tls_off")

	// The server's certificate names the host the agent reaches it by, from another machine.
	ca := newAuthority(t, "yc-e2e test CA")
	ca.issue(t, dir, "server", "host.docker.internal")
	db.enableTLS(t, filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))

	// The authority's certificate is copied into the run's directory; the path is
	// absolute, as a capture reads files from a directory of its own.
	verified := []string{"enabled: true", "verifyServerCertificate: true", "caFile: " + harness.ContainerRunDir + "/ca.crt"}

	t.Run("signed by the configured authority", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		writeFile(t, filepath.Join(dir, "ca.crt"), ca.certPEM)
		srv, server := harness.StartServerForContainers(t, dir, serverOptions())
		config := db.config(t, dir, target{where: fromAnotherMachine, configFile: configFile{tls: verified}})

		res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
			Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.NotContains(t, res.Console, "connection failed", "the console")
		assert.Equal(t, databaseUploads(), harness.Uploads(srv, fakeserver.Receiver), "uploads to /ycrash-receiver by dt")

		meta := string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta"))
		for _, row := range []string{"target_sslmode,verify-full\n", "target_tls_verify,true\n", "target_tls_ca_file," + harness.ContainerRunDir + "/ca.crt\n"} {
			assert.Contains(t, meta, row, "pg_metadata.txt as the server received it")
		}

		assert.NotContains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
			"pg_sessions.txt as the server received it")
		harness.RequireFinLast(t, srv)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("signed by another authority", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		writeFile(t, filepath.Join(dir, "ca.crt"), newAuthority(t, "another test CA").certPEM)
		srv, server := harness.StartServerForContainers(t, dir, serverOptions())
		config := db.config(t, dir, target{where: fromAnotherMachine, configFile: configFile{tls: verified}})

		res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
			Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Contains(t, res.Console, "PostgreSQL connection failed: the server's TLS certificate failed verification",
			"the console")
		assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
			"pg_sessions.txt as the server received it")
		harness.RequireFinLast(t, srv)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("no tls key: encrypted, the certificate not checked", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		srv, server := harness.StartServerForContainers(t, dir, serverOptions())
		config := db.config(t, dir, target{where: fromAnotherMachine, configFile: configFile{
			noTLSKey: true, database: "yc_tls_default", captureDuration: "10s",
		}})

		res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
			Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.NotContains(t, res.Console, "connection failed", "the console")

		meta := string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta"))
		for _, row := range []string{
			"target_sslmode,require\n", "target_tls_enabled,true\n", "target_tls_verify,false\n", "target_tls_ca_file,\n",
		} {
			assert.Contains(t, meta, row, "pg_metadata.txt as the server received it")
		}

		connections := db.connectionsTo(t, "yc_tls_default")
		require.NotEmpty(t, connections, "the agent's connections in the server's log")

		for _, line := range connections {
			assert.Contains(t, line, "SSL enabled", "the server's log of the agent's connection")
		}

		harness.RequireFinLast(t, srv)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("enabled: false: plaintext, with a warning", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		srv, server := harness.StartServerForContainers(t, dir, serverOptions())
		config := db.config(t, dir, target{where: fromAnotherMachine, configFile: configFile{
			database: "yc_tls_off", captureDuration: "10s",
		}})

		res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
			Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Contains(t, res.Console, "db.tls.enabled=false - the connection will not be encrypted", "the console")

		meta := string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta"))
		for _, row := range []string{"target_sslmode,disable\n", "target_tls_enabled,false\n"} {
			assert.Contains(t, meta, row, "pg_metadata.txt as the server received it")
		}

		connections := db.connectionsTo(t, "yc_tls_off")
		require.NotEmpty(t, connections, "the agent's connections in the server's log")

		for _, line := range connections {
			assert.NotContains(t, line, "SSL enabled", "the server's log of the agent's connection")
		}

		harness.RequireFinLast(t, srv)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("an address the certificate does not name, then serverName", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		client := anotherMachine(t, dir)

		// The database's address, which the certificate does not carry: it names the host.
		hosts := strings.Fields(client.Exec(t, "getent", "ahostsv4", "host.docker.internal"))
		require.NotEmpty(t, hosts, "the address of host.docker.internal")
		address := hosts[0]

		capture := func(dir string, tls []string) (harness.Result, *fakeserver.Server) {
			writeFile(t, filepath.Join(dir, "ca.crt"), ca.certPEM)
			srv, server := harness.StartServerForContainers(t, dir, serverOptions())
			config := writeConfig(t, dir, configFile{host: address, port: db.port, tls: tls, captureDuration: "10s"})

			return harness.StartInContainer(t, client.Name, harness.Command{
				Bin: ycLinux, Dir: dir, Env: []string{passwordEnv}, Args: captureArgs(config, server, srv.APIKey()),
			}).Wait(t, harness.RunTimeout), srv
		}

		res, srv := capture(dir, verified)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Contains(t, res.Console, "PostgreSQL connection failed: the server's TLS certificate failed verification",
			"the console")
		assert.Contains(t, res.Console, "x509: certificate is valid for 127.0.0.1, not "+address, "the console")
		assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgSessions")), "status=connect_failed",
			"pg_sessions.txt as the server received it")
		harness.RequireNoViolations(t, srv)

		named := filepath.Join(dir, "with-server-name")
		require.NoError(t, os.Mkdir(named, 0o700))

		res, srv = capture(named, append(verified, "serverName: host.docker.internal"))

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.NotContains(t, res.Console, "connection failed", "the console")

		meta := string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta"))
		for _, row := range []string{"target_sslmode,verify-full\n", "target_tls_server_name,host.docker.internal\n"} {
			assert.Contains(t, meta, row, "pg_metadata.txt as the server received it")
		}

		harness.RequireFinLast(t, srv)
		harness.RequireNoViolations(t, srv)
	})

	t.Run("verified with no caFile: the system's trust store", func(t *testing.T) {
		t.Parallel()

		dir := harness.TestDir(t)
		srv, server := harness.StartServerForContainers(t, dir, serverOptions())
		config := db.config(t, dir, target{where: fromAnotherMachine, configFile: configFile{
			tls: []string{"enabled: true", "verifyServerCertificate: true"}, captureDuration: "10s",
		}})

		res := startAgentOnAnotherMachine(t, dir, passwordEnv, captureArgs(config, server, srv.APIKey())).
			Wait(t, harness.RunTimeout)

		assert.Equal(t, 0, res.ExitCode, "exit code")
		assert.Contains(t, res.Console, "PostgreSQL connection failed: the server's TLS certificate failed verification",
			"the console")
		assert.Contains(t, string(harness.Body(t, srv, fakeserver.Receiver, "pgMeta")), "target_tls_ca_file,system\n",
			"pg_metadata.txt as the server received it")
		harness.RequireFinLast(t, srv)
		harness.RequireNoViolations(t, srv)
	})
}

// connectionsTo is the lines the server logged for each connection the agent's role was
// authorized on database.
func (d *database) connectionsTo(t *testing.T, database string) []string {
	t.Helper()

	var lines []string

	for line := range strings.Lines(d.container.Exec(t, "sh", "-c", `cat "$PGDATA"/log/*.log`)) {
		if strings.Contains(line, "connection authorized: user="+monitorUser+" database="+database+" ") {
			lines = append(lines, line)
		}
	}

	return lines
}

// enableTLS gives the server the certificate and key in the files named, owned by its
// account and the key readable by it alone, where it looks for them by default, and turns
// SSL on with a reload.
func (d *database) enableTLS(t *testing.T, cert, key string) {
	t.Helper()

	for _, file := range []string{cert, key} {
		out, err := exec.Command("docker", "cp", file, d.container.Name+":/tmp/").CombinedOutput()
		require.NoError(t, err, "copying %s into the database's container: %s", file, out)
	}

	d.container.Exec(t, "sh", "-c", `install -o postgres -m 644 /tmp/server.crt "$PGDATA"/server.crt && `+
		`install -o postgres -m 600 /tmp/server.key "$PGDATA"/server.key`)
	d.exec(t, "ALTER SYSTEM SET ssl = on")
	d.exec(t, "SELECT pg_reload_conf()")

	harness.WaitUntil(t, 30*time.Second, "the server to take SSL on", func() bool {
		return d.exec(t, "SHOW ssl") == "on\n"
	})
}

// authority is a certificate authority made for one test.
type authority struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM string
}

func newAuthority(t *testing.T, name string) *authority {
	t.Helper()

	key := newKey(t)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return &authority{cert: cert, key: key, certPEM: pemBlock("CERTIFICATE", der)}
}

// issue writes <name>.crt and <name>.key into dir: a server certificate for host,
// localhost and 127.0.0.1, signed by a.
func (a *authority) issue(t *testing.T, dir, name, host string) {
	t.Helper()

	key := newKey(t)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host, "localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	writeFile(t, filepath.Join(dir, name+".crt"), pemBlock("CERTIFICATE", der))
	writeFile(t, filepath.Join(dir, name+".key"), pemBlock("EC PRIVATE KEY", keyDER))
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	return key
}

func pemBlock(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()

	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
}
