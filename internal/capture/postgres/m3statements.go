package postgres

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"

	"yc-agent/internal/capture/dbcore"
)

// m3ExtensionSQL is the full capture's extension check, made against the objects M3
// reads: the function by its signature, and the extension's own views by OID.
const m3ExtensionSQL = `WITH own AS (
    SELECT c.oid, c.relname
      FROM pg_catalog.pg_class c
      JOIN pg_catalog.pg_extension e ON c.relnamespace = e.extnamespace
     WHERE e.extname = 'pg_stat_statements'
       AND c.relname IN ('pg_stat_statements', 'pg_stat_statements_info')
)
SELECT COALESCE((SELECT n.nspname::text
                   FROM pg_catalog.pg_extension e
                   JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
                  WHERE e.extname = 'pg_stat_statements'), '') AS schema,
       COALESCE((SELECT e.extversion
                   FROM pg_catalog.pg_extension e
                  WHERE e.extname = 'pg_stat_statements'), '') AS version,
       EXISTS (SELECT 1 FROM pg_catalog.pg_settings
                WHERE name = 'pg_stat_statements.max')          AS library_loaded,
       EXISTS (SELECT 1
                 FROM pg_catalog.pg_proc p
                 JOIN pg_catalog.pg_extension e ON p.pronamespace = e.extnamespace
                WHERE e.extname = 'pg_stat_statements'
                  AND p.oid = to_regprocedure('pg_stat_statements(boolean)')::oid) AS visible,
       COALESCE((SELECT pg_catalog.has_schema_privilege(current_user, e.extnamespace, 'USAGE')
                   FROM pg_catalog.pg_extension e
                  WHERE e.extname = 'pg_stat_statements'), false) AS schema_usage,
       COALESCE(to_regclass('pg_stat_statements_info')::oid =
                (SELECT oid FROM own WHERE relname = 'pg_stat_statements_info'), false) AS has_info,
       EXISTS (
           SELECT 1
             FROM pg_catalog.pg_attribute
            WHERE attrelid = (SELECT oid FROM own WHERE relname = 'pg_stat_statements')
              AND attname = 'total_exec_time'
              AND NOT attisdropped
       )                                                        AS meets_min_version,
       (SELECT string_agg(attname, ',' ORDER BY attname)
          FROM pg_catalog.pg_attribute
         WHERE attrelid = (SELECT oid FROM own WHERE relname = 'pg_stat_statements')
           AND attname = ANY($1::text[])
           AND NOT attisdropped)                                AS optional_columns,
       COALESCE(pg_catalog.has_function_privilege(
                    to_regprocedure('pg_stat_statements(boolean)'), 'EXECUTE'), false) AS executable,
       COALESCE(pg_catalog.has_table_privilege(
                    (SELECT oid FROM own WHERE relname = 'pg_stat_statements_info'), 'SELECT'), false) AS info_readable`

// m3Extension is m3ExtensionSQL's row: the full capture's facts, and whether the role
// may call the function and read the info view.
type m3Extension struct {
	extensionFacts

	executable   bool
	infoReadable bool
}

// optional returns the optional statement columns the extension has.
func (e m3Extension) optional() []string {
	listed := text(e.optionalColumns)
	if listed == "" {
		return nil
	}

	return strings.Split(listed, ",")
}

// statementsReason returns why the statement read cannot be made; empty when it can.
func (e m3Extension) statementsReason() string {
	if reason := e.reason(); reason != "" {
		return reason
	}

	if !e.executable {
		return reasonPermissionDenied
	}

	return ""
}

// infoReason returns why the info view cannot be read; empty when it can. At 1.8,
// which predates the view, it is reasonViewAbsent.
func (e m3Extension) infoReason() string {
	if reason := e.reason(); reason != "" {
		return reason
	}

	switch {
	case !e.hasInfo:
		return reasonViewAbsent

	case !e.infoReadable:
		return reasonPermissionDenied
	}

	return ""
}

func readM3Extension(ctx context.Context, q RowQuerier) (m3Extension, error) {
	stmtCtx, cancel := statementContext(ctx)
	defer cancel()

	var ext m3Extension

	if err := q.QueryRow(stmtCtx, m3ExtensionSQL, m3OptionalStatementColumns).Scan(
		&ext.schema,
		&ext.version,
		&ext.libraryLoaded,
		&ext.visible,
		&ext.schemaUsage,
		&ext.hasInfo,
		&ext.meetsMinVersion,
		&ext.optionalColumns,
		&ext.executable,
		&ext.infoReadable,
	); err != nil {
		return m3Extension{}, err
	}

	return ext, nil
}

