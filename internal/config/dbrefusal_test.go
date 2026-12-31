package config

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusalFor validates p, which must fail, and returns the console message for it.
func refusalFor(t *testing.T, p *Postgres, windows bool) string {
	t.Helper()

	_, err := p.Validate()
	require.Error(t, err)

	return databaseConfigRefusal(err, "yc-config.yaml", windows)
}

func TestDatabaseConfigRefusalForAPasswordVariable(t *testing.T) {
	t.Run("not set", func(t *testing.T) {
		requireUnsetEnv(t, "YC_PG_PASSWORD")

		p := validPostgres()
		p.Password = "${YC_PG_PASSWORD}"

		assert.Equal(t, `Stopped before connecting to your database: the environment variable YC_PG_PASSWORD is not set.

The password line in yc-config.yaml is ${YC_PG_PASSWORD}, which tells the yc-360 script to pull your database password from the environment variable YC_PG_PASSWORD rather than from the file.

To set it, run this command with your database password in place of <your-password>:

    export YC_PG_PASSWORD='<your-password>'

Then run the yc-360 script again in the same terminal.`, refusalFor(t, p, false))
	})

	t.Run("set but empty", func(t *testing.T) {
		t.Setenv("YC_PG_PASSWORD", "")

		p := validPostgres()
		p.Password = "${YC_PG_PASSWORD}"

		assert.Equal(t, `Stopped before connecting to your database: the environment variable YC_PG_PASSWORD is empty.

The password line in yc-config.yaml is ${YC_PG_PASSWORD}, which tells the yc-360 script to pull your database password from the environment variable YC_PG_PASSWORD rather than from the file.

To set it, run this command with your database password in place of <your-password>:

    export YC_PG_PASSWORD='<your-password>'

Then run the yc-360 script again in the same terminal.`, refusalFor(t, p, false))
	})

	t.Run("on Windows", func(t *testing.T) {
		requireUnsetEnv(t, "YC_PG_PASSWORD")

		p := validPostgres()
		p.Password = "${YC_PG_PASSWORD}"

		assert.Equal(t, `Stopped before connecting to your database: the environment variable YC_PG_PASSWORD is not set.

The password line in yc-config.yaml is ${YC_PG_PASSWORD}, which tells the yc-360 script to pull your database password from the environment variable YC_PG_PASSWORD rather than from the file.

To set it, run one of these commands with your database password in place of <your-password>. In PowerShell:

    $env:YC_PG_PASSWORD = '<your-password>'

In Command Prompt:

    set "YC_PG_PASSWORD=<your-password>"

Then run the yc-360 script again in that same window.`, refusalFor(t, p, true))
	})

	t.Run("a MySQL target", func(t *testing.T) {
		requireUnsetEnv(t, "YC_MY_PASSWORD")

		m := &MySQL{DBTarget: validPostgres().DBTarget}
		m.Password = "${YC_MY_PASSWORD}"

		_, err := m.Validate()
		require.Error(t, err)
		assert.Contains(t, databaseConfigRefusal(err, "yc-config.yaml", false),
			"Stopped before connecting to your database: the environment variable YC_MY_PASSWORD is not set.")
	})
}

func TestDatabaseConfigRefusalListsSeveralProblems(t *testing.T) {
	requireUnsetEnv(t, "YC_PG_PASSWORD")

	p := validPostgres()
	p.Password = "${YC_PG_PASSWORD}"
	p.CaptureDuration = nil

	assert.Equal(t, `Stopped before connecting to your database. Fix these 2 problems first:

1. The environment variable YC_PG_PASSWORD is not set. The password line in yc-config.yaml is ${YC_PG_PASSWORD}, which tells the yc-360 script to pull your database password from the environment variable YC_PG_PASSWORD rather than from the file. To set it, run this command with your database password in place of <your-password>:

    export YC_PG_PASSWORD='<your-password>'

2. db.captureDuration is required: how long to capture, for example 2m (at most 2h, or 24h with -onlyCapture).

Then run the yc-360 script again in the same terminal.`, refusalFor(t, p, false))
}

func TestDatabaseConfigRefusalForOneOtherProblem(t *testing.T) {
	p := validPostgres()
	p.CaptureDuration = nil

	assert.Equal(t, `Stopped before connecting to your database. Fix this problem first:

db.captureDuration is required: how long to capture, for example 2m (at most 2h, or 24h with -onlyCapture).

Then run the yc-360 script again.`, refusalFor(t, p, false))
}

