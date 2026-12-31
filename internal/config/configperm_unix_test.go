//go:build !windows

package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func configFileWithMode(t *testing.T, mode os.FileMode) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "db.yaml")
	require.NoError(t, os.WriteFile(path, []byte("options:\n  postgres:\n    host: db\n"), 0o600))

	// Explicitly, since WriteFile's mode is masked by the umask.
	require.NoError(t, os.Chmod(path, mode))

	return path
}

func optionsWithConfigFile(path, username, password string) *Options {
	return &Options{
		ConfigPath: path,
		Postgres:   &Postgres{DBTarget: DBTarget{ID: "orders-primary", Username: username, Password: password}},
	}
}

func TestCheckConfigFilePermissionsAcceptsOwnerOnly(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o400, 0o700, 0o200} {
		o := optionsWithConfigFile(configFileWithMode(t, mode), "yc_monitor", "secret")
		assert.NoError(t, o.CheckConfigFilePermissions(), "%04o", mode)
	}
}

func TestCheckConfigFilePermissionsRefusesAnyGroupOrOtherAccess(t *testing.T) {
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o620, 0o610, 0o602, 0o601, 0o666, 0o777} {
		path := configFileWithMode(t, mode)

		err := optionsWithConfigFile(path, "yc_monitor", "secret").CheckConfigFilePermissions()
		require.Error(t, err, "%04o", mode)

		var access *ConfigFileAccessError
		require.True(t, errors.As(err, &access), "%04o: a refusal the command line prints on its own", mode)
		assert.Contains(t, err.Error(), "the configuration file "+path+".", "%04o: the message names the file", mode)
		assert.Contains(t, err.Error(), "\n    chmod 600 "+path+"\n", "%04o: and gives the fix for a file the runner owns", mode)
	}
}

func TestCheckConfigFilePermissionsDescribesTheRealFile(t *testing.T) {
	path := configFileWithMode(t, 0o644)

	err := optionsWithConfigFile(path, " yc_monitor ", "secret").CheckConfigFilePermissions()
	require.Error(t, err)

	want := `Stopped before connecting to your database: other users on this machine can read the configuration file ` + path + `.

This file contains the password that the yc-360 script uses to connect to your database as yc_monitor. Any user or program on this machine that can read the file could in theory use it to connect as well.
The script only runs when the file's owner is the only one who can read it. Currently, every user on this machine can read it (-rw-r--r--, mode 0644).

To fix it, run this command, which lets only you read and change the file:

    chmod 600 ` + path + `

Then run the yc-360 script again.`
	assert.Equal(t, want, err.Error())
}

func TestCheckConfigFilePermissionsFollowsASymlinkToItsFile(t *testing.T) {
	target := configFileWithMode(t, 0o644)
	link := filepath.Join(t.TempDir(), "link.yaml")
	require.NoError(t, os.Symlink(target, link))

	o := optionsWithConfigFile(link, "yc_monitor", "secret")
	assert.Error(t, o.CheckConfigFilePermissions(), "the file read is the target, whatever the link's own mode")

	require.NoError(t, os.Chmod(target, 0o600))
	assert.NoError(t, o.CheckConfigFilePermissions())
}

func TestCheckConfigFilePermissionsWithNoFile(t *testing.T) {
	assert.NoError(t, optionsWithConfigFile("", "yc_monitor", "secret").CheckConfigFilePermissions(),
		"no path: the settings did not come from a file")

	err := optionsWithConfigFile(filepath.Join(t.TempDir(), "missing.yaml"), "yc_monitor", "secret").CheckConfigFilePermissions()
	require.Error(t, err, "a path that cannot be read is not passed")

	var access *ConfigFileAccessError
	assert.False(t, errors.As(err, &access), "a file that cannot be read is not a file others can read")
}