// m3OptionalStatementColumns are the statement block's columns that only some
// extension versions have: toplevel from 1.9, stats_since from 1.11.
var m3OptionalStatementColumns = []string{"toplevel", "stats_since"}

// m3StatementColumns head the statement block. toplevel and stats_since are empty
// where the extension lacks them, and optional_columns= says which it has.
var m3StatementColumns = []column{
	{"queryid", intValue},
	{"userid", textValue},
	{"dbid", textValue},
	{"toplevel", boolValue},
	{"calls", intValue},
	{"total_exec_time", floatValue},
	{"stats_since", timeValue},
}

// m3StatementsSQL returns the read of the 500 statements with the most time for the
// optional columns the extension has, and the columns it selects, in order.
func m3StatementsSQL(optional []string) (string, []column) {
	toplevel := slices.Contains(optional, "toplevel")

	var sql strings.Builder

	sql.WriteString("SELECT queryid, userid, dbid,\n")

	if toplevel {
		sql.WriteString("       toplevel,\n")
	}

	sql.WriteString("       calls, total_exec_time,\n")

	if slices.Contains(optional, "stats_since") {
		sql.WriteString("       stats_since,\n")
	}

	sql.WriteString(`       count(*) OVER ()                               AS statements_total
  FROM pg_stat_statements(false)
 WHERE queryid IS NOT NULL
   AND userid <> (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user)
 ORDER BY total_exec_time DESC, queryid, userid, dbid`)

	if toplevel {
		sql.WriteString(", toplevel")
	}

	sql.WriteString("\n LIMIT 500")

	selected := slices.DeleteFunc(slices.Clone(m3StatementColumns), func(c column) bool {
		return slices.Contains(m3OptionalStatementColumns, c.name) && !slices.Contains(optional, c.name)
	})

	return sql.String(), append(selected, column{"statements_total", intValue})
}

// m3HiddenStatementsSQL counts the rows the statement read leaves out for having no
// queryid: other roles' statements, to a role without pg_read_all_stats.
const m3HiddenStatementsSQL = `SELECT count(*) AS statements_hidden
  FROM pg_stat_statements(false)
 WHERE queryid IS NULL`

// m3StatementInfoBlock is the sample's pg_stat_statements_info block.
type m3StatementInfoBlock struct {
	facts *m3CycleFacts
}

// Info implements dbcore.SampleBlock.
func (m3StatementInfoBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: "pg_stat_statements_info", NeedsConnection: true}
}

// Read reads the view where the extension check allows it.
func (b m3StatementInfoBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	var reads span

	ext, err := b.facts.forCycle(c).extensionCheck(ctx, c, &reads)

	fields := []dbcore.HeaderField{{Key: "extension_version", Value: ext.version}}

	var cells [][]string

	if err == nil {
		if reason := ext.infoReason(); reason != "" {
			fields = append(fields, dbcore.HeaderField{Key: "reason", Value: reason})
		} else {
			cells, err = timed(c, &reads, func() ([][]string, error) {
				return readTable(ctx, c.Querier, infoSQL, []valueType{intValue, timeValue})
			})
		}
	}

	if err != nil {
		fields = append(fields, dbcore.HeaderField{Key: "error", Value: c.Sample.ErrorText(err)})
	}

	return dbcore.SampleHeader{
		Reads:  dbcore.Span{Start: reads.start, End: reads.end},
		Status: readStatus(err),
		Rows:   len(cells),
		Fields: fields,
	}, writeRows(body, infoColumns, cells)
}

// m3StatementsBlock is the sample's pg_stat_statements block: the 500 statements
// with the most time, whole rows every cycle.
type m3StatementsBlock struct {
	facts *m3CycleFacts
}

// Info implements dbcore.SampleBlock.
func (m3StatementsBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: "pg_stat_statements", NeedsConnection: true}
}

