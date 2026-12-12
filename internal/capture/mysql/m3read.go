package mysql

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"

	"yc-agent/internal/capture/dbcore"
)

// m3QueryBlock is a read of one statement, written as the rows it returns. A refused
// statement is not sent again in the run, nor an instrumented one with performance_schema off.
type m3QueryBlock struct {
	source string
	query  string

	// columns are written in this order, each taken from the result by name. A column
	// the result lacks is empty and named in unavailable=.
	columns []string

	// counted marks a read with a limit whose statement also selects rows_total, the
	// number of rows before the limit, written as rows_total= beside rows=.
	counted bool

	// instrumented marks a read of a table that performance_schema's instruments fill.
	instrumented bool

	// fields come first on the sample line, whatever the read's outcome.
	fields []dbcore.HeaderField

	// onRead, unless nil, is given the whole result of a read that succeeded.
	onRead func(c MonitorCycle, res result)
}

// Info implements dbcore.SampleBlock.
func (b m3QueryBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: b.source, NeedsConnection: true}
}

// NeedsConnection implements dbcore.ConditionalReadBlock: the block reads the connection
// only where it has no reason= to write in place of the read.
func (b m3QueryBlock) NeedsConnection(c MonitorCycle) bool {
	return skipReason(c, b.source, b.instrumented) == ""
}

// Read runs the statement and writes its rows. A refusal is written as the full
// capture writes one, status=OK with reason=permission_denied; any other failure
// writes no rows, with the statement's status and error=.
func (b m3QueryBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	if reason := skipReason(c, b.source, b.instrumented); reason != "" {
		return reasonHeader(b.fields, reason), dbcore.WriteRows(body, b.columns, nil)
	}

	res, err := read(ctx, c.Querier, c.Sample, block{query: b.query, counted: b.counted})

	header := dbcore.SampleHeader{Reads: res.reads, Status: readStatus(err), Fields: slices.Clone(b.fields)}

	var rows [][]string

	switch {
	case err != nil && permissionDenied(err):
		c.Run.MarkRefused(b.source)

		header.Status, header.Refused = dbcore.StatusOK, true
		header.Fields = append(header.Fields, kv("reason", reasonPermissionDenied), kv("error", c.Sample.ErrorText(err)))

	case err != nil:
		if b.counted {
			header.Fields = append(header.Fields, kv(rowsTotalColumn, ""))
		}

		header.Fields = append(header.Fields, kv("error", c.Sample.ErrorText(err)))

	default:
		var unavailable []string

		rows, unavailable = pickColumns(res, b.columns)

		if b.onRead != nil {
			b.onRead(c, res)
		}

		if b.counted {
			header.Fields = append(header.Fields, kv(rowsTotalColumn, strconv.FormatInt(res.total, 10)))
		}

		if len(unavailable) > 0 {
			header.Fields = append(header.Fields, kv("unavailable", strings.Join(unavailable, ",")))
		}

		if res.textCut > 0 {
			header.Fields = append(header.Fields, kv("text_cut", strconv.Itoa(res.textCut)))
		}

		header.Rows, header.Truncated = len(rows), res.truncated
	}

	return header, dbcore.WriteRows(body, b.columns, rows)
}

// skipReason is why a connected cycle does not send statement: performance_schema_off
// for an instrumented one, or permission_denied once refused in the run; else empty.
func skipReason(c MonitorCycle, statement string, instrumented bool) string {
	switch {
	case !c.Connected():
		return ""

	case instrumented && c.Sample.Engine.PerformanceSchemaOff:
		return reasonPerformanceSchemaOff

	case c.Run.Refused[statement]:
		return reasonPermissionDenied
	}

	return ""
}

// cycleValue holds a value one block reads for a later block of the same cycle, or of a
// later cycle of the same run.
type cycleValue[T any] struct {
	// run and sampleID identify the cycle: each run has its own state, and a cycle that
	// could not connect has none.
	run      *dbcore.RunState
	sampleID int

	value T
}

// inCycle returns the value set in c, or the zero value where c set none.
func (v *cycleValue[T]) inCycle(c MonitorCycle) T {
	if v.run != c.Run || v.sampleID != c.Sample.Index {
		var zero T

		return zero
	}

	return v.value
}

// lastInRun returns the value last set in c's run, or the zero value where the run set
// none.
func (v *cycleValue[T]) lastInRun(c MonitorCycle) T {
	if v.run != c.Run {
		var zero T

		return zero
	}

	return v.value
}

// set records value as the one set in c.
func (v *cycleValue[T]) set(c MonitorCycle, value T) {
	v.run, v.sampleID, v.value = c.Run, c.Sample.Index, value
}

// reasonHeader is the sample line of a block that writes reason= in place of a read:
// status=OK, no rows and no times.
func reasonHeader(fields []dbcore.HeaderField, reason string) dbcore.SampleHeader {
	return dbcore.SampleHeader{Status: dbcore.StatusOK, Fields: append(slices.Clone(fields), kv("reason", reason))}
}

// pickColumns returns each row's values under columns, found in the result by name
// whatever their case. A column the result lacks is empty, and returned as unavailable.
func pickColumns(res result, columns []string) (rows [][]string, unavailable []string) {
	at := make([]int, len(columns))

	for i, name := range columns {
		at[i] = slices.IndexFunc(res.columns, func(c string) bool { return strings.EqualFold(c, name) })
		if at[i] < 0 {
			unavailable = append(unavailable, name)
		}
	}

	rows = make([][]string, len(res.rows))

	for r, row := range res.rows {
		rows[r] = make([]string, len(columns))

		for i, j := range at {
			if j >= 0 {
				rows[r][i] = row[j]
			}
		}
	}

	return rows, unavailable
}
