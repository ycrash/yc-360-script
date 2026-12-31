package postgres

import (
	"context"
	"io"
	"slices"
	"strconv"

	"yc-agent/internal/capture/dbcore"
)

// m3TextsSQL reads the text of each statement whose key is in the arrays. Reading
// text loads the whole query-text file, whatever the WHERE clause keeps.
const m3TextsSQL = `SELECT queryid, userid, dbid, toplevel, query
  FROM pg_stat_statements(true)
 WHERE (queryid, userid, dbid, toplevel) IN
       (SELECT * FROM unnest($1::bigint[], $2::oid[], $3::oid[], $4::bool[]))`

// m3ThreePartTextsSQL is m3TextsSQL at extension 1.8, whose key has no toplevel.
const m3ThreePartTextsSQL = `SELECT queryid, userid, dbid, query
  FROM pg_stat_statements(true)
 WHERE (queryid, userid, dbid) IN
       (SELECT * FROM unnest($1::bigint[], $2::oid[], $3::oid[]))`

// m3MaxQueryText is where M3 cuts a statement's text, in runes.
const m3MaxQueryText = 1000

// reasonBackingOff is reason= on the text block during the delay after a failed read.
const reasonBackingOff = "backing_off"

// m3TextColumns head the text block; toplevel is empty at 1.8.
var m3TextColumns = []string{"queryid", "userid", "dbid", "toplevel", "query"}

// m3TextQuery is the query's index in a text block's row.
const m3TextQuery = 4

// m3StatementKey is a statement's key as the statement block writes it; toplevel is
// empty at 1.8, where the key has three parts.
type m3StatementKey struct {
	queryID, userID, dbID, toplevel string
}

// String returns the key as the run state holds it.
func (k m3StatementKey) String() string {
	return k.queryID + "/" + k.userID + "/" + k.dbID + "/" + k.toplevel
}

// keyStrings returns each key as the run state holds it.
func keyStrings(keys []m3StatementKey) []string {
	strs := make([]string, len(keys))
	for i, key := range keys {
		strs[i] = key.String()
	}

	return strs
}

// m3TextsBlock is the sample's pg_stat_statements_text block: the text of each
// listed statement whose text the server does not have yet in this run.
type m3TextsBlock struct {
	facts *m3CycleFacts

	// sent are the keys whose text the last read carried, acknowledged in the run
	// once that sample's upload is answered 200.
	sent []string
}

// Info implements dbcore.SampleBlock.
func (*m3TextsBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: "pg_stat_statements_text", NeedsConnection: true}
}

// Applies implements dbcore.ConditionalBlock: the block is in the sample where the
// statement block has a reason=, or where a listed statement's text is pending.
func (b *m3TextsBlock) Applies(c MonitorCycle) bool {
	return b.facts.forCycle(c).statementsReason != "" || len(b.pending(c)) > 0
}

// NeedsConnection implements dbcore.ConditionalReadBlock: the block reads the connection
// only where it writes no reason= in place of the texts.
func (b *m3TextsBlock) NeedsConnection(c MonitorCycle) bool {
	return b.reasonFields(c) == nil
}

// reasonFields returns the keys the block writes in place of reading the texts: the
// statement block's reason=, or backing_off during the delay after a failed read.
// None where it reads them.
func (b *m3TextsBlock) reasonFields(c MonitorCycle) []dbcore.HeaderField {
	if reason := b.facts.forCycle(c).statementsReason; reason != "" {
		return []dbcore.HeaderField{{Key: "reason", Value: reason}}
	}

	if c.Run.TextReadDelayed(c.Sample.Index) {
		return []dbcore.HeaderField{
			{Key: "reason", Value: reasonBackingOff},
			{Key: "texts_pending", Value: strconv.Itoa(len(b.pending(c)))},
		}
	}

	return nil
}

// pending returns the listed keys whose text the run has not had acknowledged; none
// where the statement read did not succeed.
func (b *m3TextsBlock) pending(c MonitorCycle) []m3StatementKey {
	facts := b.facts.forCycle(c)
	if !facts.statementsListed {
		return nil
	}

	var pending []m3StatementKey

	for _, key := range facts.listedKeys {
		if !c.Run.TextsAcknowledged[key.String()] {
			pending = append(pending, key)
		}
	}

	return pending
}

