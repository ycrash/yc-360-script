package mysql

import (
	"context"
	"io"
	"path/filepath"
	"strings"

	"yc-agent/internal/capture/dbcore"
)

// m3ServerVariablesSQL reads the server's variables the server block writes. Any user
// may read them, with performance_schema off too.
const m3ServerVariablesSQL = `SELECT VARIABLE_NAME, VARIABLE_VALUE
  FROM performance_schema.global_variables
 WHERE VARIABLE_NAME IN ('version', 'max_connections', 'read_only', 'datadir', 'log_error',
                         'log_error_services', 'log_bin_basename', 'performance_schema', 'server_uuid')`

// m3ServerVariables are the variables m3ServerVariablesSQL asks for, in the block's
// order.
var m3ServerVariables = []string{
	"version",
	"max_connections",
	"read_only",
	"datadir",
	"log_error",
	"log_error_services",
	"log_bin_basename",
	"performance_schema",
	"server_uuid",
}

// m3OwnThreadSQL reads whether the held connection's own thread is instrumented,
// written as agent_instrumented; no row where performance_schema has no thread for it.
const m3OwnThreadSQL = `SELECT INSTRUMENTED AS agent_instrumented
  FROM performance_schema.threads
 WHERE PROCESSLIST_ID = CONNECTION_ID()`

// m3ConsumersSQL reads the consumers the session counts and the statement blocks rest
// on.
const m3ConsumersSQL = `SELECT NAME, ENABLED
  FROM performance_schema.setup_consumers
 WHERE NAME IN ('global_instrumentation', 'thread_instrumentation', 'events_waits_current', 'statements_digest')`

// m3Consumers are the consumers m3ConsumersSQL asks for, in the block's order.
var m3Consumers = []string{"global_instrumentation", "thread_instrumentation", "events_waits_current", "statements_digest"}

// The server block's statements in RunState.Refused.
const (
	serverVariablesStatement = "my_metadata_server/variables"
	ownThreadStatement       = "my_metadata_server/own_thread"
	consumersStatement       = "my_metadata_server/consumers"
)

// m3ServerBlock is the sample's my_metadata_server block, one key a row, from three
// statements. It sets the directories host_volumes measures and the variables that give
// the error log's path, and passes agent_instrumented to the agent_statement_digests block.
type m3ServerBlock struct {
	directories  *dbcore.VolumeDirectories
	errorLog     *errorLogSettings
	instrumented *cycleValue[string]
}

// m3ServerStatement is one of the server block's statements.
type m3ServerStatement struct {
	key          string
	query        string
	instrumented bool
}

var m3ServerStatements = []m3ServerStatement{
	{key: serverVariablesStatement, query: m3ServerVariablesSQL},
	{key: ownThreadStatement, query: m3OwnThreadSQL, instrumented: true},
	{key: consumersStatement, query: m3ConsumersSQL, instrumented: true},
}

// Info implements dbcore.SampleBlock.
func (m3ServerBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: "my_metadata_server", NeedsConnection: true}
}

// NeedsConnection implements dbcore.ConditionalReadBlock: the block reads the connection
// where the cycle sends any of its statements.
func (m3ServerBlock) NeedsConnection(c MonitorCycle) bool {
	for _, st := range m3ServerStatements {
		if skipReason(c, st.key, st.instrumented) == "" {
			return true
		}
	}

	return false
}

// m3ServerRead is what the server block's statements returned.
type m3ServerRead struct {
	reads dbcore.Span

	// rows holds each statement's rows by its key; none for a statement not sent,
	// refused or failed.
	rows map[string][][]string

	// refused reports that a statement was refused, in this cycle or earlier in the
	// run, and refusal is this cycle's first refusal.
	refused bool
	refusal error

	// failure is the failed statement's error, which stopped the block.
	failure error
}

