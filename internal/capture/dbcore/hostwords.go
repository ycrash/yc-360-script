package dbcore

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// HostReason is a same-host answer's reason in words, for the console.
type HostReason struct {
	// Why says what kept the answer from being a yes; for a no, what was found.
	Why string

	// Step is what the user can do about it, a sentence; empty where nothing can be done.
	Step string
}

// HostWording is how a console line names host data and what is done with it, which
// differs between a monitoring cycle and a full capture.
type HostWording struct {
	// Data names host data, for example "host data (top, df)".
	Data string

	// Sent and NotSent complete "<Data> is", for example "sent each cycle" and "not sent".
	Sent, NotSent string

	// CouldNotCheck is the sentence that says the check reached no answer, and
	// LastFound the words that open what the earlier checks found.
	CouldNotCheck, LastFound string
}

// HostLine returns the console line for a same-host answer, and whether it is a
// warning; ok is false where no line is needed. contradicted says agentOnDbHost was
// set and a measured no overrode it; nothingListening says the connection failed
// because nothing accepts connections where the target is, so the database may be
// down. reasons turns the engine's reasons into words, and for a measured yes says
// how the check matched the database, from agent_on_db_host_by.
func (w HostWording) HostLine(answer SameHostAnswer, contradicted, nothingListening bool,
	reasons func(reason string) HostReason,
) (line string, warn, ok bool) {
	switch {
	case answer.By == OnDBHostByCarried && answer.OnDBHost == OnDBHostYes:
		return fmt.Sprintf("%s %s that it is this machine, so %s is %s.",
			w.CouldNotCheck, w.LastFound, w.Data, w.Sent), false, true

	case answer.By == OnDBHostByCarried:
		return fmt.Sprintf("%s %s that it is another machine, so %s is %s.",
			w.CouldNotCheck, w.LastFound, w.Data, w.NotSent), false, true

	case answer.By == OnDBHostByConfigured:
		return fmt.Sprintf("agentOnDbHost: true is set and the check could not answer, so %s is %s as declared.",
			w.Data, w.Sent), false, true

	case answer.OnDBHost == OnDBHostYes:
		how := ""
		if words := reasons(answer.By).Why; words != "" {
			how = " (" + words + ")"
		}

		return fmt.Sprintf("This machine runs the database%s, so %s is %s.", how, w.Data, w.Sent), false, true

	case answer.OnDBHost == OnDBHostNo && contradicted:
		return fmt.Sprintf("agentOnDbHost: true in the db: block is overridden: the database does not run on "+
			"this machine (%s). %s is %s.", reasons(answer.Reason).Why, capitalize(w.Data), w.NotSent), true, true

	case answer.OnDBHost == OnDBHostNo:
		return fmt.Sprintf("This machine does not run the database, so %s is %s.", w.Data, w.NotSent), false, true

	case answer.Reason == HostReasonNoConnection:
		if !nothingListening {
			return "", false, false
		}

		return "If the database is down and runs on this machine, set agentOnDbHost: true in the db: block " +
			"to capture host data anyway.", false, true
	}

	reason := reasons(answer.Reason)
	line = "Could not tell whether this machine runs the database"

	if reason.Why != "" {
		line += ": " + reason.Why
	}

	line += ". "
	if reason.Step != "" {
		line += reason.Step + " "
	}

	return line + capitalize(w.Data) + " is " + w.NotSent + ".", reason.Step != "", true
}

// ShortDuration writes d without the zero units String ends with: 2m, not 2m0s.
func ShortDuration(d time.Duration) string {
	text := d.String()

	if strings.HasSuffix(text, "m0s") {
		text = text[:len(text)-2]
	}

	if strings.HasSuffix(text, "h0m") {
		text = text[:len(text)-2]
	}

	return text
}

func capitalize(s string) string {
	r, size := utf8.DecodeRuneInString(s)

	return strings.ToUpper(string(r)) + s[size:]
}
