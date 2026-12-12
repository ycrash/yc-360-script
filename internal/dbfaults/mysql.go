package dbfaults

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

// The MySQL error numbers the events cause.
const (
	errTooManyConnections = 1040
	errDuplicateEntry     = 1062
	errLockWaitTimeout    = 1205
	errDeadlock           = 1213
)

// eventErrorCode is the error log's code for an event the event scheduler could not run.
const eventErrorCode = "MY-010045"

// MySQLInjector provokes events on one MySQL server. Its methods are not safe for
// concurrent use.
type MySQLInjector struct {
	recorder

	target Target
	admin  *sql.DB
	// sessions opens a new connection for each Conn and closes it when the Conn is closed.
	sessions *sql.DB
}

// OpenMySQL connects to target as a user with every privilege, such as root, creates the
// injector's database and table, and turns the event scheduler on.
func OpenMySQL(ctx context.Context, target Target, opts Options) (*MySQLInjector, error) {
	if !opts.Disposable {
		return nil, errNotDisposable
	}

	f := &MySQLInjector{target: target, recorder: newRecorder(opts.Log)}

	var err error
	if f.admin, err = f.open(target.User, target.Password); err != nil {
		return nil, err
	}

	if f.sessions, err = f.open(target.User, target.Password); err != nil {
		f.Close()

		return nil, err
	}

	f.sessions.SetMaxIdleConns(0)

	rows := make([]string, 10)
	for i := range rows {
		rows[i] = fmt.Sprintf("(%d, 'item-%d', '')", i+1, i+1)
	}

	setup := []string{
		"CREATE DATABASE IF NOT EXISTS " + Schema,
		"CREATE TABLE IF NOT EXISTS " + Schema + ".items (id INT PRIMARY KEY, code VARCHAR(100) UNIQUE, note VARCHAR(200))",
		"INSERT IGNORE INTO " + Schema + ".items (id, code, note) VALUES " + strings.Join(rows, ", "),
		"SET GLOBAL event_scheduler = ON",
	}

	for _, statement := range setup {
		if _, err := f.admin.ExecContext(ctx, statement); err != nil {
			f.Close()

			return nil, fmt.Errorf("dbfaults: setting up: %s: %w", statement, err)
		}
	}

	return f, nil
}

// open returns a pool of connections as user.
func (f *MySQLInjector) open(user, password string) (*sql.DB, error) {
	cfg := gomysql.NewConfig()
	cfg.User, cfg.Passwd = user, password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(f.target.Host, strconv.Itoa(f.target.Port))
	cfg.DBName = f.target.Database
	cfg.TLSConfig = "preferred"
	cfg.Timeout = 10 * time.Second
	cfg.ConnectionAttributes = "program_name:" + ApplicationName

	connector, err := gomysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("dbfaults: %w", err)
	}

	return sql.OpenDB(connector), nil
}

// Close ends the injector's own sessions. Sessions an event holds are its own to end.
func (f *MySQLInjector) Close() {
	for _, db := range []*sql.DB{f.admin, f.sessions} {
		if db != nil {
			_ = db.Close()
		}
	}
}

// session opens a session of its own as the injector's user, and returns it with its
// connection id.
func (f *MySQLInjector) session(ctx context.Context) (conn *sql.Conn, id int64, err error) {
	conn, err = f.sessions.Conn(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("dbfaults: connecting as %s: %w", f.target.User, err)
	}

	if err := conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id); err != nil {
		conn.Close()

		return nil, 0, fmt.Errorf("dbfaults: reading the session's id: %w", err)
	}

	return conn, id, nil
}

// expectErrorNumber returns nil when err is the server's answer with error number.
func expectErrorNumber(err error, number uint16) error {
	var myErr *gomysql.MySQLError
	if errors.As(err, &myErr) && myErr.Number == number {
		return nil
	}

	if err == nil {
		return fmt.Errorf("expected error %d, and the statement succeeded", number)
	}

	return fmt.Errorf("expected error %d: %w", number, err)
}

// waitFor checks query, which returns one boolean, until it is true.
func (f *MySQLInjector) waitFor(ctx context.Context, what, query string, args ...any) error {
	return waitUntil(ctx, what, func() (bool, error) {
		var done bool
		err := f.admin.QueryRowContext(ctx, query, args...).Scan(&done)

		return done, err
	})
}

