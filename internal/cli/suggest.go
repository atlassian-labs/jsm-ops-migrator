package cli

import (
	"path/filepath"
	"runtime"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// commandLine is a command for the operator to run next, as one to paste:
// the tool, the folder this command got with --workspace, then args. Pasted
// without the folder, it would open the default workspace, which can hold
// another migration. workspace is "" where no flag gave one.
func commandLine(workspace, args string) string {
	if workspace == "" {
		return "jsm-ops-migrator " + args
	}
	return "jsm-ops-migrator --workspace " + shellQuoted(workspace, runtime.GOOS == "windows") + " " + args
}

// suggested are the commands text tells the operator to run, in its order:
// each stands in single quotes and starts with the tool's name, as every
// sentence around commandLine has it. A text stays a plain sentence for the
// log, the JSON output and the menu, and only what wraps it for a terminal
// asks which parts of it are commands, to keep each of them whole: a line
// break in a pasted command runs its first half alone. workspace is the
// folder commandLine was given. Its quoted form can hold a single quote of
// its own, so it is stepped over whole; after it, and in a command without a
// folder, the next single quote ends the command.
func suggested(text, workspace string) []string {
	const open = "'jsm-ops-migrator "
	named := commandLine(workspace, "")
	var out []string
	for {
		at := strings.Index(text, open)
		if at < 0 {
			return out
		}
		text = text[at+1:]
		from := len(open) - 1
		if workspace != "" && strings.HasPrefix(text, named) {
			from = len(named)
		}
		end := strings.Index(text[from:], "'")
		if end < 0 {
			return out
		}
		out = append(out, text[:from+end])
		text = text[from+end+1:]
	}
}

// shellQuoted is arg as one word of a command line, so a path with a space
// in it is still one argument once it is pasted. Double quotes come first:
// the sentence around a command has it in single quotes, and cmd.exe and
// PowerShell both take them. A POSIX shell still reads $, a backquote, a
// backslash and ! inside them, so there a path with one of those goes in
// single quotes. On Windows no quoting keeps % from cmd.exe and $ from
// PowerShell alike, and a path with one of them is rare enough to leave.
func shellQuoted(arg string, windows bool) string {
	plain, special := "@%+=:,./-_", "\"$`\\!"
	if windows {
		// A short file name, as in C:\Users\RUNNER~1, has a tilde.
		plain, special = `\/:.-_~`, ""
	}
	bare := arg != ""
	for _, r := range arg {
		bare = bare && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(plain, r))
	}
	switch {
	case bare:
		return arg
	case !strings.ContainsAny(arg, special):
		return `"` + arg + `"`
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// flagWorkspace is the folder a command suggested to the operator has to
// name: the one --workspace gave, absolute, so the command opens the same
// folder from wherever it is pasted. It is "" without the flag: the default
// folder needs none, and one from JSM_OPS_MIGRATOR_WORKSPACE is left to the
// environment, which the shell that takes the command usually shares.
func (r *runner) flagWorkspace() string {
	dir := r.global.workspace
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// command is commandLine for the workspace of the command that is running.
func (r *runner) command(args string) string { return commandLine(r.flagWorkspace(), args) }

// command is commandLine for the workspace of the command that is running.
func (e *Env) command(args string) string { return commandLine(e.flagWorkspace, args) }

// command is commandLine for the workspace the menu or the hint is about.
func (s MenuState) command(args string) string { return commandLine(s.Workspace, args) }

// suggested are the commands text tells the operator to run.
func (e *Env) suggested(text string) []string { return suggested(text, e.flagWorkspace) }

// columns is tui.Columns at the width of the screen, with the commands the
// cells name kept whole.
func (e *Env) columns(rows [][]string, indent string) string {
	var commands []string
	for _, row := range rows {
		for _, cell := range row {
			commands = append(commands, e.suggested(cell)...)
		}
	}
	return tui.Columns(rows, indent, e.width(), commands...)
}