func TestDatabaseConfigRefusalForAPasswordOfSeveralVariables(t *testing.T) {
	t.Run("all of them not set", func(t *testing.T) {
		requireUnsetEnv(t, "PG_PASS_1")
		requireUnsetEnv(t, "PG_PASS_2")

		p := validPostgres()
		p.Password = "${PG_PASS_1}${PG_PASS_2}"

		assert.Equal(t, `Stopped before connecting to your database: the environment variables PG_PASS_1 and PG_PASS_2 are not set.

The password line in yc-config.yaml is ${PG_PASS_1}${PG_PASS_2}, which tells the yc-360 script to pull your database password from the environment variables PG_PASS_1 and PG_PASS_2 rather than from the file.

To set them, run these commands with each value in place of <value>:

    export PG_PASS_1='<value>'
    export PG_PASS_2='<value>'

Then run the yc-360 script again in the same terminal.`, refusalFor(t, p, false))
	})

	t.Run("one not set and one empty", func(t *testing.T) {
		requireUnsetEnv(t, "PG_PASS_1")
		t.Setenv("PG_PASS_2", "")

		p := validPostgres()
		p.Password = "${PG_PASS_1}${PG_PASS_2}"

		assert.Contains(t, refusalFor(t, p, false),
			"Stopped before connecting to your database: the environment variable PG_PASS_1 is not set and PG_PASS_2 is empty.\n")
	})

	t.Run("one of them not set", func(t *testing.T) {
		t.Setenv("PG_PASS_1", "first-half")
		requireUnsetEnv(t, "PG_PASS_2")

		p := validPostgres()
		p.Password = "${PG_PASS_1}${PG_PASS_2}"

		message := refusalFor(t, p, false)
		assert.Contains(t, message, "the environment variable PG_PASS_2 is not set.\n")
		assert.Contains(t, message, "The password line in yc-config.yaml is ${PG_PASS_1}${PG_PASS_2}, which tells "+
			"the yc-360 script to pull your database password from the environment variables PG_PASS_1 and PG_PASS_2")
		assert.Contains(t, message, "To set it, run this command with its value in place of <value>:\n\n    export PG_PASS_2='<value>'\n")
		assert.NotContains(t, message, "first-half", "a variable's value never reaches the console")
	})

	t.Run("on Windows", func(t *testing.T) {
		requireUnsetEnv(t, "PG_PASS_1")
		requireUnsetEnv(t, "PG_PASS_2")

		p := validPostgres()
		p.Password = "${PG_PASS_1}${PG_PASS_2}"

		assert.Contains(t, refusalFor(t, p, true), `To set them, run the commands for your shell with each value in place of <value>. In PowerShell:

    $env:PG_PASS_1 = '<value>'
    $env:PG_PASS_2 = '<value>'

In Command Prompt:

    set "PG_PASS_1=<value>"
    set "PG_PASS_2=<value>"

Then run the yc-360 script again in that same window.`)
	})
}

func TestDatabaseConfigRefusalNeverPrintsATypedPartOfThePassword(t *testing.T) {
	requireUnsetEnv(t, "PG_PART")

	p := validPostgres()
	p.Password = "typed-part-${PG_PART}"

	_, err := p.Validate()
	require.Error(t, err)

	var variable *PasswordVariableError
	require.True(t, errors.As(err, &variable))
	assert.Empty(t, variable.References, "only a password made of references alone is kept to print")

	message := databaseConfigRefusal(err, "yc-config.yaml", false)
	assert.NotContains(t, message, "typed-part", "the console")
	assert.Contains(t, message, "The password line in yc-config.yaml contains ${PG_PART}, which tells the yc-360 script "+
		"to pull part of your database password from the environment variable PG_PART rather than from the file.")
	assert.Contains(t, message, "To set it, run this command with its value in place of <value>:\n\n    export PG_PART='<value>'\n")
}

func TestDatabaseConfigRefusalWithNoConfigPath(t *testing.T) {
	err := &PasswordVariableError{Key: "db", Name: "YC_PG_PASSWORD", References: "${YC_PG_PASSWORD}"}

	assert.Contains(t, databaseConfigRefusal(err, "", false), "The password line in your configuration file is ${YC_PG_PASSWORD},")
}
