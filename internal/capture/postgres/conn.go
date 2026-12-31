// Package postgres captures PostgreSQL server state for a yc-360 bundle.
// The target is assumed already in trouble, so every statement is read-only
// and bounded, and session limits ride in the startup packet rather than
// SETs after connect.
package postgres

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// ApplicationName tags the session so pg_stat_activity can identify it.
	ApplicationName = "yCrash-DB-Agent"

	// agentComment marks the agent's statements in pg_stat_statements under any role,
	// queryid unaffected. Redaction keeps it: its text is the agent's own.
	agentComment = "/* " + ApplicationName + " */"

	// statementMarker prefixes every statement the agent sends.
	statementMarker = agentComment + " "

	// ConnectTimeout bounds TCP connect plus authentication.
	ConnectTimeout = 5 * time.Second

	// StatementTimeout is the server-side statement_timeout, sent in the startup
	// packet. A statement that reaches it fails with SQLSTATE 57014 and the
	// connection stays open. It is also the floor config puts under postgres.frequency
	// (MinPostgresFrequency, pinned equal by a test in internal/capture), so one
	// statement at its limit consumes at most its whole interval and does not by
	// itself make the next tick late.
	StatementTimeout = 5 * time.Second

	// StatementDeadline is the client-side bound on the same statement, the
	// backstop for a server that never answers. It sits above StatementTimeout so
	// the server's error is what arrives: pgx closes the connection when a context
	// expires mid-statement, and at equal values the client's timer fires first
	// every time (measured on 14 and 17), which turns one slow statement into a
	// lost connection and ends the window. The margin covers the error's trip back.
	StatementDeadline = StatementTimeout + 5*time.Second

	// ModuleDeadline bounds the one-shot metadata capture; a sampled capture
	// derives its own (see Window.moduleDeadline).
	ModuleDeadline = 30 * time.Second

	// DefaultSampleBudget covers one sample of an artifact that declares none:
	// two statements at StatementTimeout each.
	DefaultSampleBudget = 2 * StatementTimeout

	// WindowCloseMargin is room to write the closing block after the last sample.
	WindowCloseMargin = 5 * time.Second
)

// tooManyConnections is SQLSTATE 53300: the server is at max_connections.
const tooManyConnections = "53300"

// ErrTooManyConnections distinguishes a max_connections refusal from every
// other connect failure.
var ErrTooManyConnections = errors.New("too_many_connections")

// Rides in the startup packet, not SETs after connect: SETs leave a window
// with no statement_timeout and not read-only, which on a wedged database is
// when things hang. idle_session_timeout=0 holds the idle session between
// samples, and floors the package at PG14, where that GUC landed (an unknown
// name in the startup packet is FATAL).
var sessionParams = map[string]string{
	"application_name":                    ApplicationName,
	"default_transaction_read_only":       "on",
	"statement_timeout":                   StatementTimeout.String(),
	"lock_timeout":                        "2s",
	"idle_in_transaction_session_timeout": "5s",
	"idle_session_timeout":                "0",
}

// Target is config.Postgres narrowed to what this package needs, keeping
// config out of this package's imports.
type Target struct {
	// ID names the target on every sample block, as target_id=.
	ID string

	Host     string
	Port     int
	Database string
	Username string
	Password string

	TLS TLS
}

// id is the target's name, or its address where it has none.
func (t Target) id() string {
	if t.ID != "" {
		return t.ID
	}

	return net.JoinHostPort(t.Host, strconv.Itoa(t.Port)) + "/" + t.Database
}

// TLS is how the connection is encrypted and checked. The zero value is
// encrypted and unverified, the config's default when it has no tls: block.
type TLS struct {
	// Disabled connects in plaintext.
	Disabled bool

	// Verify checks the certificate's chain, and that it names ServerName, or
	// Host when that is empty.
	Verify bool

	// CAFile is what the certificate must chain to; empty is the system's trust
	// store.
	CAFile string

	// ServerName is the name checked on the certificate and sent to the server.
	ServerName string
}

// SSLMode is the libpq mode the settings amount to.
func (t TLS) SSLMode() string {
	switch {
	case t.Disabled:
		return "disable"

	case t.Verify:
		return "verify-full"
	}

	return "require"
}

// caFileText is target_tls_ca_file: the file verified against, "system" for
// the system's trust store, and empty when nothing is verified.
func (t TLS) caFileText() string {
	switch {
	case t.SSLMode() != "verify-full":
		return ""

	case t.CAFile == "":
		return "system"
	}

	return t.CAFile
}