// waitForLockWait waits until the server shows the session id waiting for a row lock.
func (f *MySQLInjector) waitForLockWait(ctx context.Context, what string, id int64) error {
	return f.waitFor(ctx, what,
		"SELECT COUNT(*) > 0 FROM information_schema.INNODB_TRX WHERE trx_mysql_thread_id = ? AND trx_state = 'LOCK WAIT'", id)
}

// updateItem is a statement that writes a planted value into one row of the injector's table.
const updateItem = "UPDATE " + Schema + ".items SET note = '%s' WHERE id = %d"

// Deadlock makes two sessions update two rows in opposite orders, so the server ends one
// with a deadlock (1213) and, with innodb_print_all_deadlocks on, logs both statements.
func (f *MySQLInjector) Deadlock(ctx context.Context) error {
	a, idA, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer a.Close()

	b, idB, err := f.session(ctx)
	if err != nil {
		return err
	}
	defer b.Close()

	for _, step := range []struct {
		conn      *sql.Conn
		statement string
	}{
		{a, "BEGIN"},
		{b, "BEGIN"},
		{a, fmt.Sprintf(updateItem, f.plant("deadlock"), 1)},
		{b, fmt.Sprintf(updateItem, f.plant("deadlock"), 2)},
	} {
		if _, err := step.conn.ExecContext(ctx, step.statement); err != nil {
			return fmt.Errorf("dbfaults: deadlock: %s: %w", step.statement, err)
		}
	}

	waited := make(chan error, 1)

	go func() {
		_, err := a.ExecContext(ctx, fmt.Sprintf(updateItem, f.plant("deadlock"), 2))
		waited <- err
	}()

	if err := f.waitForLockWait(ctx, "the first session to wait for the second's lock", idA); err != nil {
		return err
	}

	_, errB := b.ExecContext(ctx, fmt.Sprintf(updateItem, f.plant("deadlock"), 1))
	errA := <-waited

	_, _ = a.ExecContext(ctx, "ROLLBACK")
	_, _ = b.ExecContext(ctx, "ROLLBACK")

	if expectErrorNumber(errA, errDeadlock) != nil && expectErrorNumber(errB, errDeadlock) != nil {
		return fmt.Errorf("dbfaults: deadlock: neither session was ended by one: %v; %v", errA, errB)
	}

	f.logf("deadlock: sessions %d and %d, one ended by the server", idA, idB)

	return nil
}

// LockWait makes a session wait for a row another holds, under an innodb_lock_wait_timeout
// of d in whole seconds, so that the server ends its statement (1205). It returns once the
// server shows the wait; wait returns once the statement has ended, nil when the server
// ended it for its timeout.
func (f *MySQLInjector) LockWait(ctx context.Context, d time.Duration) (wait func() error, err error) {
	holder, _, err := f.session(ctx)
	if err != nil {
		return nil, err
	}

	waiter, id, err := f.session(ctx)
	if err != nil {
		holder.Close()

		return nil, err
	}

	closeSessions := func() {
		_, _ = holder.ExecContext(ctx, "ROLLBACK")
		holder.Close()
		waiter.Close()
	}

	seconds := int((d + time.Second - 1) / time.Second)

	for _, step := range []struct {
		conn      *sql.Conn
		statement string
	}{
		{holder, "BEGIN"},
		{holder, fmt.Sprintf(updateItem, f.plant("lock"), 3)},
		{waiter, fmt.Sprintf("SET SESSION innodb_lock_wait_timeout = %d", seconds)},
	} {
		if _, err := step.conn.ExecContext(ctx, step.statement); err != nil {
			closeSessions()

			return nil, fmt.Errorf("dbfaults: lock wait: %s: %w", step.statement, err)
		}
	}

	waited := make(chan error, 1)

	go func() {
		_, err := waiter.ExecContext(ctx, fmt.Sprintf(updateItem, f.plant("lock"), 3))
		waited <- err
	}()

	if err := f.waitForLockWait(ctx, "the session to wait for the row", id); err != nil {
		holder.Close()
		<-waited
		waiter.Close()

		return nil, err
	}

	f.logf("lock wait: session %d, for %ds", id, seconds)

	return func() error {
		err := <-waited
		closeSessions()

		if err := expectErrorNumber(err, errLockWaitTimeout); err != nil {
			return fmt.Errorf("dbfaults: lock wait: %w", err)
		}

		f.logf("lock wait: session %d ended by the server", id)

		return nil
	}, nil
}

