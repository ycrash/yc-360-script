// Package dbfaults injects faults into a PostgreSQL or MySQL test server, the events a
// database capture records: deadlocks, lock waits and timeouts, errors, sessions and
// statements that carry values, statements whose values or plans the server logs, a full
// set of connection slots, and steady load. Every value it sends starts with a prefix made
// for the run (Prefix), so a test can check that none reaches the yCrash server.
//
// It is for test servers only: it logs errors, can fill every connection slot, and creates
// objects of its own, so Open and OpenMySQL refuse to run unless Options.Disposable is set.
package dbfaults

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ApplicationName is how the injector's sessions name themselves to the server.
const ApplicationName = "yc-db-faults"

// Schema holds the injector's table.
const Schema = "yc_faults"

// MissingDatabase is the database Errors logs in to, which does not exist.
const MissingDatabase = "yc_faults_missing"

const (
	// passwordRole is the role whose password Statements sets; it cannot log in.
	passwordRole = "yc_faults_role"
	// fillerRole holds the connections FillConnections opens. It is not a superuser, so
	// the server refuses it once only the reserved slots are left.
	fillerRole = "yc_faults_filler"
	// waitLimit bounds every wait for the server to reach a state the injector set up.
	waitLimit = 30 * time.Second
)

var errNotDisposable = errors.New("dbfaults: refusing to run against a server not marked disposable: " +
	"the injector logs errors, can fill every connection slot and creates objects of its own")

// Target is the server, and a user with every privilege to connect as: a superuser on
// PostgreSQL, root on MySQL.
type Target struct {
	Host string
	Port int
	// Database is the one the injector connects to: postgres when empty on PostgreSQL,
	// none on MySQL.
	Database string
	User     string
	Password string
}

// Options sets up an Injector.
type Options struct {
	// Disposable says the target is a server for testing. Open refuses to run without it.
	Disposable bool
	// Log receives a line for each event, with the time it happened; nil discards them.
	Log io.Writer
}

// Injector provokes events on one PostgreSQL server. Its methods are not safe for
// concurrent use.
type Injector struct {
	recorder

	target Target
	admin  *pgx.Conn
}

// recorder makes the values an injector plants, each starting with a prefix made for the
// run, and records them and the events the injector causes.
type recorder struct {
	prefix string
	log    io.Writer

	mu      sync.Mutex
	planted []string
}

// Open connects to target as a superuser and creates the injector's objects.
func Open(ctx context.Context, target Target, opts Options) (*Injector, error) {
	if !opts.Disposable {
		return nil, errNotDisposable
	}

	if target.Database == "" {
		target.Database = "postgres"
	}

	f := &Injector{target: target, recorder: newRecorder(opts.Log)}

	admin, err := f.connect(ctx, target.User, target.Password, target.Database)
	if err != nil {
		return nil, err
	}

	f.admin = admin

	var superuser bool
	if err := admin.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil {
		f.Close()

		return nil, fmt.Errorf("dbfaults: reading whether %s is a superuser: %w", target.User, err)
	}

	if !superuser {
		f.Close()

		return nil, fmt.Errorf("dbfaults: %s is not a superuser", target.User)
	}

	setup := []string{
		"CREATE SCHEMA IF NOT EXISTS " + Schema,
		"CREATE TABLE IF NOT EXISTS " + Schema + ".items (id int PRIMARY KEY, code text UNIQUE, note text)",
		"INSERT INTO " + Schema + ".items (id, code, note) SELECT g, 'item-' || g, '' FROM generate_series(1, 10) g " +
			"ON CONFLICT DO NOTHING",
		"DO $$ BEGIN CREATE ROLE " + passwordRole + " NOLOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$",
	}

	for _, statement := range setup {
		if _, err := admin.Exec(ctx, statement); err != nil {
			f.Close()

			return nil, fmt.Errorf("dbfaults: setting up: %s: %w", statement, err)
		}
	}

	return f, nil
}