func TestConfigFileAccessMessage(t *testing.T) {
	tests := []struct {
		name   string
		access configFileAccess
		want   string
	}{
		{
			name: "the runner owns the file and the password is written in it",
			access: configFileAccess{
				path: "yc-config.yaml", perm: 0o644, owner: "andy", group: "the staff group", runner: "andy",
				runnerOwnsFile: true, dbUser: "yc_monitor", password: "s3cret",
			},
			want: `Stopped before connecting to your database: other users on this machine can read the configuration file yc-config.yaml.

This file contains the password that the yc-360 script uses to connect to your database as yc_monitor. Any user or program on this machine that can read the file could in theory use it to connect as well.
The script only runs when the file's owner is the only one who can read it. Currently, every user on this machine can read it (-rw-r--r--, mode 0644).

To fix it, run this command, which lets only you read and change the file:

    chmod 600 yc-config.yaml

Then run the yc-360 script again.`,
		},
		{
			name: "the runner owns the file and the password comes from the environment",
			access: configFileAccess{
				path: "db.yaml", perm: 0o640, owner: "andy", group: "the staff group", runner: "andy",
				runnerOwnsFile: true, dbUser: "yc_monitor", password: "${YC_ORDERS_DB_PASSWORD}",
			},
			want: `Stopped before connecting to your database: other users on this machine can read the configuration file db.yaml.

The password isn't in that file at all. The yc-360 script pulls it from the environment variable YC_ORDERS_DB_PASSWORD. The file as it stands will still tell anyone who looks at it where your database is and that the script connects as yc_monitor.
The script only runs when the file's owner is the only one who can read it. Currently, users in the staff group can read it (-rw-r-----, mode 0640).

To fix it, run this command, which lets only you read and change the file:

    chmod 600 db.yaml

Then run the yc-360 script again.`,
		},
		{
			name: "another user owns the file and it has no password",
			access: configFileAccess{
				path: "/etc/ycrash/yc-config.yaml", perm: 0o644, owner: "root", group: "the root group", runner: "ycuser",
				dbUser: "yc_monitor",
			},
			want: `Stopped before connecting to your database: other users on this machine can read the configuration file /etc/ycrash/yc-config.yaml.

This file has no password, but it does tell anyone who reads it where your database is and that the yc-360 script connects as yc_monitor.
The script only runs when the file's owner is the only one who can read it. Currently, every user on this machine can read it (-rw-r--r--, mode 0644).

The file is owned by root and you're running the script as ycuser, so you can't change who can read it. Make a copy of it for yourself that only you can read:

    cp /etc/ycrash/yc-config.yaml ~/yc-config.yaml
    chmod 600 ~/yc-config.yaml

Then re-run the yc-360 script with -c ~/yc-config.yaml.`,
		},
		{
			name: "root runs another user's file with the password written in it",
			access: configFileAccess{
				path: "/home/alice/yc-config.yaml", perm: 0o664, owner: "alice", group: "the staff group", runner: "root",
				runnerIsRoot: true, dbUser: "postgres", password: "s3cret",
			},
			want: `Stopped before connecting to your database: other users on this machine can read the configuration file /home/alice/yc-config.yaml.

This file contains the password that the yc-360 script uses to connect to your database as postgres. Any user or program on this machine that can read the file could in theory use it to connect as well.
The script only runs when the file's owner is the only one who can read it. Currently, users in the staff group can both read and change it, and all other users on this machine can read it (-rw-rw-r--, mode 0664).

To fix it, run this command, which lets only its owner, alice, read and change the file:

    chmod 600 /home/alice/yc-config.yaml

Then run the yc-360 script again.`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.access.message())
		})
	}
}