// Read writes the keys reasonFields returns, or reads the pending texts, each cut
// and redacted.
func (b *m3TextsBlock) Read(ctx context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	b.sent = nil

	header := dbcore.SampleHeader{Status: statusOK}

	if fields := b.reasonFields(c); fields != nil {
		header.Fields = fields

		return header, writeRows(body, m3TextColumns, nil)
	}

	toplevel := slices.Contains(b.facts.forCycle(c).extension.optional(), "toplevel")

	var reads span

	rows, err := timed(c, &reads, func() ([][]string, error) {
		return readTexts(ctx, c.Querier, b.pending(c), toplevel)
	})

	header.Reads = dbcore.Span{Start: reads.start, End: reads.end}
	header.Status = readStatus(err)

	if err != nil {
		c.Run.TextReadFailed(c.Sample.Index)
		header.Fields = []dbcore.HeaderField{{Key: "error", Value: c.Sample.ErrorText(err)}}

		return header, writeRows(body, m3TextColumns, nil)
	}

	// A text the server could not load from its file comes back NULL, read as empty:
	// it carries nothing, so its row is left out and the text stays pending.
	rows = slices.DeleteFunc(rows, func(row []string) bool { return row[m3TextQuery] == "" })

	truncated, redacted := 0, 0

	for _, row := range rows {
		query, cut, n := queryCell(row[m3TextQuery], m3MaxQueryText)
		row[m3TextQuery] = query
		redacted += n

		if cut {
			truncated++
		}

		key := m3StatementKey{queryID: row[0], userID: row[1], dbID: row[2], toplevel: row[3]}
		b.sent = append(b.sent, key.String())
	}

	if truncated > 0 {
		header.Fields = append(header.Fields, dbcore.HeaderField{Key: "queries_truncated", Value: strconv.Itoa(truncated)})
	}

	header.Fields = append(header.Fields, dbcore.HeaderField{Key: "redacted", Value: strconv.Itoa(redacted)})
	header.Rows = len(rows)

	return header, writeRows(body, m3TextColumns, rows)
}

// Uploaded implements dbcore.UploadListener: a 200 acknowledges the texts sent.
func (b *m3TextsBlock) Uploaded(run *dbcore.RunState, ok bool) {
	if ok && run != nil {
		run.AcknowledgeTexts(b.sent)
	}
}

// readTexts reads the texts of keys, with toplevel in the key from extension 1.9.
// Each row has m3TextColumns' values, toplevel empty at 1.8.
func readTexts(ctx context.Context, q RowQuerier, keys []m3StatementKey, toplevel bool) ([][]string, error) {
	if toplevel {
		return readTable(ctx, q, m3TextsSQL, []valueType{intValue, textValue, textValue, boolValue, textValue},
			textKeyArrays(keys, true)...)
	}

	rows, err := readTable(ctx, q, m3ThreePartTextsSQL, []valueType{intValue, textValue, textValue, textValue},
		textKeyArrays(keys, false)...)

	for i, row := range rows {
		rows[i] = slices.Insert(row, 3, "")
	}

	return rows, err
}

// textKeyArrays returns the text read's arrays, each value as the statement read
// wrote it: queryid, userid, dbid and, where the key has four parts, toplevel.
func textKeyArrays(keys []m3StatementKey, toplevel bool) []any {
	queryIDs := make([]string, len(keys))
	userIDs := make([]string, len(keys))
	dbIDs := make([]string, len(keys))
	toplevels := make([]string, len(keys))

	for i, key := range keys {
		queryIDs[i], userIDs[i], dbIDs[i], toplevels[i] = key.queryID, key.userID, key.dbID, key.toplevel
	}

	if !toplevel {
		return []any{queryIDs, userIDs, dbIDs}
	}

	return []any{queryIDs, userIDs, dbIDs, toplevels}
}
