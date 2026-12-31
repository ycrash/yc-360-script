package dbcore

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedactPasswordReplacesALongPasswordWhereverItAppears(t *testing.T) {
	assert.Equal(t, "dial <redacted>: bad <redacted>x", RedactPassword("dial s3cret-pw: bad s3cret-pwx", "s3cret-pw"))
	assert.Equal(t, "no password here", RedactPassword("no password here", "s3cret-pw"))
	assert.Equal(t, "unchanged", RedactPassword("unchanged", ""))
}

func TestRedactPasswordReplacesAShortPasswordOnlyApartFromWords(t *testing.T) {
	tests := []struct {
		name, text, want string
	}{
		{"inside words", "Details: failed to connect", "Details: failed to connect"},
		{"after =", "password=a", "password=<redacted>"},
		{"after = before a space", "user=u password=a host=h", "user=u password=<redacted> host=h"},
		{"after :", "password:a", "password:<redacted>"},
		{"between : and @", "postgres://u:a@db:5432", "postgres://u:<redacted>@db:5432"},
		{"after a space", "wrong password a for user", "wrong password <redacted> for user"},
		{"at the start", "a is wrong", "<redacted> is wrong"},
		{"at the end", "wrong password is a", "wrong password is <redacted>"},
		{"next to a digit", "a1 and 1a", "a1 and 1a"},
		{"next to an underscore", "_a and a_", "_a and a_"},
		{"twice in a row", "a a", "<redacted> <redacted>"},
		{"every occurrence of the match counts", "a,a", "<redacted>,<redacted>"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RedactPassword(tt.text, "a"))
		})
	}
}

func TestRedactPasswordTreatsSevenCharactersAsShortAndEightAsLong(t *testing.T) {
	assert.Equal(t, "xs3cret7y", RedactPassword("xs3cret7y", "s3cret7"), "seven: kept inside a word")
	assert.Equal(t, "x<redacted>y", RedactPassword("xs3cret78y", "s3cret78"), "eight: replaced anywhere")
}

func TestRedactPasswordJudgesAShortPasswordByTheCharactersAtItsEdges(t *testing.T) {
	assert.Equal(t, "pw=<redacted>.", RedactPassword("pw=p@ss.", "p@ss"))
	assert.Equal(t, "xp@ss", RedactPassword("xp@ss", "p@ss"), "a letter on both sides of the edge continues a word")
	assert.Equal(t, "x<redacted>", RedactPassword("x!ab", "!ab"), "a symbol at the edge starts no word with the letter before it")
	assert.Equal(t, "<redacted>x", RedactPassword("ab!x", "ab!"), "a symbol at the edge ends no word with the letter after it")
}

func TestRedactErrorGivesAShortPasswordNoHarmToTheMessage(t *testing.T) {
	assert.Equal(t, "Details: failed to connect, password <redacted>", RedactError(errors.New("Details: failed to connect, password a"), "a"))
}
