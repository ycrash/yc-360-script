package config

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
)

// DatabaseConfigRefusal is the console message for the errors validating a db:
// block returned: every problem to fix and, for a password variable, the
// command that sets it.
func DatabaseConfigRefusal(err error, configPath string) string {
	return databaseConfigRefusal(err, configPath, runtime.GOOS == "windows")
}

func databaseConfigRefusal(err error, configPath string, windows bool) string {
	file := configPath
	if file == "" {
		file = "your configuration file"
	}

	var (
		items    []string
		password *passwordProblem
		// passwordItem is where the password's variables are listed: at the first one's place.
		passwordItem int
	)

	for _, e := range splitJoined(err) {
		var variable *PasswordVariableError
		if !errors.As(e, &variable) {
			items = append(items, sentence(e.Error()))

			continue
		}

		if password == nil {
			password = &passwordProblem{references: variable.References, file: file, windows: windows}
			passwordItem = len(items)
			items = append(items, "")
		}

		password.missing = append(password.missing, variable)
	}

	if password != nil {
		items[passwordItem] = capitalize(password.headline()) + ". " + password.explanation() + " " + password.fix()
	}

	again := "Then run the yc-360 script again."
	if password != nil {
		again = password.runAgain()
	}

	switch {
	case len(items) == 1 && password != nil:
		return "Stopped before connecting to your database: " + password.headline() + ".\n\n" +
			password.explanation() + "\n\n" + password.fix() + "\n\n" + again

	case len(items) == 1:
		return "Stopped before connecting to your database. Fix this problem first:\n\n" + items[0] + "\n\n" + again
	}

	var b strings.Builder

	fmt.Fprintf(&b, "Stopped before connecting to your database. Fix these %d problems first:\n\n", len(items))

	for i, item := range items {
		fmt.Fprintf(&b, "%d. %s\n\n", i+1, item)
	}

	b.WriteString(again)

	return b.String()
}

// splitJoined lists the errors errors.Join put together; any other error is a list of one.
func splitJoined(err error) []error {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return []error{err}
	}

	var errs []error
	for _, e := range joined.Unwrap() {
		errs = append(errs, splitJoined(e)...)
	}

	return errs
}

// passwordProblem is every variable in the password that has no value, said as one problem.
type passwordProblem struct {
	missing    []*PasswordVariableError
	references string
	file       string
	windows    bool
}

// headline says which variables have no value, starting in lower case.
func (p *passwordProblem) headline() string {
	if len(p.missing) == 1 {
		return "the environment variable " + p.missing[0].Name + " " + emptiness(p.missing[0], false)
	}

	var names, states []string

	empty := 0
	for _, v := range p.missing {
		names = append(names, v.Name)
		states = append(states, v.Name+" "+emptiness(v, false))

		if v.Empty {
			empty++
		}
	}

	switch empty {
	case 0, len(p.missing):
		return "the environment variables " + joinWords(names) + " " + emptiness(p.missing[0], true)
	default:
		return "the environment variable " + joinWords(states)
	}
}

func emptiness(v *PasswordVariableError, plural bool) string {
	switch {
	case v.Empty && plural:
		return "are empty"
	case v.Empty:
		return "is empty"
	case plural:
		return "are not set"
	default:
		return "is not set"
	}
}

// explanation says what the password line asks of the script. It prints the
// line only when it is made of references alone, so no typed part of a
// password reaches the console.
func (p *passwordProblem) explanation() string {
	if p.references != "" {
		names := referenceNames(p.references)

		return "The password line in " + p.file + " is " + p.references + ", which tells the yc-360 script to pull " +
			"your database password from " + variableNoun(len(names)) + " " + joinWords(names) + " rather than from the file."
	}

	var refs, names []string
	for _, v := range p.missing {
		refs = append(refs, "${"+v.Name+"}")
		names = append(names, v.Name)
	}

	return "The password line in " + p.file + " contains " + joinWords(refs) + ", which tells the yc-360 script to pull " +
		"part of your database password from " + variableNoun(len(names)) + " " + joinWords(names) +
		" rather than from the file."
}

func variableNoun(n int) string {
	if n == 1 {
		return "the environment variable"
	}

	return "the environment variables"
}

// referenceNames are the variables a password made of references names, each once.
func referenceNames(references string) []string {
	var names []string

	seen := map[string]bool{}
	for _, match := range envRef.FindAllStringSubmatch(references, -1) {
		if !seen[match[1]] {
			seen[match[1]] = true
			names = append(names, match[1])
		}
	}

	return names
}

// fix is the command, or one per variable, that gives the variables a value:
// export on Linux and macOS, PowerShell and Command Prompt on Windows.
func (p *passwordProblem) fix() string {
	placeholder, what := "<value>", "its value"
	if len(p.missing) > 1 {
		what = "each value"
	} else if p.references != "" && len(referenceNames(p.references)) == 1 {
		placeholder, what = "<your-password>", "your database password"
	}

	commands := func(format string) string {
		var lines []string
		for _, v := range p.missing {
			lines = append(lines, "    "+fmt.Sprintf(format, v.Name, placeholder))
		}

		return strings.Join(lines, "\n")
	}

	switch {
	case !p.windows && len(p.missing) == 1:
		return "To set it, run this command with " + what + " in place of " + placeholder + ":\n\n" +
			commands("export %s='%s'")

	case !p.windows:
		return "To set them, run these commands with " + what + " in place of " + placeholder + ":\n\n" +
			commands("export %s='%s'")

	case len(p.missing) == 1:
		return "To set it, run one of these commands with " + what + " in place of " + placeholder + ". In PowerShell:\n\n" +
			commands("$env:%s = '%s'") + "\n\nIn Command Prompt:\n\n" + commands(`set "%s=%s"`)

	default:
		return "To set them, run the commands for your shell with " + what + " in place of " + placeholder +
			". In PowerShell:\n\n" + commands("$env:%s = '%s'") + "\n\nIn Command Prompt:\n\n" + commands(`set "%s=%s"`)
	}
}

// runAgain says to run the script where the variables were just set.
func (p *passwordProblem) runAgain() string {
	if p.windows {
		return "Then run the yc-360 script again in that same window."
	}

	return "Then run the yc-360 script again in the same terminal."
}

// sentence ends text with a full stop unless it already ends a sentence.
func sentence(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasSuffix(text, ".") || strings.HasSuffix(text, "!") || strings.HasSuffix(text, "?") {
		return text
	}

	return text + "."
}

func capitalize(text string) string {
	if text == "" {
		return text
	}

	return strings.ToUpper(text[:1]) + text[1:]
}

// joinWords lists words as a sentence does: "a", "a and b", "a, b and c".
func joinWords(words []string) string {
	if len(words) <= 1 {
		return strings.Join(words, "")
	}

	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}
