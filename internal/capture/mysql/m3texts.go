package mysql

import (
	"context"
	"io"
	"strconv"
	"strings"

	"yc-agent/internal/capture/dbcore"
)

// m3DigestTextColumns are the text block's column names.
var m3DigestTextColumns = []string{"schema_name", "digest", "digest_text"}

// m3DigestText is one row of the digest list: its key and its text, cut at 1,000
// characters by the read.
type m3DigestText struct {
	schemaName, digest, text string

	// cut reports that the digest's text was longer than the read returned.
	cut bool
}

// key is the digest's key as the run state holds it.
func (t m3DigestText) key() string { return t.schemaName + "/" + t.digest }

// written returns the text as the block writes it, redacted, with "..." where the read
// cut it; a name or hint the cut left open is closed first, so the rule keeps it.
func (t m3DigestText) written() (string, int) {
	if !t.cut {
		return redactStatement(t.text)
	}

	closing := closingDelimiters(t.text)
	text, redacted := redactStatement(t.text + closing)

	return strings.TrimSuffix(text, closing) + "...", redacted
}

// m3DigestList is what the cycle's digest read returned, for the text block after it.
type m3DigestList struct {
	// run and sampleID identify the cycle: each run has its own state, and a cycle that
	// could not connect has none.
	run      *dbcore.RunState
	sampleID int

	// texts hold the rows of a digest read that succeeded in the cycle, in the list's
	// order; none where it did not.
	texts []m3DigestText
}

// forCycle returns l, emptied when c is a new cycle.
func (l *m3DigestList) forCycle(c MonitorCycle) *m3DigestList {
	if l.run != c.Run || l.sampleID != c.Sample.Index {
		*l = m3DigestList{run: c.Run, sampleID: c.Sample.Index}
	}

	return l
}

// keep records the texts of a digest read that succeeded, and has the run forget the
// acknowledged texts of keys no longer listed, so a key that returns is sent again.
func (l *m3DigestList) keep(c MonitorCycle, res result) {
	rows, _ := pickColumns(res, []string{"schema_name", "digest", "digest_text", "digest_text_cut"})

	list := l.forCycle(c)
	list.texts = make([]m3DigestText, len(rows))

	keys := make([]string, len(rows))

	for i, row := range rows {
		list.texts[i] = m3DigestText{schemaName: row[0], digest: row[1], text: row[2], cut: row[3] == "1"}
		keys[i] = list.texts[i].key()
	}

	c.Run.ForgetTextsNotIn(keys)
}

// m3DigestTextsBlock is the sample's events_statements_summary_by_digest_text block:
// the text of each listed digest the server does not have yet in this run. The texts
// come from the digest read, so the block sends no statement of its own.
type m3DigestTextsBlock struct {
	list *m3DigestList

	// sent are the keys whose text the last sample carried, acknowledged in the run
	// once that sample's upload is answered 200.
	sent []string
}

// Info implements dbcore.SampleBlock.
func (*m3DigestTextsBlock) Info() dbcore.BlockInfo {
	return dbcore.BlockInfo{Source: "events_statements_summary_by_digest_text"}
}

// Applies implements dbcore.ConditionalBlock: the block is in the sample where the
// digest block has a reason=, or where a listed digest's text is pending.
func (b *m3DigestTextsBlock) Applies(c MonitorCycle) bool {
	return skipReason(c, m3DigestsSource, true) != "" || len(b.pending(c)) > 0
}

// pending returns the listed digests whose text the run has not had acknowledged;
// none where the digest read did not succeed.
func (b *m3DigestTextsBlock) pending(c MonitorCycle) []m3DigestText {
	var pending []m3DigestText

	for _, text := range b.list.forCycle(c).texts {
		if !c.Run.TextsAcknowledged[text.key()] {
			pending = append(pending, text)
		}
	}

	return pending
}

// Read writes the digest block's reason=, or the pending texts, each redacted and,
// where the read cut it, ended with "...".
func (b *m3DigestTextsBlock) Read(_ context.Context, c MonitorCycle, body io.Writer) (dbcore.SampleHeader, error) {
	b.sent = nil

	if reason := skipReason(c, m3DigestsSource, true); reason != "" {
		return reasonHeader(nil, reason), dbcore.WriteRows(body, m3DigestTextColumns, nil)
	}

	pending := b.pending(c)
	rows := make([][]string, len(pending))
	redacted, textCut := 0, 0

	for i, digest := range pending {
		text, n := digest.written()
		redacted += n

		if digest.cut {
			textCut++
		}

		rows[i] = []string{digest.schemaName, digest.digest, text}
		b.sent = append(b.sent, digest.key())
	}

	header := dbcore.SampleHeader{Status: dbcore.StatusOK, Rows: len(rows), Fields: []dbcore.HeaderField{
		kv("redacted", strconv.Itoa(redacted)),
	}}

	if textCut > 0 {
		header.Fields = append(header.Fields, kv("text_cut", strconv.Itoa(textCut)))
	}

	return header, dbcore.WriteRows(body, m3DigestTextColumns, rows)
}

// closingDelimiters returns the delimiters that close a backtick name and a block comment
// left open at the end of text; empty where none is. A digest text holds no string.
func closingDelimiters(text string) string {
	comment := false

	for i := 0; i < len(text); {
		switch {
		case text[i] == '`':
			n, closed := quotedSpan(text[i:], '`', false)
			if !closed && comment {
				return "`*/"
			}

			if !closed {
				return "`"
			}

			i += n

		case comment && strings.HasPrefix(text[i:], "*/"):
			comment = false
			i += 2

		case !comment && strings.HasPrefix(text[i:], "/*"):
			comment = true
			i += 2

		default:
			i++
		}
	}

	if comment {
		return "*/"
	}

	return ""
}

// Uploaded implements dbcore.UploadListener: a 200 acknowledges the texts sent.
func (b *m3DigestTextsBlock) Uploaded(run *dbcore.RunState, ok bool) {
	if ok && run != nil {
		run.AcknowledgeTexts(b.sent)
	}
}
