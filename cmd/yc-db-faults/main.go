// Command yc-db-faults injects faults into a PostgreSQL test server, the events a database
// capture records, for runs by hand. Run yc-db-faults -h for its flags and events.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"yc-agent/internal/dbfaults"
)

// passwordVariable holds the superuser's password, which never goes on the command line.
const passwordVariable = "YC_FAULTS_PASSWORD"

const usageHeader = `Usage: yc-db-faults [flags] -disposable event...

Injects faults into a PostgreSQL test server, the events a database capture records,
in the order they are given. Every value it sends starts with a prefix made for the run; with
-secrets-out it writes them to a file that yc-fake-server's -secrets-file reads, so a
capture that sends one is a violation. The superuser's password is read from
` + passwordVariable + `.

Events:
  deadlock            two sessions update two rows in opposite orders (40P01)
  lock-timeout        a statement waits past a 1s lock_timeout (55P03)
  statement-timeout   a statement runs past a 1s statement_timeout (57014)
  idle-timeout        a session idles in a transaction past 1s (FATAL 25P03)
  timeouts            the three timeouts
  errors              a unique violation, a division by zero, a value the integer type
                      refuses, and a FATAL login to a database that does not exist
  statements          a table comment and a role password, kept by pg_stat_statements
  incident            deadlock, timeouts, errors and statements
  marker=NAME         an ERROR naming the relation yc_marker_NAME, to find in a capture
  rotate              the logging collector starts a new log file
  session=DURATION    a session runs a statement carrying a value for DURATION
  bound=N             a statement runs N times with a value bound as $1, each execution
                      logged with its parameters (explain: all plans it with that value)
  plans=N             a statement carrying a value runs N times, auto_explain logging
                      each plan (explain: logged copies them)
  fill=DURATION       connections fill every slot a non-superuser may take, for DURATION
  load=CLIENTSxDURATION  steady reads and writes, e.g. load=4x10m
  sleep=DURATION      waits

Flags:
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)

	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("yc-db-faults", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usageHeader)
		fs.PrintDefaults()
	}

	target := dbfaults.Target{Password: os.Getenv(passwordVariable)}

	fs.StringVar(&target.Host, "host", "127.0.0.1", "the server's `host`")
	fs.IntVar(&target.Port, "port", 5432, "the server's `port`")
	fs.StringVar(&target.Database, "database", "postgres", "the `database` the injector's objects go in")
	fs.StringVar(&target.User, "user", "postgres", "a superuser to connect as")
	disposable := fs.Bool("disposable", false, "confirms the server is for testing: the injector logs FATAL entries, "+
		"can fill every connection slot and creates objects of its own")
	secretsOut := fs.String("secrets-out", "", "a `file` to write the run's prefix and planted values to, one per line")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		return 2
	}

	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, "yc-db-faults: name at least one event; -h lists them")

		return 2
	}

	f, err := dbfaults.Open(ctx, target, dbfaults.Options{Disposable: *disposable, Log: stdout})
	if err != nil {
		fmt.Fprintln(stderr, err)

		return 1
	}
	defer f.Close()

	fmt.Fprintf(stdout, "planted values start with %s\n", f.Prefix())

	err = runEvents(ctx, f, fs.Args())

	if *secretsOut != "" {
		lines := append([]string{f.Prefix()}, f.Planted()...)
		if werr := os.WriteFile(*secretsOut, []byte(strings.Join(lines, "\n")+"\n"), 0o600); werr != nil {
			fmt.Fprintln(stderr, "yc-db-faults: -secrets-out:", werr)

			return 1
		}
	}

	if err != nil {
		fmt.Fprintln(stderr, err)

		return 1
	}

	return 0
}

func runEvents(ctx context.Context, f *dbfaults.Injector, events []string) error {
	for _, event := range events {
		name, value, _ := strings.Cut(event, "=")

		var err error

		switch name {
		case "deadlock":
			err = f.Deadlock(ctx)
		case "lock-timeout":
			err = f.LockTimeout(ctx)
		case "statement-timeout":
			err = f.StatementTimeout(ctx)
		case "idle-timeout":
			err = f.IdleInTransactionTimeout(ctx)
		case "timeouts":
			err = timeouts(ctx, f)
		case "errors":
			err = f.Errors(ctx)
		case "statements":
			err = f.Statements(ctx)
		case "incident":
			err = incident(ctx, f)
		case "marker":
			err = f.LogMarker(ctx, value)
		case "rotate":
			err = f.RotateLog(ctx)
		case "session":
			err = forDuration(value, func(d time.Duration) error {
				wait, err := f.HoldSession(ctx, d)
				if err == nil {
					wait()
				}

				return err
			})
		case "bound":
			err = times(value, func(n int) error { return f.BoundStatements(ctx, n) })
		case "plans":
			err = times(value, func(n int) error { return f.LoggedPlans(ctx, n) })
		case "fill":
			err = forDuration(value, func(d time.Duration) error {
				release, _, err := f.FillConnections(ctx)
				if err != nil {
					return err
				}
				defer release()

				return sleep(ctx, d)
			})
		case "load":
			err = load(ctx, f, value)
		case "sleep":
			err = forDuration(value, func(d time.Duration) error { return sleep(ctx, d) })
		default:
			err = fmt.Errorf("unknown event %q; -h lists them", event)
		}

		if err != nil {
			return fmt.Errorf("%s: %w", event, err)
		}
	}

	return nil
}

// times runs event with the count value gives, a whole number above zero.
func times(value string, event func(n int) error) error {
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return fmt.Errorf("%q is not a count of executions, such as 40", value)
	}

	return event(n)
}

func timeouts(ctx context.Context, f *dbfaults.Injector) error {
	for _, event := range []func(context.Context) error{f.StatementTimeout, f.LockTimeout, f.IdleInTransactionTimeout} {
		if err := event(ctx); err != nil {
			return err
		}
	}

	return nil
}

func incident(ctx context.Context, f *dbfaults.Injector) error {
	for _, event := range []func(context.Context) error{f.Deadlock, func(ctx context.Context) error {
		return timeouts(ctx, f)
	}, f.Errors, f.Statements} {
		if err := event(ctx); err != nil {
			return err
		}
	}

	return nil
}

func load(ctx context.Context, f *dbfaults.Injector, value string) error {
	clients, duration, ok := strings.Cut(value, "x")
	if !ok {
		return errors.New("write load=CLIENTSxDURATION, e.g. load=4x10m")
	}

	n, err := strconv.Atoi(clients)
	if err != nil || n < 1 {
		return fmt.Errorf("the number of clients %q is not a positive number", clients)
	}

	return forDuration(duration, func(d time.Duration) error { return f.Load(ctx, n, d) })
}

func forDuration(value string, f func(time.Duration) error) error {
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return fmt.Errorf("%q is not a duration such as 30s or 2m", value)
	}

	return f(d)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