func (t Target) String() string {
	password := `""`
	if t.Password != "" {
		password = "<redacted>"
	}

	return fmt.Sprintf(
		"host=%q port=%d database=%q username=%q password=%s sslmode=%s",
		t.Host, t.Port, t.Database, t.Username, password, t.TLS.SSLMode(),
	)
}

// GoString redacts under %#v, which ignores String; WrapRun formats a failing
// task with %#v into an agent log that is itself uploaded.
func (t Target) GoString() string {
	return "postgres.Target{" + t.String() + "}"
}

// Conn is a single pgx connection, not a pool.
type Conn struct {
	conn *pgx.Conn

	// connectDuration is the dial: TCP, TLS and authentication. Measured here
	// because this is the only place that sees both ends of the attempt.
	connectDuration time.Duration

	loss loss
}

// loss keeps the first error observed as the driver closed the connection. A
// lost connection surfaces through whichever statement runs first, and a
// collector may fold that error into its own block header rather than return
// it. pgx then invalidates that statement's cache entry, and every later
// statement fails on the deallocation of the cached statement against the
// closed socket - "failed to deallocate cached statement(s): conn closed" -
// before it reaches the server. The first error is the server's own message,
// or the deadline that fired, and it is what the window reports.
type loss struct {
	closed func() bool
	err    error
}

func (l *loss) note(err error) {
	if err == nil || l.err != nil || l.closed == nil || !l.closed() {
		return
	}

	l.err = err
}

// lossRows reports a row set's terminal error to the connection's loss record.
// pgx closes the rows itself when Next returns false, so both ends are watched.
type lossRows struct {
	pgx.Rows

	loss *loss
}

func (r *lossRows) Next() bool {
	next := r.Rows.Next()
	if !next {
		r.loss.note(r.Err())
	}

	return next
}

func (r *lossRows) Close() {
	r.Rows.Close()
	r.loss.note(r.Err())
}

type lossRow struct {
	pgx.Row

	loss *loss
}

func (r lossRow) Scan(dest ...any) error {
	err := r.Row.Scan(dest...)
	r.loss.note(err)

	return err
}

// ConnectDuration is what the connection cost - the measurement an operator
// reaches for ping.out expecting, against the endpoint actually reached.
func (c *Conn) ConnectDuration() time.Duration { return c.connectDuration }

// Connect opens one connection to t, classifying a max_connections refusal as
// ErrTooManyConnections. No returned error exposes the password - it never
// enters the DSN.
func Connect(ctx context.Context, t Target) (*Conn, error) {
	cfg, err := buildConfig(t)
	if err != nil {
		return nil, err
	}

	dialedAt := time.Now()

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, classifyConnectError(err)
	}

	return &Conn{
		conn:            conn,
		connectDuration: time.Since(dialedAt),
		loss:            loss{closed: conn.IsClosed},
	}, nil
}

// ExecSimple runs sql over PostgreSQL's simple query protocol and returns the first
// column of every row, in order.
//
// pgx's QueryExecModeSimpleProtocol is not this: it substitutes $n client-side, so an
// unbound placeholder fails with "insufficient arguments" before reaching the server.
// EXPLAIN (GENERIC_PLAN) needs the placeholders delivered intact, as psql delivers them.
//
// The simple protocol executes every statement in a batch, so the caller must refuse a
// multi-statement text first. maxBytes bounds what is retained, not what is read: rows
// past the cap are drained and dropped so the statement still completes on the shared
// connection, and the second return says the cut happened.
func (c *Conn) ExecSimple(ctx context.Context, sql string, maxBytes int) ([]string, bool, error) {
	mrr := c.conn.PgConn().Exec(ctx, statementMarker+sql)

	var (
		lines     []string
		held      int
		truncated bool
	)

	for mrr.NextResult() {
		reader := mrr.ResultReader()

		for reader.NextRow() {
			values := reader.Values()
			if len(values) == 0 {
				continue
			}

			if maxBytes > 0 && held >= maxBytes {
				truncated = true

				continue
			}

			line := string(values[0])
			held += len(line) + 1

			lines = append(lines, line)
		}
	}

	// Close drains to the end and returns the first error of the exchange.
	if err := mrr.Close(); err != nil {
		c.loss.note(err)

		return nil, false, err
	}

	return lines, truncated, nil
}

// statementContext bounds one statement on the client side, at StatementDeadline;
// the server's own statement_timeout is the bound expected to fire.
func statementContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, StatementDeadline)
}

// agentStatement reports a statement text the agent itself sent.
func agentStatement(query string) bool {
	return strings.HasPrefix(strings.TrimLeft(query, " \t\r\n"), statementMarker)
}

