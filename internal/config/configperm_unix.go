//go:build !windows

package config

import (
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// CheckConfigFilePermissions refuses a config file that grants any access to
// group or others. It carries the database's host, port, user name and TLS
// file paths in plain text, even when the password is a ${VAR} reference.
// No path means the settings did not come from a file, and there is nothing
// to check. A refusal is a *ConfigFileAccessError.
func (o *Options) CheckConfigFilePermissions() error {
	path := o.ConfigPath
	if path == "" {
		return nil
	}

	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("config file %s: %w", path, err)
	}

	perm := info.Mode().Perm()
	if perm&0o077 == 0 {
		return nil
	}

	access := configFileAccess{path: path, perm: perm}

	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		uid := os.Geteuid()
		access.owner = userName(int(stat.Uid))
		access.group = groupName(int(stat.Gid))
		access.runner = userName(uid)
		access.runnerOwnsFile = int(stat.Uid) == uid
		access.runnerIsRoot = uid == 0
	} else {
		// No owner to compare with: give the fix for a file the runner owns.
		access.runnerOwnsFile = true
		access.group = "the file's group"
	}

	if target := o.configuredDBTarget(); target != nil {
		access.dbUser = strings.TrimSpace(target.Username)
		access.password = target.Password
	}

	return &ConfigFileAccessError{Msg: access.message()}
}

// configFileAccess is what the refusal of a config file other users can access describes.
type configFileAccess struct {
	path string
	perm fs.FileMode

	// owner and runner are user names, or "the user with ID <n>"; group is
	// "the <name> group" or "the group with ID <n>".
	owner, group, runner         string
	runnerOwnsFile, runnerIsRoot bool

	// dbUser and password are as written in the file: the password before its
	// ${VAR} references are filled in.
	dbUser, password string
}

// message says who can access the file, why that stops the run, and the command that fixes it.
func (a configFileAccess) message() string {
	var b strings.Builder

	fmt.Fprintf(&b, "Stopped before connecting to your database: other users on this machine %s the configuration file %s.\n\n",
		a.headlineAccess(), a.path)

	b.WriteString(a.whatTheFileTells())
	b.WriteString("\nThe script only runs when the file's owner is the only one who can read it. ")
	fmt.Fprintf(&b, "Currently, %s (%s, mode %04o).\n\n", a.whoCanAccess(), a.perm, uint32(a.perm))
	b.WriteString(a.fix())

	return b.String()
}

// headlineAccess is the strongest access group or others have: read, then change, then any.
func (a configFileAccess) headlineAccess() string {
	bits := (a.perm >> 3 & 0o7) | (a.perm & 0o7)

	switch {
	case bits&0o4 != 0:
		return "can read"
	case bits&0o2 != 0:
		return "can change"
	default:
		return "have access to"
	}
}

// whatTheFileTells says what someone who reads the file learns, by what its password holds.
func (a configFileAccess) whatTheFileTells() string {
	// connectsAs follows "the script" or "the yc-360 script"; empty without a user name.
	connectsAs := ""
	if a.dbUser != "" {
		connectsAs = " as " + a.dbUser
	}

	if a.password == "" {
		tells := "where your database is"
		if a.dbUser != "" {
			tells += " and that the yc-360 script connects" + connectsAs
		}

		return "This file has no password, but it does tell anyone who reads it " + tells + "."
	}

	if vars := passwordVariables(a.password); len(vars) > 0 {
		variable := "the environment variable "
		if len(vars) > 1 {
			variable = "the environment variables "
		}

		tells := "where your database is"
		if a.dbUser != "" {
			tells += " and that the script connects" + connectsAs
		}

		return "The password isn't in that file at all. The yc-360 script pulls it from " + variable + joinWords(vars) +
			". The file as it stands will still tell anyone who looks at it " + tells + "."
	}

	return "This file contains the password that the yc-360 script uses to connect to your database" + connectsAs +
		". Any user or program on this machine that can read the file could in theory use it to connect as well."
}

