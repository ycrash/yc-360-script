package mysql

import (
	"context"
	"io"
	"strings"

	"yc-agent/internal/capture/dbcore"
)

// m3OwnDigestsSource is the block's source=.
const m3OwnDigestsSource = "agent_statement_digests"

// m3OwnDigestColumns are the block's column names.
var m3OwnDigestColumns = []string{"schema_name", "digest"}

// ownDigestSQL returns the statement that reads statement's digest, passing it as a string
// literal. A doubled quote reads as one under every sql_mode; no statement on the list has a
// backslash.
func ownDigestSQL(statement string) string {
	return "SELECT STATEMENT_DIGEST('" + strings.ReplaceAll(statement, "'", "''") + "') AS digest"
}

// ownStatements returns the statements a cycle sends to a server of f's variant and
// version: the session SET of each connection, every read, the health check's, and the
// digest read itself, whose digest is the same whatever statement it quotes.
func ownStatements(f Facts) []string {
	statements := []string{sessionStatement(sessionVariables)}
	sameHost := sameHostFactsSQL

	if f.Variant == VariantMariaDB {
		// Connect sends MySQL's SET first, and MariaDB's after MariaDB refuses it.
		statements = append(statements, sessionStatement(mariadbSessionVariables))
		sameHost = mariadbSameHostFactsSQL
	}

	return append(statements,
		identifySQL,
		sameHost,
		m3ServerVariablesSQL,
		m3OwnThreadSQL,
		m3ConsumersSQL,
		m3GlobalStatusSQL,
		m3StatementTotalsSQL,
		m3InnoDBMetricsSQL,
		m3WaitInstrumentsSQL,
		m3ThreadsCountsSQL,
		monitoringUserSQL,
		healthCheckSQL,
		m3ThreadsByApplicationSQL,
		m3DigestOverflowSQL,
		m3DigestsSQL,
		replicaStatusSQL(f.Version),
		ownDigestSQL(""),
	)
}

// m3OwnDigestsBlock is the sample's agent_statement_digests block: the digest of each
// statement a cycle sends, under the connection's schema, so the server can tell them
// apart in the digest list. It applies where the held connection's own thread is
// instrumented or that is unknown. A run reads the list in each cycle until a read
// succeeds on an identified server, then writes that list in every cycle.
type m3OwnDigestsBlock struct {
	instrumented *cycleValue[string]

	// rows is the list kept for run; run is nil until a list is kept.
	run  *dbcore.RunState
	rows [][]string
}

// Info implements dbcore.SampleBlock. The digests describe the agent's own statements,
// not the database's state, so their read does not count towards samples_written.
func (*m3OwnDigestsBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: m3OwnDigestsSource, NeedsConnection: true, NotCounted: true}
}

// Applies implements dbcore.ConditionalBlock: the block is in the sample where
// agent_instrumented is YES or empty. A cycle whose server block did not run takes the
// run's last value, so a run whose thread is not instrumented never lists the block in
// blocks_not_read=.
func (b *m3OwnDigestsBlock) Applies(c MonitorCycle) bool {
	instrumented := b.instrumented.lastInRun(c)

	return instrumented == "" || instrumented == "YES"
}

// NeedsConnection implements dbcore.ConditionalReadBlock: the block reads the connection
// until a read succeeds in the run, and not where it writes a reason= in its place.
func (b *m3OwnDigestsBlock) NeedsConnection(c MonitorCycle) bool {
	return skipReason(c, m3OwnDigestsSource, true) == "" && !b.hasList(c)
}

// hasList reports whether the block holds a list read in c's run.
func (b *m3OwnDigestsBlock) hasList(c MonitorCycle) bool {
	return b.run != nil && b.run == c.Run
}

// Read writes the run's list, reading it first where no read has succeeded in the run.
// A failed read writes no rows, and the next cycle tries again. A list read where the
// server's version and variant are unknown is written but not kept, since the
// statements depend on them.
func (b *m3OwnDigestsBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	if reason := skipReason(c, m3OwnDigestsSource, true); reason != "" {
		return reasonHeader(nil, reason), dbcore.WriteRows(body, m3OwnDigestColumns, nil)
	}

	if b.hasList(c) {
		return dbcore.SampleHeader{Status: dbcore.StatusOK, Rows: len(b.rows)}, dbcore.WriteRows(body, m3OwnDigestColumns, b.rows)
	}

	rows, reads, err := readOwnDigests(ctx, c)

	header := dbcore.SampleHeader{Reads: reads, Status: readStatus(err)}
	if err != nil {
		header.Fields = []dbcore.HeaderField{kv("error", c.Sample.ErrorText(err))}

		return header, dbcore.WriteRows(body, m3OwnDigestColumns, nil)
	}

	if c.Sample.EngineVersion != "" {
		b.run, b.rows = c.Run, rows
	}

	header.Rows = len(rows)

	return header, dbcore.WriteRows(body, m3OwnDigestColumns, rows)
}

// readOwnDigests reads the digest of each of ownStatements, one statement each, and
// returns them in the list's order under the connection's schema.
func readOwnDigests(ctx context.Context, c MonitorCycle) ([][]string, dbcore.Span, error) {
	var (
		rows  [][]string
		reads dbcore.Span
	)

	for _, statement := range ownStatements(c.Sample.Engine) {
		res, err := read(ctx, c.Querier, c.Sample, block{query: ownDigestSQL(statement)})

		if reads.Start.IsZero() {
			reads.Start = res.reads.Start
		}

		reads.End = res.reads.End

		if err != nil {
			return nil, reads, err
		}

		for _, row := range res.rows {
			rows = append(rows, []string{c.Sample.Database, row[0]})
		}
	}

	return rows, reads, nil
}