// statementsRead is what the statement read and the hidden count returned. A count
// is empty where its statement did not run or failed.
type statementsRead struct {
	cells                  [][]string
	written, total, hidden string
	truncated              bool

	// listed reports that the statement read succeeded, and keys are its rows' keys.
	listed bool
	keys   []m3StatementKey
}

// Read reads the statements and the count of hidden ones where the extension check
// allows it. Without a reason=, the counts are written, empty where not read. What it
// read is passed on to the text block.
func (b m3StatementsBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	var reads span

	facts := b.facts.forCycle(c)

	ext, err := facts.extensionCheck(ctx, c, &reads)

	fields := []dbcore.HeaderField{
		{Key: "extension_version", Value: ext.version},
		{Key: "extension_schema", Value: ext.schema},
		{Key: "library_loaded", Value: libraryLoadedText(ext, err)},
	}

	var reason string
	if err == nil {
		reason = ext.statementsReason()
	}

	var read statementsRead

	if reason != "" {
		facts.statementsReason = reason

		if reason == reasonNotInSearchPath {
			fields = append(fields, dbcore.HeaderField{Key: "schema_usage", Value: strconv.FormatBool(ext.schemaUsage)})
		}

		fields = append(fields, dbcore.HeaderField{Key: "reason", Value: reason})
	} else {
		if err == nil {
			read, err = b.readStatements(ctx, c, ext, &reads)
		}

		if read.listed {
			facts.statementsListed, facts.listedKeys = true, read.keys
			c.Run.ForgetTextsNotIn(keyStrings(read.keys))
		}

		fields = append(fields,
			dbcore.HeaderField{Key: "optional_columns", Value: text(ext.optionalColumns)},
			dbcore.HeaderField{Key: "statements_written", Value: read.written},
			dbcore.HeaderField{Key: "statements_total", Value: read.total},
			dbcore.HeaderField{Key: "statements_hidden", Value: read.hidden},
		)
	}

	if err != nil {
		fields = append(fields, dbcore.HeaderField{Key: "error", Value: c.Sample.ErrorText(err)})
	}

	return dbcore.SampleHeader{
		Reads:     dbcore.Span{Start: reads.start, End: reads.end},
		Status:    readStatus(err),
		Rows:      len(read.cells),
		Truncated: read.truncated,
		Fields:    fields,
	}, writeRows(body, columnNames(m3StatementColumns), read.cells)
}

// readStatements runs the statement read, then the hidden count. Rows read before
// the count failed are kept.
func (b m3StatementsBlock) readStatements(ctx context.Context, c MonitorCycle, ext m3Extension,
	reads *span,
) (statementsRead, error) {
	sql, selected := m3StatementsSQL(ext.optional())

	rows, err := timed(c, reads, func() ([][]string, error) {
		return readTable(ctx, c.Querier, sql, columnTypes(selected))
	})
	if err != nil {
		return statementsRead{}, err
	}

	read := statementsRead{listed: true}

	rows, read.total = withoutTotal(rows)
	read.cells = m3StatementCells(rows, selected[:len(selected)-1])
	read.written = strconv.Itoa(len(read.cells))

	for _, row := range read.cells {
		read.keys = append(read.keys, m3StatementKey{queryID: row[0], userID: row[1], dbID: row[2], toplevel: row[3]})
	}

	total, _ := strconv.Atoi(read.total)
	read.truncated = total > len(read.cells)

	hidden, err := timed(c, reads, func() ([][]string, error) {
		return readTable(ctx, c.Querier, m3HiddenStatementsSQL, []valueType{intValue})
	})
	if err == nil && len(hidden) == 1 {
		read.hidden = hidden[0][0]
	}

	return read, err
}

// m3StatementCells places each row's values under the block's columns, leaving a
// column the statement did not select empty.
func m3StatementCells(rows [][]string, selected []column) [][]string {
	cells := make([][]string, len(rows))

	for i, row := range rows {
		values := make(map[string]string, len(row))
		for j, c := range selected {
			values[c.name] = row[j]
		}

		cells[i] = make([]string, len(m3StatementColumns))
		for j, c := range m3StatementColumns {
			cells[i][j] = values[c.name]
		}
	}

	return cells
}

// libraryLoadedText is library_loaded=, empty where the check did not run.
func libraryLoadedText(ext m3Extension, err error) string {
	if err != nil {
		return ""
	}

	return strconv.FormatBool(ext.libraryLoaded)
}