func TestConfigFileAccessSaysWhoCanDoWhat(t *testing.T) {
	tests := []struct {
		perm         fs.FileMode
		headline     string
		whoCanAccess string
	}{
		{0o644, "can read", "every user on this machine can read it"},
		{0o666, "can read", "every user on this machine can both read and change it"},
		{0o777, "can read", "every user on this machine can read, change and run it"},
		{0o640, "can read", "users in the staff group can read it"},
		{0o660, "can read", "users in the staff group can both read and change it"},
		{0o604, "can read", "users outside the staff group can read it"},
		{0o664, "can read", "users in the staff group can both read and change it, and all other users on this machine can read it"},
		{0o674, "can read", "users in the staff group can read, change and run it, and all other users on this machine can read it"},
		{0o620, "can change", "users in the staff group can change it"},
		{0o602, "can change", "users outside the staff group can change it"},
		{0o610, "have access to", "users in the staff group can run it"},
		{0o601, "have access to", "users outside the staff group can run it"},
	}

	for _, tt := range tests {
		a := configFileAccess{perm: tt.perm, group: "the staff group"}

		assert.Equal(t, tt.headline, a.headlineAccess(), "%04o", tt.perm)
		assert.Equal(t, tt.whoCanAccess, a.whoCanAccess(), "%04o", tt.perm)
	}
}

func TestConfigFileAccessSaysWhatThePasswordHolds(t *testing.T) {
	tests := []struct {
		name     string
		dbUser   string
		password string
		want     string
	}{
		{
			name: "two variables, one named twice", dbUser: "yc_monitor", password: "${PG_PART1}${PG_PART2}${PG_PART1}",
			want: "The password isn't in that file at all. The yc-360 script pulls it from the environment variables " +
				"PG_PART1 and PG_PART2. The file as it stands will still tell anyone who looks at it where your database is " +
				"and that the script connects as yc_monitor.",
		},
		{
			name: "text around a variable is written in the file", dbUser: "yc_monitor", password: "pre-${PG_PART}",
			want: "This file contains the password that the yc-360 script uses to connect to your database as yc_monitor. " +
				"Any user or program on this machine that can read the file could in theory use it to connect as well.",
		},
		{
			name: "a written password and no user name", password: "s3cret",
			want: "This file contains the password that the yc-360 script uses to connect to your database. " +
				"Any user or program on this machine that can read the file could in theory use it to connect as well.",
		},
		{
			name: "a variable and no user name", password: "${PG_PASSWORD}",
			want: "The password isn't in that file at all. The yc-360 script pulls it from the environment variable " +
				"PG_PASSWORD. The file as it stands will still tell anyone who looks at it where your database is.",
		},
		{
			name: "no password and no user name",
			want: "This file has no password, but it does tell anyone who reads it where your database is.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := configFileAccess{dbUser: tt.dbUser, password: tt.password}
			assert.Equal(t, tt.want, a.whatTheFileTells())
		})
	}
}

func TestConfigFileAccessFixQuotesThePathForTheShell(t *testing.T) {
	owned := configFileAccess{path: "/etc/yc/my config.yaml", runnerOwnsFile: true}
	assert.Contains(t, owned.fix(), "\n    chmod 600 '/etc/yc/my config.yaml'\n")

	dash := configFileAccess{path: "-db.yaml", runnerOwnsFile: true}
	assert.Contains(t, dash.fix(), "\n    chmod 600 ./-db.yaml\n", "a path chmod would read as an option")

	quote := configFileAccess{path: "it's.yaml", runnerOwnsFile: true}
	assert.Contains(t, quote.fix(), `chmod 600 'it'\''s.yaml'`)

	other := configFileAccess{path: "/srv/yc/my config.yaml", owner: "root", runner: "ycuser"}
	assert.Contains(t, other.fix(), "\n    cp '/srv/yc/my config.yaml' ~/'my config.yaml'\n    chmod 600 ~/'my config.yaml'\n",
		"the home directory stays outside the quotes")
	assert.Contains(t, other.fix(), "with -c ~/'my config.yaml'.")
}

func TestConfigFileAccessNamesUnknownUsersByID(t *testing.T) {
	assert.Equal(t, "the user with ID 2147480001", userName(2147480001))
	assert.Equal(t, "the group with ID 2147480001", groupName(2147480001))

	assert.Equal(t, "root", userName(0), "a known user by name")
}