// Close ends the injector's own session. Sessions an event holds are its own to end.
func (f *Injector) Close() {
	if f.admin != nil {
		_ = f.admin.Close(context.Background())
	}
}

// newRecorder returns a recorder with a new prefix that logs to log, or nowhere if log is nil.
func newRecorder(log io.Writer) recorder {
	if log == nil {
		log = io.Discard
	}

	return recorder{prefix: "ycplant-" + randomHex(), log: log}
}

func randomHex() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)

	return hex.EncodeToString(b)
}

// Prefix starts every value the injector plants. Checking for it finds any planted value,
// whole or in part.
func (r *recorder) Prefix() string { return r.prefix }

// Planted lists the values the injector has sent so far, in order.
func (r *recorder) Planted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.planted...)
}

// plant makes a value for one statement of event, and records it.
func (r *recorder) plant(event string) string {
	value := r.prefix + "-" + event + "-" + randomHex()

	r.mu.Lock()
	r.planted = append(r.planted, value)
	r.mu.Unlock()

	return value
}

func (r *recorder) logf(format string, args ...any) {
	fmt.Fprintf(r.log, "%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

// connect opens a session in the simple protocol, so the server logs each statement as it
// was written, values included.
func (f *Injector) connect(ctx context.Context, user, password, database string) (*pgx.Conn, error) {
	return f.connectIn(ctx, pgx.QueryExecModeSimpleProtocol, user, password, database)
}

// connectIn opens a session that sends its statements in mode.
func (f *Injector) connectIn(ctx context.Context, mode pgx.QueryExecMode, user, password, database string) (*pgx.Conn, error) {
	dsn := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, password),
		Host:   net.JoinHostPort(f.target.Host, strconv.Itoa(f.target.Port)),
		Path:   "/" + database,
		RawQuery: url.Values{
			"sslmode":          {"prefer"},
			"connect_timeout":  {"10"},
			"application_name": {ApplicationName},
		}.Encode(),
	}

	cfg, err := pgx.ParseConfig(dsn.String())
	if err != nil {
		return nil, fmt.Errorf("dbfaults: %w", err)
	}

	cfg.DefaultQueryExecMode = mode

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("dbfaults: connecting as %s to %s: %w", user, database, err)
	}

	return conn, nil
}

// session opens another session as the injector's superuser.
func (f *Injector) session(ctx context.Context) (*pgx.Conn, error) {
	return f.connect(ctx, f.target.User, f.target.Password, f.target.Database)
}

// expectCode is nil when err is the server's answer with SQLSTATE code.
func expectCode(err error, code string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == code {
		return nil
	}

	if err == nil {
		return fmt.Errorf("expected SQLSTATE %s, and the statement succeeded", code)
	}

	return fmt.Errorf("expected SQLSTATE %s: %w", code, err)
}

// waitFor checks query, which returns one boolean, until it is true.
func (f *Injector) waitFor(ctx context.Context, what, query string, args ...any) error {
	return waitUntil(ctx, what, func() (bool, error) {
		var done bool
		err := f.admin.QueryRow(ctx, query, args...).Scan(&done)

		return done, err
	})
}