// QueryRow's per-statement deadline is the caller's: Scan reads the row after
// this returns. Same for Query.
func (c *Conn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return lossRow{Row: c.conn.QueryRow(ctx, statementMarker+sql, args...), loss: &c.loss}
}

func (c *Conn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := c.conn.Query(ctx, statementMarker+sql, args...)
	if err != nil {
		c.loss.note(err)

		return rows, err
	}

	return &lossRows{Rows: rows, loss: &c.loss}, nil
}

func (c *Conn) Close(ctx context.Context) error {
	return c.conn.Close(ctx)
}

// Lost reports whether the driver has closed the connection underneath the window: a
// terminated backend, a broken socket, or a context that expired mid-statement - pgx
// closes on all three. Read after every sample, it is what tells a lost connection
// from a failed statement, which leaves the connection open.
func (c *Conn) Lost() bool { return c.conn.IsClosed() }

// LossError is the error the driver closed the connection on; nil while it is open.
func (c *Conn) LossError() error { return c.loss.err }

func buildConfig(t Target) (*pgx.ConnConfig, error) {
	cfg, err := parseConfigWithoutEnvironment(dsn(t))
	if err != nil {
		return nil, err
	}

	// Assigned even when empty: otherwise the connection could fall back to
	// PGPASSWORD or .pgpass.
	cfg.Password = t.Password

	// Replaced wholesale, not merged: pgx can populate this from the DSN, env,
	// or a service file - assignment drops all of it without depending on
	// libpqEnv staying current.
	cfg.RuntimeParams = maps.Clone(sessionParams)

	cfg.ConnectTimeout = ConnectTimeout

	// libpq has no keyword for a name other than the host's, so it is set on the
	// parsed TLS settings: the name the certificate is checked against, and the
	// one sent to the server.
	if name := t.TLS.ServerName; name != "" {
		for _, tlsConfig := range tlsConfigs(cfg) {
			tlsConfig.ServerName = name
		}
	}

	return cfg, nil
}

// tlsConfigs is every TLS setting the connection may use: the first attempt's
// and each fallback's. None for a plaintext connection.
func tlsConfigs(cfg *pgx.ConnConfig) []*tls.Config {
	var configs []*tls.Config

	if cfg.TLSConfig != nil {
		configs = append(configs, cfg.TLSConfig)
	}

	for _, fallback := range cfg.Fallbacks {
		if fallback.TLSConfig != nil {
			configs = append(configs, fallback.TLSConfig)
		}
	}

	return configs
}

// dsn renders the target in libpq keyword/value form. The password is absent -
// buildConfig assigns it after parsing - so a logged DSN cannot expose it.
func dsn(t Target) string {
	pairs := [][2]string{
		{"host", t.Host},
		{"port", strconv.Itoa(t.Port)},
		{"dbname", t.Database},
		{"user", t.Username},
		{"sslmode", t.TLS.SSLMode()},
		{"application_name", ApplicationName},
	}

	// Always named, and empty unless verifying against a file. Left out, pgx reads
	// ~/.postgresql/root.crt, and beside sslmode=require a root certificate is a
	// request to check the chain.
	rootCert := ""
	if t.TLS.SSLMode() == "verify-full" {
		rootCert = t.TLS.CAFile
	}

	pairs = append(pairs, [2]string{"sslrootcert", rootCert})

	parts := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		parts = append(parts, pair[0]+"="+quoteDSNValue(pair[1]))
	}

	return strings.Join(parts, " ")
}

// quoteDSNValue escapes v for libpq. Host, database and user are free-form YAML.
func quoteDSNValue(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)

	b.WriteByte('\'')
	for i := 0; i < len(v); i++ {
		if c := v[i]; c == '\\' || c == '\'' {
			b.WriteByte('\\')
		}
		b.WriteByte(v[i])
	}
	b.WriteByte('\'')

	return b.String()
}

// Mirrors pgconn's unexported parseEnvSettings map (pgconn/config.go), verified
// against pgx v5.10.0 - re-check on that dependency's bump. Drift is silent,
// but a missed variable can only affect parsing, never inject a GUC:
// buildConfig replaces RuntimeParams after the parse.
var libpqEnv = []string{
	"PGHOST",
	"PGPORT",
	"PGDATABASE",
	"PGUSER",
	"PGPASSWORD",
	"PGPASSFILE",
	"PGAPPNAME",
	"PGCONNECT_TIMEOUT",
	"PGSSLMODE",
	"PGSSLKEY",
	"PGSSLCERT",
	"PGSSLSNI",
	"PGSSLROOTCERT",
	"PGSSLPASSWORD",
	"PGSSLNEGOTIATION",
	"PGTARGETSESSIONATTRS",
	"PGSERVICE",
	"PGSERVICEFILE",
	"PGTZ",
	"PGOPTIONS",
	"PGMINPROTOCOLVERSION",
	"PGMAXPROTOCOLVERSION",
	"PGCHANNELBINDING",
	"PGREQUIREAUTH",
}

