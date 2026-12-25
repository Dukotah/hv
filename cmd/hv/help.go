package main

// help.go prints what commands.go says: the `hv help` list, and one command's
// usage, flags, examples and exit codes for `hv <command> -h`, `--help` and
// `hv help <command>`, which are the same text by construction. Flags are not
// written down twice: a command's help reads them off the flag set the
// command itself parses, when that parse meets -h.

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/Dukotah/hv/internal/ui"
)

// cliOut and cliErr are where help and usage errors go. Variables so tests can
// read them.
var (
	cliOut io.Writer = os.Stdout
	cliErr io.Writer = os.Stderr
)

// helpCapture, when set, receives a command's flag set at -h instead of the
// help being printed. It is how gen-docs and the tests learn a command's
// flags without running it.
var helpCapture func(c *command, fs *flag.FlagSet)

// newFlagSet builds a subcommand flag set named after the command ("worktree
// rm"), which is how its help is found. ContinueOnError so a bad flag is a
// usage exit, not a panic, and so -h is distinguishable from a mistake. The
// flag package's own messages are silenced: flagError prints them, in hv's
// form.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// parseFlags parses and reports whether the caller should stop: -h prints the
// command's help and exits 0, a bad flag exits 2. Parsing stops at the first
// argument that is not a flag; parseOrExit is the form that takes flags
// anywhere.
func parseFlags(fs *flag.FlagSet, args []string) (int, bool) {
	if err := fs.Parse(args); err != nil {
		return flagError(fs, err), true
	}
	return 0, false
}

// parseNoArgs is parseFlags for a command that takes no arguments: one is a
// usage error, not something to ignore.
func parseNoArgs(fs *flag.FlagSet, args []string) (int, bool) {
	pos, code, done := parseOrExit(fs, args)
	if done {
		return code, true
	}
	if len(pos) > 0 {
		return usageError(fs.Name(), fmt.Sprintf("unexpected argument %q", pos[0])), true
	}
	return 0, false
}

// flagError handles what fs.Parse returned: the help for -h, else the error,
// the closest flag the user may have meant, and the usage line.
func flagError(fs *flag.FlagSet, err error) int {
	if errors.Is(err, flag.ErrHelp) {
		showHelp(fs)
		return exitOK
	}
	msg := err.Error()
	if bad, ok := strings.CutPrefix(msg, "flag provided but not defined: -"); ok {
		var names []string
		fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
		if s := closest(strings.TrimLeft(bad, "-"), names); s != "" {
			msg += fmt.Sprintf(" (did you mean -%s?)", s)
		}
	}
	return usageError(fs.Name(), msg)
}

// usageError prints a usage mistake for the command called name, with its
// usage line and where to read more, and returns the usage exit code.
func usageError(name, msg string) int {
	c := lookup(name)
	if c == nil {
		fmt.Fprintf(cliErr, "hv: %s: %s\n", name, msg)
		return exitUsage
	}
	if c == rootCmd {
		fmt.Fprintf(cliErr, "hv: %s\n", msg)
	} else {
		fmt.Fprintf(cliErr, "hv: %s: %s\n", c.Name, msg)
	}
	fmt.Fprintf(cliErr, "usage: %s\n", c.usageLines()[0])
	fmt.Fprintf(cliErr, "Run '%s' for more.\n", strings.TrimSpace("hv help "+c.Name))
	return exitUsage
}

// showHelp prints the help of the command fs belongs to.
func showHelp(fs *flag.FlagSet) {
	c := lookup(fs.Name())
	if helpCapture != nil {
		helpCapture(c, fs)
		return
	}
	if c == nil {
		// A flag set that is not a command's: say what it has.
		fmt.Fprintf(cliOut, "usage: hv %s [flags]\n", fs.Name())
		writeFlags(cliOut, fs)
		return
	}
	if c == rootCmd {
		writeOverview(cliOut)
		return
	}
	writeHelp(cliOut, c, fs)
}

// runHelp is `hv help [command...]`.
func runHelp(args []string) int {
	fs := newFlagSet("help")
	pos, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if len(pos) == 0 {
		writeOverview(cliOut)
		return exitOK
	}
	c := findIn(commands, pos[0])
	if c == nil {
		return unknownCommand(pos[0])
	}
	for _, w := range pos[1:] {
		s := findIn(c.Subs, w)
		if s == nil {
			fmt.Fprintf(cliErr, "hv: unknown command %q for %s%s\n", w, c.path(), didYouMean(w, subWords(c)))
			fmt.Fprintf(cliErr, "Run 'hv help %s' for usage.\n", c.Name)
			return exitUsage
		}
		c = s
	}
	if c.Hidden || c.Run == nil {
		// Never run a hidden command to read its flags: overseer-gate reads
		// stdin, agent-hook answers nothing. A group has no flags.
		writeHelp(cliOut, c, nil)
		return exitOK
	}
	// The command's own -h: the same text `hv <command> -h` prints, from the
	// same flag set.
	return c.Run([]string{"-h"})
}

