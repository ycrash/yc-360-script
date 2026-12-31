package postgres

import (
	"context"
	"strings"
	"time"

	"yc-agent/internal/capture/dbcore"
)

// sameHostFactsSQL reads what the same-host check compares with this machine's
// process table. update_process_title comes from pg_settings, which every role reads.
const sameHostFactsSQL = `SELECT
    pg_backend_pid(),
    current_user::text,
    current_database()::text,
    host(inet_client_addr()),
    inet_client_port(),
    host(inet_server_addr()),
    pg_postmaster_start_time(),
    (SELECT setting FROM pg_catalog.pg_settings WHERE name = 'update_process_title')`

// Every scalar is a pointer so an unexpected NULL cannot fail the statement.
type sameHostFactsRow struct {
	backendPID         *int32
	role               *string
	database           *string
	clientAddr         *string
	clientPort         *int32
	serverAddr         *string
	postmasterStart    *time.Time
	updateProcessTitle *string
}

// dest is in sameHostFactsSQL's selection order.
func (r *sameHostFactsRow) dest() []any {
	return []any{
		&r.backendPID,
		&r.role,
		&r.database,
		&r.clientAddr,
		&r.clientPort,
		&r.serverAddr,
		&r.postmasterStart,
		&r.updateProcessTitle,
	}
}

// m3SameHost runs the full capture's same-host check in an M3 cycle, over the held
// connection.
type m3SameHost struct {
	target Target

	// inspect returns the process table to check; newProcessInspector in
	// production.
	inspect func(updateProcessTitle string) processInspector

	// logDirect reports whether the log block has the server's log open, as the
	// cycle before left it; nil when there is none.
	logDirect func() bool
}

// check reads the connection's facts and looks for its backend among this
// machine's processes.
func (h m3SameHost) check(ctx context.Context, c MonitorCycle) dbcore.SameHostCheck {
	statementCtx, cancel := statementContext(ctx)
	defer cancel()

	var row sameHostFactsRow

	start := c.Sample.Now()
	err := c.Querier.QueryRow(statementCtx, sameHostFactsSQL).Scan(row.dest()...)
	end := c.Sample.Now()

	reads := dbcore.Span{Start: start, End: end}

	if err != nil {
		// No backend to look for. The evidence is left out with it: an unread
		// server address is not one the server reported as NULL.
		return dbcore.SameHostCheck{
			Answer: dbcore.SameHostAnswer{OnDBHost: OnDBHostUnknown, Reason: hostReasonBackendPIDUnread},
			Reads:  reads,
			Err:    err,
			Status: readStatus(err),
		}
	}

	result := checkSameHost(ctx, sameHostFacts{
		backendPID:      int32Text(row.backendPID),
		role:            text(row.role),
		database:        text(row.database),
		clientAddr:      text(row.clientAddr),
		clientPort:      int32Text(row.clientPort),
		serverAddr:      text(row.serverAddr),
		postmasterStart: timeText(row.postmasterStart),
		dialedSocket:    strings.HasPrefix(h.target.Host, "/"),
		logDirect:       h.logDirect != nil && h.logDirect(),
	}, h.inspect(text(row.updateProcessTitle)))

	return dbcore.SameHostCheck{
		Answer: dbcore.SameHostAnswer{
			OnDBHost: result.verdict,
			By:       result.by,
			Evidence: strings.Join(result.evidence, ","),
			Reason:   result.reason,
		},
		Reads: reads,
	}
}