var parseConfigMu sync.Mutex

// parseConfigWithoutEnvironment clears the libpq env for the parse, not just
// overrides after: PGSERVICE can't be beaten any other way, since it makes
// ParseConfig read a service file, fail if that file is missing, and inject
// settings the DSN doesn't name. Cost: a process-wide window where a sibling
// capture that execs a child passes on an environment missing the PG* vars.
func parseConfigWithoutEnvironment(dsn string) (*pgx.ConnConfig, error) {
	parseConfigMu.Lock()
	defer parseConfigMu.Unlock()

	defer clearEnv(libpqEnv)()

	return pgx.ParseConfig(dsn)
}

func clearEnv(names []string) (restore func()) {
	saved := make(map[string]string, len(names))

	for _, name := range names {
		if value, ok := os.LookupEnv(name); ok {
			saved[name] = value
			os.Unsetenv(name)
		}
	}

	return func() {
		for name, value := range saved {
			os.Setenv(name, value)
		}
	}
}

func classifyConnectError(err error) error {
	if err == nil {
		return nil
	}

	if hasSQLState(err, tooManyConnections) {
		return fmt.Errorf("%w: %w", ErrTooManyConnections, err)
	}

	return err
}

// ConnectErrorText renders a Connect failure for the artifact's connect_error
// row. A classified failure is written as the bare token the contract pins,
// not err.Error(), which would read "too_many_connections: failed to connect
// to ..." - wrong for anything matching on it.
func ConnectErrorText(err error, t Target) string {
	switch {
	case err == nil:
		return ""

	case errors.Is(err, ErrTooManyConnections):
		return ErrTooManyConnections.Error()

	default:
		return errorText(err, t.Password)
	}
}

// ConnectDetailText renders a Connect failure for the console: the error as the file
// would write it, without the token that classifies it.
func ConnectDetailText(err error, t Target) string {
	if errors.Is(err, ErrTooManyConnections) {
		err = errors.New(strings.TrimPrefix(err.Error(), ErrTooManyConnections.Error()+": "))
	}

	return errorText(err, t.Password)
}

// ConnectMessageText returns connect_message=: the server's own message beside
// too_many_connections, with its SQLSTATE, since the bare word cannot say whether the
// server, the role or the database ran out. Empty for any other refusal.
func ConnectMessageText(err error, t Target) string {
	pgErr := findSQLState(err, tooManyConnections)
	if pgErr == nil {
		return ""
	}

	return errorText(pgErr, t.Password)
}

// hasSQLState reports whether err's tree holds a *pgconn.PgError with the given
// SQLSTATE.
func hasSQLState(err error, sqlState string) bool {
	return findSQLState(err, sqlState) != nil
}

// findSQLState returns the first *pgconn.PgError in err's tree with the given
// SQLSTATE, or nil.
// Not errors.As: pgx joins one error per resolved address, and errors.As stops
// at the first PgError - on a host with both an A and AAAA record, an
// unrelated rejection from the first would mask a 53300 from the second.
func findSQLState(err error, sqlState string) *pgconn.PgError {
	if err == nil {
		return nil
	}

	if pgErr, ok := err.(*pgconn.PgError); ok && pgErr.Code == sqlState {
		return pgErr
	}

	switch unwrapper := err.(type) {
	case interface{ Unwrap() error }:
		return findSQLState(unwrapper.Unwrap(), sqlState)
	case interface{ Unwrap() []error }:
		for _, joined := range unwrapper.Unwrap() {
			if pgErr := findSQLState(joined, sqlState); pgErr != nil {
				return pgErr
			}
		}
	}

	return nil
}

// sqlState returns the first SQLSTATE in err's tree, or "" when the failure never
// reached the server. It walks the tree as findSQLState does.
func sqlState(err error) string {
	if err == nil {
		return ""
	}

	if pgErr, ok := err.(*pgconn.PgError); ok {
		return pgErr.Code
	}

	switch unwrapper := err.(type) {
	case interface{ Unwrap() error }:
		return sqlState(unwrapper.Unwrap())
	case interface{ Unwrap() []error }:
		for _, joined := range unwrapper.Unwrap() {
			if code := sqlState(joined); code != "" {
				return code
			}
		}
	}

	return ""
}