// passwordVariables are the variables a password made of ${VAR} references alone
// names, each once; none when any of it is written in the file.
func passwordVariables(password string) []string {
	if password == "" || envRef.ReplaceAllString(password, "") != "" {
		return nil
	}

	var names []string

	seen := map[string]bool{}
	for _, match := range envRef.FindAllStringSubmatch(password, -1) {
		if !seen[match[1]] {
			seen[match[1]] = true
			names = append(names, match[1])
		}
	}

	return names
}

// whoCanAccess names who other than the owner can do what with the file.
func (a configFileAccess) whoCanAccess() string {
	group, others := a.perm>>3&0o7, a.perm&0o7

	switch {
	case group == others:
		return "every user on this machine can " + accessVerbs(group) + " it"
	case others == 0:
		return "users in " + a.group + " can " + accessVerbs(group) + " it"
	case group == 0:
		return "users outside " + a.group + " can " + accessVerbs(others) + " it"
	default:
		return "users in " + a.group + " can " + accessVerbs(group) + " it, and all other users on this machine can " +
			accessVerbs(others) + " it"
	}
}

// accessVerbs says what one class's read, write and execute bits allow.
func accessVerbs(bits fs.FileMode) string {
	var verbs []string

	if bits&0o4 != 0 {
		verbs = append(verbs, "read")
	}

	if bits&0o2 != 0 {
		verbs = append(verbs, "change")
	}

	if bits&0o1 != 0 {
		verbs = append(verbs, "run")
	}

	if len(verbs) == 2 {
		return "both " + verbs[0] + " and " + verbs[1]
	}

	return joinWords(verbs)
}

// joinWords lists words as a sentence does: "a", "a and b", "a, b and c".
func joinWords(words []string) string {
	if len(words) <= 1 {
		return strings.Join(words, "")
	}

	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

func (a configFileAccess) fix() string {
	path := a.path
	if !filepath.IsAbs(path) && strings.HasPrefix(path, "-") {
		// So that chmod and cp do not read it as an option.
		path = "./" + path
	}

	path = shellQuote(path)

	switch {
	case a.runnerOwnsFile:
		return "To fix it, run this command, which lets only you read and change the file:\n\n" +
			"    chmod 600 " + path + "\n\n" +
			"Then run the yc-360 script again."

	case a.runnerIsRoot:
		return "To fix it, run this command, which lets only its owner, " + a.owner + ", read and change the file:\n\n" +
			"    chmod 600 " + path + "\n\n" +
			"Then run the yc-360 script again."

	default:
		copyPath := "~/" + shellQuote(filepath.Base(a.path))

		return "The file is owned by " + a.owner + " and you're running the script as " + a.runner +
			", so you can't change who can read it. Make a copy of it for yourself that only you can read:\n\n" +
			"    cp " + path + " " + copyPath + "\n" +
			"    chmod 600 " + copyPath + "\n\n" +
			"Then re-run the yc-360 script with -c " + copyPath + "."
	}
}

// shellSafe matches a word every POSIX shell reads as itself.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./+,:@%=-]+$`)

// shellQuote writes a word so that a POSIX shell reads it as one argument.
func shellQuote(word string) string {
	if shellSafe.MatchString(word) {
		return word
	}

	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

func userName(uid int) string {
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil && u.Username != "" {
		return u.Username
	}

	return fmt.Sprintf("the user with ID %d", uid)
}

func groupName(gid int) string {
	if g, err := user.LookupGroupId(strconv.Itoa(gid)); err == nil && g.Name != "" {
		return "the " + g.Name + " group"
	}

	return fmt.Sprintf("the group with ID %d", gid)
}

// configuredDBTarget is the configured database target as written in the file;
// nil when there is none.
func (o *Options) configuredDBTarget() *DBTarget {
	switch {
	case o.Postgres.IsConfigured():
		return &o.Postgres.DBTarget

	case o.MySQL.IsConfigured():
		return &o.MySQL.DBTarget
	}

	return nil
}