// writeHelp prints one command's help. fs is its flag set, nil when it has
// none (a group) or it is not to be run to find out (a hidden command).
func writeHelp(w io.Writer, c *command, fs *flag.FlagSet) {
	fmt.Fprintf(w, "%s — %s\n\nUsage:\n", c.path(), c.Summary)
	for _, l := range c.usageLines() {
		fmt.Fprintf(w, "  %s\n", l)
	}
	if c.Long != "" {
		fmt.Fprintf(w, "\n%s\n", strings.TrimSpace(c.Long))
	}
	if len(c.Subs) > 0 {
		fmt.Fprintln(w, "\nCommands:")
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		for _, s := range c.Subs {
			fmt.Fprintf(tw, "  %s\t%s\n", s.word(), s.Summary)
		}
		_ = tw.Flush()
	}
	if fs != nil && hasFlags(fs) {
		fmt.Fprintln(w, "\nFlags:")
		writeFlags(w, fs)
	}
	if len(c.Examples) > 0 {
		fmt.Fprintln(w, "\nExamples:")
		for _, e := range c.Examples {
			fmt.Fprintf(w, "  %s\n", e)
		}
	}
	if len(c.Exit) > 0 {
		fmt.Fprintln(w, "\nExit codes:")
		fmt.Fprintf(w, "  0  success\n")
		for _, e := range c.Exit {
			for i, l := range wrap(e.Means, 80-5) {
				if i == 0 {
					fmt.Fprintf(w, "  %d  %s\n", e.Code, l)
				} else {
					fmt.Fprintf(w, "     %s\n", l)
				}
			}
		}
		fmt.Fprintln(w, "  (the codes every command shares: docs/CLI.md)")
	}
	if len(c.Subs) > 0 {
		fmt.Fprintf(w, "\nRun 'hv help %s <command>' for one of them.\n", c.Name)
	}
}

func hasFlags(fs *flag.FlagSet) bool {
	n := 0
	fs.VisitAll(func(*flag.Flag) { n++ })
	return n > 0
}

// flagDoc is one flag as help and the reference show it.
type flagDoc struct {
	Name    string // "confirm"
	Arg     string // "duration"; "" for a switch
	Usage   string
	Default string // "" when the zero value
}

func (f flagDoc) synopsis() string {
	if f.Arg == "" {
		return "-" + f.Name
	}
	return "-" + f.Name + " " + f.Arg
}

// flagDocs reads fs's flags, in name order.
func flagDocs(fs *flag.FlagSet) []flagDoc {
	var out []flagDoc
	fs.VisitAll(func(f *flag.Flag) {
		arg, usage := flag.UnquoteUsage(f)
		d := flagDoc{Name: f.Name, Arg: arg, Usage: usage}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			d.Arg = ""
		}
		switch {
		case f.DefValue == "", f.DefValue == "false", f.DefValue == "0", f.DefValue == "0s":
		case fmt.Sprintf("%T", f.Value) == "*flag.stringValue":
			d.Default = fmt.Sprintf("%q", f.DefValue) // as Go's own -h shows a string
		default:
			d.Default = f.DefValue
		}
		out = append(out, d)
	})
	return out
}

// writeFlags prints fs's flags the way Go tools do: the flag on one line, what
// it does on the next.
func writeFlags(w io.Writer, fs *flag.FlagSet) {
	for _, f := range flagDocs(fs) {
		fmt.Fprintf(w, "  %s\n", f.synopsis())
		line := f.Usage
		if f.Default != "" {
			line += fmt.Sprintf(" (default %s)", f.Default)
		}
		for _, l := range wrap(line, 80-6) {
			fmt.Fprintf(w, "      %s\n", l)
		}
	}
}

// wrap breaks text into lines of at most width columns, at spaces. A word
// longer than width gets a line of its own.
func wrap(text string, width int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		switch {
		case line == "":
			line = word
		case len([]rune(line))+1+len([]rune(word)) <= width:
			line += " " + word
		default:
			lines = append(lines, line)
			line = word
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// sectionHeads are the `hv help` list's headings, in order. The first has
// none: it follows the Console's own line.
var sectionHeads = []struct {
	sec  section
	head string
}{
	{secAgents, ""},
	{secDaemon, "Closing the window never stops an agent. They run in a background daemon:"},
	{secSetup, "Setup and scripting:"},
	{secScript, "Driving agents from a script or another agent (docs/AGENT-API.md):"},
}

// writeOverview prints `hv help`: every visible command, by section.
func writeOverview(w io.Writer) {
	fmt.Fprint(w, ui.BannerASCII)
	fmt.Fprintf(w, "\nhv — %s\n", rootCmd.Summary)
	for i, s := range sectionHeads {
		if s.head != "" {
			fmt.Fprintf(w, "\n%s\n", s.head)
		}
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		if s.sec == secAgents {
			fmt.Fprintf(tw, "  hv\tthe Console: every agent, and which ones are waiting on you\n")
		}
		if s.sec == secSetup {
			fmt.Fprintf(tw, "  hv -once | -json\tprint the agent list once and exit\n")
		}
		walk(commands, func(c *command) {
			top := c
			for top.parent != nil {
				top = top.parent
			}
			if top.Section != s.sec || top.Hidden || c.Run == nil {
				return
			}
			fmt.Fprintf(tw, "  %s\t%s\n", c.path(), c.Summary)
		})
		_ = tw.Flush()
		if i == 0 {
			fmt.Fprint(w, `
In the Console:  enter open · n new · o projects · / filter · ? all keys · q quit
Inside an agent: ctrl+] then  d back to the Console · [ scrollback · | - split · ? all keys
`)
		}
	}
	fmt.Fprint(w, `
Run 'hv help <command>' (or hv <command> -h) for its flags, examples and exit codes.
Every command and exit code: docs/CLI.md, or man hv.
`)
}
