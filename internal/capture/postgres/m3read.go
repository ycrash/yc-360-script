package postgres

import (
	"context"
	"io"
	"strconv"
	"time"

	"yc-agent/internal/capture/dbcore"
)

// valueType is how a column is scanned and written.
type valueType int

const (
	// textValue is a value as text: text, name, oid, pg_lsn, and a numeric's exact
	// decimal value.
	textValue valueType = iota
	intValue
	floatValue
	boolValue
	timeValue
)

// column is one column of a read's statement.
type column struct {
	name string
	typ  valueType
}

func columnNames(columns []column) []string {
	names := make([]string, len(columns))
	for i, c := range columns {
		names[i] = c.name
	}

	return names
}

func columnTypes(columns []column) []valueType {
	types := make([]valueType, len(columns))
	for i, c := range columns {
		types[i] = c.typ
	}

	return types
}

// dest returns where a value of t is scanned; a NULL leaves it nil.
func (t valueType) dest() any {
	switch t {
	case intValue:
		return new(*int64)
	case floatValue:
		return new(*float64)
	case boolValue:
		return new(*bool)
	case timeValue:
		return new(*time.Time)
	}

	return new(*string)
}

// cellText writes a scanned value as the full capture writes it; NULL is empty.
func cellText(dest any) string {
	switch v := dest.(type) {
	case **int64:
		return int64Text(*v)
	case **float64:
		return float64Text(*v)
	case **bool:
		return boolText(*v)
	case **time.Time:
		return timeText(*v)
	case **string:
		return text(*v)
	}

	return ""
}

// readTable runs sql with args and returns each row's values as text, in the order of
// types.
func readTable(ctx context.Context, q RowQuerier, sql string, types []valueType, args ...any) ([][]string, error) {
	stmtCtx, cancel := statementContext(ctx)
	defer cancel()

	rows, err := q.Query(stmtCtx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var cells [][]string

	for rows.Next() {
		dest := make([]any, len(types))
		for i, t := range types {
			dest[i] = t.dest()
		}

		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}

		row := make([]string, len(dest))
		for i, d := range dest {
			row[i] = cellText(d)
		}

		cells = append(cells, row)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return cells, nil
}

// timed runs read, one or more statements, and widens reads to cover it.
func timed[T any](c MonitorCycle, reads *span, read func() (T, error)) (T, error) {
	start := c.Sample.Now()
	value, err := read()
	end := c.Sample.Now()

	if reads.start.IsZero() {
		reads.start = start
	}

	reads.end = end

	return value, err
}

// m3CycleFacts is what a cycle's reads learn for the reads after them. Each cycle
// starts with none, so nothing read in an earlier cycle is used.
type m3CycleFacts struct {
	captureID string
	sampleID  int

	// inRecovery is pg_is_in_recovery(); nil where the server block did not read it.
	inRecovery *bool

	extensionChecked bool
	extension        m3Extension
	extensionErr     error

	// statementsReason is the statement block's reason=: why it made no read.
	statementsReason string

	// statementsListed reports that the statement read succeeded, and listedKeys holds
	// the keys it returned.
	statementsListed bool
	listedKeys       []m3StatementKey
}

// forCycle returns c's facts, emptied when c is a new cycle.
func (f *m3CycleFacts) forCycle(c MonitorCycle) *m3CycleFacts {
	if f.captureID != c.Sample.CaptureID || f.sampleID != c.Sample.Index {
		*f = m3CycleFacts{captureID: c.Sample.CaptureID, sampleID: c.Sample.Index}
	}

	return f
}

// standby reports whether the server block read that the server is in recovery.
func (f *m3CycleFacts) standby() bool {
	return f.inRecovery != nil && *f.inRecovery
}

// extensionCheck returns the pg_stat_statements check, run once a cycle by the first
// block that asks; its time is that block's.
func (f *m3CycleFacts) extensionCheck(ctx context.Context, c MonitorCycle, reads *span) (m3Extension, error) {
	if !f.extensionChecked {
		f.extensionChecked = true
		f.extension, f.extensionErr = timed(c, reads, func() (m3Extension, error) {
			return readM3Extension(ctx, c.Querier)
		})
	}

	return f.extension, f.extensionErr
}

// m3QueryBlock is a read of one statement, written as the rows it returns.
type m3QueryBlock struct {
	source  string
	sql     string
	columns []column

	// countsPrefix is set for a read with a limit: its last column, the count before
	// the limit, is written as <countsPrefix>_total= beside <countsPrefix>_written=.
	countsPrefix string

	// standbyOnly marks a read that belongs in a standby's sample only.
	standbyOnly bool
	facts       *m3CycleFacts
}

// Info implements dbcore.SampleBlock.
func (b m3QueryBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: b.source, NeedsConnection: true}
}

// Applies implements dbcore.ConditionalBlock.
func (b m3QueryBlock) Applies(c MonitorCycle) bool {
	return !b.standbyOnly || b.facts.forCycle(c).standby()
}

// Read runs the statement and writes its rows; a failed statement writes none.
func (b m3QueryBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	var reads span

	cells, err := timed(c, &reads, func() ([][]string, error) {
		return readTable(ctx, c.Querier, b.sql, columnTypes(b.columns))
	})

	header := dbcore.SampleHeader{
		Reads:  dbcore.Span{Start: reads.start, End: reads.end},
		Status: readStatus(err),
	}

	columns := b.columns

	if b.countsPrefix != "" {
		columns = columns[:len(columns)-1]

		var written, total string

		if err == nil {
			cells, total = withoutTotal(cells)
			written = strconv.Itoa(len(cells))

			n, _ := strconv.Atoi(total)
			header.Truncated = n > len(cells)
		}

		header.Fields = []dbcore.HeaderField{
			{Key: b.countsPrefix + "_written", Value: written},
			{Key: b.countsPrefix + "_total", Value: total},
		}
	}

	if err != nil {
		header.Fields = append(header.Fields, dbcore.HeaderField{Key: "error", Value: c.Sample.ErrorText(err)})
	}

	header.Rows = len(cells)

	return header, writeRows(body, columnNames(columns), cells)
}

// withoutTotal removes each row's last value, the count of rows before the limit,
// and returns it: 0 where there are no rows.
func withoutTotal(cells [][]string) ([][]string, string) {
	total := "0"

	for i, row := range cells {
		total = row[len(row)-1]
		cells[i] = row[:len(row)-1]
	}

	return cells, total
}
