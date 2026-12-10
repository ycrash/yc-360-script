package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validMySQL() *MySQL {
	return &MySQL{DBTarget: DBTarget{
		ID:              "orders-primary",
		Host:            "db-prod-02.internal",
		Username:        "ycrash_monitor",
		CaptureDuration: newDuration(2 * time.Minute),
		Frequency:       newDuration(30 * time.Second),
	}}
}

func TestMySQLDefaultsThePortAndLeavesTheDatabaseOptional(t *testing.T) {
	m := validMySQL()

	warnings, err := m.Validate()
	require.NoError(t, err)

	assert.Empty(t, warnings, "no database is needed to connect, so none is defaulted or warned about")
	assert.Equal(t, DefaultMySQLPort, m.Port)
	assert.Empty(t, m.Database)
	assert.True(t, m.TLSEnabled())
	assert.False(t, m.TLSVerified())
}

func TestMySQLWindowCeilingFollowsOnlyCapture(t *testing.T) {
	m := validMySQL()
	m.CaptureDuration = newDuration(16 * time.Hour)

	warnings, err := m.Validate()
	require.NoError(t, err)
	assert.Equal(t, MaxCaptureDuration, m.CaptureDuration.Duration(), "an uploading run keeps the shorter ceiling")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "db.captureDuration 16h0m0s exceeds the 2h0m0s maximum")

	m = validMySQL()
	m.CaptureDuration = newDuration(16 * time.Hour)

	warnings, err = m.ValidateFor(true)
	require.NoError(t, err)
	assert.Equal(t, 16*time.Hour, m.CaptureDuration.Duration(), "-onlyCapture allows up to a day")
	assert.Empty(t, warnings)
}

func TestMySQLExplainTakesOnlyAll(t *testing.T) {
	m := validMySQL()
	m.Explain = "logged"

	_, err := m.Validate()
	assert.ErrorContains(t, err, `db.explain is "logged" - MySQL has no auto_explain`)

	m = validMySQL()
	m.Explain = "true"

	_, err = m.Validate()
	assert.ErrorContains(t, err, `db.explain is "true" - it takes "all"`)

	m = validMySQL()
	m.Explain = " ALL "

	warnings, err := m.Validate()
	require.NoError(t, err)
	assert.Equal(t, ExplainAll, m.ExplainMode())
	assert.Contains(t, warnings[0], "db.explain=all - each statement's query_sample_text")
}

func TestMySQLTargetIDRule(t *testing.T) {
	m := validMySQL()
	m.ID = "orders primary"

	_, err := m.Validate()
	assert.ErrorContains(t, err, `db.id "orders primary" contains ' '`, "both engines share the id rule")
}

func TestMySQLMessagesNameTheirOwnBlock(t *testing.T) {
	m := &MySQL{DBTarget: DBTarget{Port: 70000, TLS: &TargetTLS{Enabled: new(bool), CAFile: "/ca.pem"}}}

	_, err := m.Validate()

	for _, want := range []string{
		"db.captureDuration is required",
		"db.id is required",
		"db.host is required",
		"db.username is required",
		"db.port 70000 is out of range",
		"db.tls.caFile and tls.serverName have no effect",
	} {
		assert.ErrorContains(t, err, want)
	}

	assert.NotContains(t, err.Error(), "postgres")
}

func TestMySQLBookendWarningNamesItsFastFiles(t *testing.T) {
	m := validMySQL()
	m.Frequency = nil

	warnings, err := m.Validate()
	require.NoError(t, err)
	assert.Contains(t, warnings[0], "fast-speed files (my_sessions.txt, my_lock_waits.txt) are unaffected")
}

func TestDBEngineIsTheConfiguredTargets(t *testing.T) {
	options := Options{Postgres: &Postgres{}}

	assert.True(t, options.DBTargetConfigured())
	assert.Equal(t, EnginePostgres, options.DBEngine())

	options = Options{MySQL: &MySQL{}}
	assert.True(t, options.DBTargetConfigured())
	assert.Equal(t, EngineMySQL, options.DBEngine())

	assert.False(t, (&Options{}).DBTargetConfigured())
	assert.Empty(t, (&Options{}).DBEngine())
}

func TestDBTargetIDIsTheConfiguredBlocksID(t *testing.T) {
	assert.Equal(t, "orders-primary", (&Options{Postgres: &Postgres{DBTarget: DBTarget{ID: "orders-primary"}}}).DBTargetID())
	assert.Equal(t, "orders-mysql", (&Options{MySQL: &MySQL{DBTarget: DBTarget{ID: "orders-mysql"}}}).DBTargetID())
	assert.Empty(t, (&Options{}).DBTargetID(), "an application capture has no target id")
}

func TestMySQLNeverPrintsItsPassword(t *testing.T) {
	m := validMySQL()
	m.Password = "s3cret"

	for _, rendered := range []string{m.String(), m.GoString()} {
		assert.NotContains(t, rendered, "s3cret")
		assert.Contains(t, rendered, "password=<redacted>")
	}
}

func writeTestCA(t *testing.T, dir string) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "yc test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	path := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))

	return path
}

func TestMySQLReadsTheCAFileAtStartup(t *testing.T) {
	verified := func(caFile string) *MySQL {
		m := validMySQL()
		m.TLS = &TargetTLS{VerifyServerCertificate: boolPtr(true), CAFile: caFile}

		return m
	}

	t.Run("a relative path is resolved before the capture leaves this directory", func(t *testing.T) {
		dir := t.TempDir()
		writeTestCA(t, dir)
		t.Chdir(dir)

		m := verified("ca.pem")

		_, err := m.Validate()
		require.NoError(t, err)

		resolved, err := filepath.EvalSymlinks(m.TLS.CAFile)
		require.NoError(t, err)

		want, err := filepath.EvalSymlinks(filepath.Join(dir, "ca.pem"))
		require.NoError(t, err)

		assert.True(t, filepath.IsAbs(m.TLS.CAFile))
		assert.Equal(t, want, resolved)
	})

	t.Run("a missing file is refused", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.pem")

		_, err := verified(missing).Validate()
		assert.ErrorContains(t, err, "db.tls.caFile: open "+missing)
	})

	t.Run("a file with no certificate is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "key.pem")
		require.NoError(t, os.WriteFile(path, []byte("not a certificate\n"), 0o600))

		_, err := verified(path).Validate()
		assert.ErrorContains(t, err, "db.tls.caFile: "+path+" holds no PEM certificate")
	})
}