// FillConnections opens connections as a user without CONNECTION_ADMIN until the server
// refuses one for want of a slot (1040), and once a second takes any slot that has freed,
// until release is called; release may be called more than once. It returns how many it
// opened at first.
func (f *MySQLInjector) FillConnections(ctx context.Context) (release func(), opened int, err error) {
	password := f.plant("filler")

	for _, statement := range []string{
		fmt.Sprintf("CREATE USER IF NOT EXISTS %s IDENTIFIED BY '%s'", fillerRole, password),
		fmt.Sprintf("ALTER USER %s IDENTIFIED BY '%s'", fillerRole, password),
	} {
		if _, err := f.admin.ExecContext(ctx, statement); err != nil {
			return nil, 0, fmt.Errorf("dbfaults: connections: %w", err)
		}
	}

	filler, err := f.open(fillerRole, password)
	if err != nil {
		return nil, 0, err
	}

	// Each Conn is a connection of its own, closed when the Conn is.
	filler.SetMaxIdleConns(0)

	var held []*sql.Conn

	openOne := func() (bool, error) {
		conn, err := filler.Conn(ctx)
		if err == nil {
			held = append(held, conn)

			return true, nil
		}

		if expectErrorNumber(err, errTooManyConnections) == nil {
			return false, nil
		}

		return false, err
	}

	closeAll := func() {
		for _, conn := range held {
			_ = conn.Close()
		}

		_ = filler.Close()
	}

	for {
		ok, err := openOne()
		if err != nil {
			closeAll()

			return nil, 0, fmt.Errorf("dbfaults: connections: %w", err)
		}

		if !ok {
			break
		}
	}

	opened = len(held)
	if opened == 0 {
		closeAll()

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
				_, _ = openOne()
			}
		}
	}()

	f.logf("connections: %d opened as %s, and the next refused for want of a slot", opened, fillerRole)

	var once sync.Once

	return func() {
		once.Do(func() {
			close(stop)
			<-stopped
			closeAll()

			f.logf("connections: %d released", len(held))
		})
	}, opened, nil
}

// EventError makes the event scheduler run an event named name that inserts a planted
// value the table already holds (1062), so that the server logs an [ERROR] carrying the
// value (MY-010045). Redaction keeps names, so the event's name shows where the entry
// landed. It returns once the server has logged the entry.
func (f *MySQLInjector) EventError(ctx context.Context, name string) error {
	if !markerName.MatchString(name) {
		return fmt.Errorf("dbfaults: an event's name is lower-case letters, digits and underscores: %q", name)
	}

	code := f.plant("event")
	insert := fmt.Sprintf("INSERT INTO %s.items (id, code) SELECT COALESCE(MAX(id), 0) + 1, '%s' FROM %s.items",
		Schema, code, Schema)

	for _, statement := range []string{
		insert,
		fmt.Sprintf("CREATE EVENT %s.%s ON SCHEDULE AT CURRENT_TIMESTAMP ON COMPLETION NOT PRESERVE DO %s",
			Schema, name, insert),
	} {
		if _, err := f.admin.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("dbfaults: event %s: %s: %w", name, statement, err)
		}
	}

	// The server's own copy of its error log holds the entry with the duplicate's message.
	err := f.waitFor(ctx, "the event's error in the log",
		"SELECT COUNT(*) > 0 FROM performance_schema.error_log WHERE ERROR_CODE = ? AND INSTR(DATA, ?) > 0",
		eventErrorCode, fmt.Sprintf("Duplicate entry '%s'", code))
	if err != nil {
		return fmt.Errorf("dbfaults: event %s: %w", name, err)
	}

	f.logf("event %s: error %d logged as %s", name, errDuplicateEntry, eventErrorCode)

	return nil
}