// Read runs the three statements in order, writing every key, empty where not read. A
// refusal leaves its keys empty and goes on; any other failure stops the block.
func (b m3ServerBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	r := b.read(ctx, c)

	_, variablesRead := r.rows[serverVariablesStatement]

	switch {
	case variablesRead:
		variables := r.rows[serverVariablesStatement]
		b.directories.Set(volumeDirectories(variables))

		values := namedValues(variables)
		b.errorLog.set(values["log_error"], values["datadir"], values["log_error_services"])

	case c.Run.Refused[serverVariablesStatement]:
		b.directories.Set(nil)
	}

	header := dbcore.SampleHeader{Reads: r.reads, Status: readStatus(r.failure), Refused: r.refused && len(r.rows) == 0}

	if r.refused {
		header.Fields = append(header.Fields, kv("reason", reasonPermissionDenied))
	}

	switch {
	case r.failure != nil:
		header.Fields = append(header.Fields, kv("error", c.Sample.ErrorText(r.failure)))

	case r.refusal != nil:
		header.Fields = append(header.Fields, kv("error", c.Sample.ErrorText(r.refusal)))
	}

	b.instrumented.set(c, ownThreadInstrumented(r.rows))

	fields := m3ServerFields(r.rows)
	header.Rows = len(fields)

	return header, dbcore.WriteKeyValueBody(body, fields)
}

func (b m3ServerBlock) read(ctx context.Context, c MonitorCycle) m3ServerRead {
	r := m3ServerRead{rows: map[string][][]string{}}

	for _, st := range m3ServerStatements {
		switch skipReason(c, st.key, st.instrumented) {
		case reasonPermissionDenied:
			r.refused = true

			continue

		case reasonPerformanceSchemaOff:
			continue
		}

		res, err := read(ctx, c.Querier, c.Sample, block{query: st.query})

		if r.reads.Start.IsZero() {
			r.reads.Start = res.reads.Start
		}

		r.reads.End = res.reads.End

		switch {
		case err != nil && permissionDenied(err):
			c.Run.MarkRefused(st.key)

			r.refused = true

			if r.refusal == nil {
				r.refusal = err
			}

		case err != nil:
			r.failure = err

			return r

		default:
			r.rows[st.key] = res.rows
		}
	}

	return r
}

// m3ServerFields are the block's rows: the variables by name, agent_instrumented as
// the server's word, and each consumer as <name>_consumer, yes or no.
func m3ServerFields(rows map[string][][]string) []dbcore.Field {
	variables := namedValues(rows[serverVariablesStatement])
	consumers := namedValues(rows[consumersStatement])
	instrumented := ownThreadInstrumented(rows)

	fields := make([]dbcore.Field, 0, len(m3ServerVariables)+1+len(m3Consumers))

	for _, name := range m3ServerVariables {
		fields = append(fields, dbcore.Field{Key: name, Value: variables[name]})
	}

	fields = append(fields, dbcore.Field{Key: "agent_instrumented", Value: instrumented})

	for _, name := range m3Consumers {
		fields = append(fields, dbcore.Field{Key: name + "_consumer", Value: strings.ToLower(consumers[name])})
	}

	return fields
}

// ownThreadInstrumented returns agent_instrumented as the server writes it, YES or NO;
// empty where the statement was not read or returned no row.
func ownThreadInstrumented(rows map[string][][]string) string {
	if thread := rows[ownThreadStatement]; len(thread) > 0 && len(thread[0]) > 0 {
		return thread[0][0]
	}

	return ""
}

// namedValues maps each name,value row to its value, by the name in lower case.
func namedValues(rows [][]string) map[string]string {
	values := make(map[string]string, len(rows))

	for _, row := range rows {
		if len(row) == 2 {
			values[strings.ToLower(row[0])] = row[1]
		}
	}

	return values
}

// volumeDirectories are the data directory and, where binary logging is on, the binary
// log's, as the variables name them; none where datadir is empty.
func volumeDirectories(variables [][]string) []dbcore.VolumeDirectory {
	values := namedValues(variables)

	datadir := values["datadir"]
	if datadir == "" {
		return nil
	}

	directories := []dbcore.VolumeDirectory{{Name: "datadir", Path: filepath.Clean(datadir)}}

	if base := values["log_bin_basename"]; base != "" {
		directories = append(directories, dbcore.VolumeDirectory{Name: "binary_log", Path: filepath.Dir(base)})
	}

	return directories
}