// waitUntil calls check every 100ms until it reports true, for at most waitLimit.
func waitUntil(ctx context.Context, what string, check func() (bool, error)) error {
	deadline := time.Now().Add(waitLimit)

	for {
		done, err := check()
		if err != nil {
			return fmt.Errorf("dbfaults: waiting for %s: %w", what, err)
		}

		if done {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("dbfaults: %s did not happen within %s", what, waitLimit)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Deadlock makes two sessions update two rows in opposite orders, so the server ends one
// with a deadlock (40P01) and logs both statements.
func (f *Injector) Deadlock(ctx context.Context) error {
	a, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer a.Close(ctx)

	b, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer b.Close(ctx)

	update := "UPDATE " + Schema + ".items SET note = '%s' WHERE id = %d"

	for _, step := range []struct {
		conn      *pgx.Conn
		statement string
	}{
		{a, "BEGIN"},
		{b, "BEGIN"},
		{a, fmt.Sprintf(update, f.plant("deadlock"), 1)},
		{b, fmt.Sprintf(update, f.plant("deadlock"), 2)},
	} {
		if _, err := step.conn.Exec(ctx, step.statement); err != nil {
			return fmt.Errorf("dbfaults: deadlock: %s: %w", step.statement, err)
		}
	}

	waited := make(chan error, 1)

	go func() {
		_, err := a.Exec(ctx, fmt.Sprintf(update, f.plant("deadlock"), 2))
		waited <- err
	}()

	if err := f.waitFor(ctx, "the first session to wait for the second's lock",
		"SELECT count(*) > 0 FROM pg_locks WHERE pid = $1 AND NOT granted", a.PgConn().PID()); err != nil {
		return err
	}

	_, errB := b.Exec(ctx, fmt.Sprintf(update, f.plant("deadlock"), 1))
	errA := <-waited

	_, _ = a.Exec(ctx, "ROLLBACK")
	_, _ = b.Exec(ctx, "ROLLBACK")

	if expectCode(errA, "40P01") != nil && expectCode(errB, "40P01") != nil {
		return fmt.Errorf("dbfaults: deadlock: neither session was ended by one: %v; %v", errA, errB)
	}

	f.logf("deadlock: sessions %d and %d, one ended by the server", a.PgConn().PID(), b.PgConn().PID())

	return nil
}

// LockTimeout makes a session wait for a row another holds, under a 1s lock_timeout, so
// the server cancels its statement (55P03).
func (f *Injector) LockTimeout(ctx context.Context) error {
	holder, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer holder.Close(ctx)

	waiter, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer waiter.Close(ctx)

	for _, statement := range []string{"BEGIN", "UPDATE " + Schema + ".items SET note = 'held' WHERE id = 3"} {
		if _, err := holder.Exec(ctx, statement); err != nil {
			return fmt.Errorf("dbfaults: lock timeout: %s: %w", statement, err)
		}
	}

	defer func() { _, _ = holder.Exec(ctx, "ROLLBACK") }()

	if _, err := waiter.Exec(ctx, "SET lock_timeout = '1s'"); err != nil {
		return fmt.Errorf("dbfaults: lock timeout: %w", err)
	}

	_, err = waiter.Exec(ctx, fmt.Sprintf("UPDATE "+Schema+".items SET note = '%s' WHERE id = 3", f.plant("lock")))
	if err := expectCode(err, "55P03"); err != nil {
		return fmt.Errorf("dbfaults: lock timeout: %w", err)
	}

	f.logf("lock timeout: session %d", waiter.PgConn().PID())

	return nil
}

// StatementTimeout runs a statement past a 1s statement_timeout, so the server cancels
// it (57014).
func (f *Injector) StatementTimeout(ctx context.Context) error {
	s, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer s.Close(ctx)

	if _, err := s.Exec(ctx, "SET statement_timeout = '1s'"); err != nil {
		return fmt.Errorf("dbfaults: statement timeout: %w", err)
	}

	_, err = s.Exec(ctx, fmt.Sprintf("SELECT pg_sleep(3), '%s'", f.plant("statement")))
	if err := expectCode(err, "57014"); err != nil {
		return fmt.Errorf("dbfaults: statement timeout: %w", err)
	}

	f.logf("statement timeout: session %d", s.PgConn().PID())

	return nil
}

// IdleInTransactionTimeout leaves a session idle in a transaction past a 1s
// idle_in_transaction_session_timeout, so the server ends the session (FATAL 25P03).
func (f *Injector) IdleInTransactionTimeout(ctx context.Context) error {
	s, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer s.Close(ctx)

	pid := s.PgConn().PID()

	for _, statement := range []string{
		"SET idle_in_transaction_session_timeout = '1s'",
		"BEGIN",
		fmt.Sprintf("SELECT '%s'", f.plant("idle")),
	} {
		if _, err := s.Exec(ctx, statement); err != nil {
			return fmt.Errorf("dbfaults: idle-in-transaction timeout: %s: %w", statement, err)
		}
	}

	if err := f.waitFor(ctx, "the server to end the idle session",
		"SELECT NOT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1)", pid); err != nil {
		return err
	}

	f.logf("idle-in-transaction timeout: session %d", pid)

	return nil
}

// Errors logs an ERROR of four kinds, each carrying a value: a unique violation (23505), a
// division by zero (22012), a value the integer type refuses (22P02); and a FATAL login to
// MissingDatabase (3D000).
func (f *Injector) Errors(ctx context.Context) error {
	s, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer s.Close(ctx)

	code := f.plant("unique")
	insert := "INSERT INTO " + Schema + ".items (id, code) SELECT coalesce(max(id), 0) + 1, '%s' FROM " + Schema + ".items"

	if _, err := s.Exec(ctx, fmt.Sprintf(insert, code)); err != nil {
		return fmt.Errorf("dbfaults: errors: %w", err)
	}

	for _, statement := range []struct{ sql, code string }{
		{fmt.Sprintf(insert, code), "23505"},
		{fmt.Sprintf("SELECT '%s' AS note, 1 / 0", f.plant("division")), "22012"},
		{fmt.Sprintf("SELECT '%s'::int", f.plant("integer")), "22P02"},
	} {
		_, err := s.Exec(ctx, statement.sql)
		if err := expectCode(err, statement.code); err != nil {
			return fmt.Errorf("dbfaults: errors: %w", err)
		}
	}

	missing, err := f.connect(ctx, f.target.User, f.target.Password, MissingDatabase)
	if err == nil {
		missing.Close(ctx)

		return fmt.Errorf("dbfaults: errors: database %s exists", MissingDatabase)
	}

	if err := expectCode(err, "3D000"); err != nil {
		return fmt.Errorf("dbfaults: errors: %w", err)
	}

	f.logf("errors: 23505, 22012, 22P02 in session %d; FATAL 3D000 logging in to %s", s.PgConn().PID(), MissingDatabase)

	return nil
}

var markerName = regexp.MustCompile(`^[a-z0-9_]+$`)

// LogMarker logs an ERROR naming the relation yc_marker_<name>, which does not exist
// (42P01). Redaction keeps names, so the marker shows where an entry landed.
func (f *Injector) LogMarker(ctx context.Context, name string) error {
	if !markerName.MatchString(name) {
		return fmt.Errorf("dbfaults: a marker's name is lower-case letters, digits and underscores: %q", name)
	}

	_, err := f.admin.Exec(ctx, "SELECT * FROM yc_marker_"+name)
	if err := expectCode(err, "42P01"); err != nil {
		return fmt.Errorf("dbfaults: marker %s: %w", name, err)
	}

	f.logf("marker: relation yc_marker_%s", name)

	return nil
}

// RotateLog makes the logging collector start a new log file. A file name made from the
// time, as the default one, changes only from one second to the next, so it rotates again
// until pg_current_logfile() names another file.
func (f *Injector) RotateLog(ctx context.Context) error {
	var before string
	if err := f.admin.QueryRow(ctx, "SELECT coalesce(pg_current_logfile(), '')").Scan(&before); err != nil {
		return fmt.Errorf("dbfaults: reading the current log file: %w", err)
	}

	if before == "" {
		return errors.New("dbfaults: the server writes no log file: is logging_collector off?")
	}

	deadline := time.Now().Add(waitLimit)

	for {
		if _, err := f.admin.Exec(ctx, "SELECT pg_rotate_logfile()"); err != nil {
			return fmt.Errorf("dbfaults: rotating the log: %w", err)
		}

		// The collector rotates when it next wakes; within a second, or the name is the same.
		for range 10 {
			var current string
			if err := f.admin.QueryRow(ctx, "SELECT coalesce(pg_current_logfile(), '')").Scan(&current); err != nil {
				return fmt.Errorf("dbfaults: reading the current log file: %w", err)
			}

			if current != before {
				f.logf("log rotated: %s, then %s", before, current)

				return nil
			}

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("dbfaults: the server still writes %s after rotating for %s", before, waitLimit)
		}
	}
}

// HoldSession runs a statement carrying a value for d in a session of its own, and returns
// once the server shows it running. wait blocks until the statement has ended by itself,
// without a cancellation an ERROR would log, and closes the session.
func (f *Injector) HoldSession(ctx context.Context, d time.Duration) (wait func(), err error) {
	s, err := f.session(ctx)
	if err != nil {
		return nil, err
	}

	pid := s.PgConn().PID()
	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = s.Exec(ctx, fmt.Sprintf("SELECT pg_sleep(%d), '%s'", int(d.Seconds()), f.plant("session")))
		_ = s.Close(context.Background())
	}()

	if err := f.waitFor(ctx, "the held session's statement to run",
		"SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1 AND state = 'active' AND query LIKE '%pg_sleep%')",
		pid); err != nil {
		return nil, err
	}

	f.logf("session %d: a statement running for %s", pid, d)

	return func() { <-done }, nil
}

// Statements runs utility statements that carry values, which pg_stat_statements keeps as
// they were written: a table comment and a role's password. Where the extension is in the
// injector's database, it checks that they are there.
func (f *Injector) Statements(ctx context.Context) error {
	comment, password := f.plant("comment"), f.plant("password")

	for _, statement := range []string{
		fmt.Sprintf("COMMENT ON TABLE %s.items IS '%s'", Schema, comment),
		fmt.Sprintf("ALTER ROLE %s PASSWORD '%s'", passwordRole, password),
	} {
		if _, err := f.admin.Exec(ctx, statement); err != nil {
			return fmt.Errorf("dbfaults: statements: %w", err)
		}
	}

	var present bool
	if err := f.admin.QueryRow(ctx, "SELECT to_regclass('pg_stat_statements') IS NOT NULL").Scan(&present); err != nil {
		return fmt.Errorf("dbfaults: statements: %w", err)
	}

	if present {
		if err := f.waitFor(ctx, "pg_stat_statements to keep the statements",
			"SELECT count(*) = 2 FROM pg_stat_statements WHERE query LIKE '%' || $1 || '%' OR query LIKE '%' || $2 || '%'",
			comment, password); err != nil {
			return err
		}
	}

	f.logf("statements: a table comment and a role password, kept by pg_stat_statements: %t", present)

	return nil
}

// planQuery joins the injector's table to itself, a statement worth a plan, filtered on a
// value.
const planQuery = "SELECT count(*) FROM " + Schema + ".items a JOIN " + Schema + ".items b ON a.id <> b.id WHERE a.note = "

// BoundStatements runs planQuery n times in a session of its own, prepared, with a value
// bound as $1, and the server logging each execution with its parameters, cut at 1024
// characters: the record from which a capture under explain: all plans a statement with
// the values that ran.
func (f *Injector) BoundStatements(ctx context.Context, n int) error {
	s, err := f.connectIn(ctx, pgx.QueryExecModeCacheStatement, f.target.User, f.target.Password, f.target.Database)
	if err != nil {
		return err
	}
	defer s.Close(context.Background())

	for _, statement := range []string{"SET log_min_duration_statement = 0", "SET log_parameter_max_length = 1024"} {
		if _, err := s.Exec(ctx, statement); err != nil {
			return fmt.Errorf("dbfaults: bound statements: %w", err)
		}
	}

	value := f.plant("bound")

	for range n {
		if _, err := s.Exec(ctx, planQuery+"$1", value); err != nil {
			return fmt.Errorf("dbfaults: bound statements: %w", err)
		}
	}

	f.logf("bound statements: %d executions, each logged with the value bound as $1", n)

	return nil
}

// LoggedPlans runs planQuery n times, its value written into the statement, in a session
// that loads auto_explain and logs every plan, verbose, with its query identifier: the
// plans a capture under explain: logged copies.
func (f *Injector) LoggedPlans(ctx context.Context, n int) error {
	s, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer s.Close(context.Background())

	for _, statement := range []string{
		"LOAD 'auto_explain'",
		"SET auto_explain.log_min_duration = 0",
		"SET auto_explain.log_verbose = on",
	} {
		if _, err := s.Exec(ctx, statement); err != nil {
			return fmt.Errorf("dbfaults: logged plans: %w", err)
		}
	}

	value := f.plant("plan")

	for range n {
		if _, err := s.Exec(ctx, planQuery+"'"+value+"'"); err != nil {
			return fmt.Errorf("dbfaults: logged plans: %w", err)
		}
	}

	f.logf("logged plans: %d executions, each plan logged by auto_explain", n)

	return nil
}

// FillConnections opens connections as a role that is not a superuser until the server
// refuses one for want of a slot (53300), and once a second takes any slot that has freed,
// until release is called; release may be called more than once. Each refusal logs a FATAL.
// It returns how many it opened at first.
func (f *Injector) FillConnections(ctx context.Context) (release func(), opened int, err error) {
	password := f.plant("filler")

	create := fmt.Sprintf("DO $$ BEGIN CREATE ROLE %s LOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$", fillerRole)
	if _, err := f.admin.Exec(ctx, create); err != nil {
		return nil, 0, fmt.Errorf("dbfaults: connections: %w", err)
	}

	if _, err := f.admin.Exec(ctx, fmt.Sprintf("ALTER ROLE %s LOGIN PASSWORD '%s'", fillerRole, password)); err != nil {
		return nil, 0, fmt.Errorf("dbfaults: connections: %w", err)
	}

	var held []*pgx.Conn

	open := func() (bool, error) {
		conn, err := f.connect(ctx, fillerRole, password, f.target.Database)
		if err == nil {
			held = append(held, conn)

			return true, nil
		}

		if expectCode(err, "53300") == nil {
			return false, nil
		}

		return false, err
	}

	for {
		ok, err := open()
		if err != nil {
			for _, conn := range held {
				_ = conn.Close(context.Background())
			}

			return nil, 0, fmt.Errorf("dbfaults: connections: %w", err)
		}

		if !ok {
			break
		}
	}

	opened = len(held)
	if opened == 0 {
		return nil, 0, errors.New("dbfaults: connections: the server had no slot for a first connection")
	}

	stop := make(chan struct{})
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Second):
				_, _ = open()
			}
		}
	}()

	f.logf("connections: %d opened as %s, and the next refused for want of a slot", opened, fillerRole)

	var once sync.Once

	return func() {
		once.Do(func() {
			close(stop)
			<-stopped

			for _, conn := range held {
				_ = conn.Close(context.Background())
			}

			f.logf("connections: %d released", len(held))
		})
	}, opened, nil
}

// Load runs steady reads and writes from clients sessions for d. Its values are not
// planted: it is for runs by hand, measuring what a capture costs.
func (f *Injector) Load(ctx context.Context, clients int, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()

	statements := []string{
		"SELECT count(*) FROM " + Schema + ".items",
		"UPDATE " + Schema + ".items SET note = md5(random()::text) WHERE id = 1 + floor(random() * 10)::int",
		"SELECT pg_sleep(0.01)",
	}

	errs := make(chan error, clients)

	var wg sync.WaitGroup

	for range clients {
		wg.Go(func() {
			s, err := f.session(ctx)
			if err != nil {
				errs <- err

				return
			}
			defer s.Close(context.Background())

			for i := 0; ctx.Err() == nil; i++ {
				if _, err := s.Exec(ctx, statements[i%len(statements)]); err != nil && ctx.Err() == nil {
					errs <- fmt.Errorf("dbfaults: load: %w", err)

					return
				}
			}
		})
	}

	wg.Wait()
	close(errs)

	f.logf("load: %d clients for %s", clients, d)

	return <-errs
}
