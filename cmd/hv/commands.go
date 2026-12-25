package main

// commands.go is the one list of hv's subcommands. main dispatches from it,
// `hv help` and every `-h` print from it, `hv completion` completes from it,
// and `hv gen-docs` writes docs/CLI.md and the man pages from it. A subcommand
// that is not in this list does not run, so it cannot be missing from the help
// or the reference. CONTRIBUTING.md, "Adding a command", says what an entry
// needs; help_test.go fails on an entry without it.

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// command is one subcommand: what it is called, what it says about itself,
// and what runs it.
type command struct {
	// Name is the words after `hv`: "send", or "worktree ls" for a
	// subcommand. Set from the tree in init; an entry gives only its last word.
	Name string
	// Aliases are other words that run it: "list" for "worktree ls".
	Aliases []string
	// Args is what follows the name in the usage line, flags included:
	// "[-json] <name|id>". Empty when it takes nothing.
	Args string
	// Also holds further usage forms, each written after "hv ".
	Also []string
	// Summary is one short phrase in lower case with no full stop, as it reads
	// in the `hv help` list: "list the agents hv is running".
	Summary string
	// Long is the rest of the help: paragraphs, wrapped at 76 columns.
	Long string
	// Examples are command lines; a line starting with "#" is a comment.
	Examples []string
	// Exit lists the exit codes that mean something for this command. The
	// table every command shares is exitCodes.
	Exit []exitDoc
	// Section is the heading the `hv help` list shows it under.
	Section section
	// Hidden commands run, and answer `hv help <name>`, but are left out of
	// the list, the completion and the reference: other programs invoke them.
	Hidden bool
	// Run runs it with the arguments after its name. Nil for a group, which
	// only holds Subs.
	Run func(args []string) int
	// Subs are its subcommands: `hv worktree ls`.
	Subs []*command

	parent *command
}

// exitDoc is one exit code and what it means.
type exitDoc struct {
	Code  int
	Means string
}

// section is a heading in the `hv help` list.
type section int

const (
	secAgents section = iota
	secDaemon
	secSetup
	secScript
)

// exitCodes is the table every command shares, written into docs/CLI.md. The
// constants are in agentcmd.go; help_test.go checks this table against them.
var exitCodes = []exitDoc{
	{exitOK, "success"},
	{exitError, "a failure: the daemon could not be reached, a write failed, a check failed"},
	{exitUsage, "a usage error: an unknown command or flag, a missing or extra argument, a bad value"},
	{exitNotFound, "no such agent, session or worktree, an ambiguous name, or no daemon running when one was named. `keep-awake` and `upgrade` use 3 differently: see each"},
	{exitRefused, "refused, and nothing was done: `send` to an agent that is not at rest, `worktree rm` of a worktree an agent works in or that would lose work"},
	{exitTimeout, "`wait` gave up after `-timeout`"},
}

// rootCmd is plain `hv`: the Console, and the flags that turn it into a
// one-shot listing. Its help is the list of commands.
var rootCmd = &command{
	Name:    "",
	Args:    "[-once | -json] [-poll n] [-timeout d]",
	Summary: "one terminal for all your coding agents",
	Long: `With no command, hv opens the Console: every agent on the machine, ranked by
which of them is waiting on you. It needs a terminal. -once and -json print
the same list once and exit, which is how hv is scripted and tested without
one.`,
	Examples: []string{
		"hv",
		"hv -once",
		"hv -json | jq '.[] | select(.bucket == \"waiting on you\")'",
	},
	Exit: []exitDoc{
		{exitError, "no discovery source works on this platform"},
	},
}

// rootOptions are plain hv's flags.
type rootOptions struct {
	once, asJSON *bool
	poll         *int
	timeout      *time.Duration
}

func rootFlags(fs *flag.FlagSet) rootOptions {
	return rootOptions{
		once:    fs.Bool("once", false, "print the ranked Inbox once and exit"),
		asJSON:  fs.Bool("json", false, "print the ranked Inbox as JSON and exit"),
		poll:    fs.Int("poll", 2, "console refresh interval in seconds"),
		timeout: fs.Duration("timeout", 10*time.Second, "budget for one discovery scan (-once, -json)"),
	}
}

// commands is every subcommand, in the order `hv help` lists them. Filled in
// init: the entries refer to runHelp, which reads this list.
var commands []*command

func init() {
	commands = []*command{
		{
			Name: "open", Section: secAgents, Run: runOpen,
			Args:    "[-agent a] [project]",
			Summary: "go to the agent in a project, starting one if needed",
			Long: `With no project, list the git repositories hv can see under the configured
project roots. With one, attach to the agent running in it, or start one there.
A name matches exactly first, then as a prefix, then anywhere in the name or
path. A name that matches several projects lists them and opens nothing.`,
			Examples: []string{"hv open", "hv open api", "hv open api -agent codex"},
			Exit: []exitDoc{
				{exitError, "no project matches, or several do, or none were found"},
			},
		},
		{
			Name: "new", Section: secAgents, Run: runNew,
			Args:    "[flags] [-- command...]",
			Summary: "start an agent here and open it",
			Long: `Start a session in the daemon and attach to it, starting the daemon if none
is running. With no command it runs the configured agent (` + "`hv config`" + ` lists
them). Flags go before the command; everything after the first argument that is
not a flag is the command to run.

-worktree starts the agent in a new git worktree of this repository, on a new
branch hv/<name>, so several agents can work on one repository without editing
each other's files. An existing branch or worktree of that name is refused
unless -reuse.`,
			Examples: []string{
				"hv new",
				"hv new -name api -dir ~/src/api",
				"hv new -agent codex",
				"hv new -worktree fix-login",
				"hv new -d -- bash -l",
			},
		},
		{
			Name: "attach", Section: secAgents, Run: runAttach,
			Args:    "[name|id]",
			Summary: "open a running agent",
			Long: `Attach the Console to one session. With no argument it attaches to the only
session; with several it opens the Console to pick from, or, with no
terminal, lists them and exits 1. A reference matches an exact id, then an
exact name, then a unique prefix of either.`,
			Examples: []string{"hv attach", "hv attach api"},
			Exit: []exitDoc{
				{exitError, "no daemon, no such session, or several sessions and no terminal to pick on"},
			},
		},
		{
			Name: "ls", Section: secAgents, Run: runLs,
			Summary: "list the agents hv is running",
			Long: `List the daemon's sessions with a STATUS column: running, or how the agent
ended (finished: exit 0, failed: exit 3, failed: signal: killed). It never
starts a daemon: asking what runs must not change what runs. With no daemon it
prints "no hv daemon running" and exits 0.`,
		},
		{
			Name: "kill", Section: secAgents, Run: runKill,
			Args:    "[-f] <name|id>...",
			Summary: "stop an agent and its panes",
			Long: `End each named session and its panes. There is no flag to kill every
session: killing one stops a live agent mid-task. An agent's worktree is kept,
and kill says how to remove it.`,
			Examples: []string{"hv kill api", "hv kill -f api web"},
			Exit: []exitDoc{
				{exitError, "no daemon, or a session could not be killed"},
				{exitNotFound, "no session of that name or id, or an ambiguous one (the others are still killed)"},
			},
		},
		{
			Name: "restore", Section: secAgents, Run: runRestore,
			Args:    "[-forget]",
			Summary: "bring back the agents that were running when hv last stopped",
			Long: `Start again, each in its folder, the agents that were running when the daemon
last stopped without shutting them down: a reboot, a crash, ` + "`hv kill-daemon -f`" + `.
R in the Console does the same. Starts the daemon if none is running.

A Claude agent resumes the conversation it was in where hv recorded it (from
Claude Code's pid files or hv's hooks). Where it did not, one agent per folder
continues the folder's latest conversation, and any other agent in that folder
starts fresh, named in the output with the reason. A fresh start counts as
back.`,
			Exit: []exitDoc{
				{exitError, "no daemon could be started, or a pane did not come back (the list is kept)"},
			},
		},
		{
			Name: "up", Section: secAgents, Run: runUp,
			Args:    "[-f file] [-d] [-dry-run] [-init] [file]",
			Summary: "start the agents and layout a checked-in hv.json describes",
			Long: `Read hv.json (in this folder or the nearest one above, or the file named) and
start each session it describes that is not running: every pane with its agent
or command, folder and worktree, in its split tree with its ratios and focus,
and its first prompt once the agent is ready. Then attach to the first session,
unless -d. Running it again starts only what is missing: a session the file
started, one somebody else started under the same name, and an agent already
running in that folder are left alone. Every problem in the file is reported
with its line and column before anything starts. -dry-run prints the plan and
starts nothing, not even a daemon. -init writes a starter file from the
sessions running now, and never overwrites one. The format is in docs/HV.md
and docs/hv-up.schema.json.`,
			Examples: []string{
				"hv up -init",
				"hv up -dry-run",
				"hv up",
				"hv up -d -f ~/src/hv.json",
			},
			Exit: []exitDoc{
				{exitError, "a pane did not start, or the daemon could not be reached"},
				{exitUsage, "the file has a problem (each is printed with its line); nothing was started"},
			},
		},
		{
			Name: "down", Section: secAgents, Run: runDown,
			Args:    "[-f file] [-y] [file]",
			Summary: "stop the sessions hv up started from a file",
			Long: `Stop the sessions that hv up started from this file, and nothing else: a
session somebody started by hand is never stopped, whatever it is called. It
lists them and asks first; -y does not ask, and without a terminal it refuses
unless -y. Worktrees are kept, as with hv kill.`,
			Examples: []string{"hv down", "hv down -y -f ~/src/hv.json"},
			Exit: []exitDoc{
				{exitError, "a session could not be stopped"},
				{exitUsage, "no terminal to ask on and no -y; nothing was stopped"},
			},
		},
		{
			Name: "worktree", Section: secAgents,
			Summary: "list or remove the worktrees hv made",
			Long: `hv new -worktree puts an agent in a git worktree of its own. These list and
remove them.`,
			Subs: []*command{
				{
					Name: "ls", Aliases: []string{"list"}, Run: runWorktreeLsCmd,
					Args:    "[-dir d] [-json]",
					Summary: "list the worktrees hv made in this repository",
					Long: `For each worktree hv made in the repository: its branch, the agents working
in it, and what removing it would lose (uncommitted changes, commits no other
branch has).`,
				},
				{
					Name: "rm", Aliases: []string{"remove"}, Run: runWorktreeRmCmd,
					Args:    "[-force] [-dir d] <name>...",
					Summary: "remove a worktree hv made (refuses to lose work)",
					Long: `Remove each named worktree. It refuses while an agent works in it, and on
uncommitted changes or commits that no other branch has, unless -force. With
-force the changes are lost; the branch is kept, so its commits are not.`,
					Examples: []string{"hv worktree rm fix-login"},
					Exit: []exitDoc{
						{exitNotFound, "no worktree of that name"},
						{exitRefused, "an agent works in it, or removing it would lose work; nothing was removed"},
					},
				},
			},
		},
		{
			Name: "ack", Section: secAgents, Run: runAck,
			Args:    "<agent>",
			Summary: "set a waiting agent aside until its state changes",
			Long: `Move an agent out of the needs-you list until its state changes; m in the
Console does the same. <agent> is an id from ` + "`hv -json`" + ` (or a unique start of
one, like pid:1234), a name, or an hv session. Never starts a daemon.`,
			Examples: []string{"hv ack api"},
			Exit: []exitDoc{
				{exitError, "no such agent, or the mark could not be saved"},
			},
		},
		{
			Name: "snooze", Section: secAgents, Run: runSnooze,
			Args:    "[<agent> [duration]]",
			Summary: "set an agent aside for a while (default 1h); no agent: list them",
			Long: `Set an agent aside for duration, or until its state changes, whichever comes
first; z in the Console does the same. With no agent, list every agent that is
set aside.`,
			Examples: []string{"hv snooze", "hv snooze api", "hv snooze api 15m"},
			Exit: []exitDoc{
				{exitError, "no such agent, or the mark could not be saved"},
			},
		},
		{
			Name: "unsnooze", Section: secAgents, Run: runUnsnooze,
			Args:    "<agent> | -all",
			Summary: "put an agent that is set aside back in the list",
			Long: `Undo ` + "`hv ack`" + ` or ` + "`hv snooze`" + `; Z in the Console does the same. With no agent,
list every agent that is set aside.`,
			Examples: []string{"hv unsnooze api", "hv unsnooze -all"},
			Exit: []exitDoc{
				{exitError, "no such agent, or it is not set aside"},
			},
		},

		{
			Name: "restart", Section: secDaemon, Run: runRestart,
			Args:    "[-y]",
			Summary: "restart the daemon on this build and bring every agent back",
			Long: `Stop the daemon, start the one this binary is, and bring every agent back in
its folder, as hv restore does (see hv help restore for which conversation each
Claude agent comes back in). Whatever an agent is doing at that moment is
interrupted, so it asks first unless -y. ` + "`hv upgrade`" + ` moves to a new
build without stopping the agents; restart is for a daemon too old to upgrade
(on Windows, one from before the ConPTY handoff). Answering no leaves
everything as it was and exits 0.`,
			Exit: []exitDoc{
				{exitError, "the old daemon could not be reached or did not stop, or some panes did not come back"},
			},
		},
		{
			Name: "kill-daemon", Section: secDaemon, Run: runKillDaemon,
			Args:    "[-f]",
			Summary: "stop the daemon (refuses while agents are running)",
			Long: `Stop the daemon. It refuses while any session is alive unless -f, which kills
their panes and keeps the list for ` + "`hv restore`" + `. With no daemon it says so and
exits 0.`,
			Exit: []exitDoc{
				{exitError, "the daemon refused (sessions alive, no -f) or could not be reached"},
			},
		},
		{
			Name: "upgrade", Section: secDaemon, Run: runDaemonUpgrade,
			Args:    "[-reason s] [-timeout d]",
			Summary: "reload the daemon without restarting agents",
			Long: `Replace the running daemon's code with this binary's without restarting the
agents: their panes are carried across, not restarted. On Linux and macOS the
daemon execs itself and keeps its process id. On Windows it hands every pane
to a new daemon process, so the daemon's id changes and the agents' do not.
Attached Consoles are dropped and can reattach. It reports whether the panes
came back, because a daemon that is not the upgraded one (or that lost
sessions) means the agents did not survive.`,
			Exit: []exitDoc{
				{exitError, "no daemon, the upgrade was refused, or the daemon did not come back with the panes"},
				{3, "the running daemon cannot upgrade (a Windows daemon from before the ConPTY handoff); use `hv restart`"},
			},
		},
		{
			Name: "daemon", Section: secDaemon, Run: runDaemon,
			Args:    "[-v]",
			Summary: "run the pane daemon in the foreground",
			Long: `Run the daemon that owns the panes, in the foreground. hv starts one on its
own when a command needs it; this is for debugging. Stopping it stops the
agents in it.`,
		},

		{
			Name: "hooks", Section: secSetup, Run: runHooks,
			Args:    "[install | uninstall | status | diff] [-path file]",
			Summary: "let Claude Code report its exact state to hv",
			Long: `install adds hv's hooks to Claude Code's settings, so each agent reports what
it is doing instead of hv reading it off the screen. uninstall removes only
the entries hv wrote. status (the default) says whether they are installed and
current. diff prints what install would change, as a unified diff, and
changes nothing. -path acts on another settings file than ~/.claude/settings.json.`,
			Examples: []string{"hv hooks install", "hv hooks status", "hv hooks diff -path ./settings.json"},
			Exit: []exitDoc{
				{exitError, "status: not installed, or out of date; any other subcommand: it failed"},
				{exitUsage, "an unknown subcommand"},
			},
		},
		{
			Name: "config", Section: secSetup, Run: runConfig,
			Summary: "show the config file and what is in effect",
			Long: `Print the config file's path, whether it is in use, and the settings in
effect: the agent new panes run, the agents hv knows, notifications, where
worktrees go and the project roots.`,
		},
		{
			Name: "doctor", Section: secSetup, Run: runDoctor,
			Args:    "[-json]",
			Summary: "check everything hv depends on and say how to fix it",
			Long: `Check the daemon (reachable, the same build, its control channel private),
the config file, Claude Code's hooks, the agent CLIs on PATH, the cache
directory, keep-awake, the terminal, WSL, notifications and the restore list,
and print each as ✓, ! or ✗ with the command that fixes it. It only looks: it
never starts, stops or upgrades a daemon and never edits a setting.`,
			Exit: []exitDoc{
				{exitError, "a check failed (✗)"},
			},
		},
		{
			Name: "keep-awake", Section: secSetup, Run: runKeepAwake,
			Args:    "[off | on | agents] [flags]",
			Summary: "stop the machine sleeping while agents work",
			Long: `With no mode, report what a hold would do here, and change nothing. off never
holds; on holds while this command runs; agents holds only while an agent is
working. Under WSL a Linux process cannot stop Windows sleeping, so hv uses
the Windows-side helper hv-awake.exe and says so when it cannot.`,
			Examples: []string{"hv keep-awake", "hv keep-awake agents"},
			Exit: []exitDoc{
				{exitError, "the hold could not be taken"},
				{exitUsage, "an unknown mode"},
				{3, "degraded: the mode is recorded but no real hold can be taken here; the output says why and how to fix it"},
			},
		},
		{
			Name: "overseer", Section: secSetup, Run: runOverseer,
			Args:    "[-mode m] [-model m] [-d]",
			Summary: "an agent that looks after the others and tells you what needs you",
			Long: `Start the overseer, or open it if it is running: a Claude Code agent that
drives the others through hv's MCP server. Its mode decides what it may do
without asking; -mode sets it and keeps it for next time.`,
			Examples: []string{"hv overseer", "hv overseer -mode cautious -d"},
			Exit: []exitDoc{
				{exitUsage, "an unknown mode, or an argument it does not take"},
			},
			Subs: []*command{
				{
					Name: "mode", Run: runOverseerModeCmd,
					Args:    "[watch | cautious | semi | auto]",
					Summary: "what the overseer may do unasked",
					Long: `With no mode, list the modes and mark the one in effect. With one, set it;
a running overseer follows the change.`,
					Examples: []string{"hv overseer mode", "hv overseer mode semi"},
					Exit: []exitDoc{
						{exitUsage, "an unknown mode"},
					},
				},
			},
		},
		{
			Name: "usage", Section: secSetup, Run: runUsage,
			Args:    "[-json]",
			Summary: "tokens each agent chat has used, wherever it runs",
		},
		{
			Name: "version", Aliases: []string{"--version", "-version", "-v"}, Section: secSetup, Run: runVersion,
			Args:    "[-json]",
			Summary: "this build, and the running daemon's",
			Long: `Print this build's version, commit, date, Go version and platform, and
whether a running daemon is the same build. It never starts a daemon.`,
		},
		{
			Name: "completion", Section: secSetup, Run: runCompletion,
			Args:    "<powershell | bash | zsh | fish>",
			Summary: "print a shell completion script",
			Long: `Print a script that completes hv's commands, and agent names for the
commands that take one (asked of ` + "`hv ls`" + `, which never starts a daemon).`,
			Examples: []string{
				"source <(hv completion bash)",
				"hv completion zsh > \"${fpath[1]}/_hv\"",
				"hv completion fish > ~/.config/fish/completions/hv.fish",
				"hv completion powershell | Out-String | Invoke-Expression",
			},
			Exit: []exitDoc{
				{exitUsage, "no shell, or one hv has no script for"},
			},
		},
		{
			Name: "help", Aliases: []string{"-h", "--help", "-help"}, Section: secSetup, Run: runHelp,
			Args:    "[command]",
			Summary: "this list, or one command's usage, flags and exit codes",
			Long: `hv help <command> prints the same text as hv <command> -h and
hv <command> --help.`,
			Examples: []string{"hv help", "hv help send", "hv help worktree rm"},
			Exit: []exitDoc{
				{exitUsage, "no such command"},
			},
		},

		{
			Name: "status", Section: secScript, Run: runStatus,
			Args:    "[-json] [name|id...]",
			Summary: "an agent's state (-json for machines)",
			Long: `Print each agent's state, why, and where it runs; every agent hv runs when
none is named. With no daemon and no name it prints "no hv daemon running"
and exits 0. -json is the schema in docs/AGENT-API.md.`,
			Examples: []string{"hv status", "hv status -json api"},
			Exit: []exitDoc{
				{exitNotFound, "a named agent does not exist or is ambiguous, or no daemon is running"},
			},
		},
		{
			Name: "peek", Section: secScript, Run: runPeek,
			Args:    "[flags] <name|id>",
			Summary: "print what is on an agent's screen",
			Long: `Print the agent's visible screen, and with -scrollback N the history above it.
-grep prints only the lines of the screen and its history (-scrollback N lines,
10,000 when not given) that contain the pattern, each once, oldest first:
literal text unless -regex, smart case (any capital letter makes it exact). An
alternate-screen frame (Claude Code draws on one) is searched as it looks now.
No match is not an error: it exits 0 and prints nothing.`,
			Examples: []string{
				"hv peek api",
				"hv peek api -lines 20",
				"hv peek -json -scrollback 200 api",
				"hv peek api -grep 'error'",
				"hv peek -json -regex -grep 'exit code [0-9]+' api",
			},
			Exit: []exitDoc{
				{exitNotFound, "no such agent, an ambiguous name, or no daemon running"},
			},
		},
		{
			Name: "send", Section: secScript, Run: runSend,
			Args:    "[flags] <name|id> [--] <text...>",
			Also:    []string{"send [flags] <name|id> -", "send -option <label> <name|id>"},
			Summary: "type into an agent that is idle, and submit",
			Long: `Type the text into the agent's input and press its submit key, only when the
agent is at rest: idle, its input box empty, no menu on the screen. Otherwise
nothing is typed and it exits 4. - reads the text from stdin (at most 1 MiB);
-- ends the flags, so the text may start with -. -queue holds the text for the
daemon to deliver once the agent is at rest. -option answers the menu on the
screen by the exact label of one of its options (Claude Code's trust dialog
says "Yes, I trust this folder", or "Yes, I trust this repository" in a git
repository or a -worktree agent). It never retries: exit 1 with
"may have reached the agent" means check with hv peek before sending again.
The rules are in docs/AGENT-API.md.`,
			Examples: []string{
				"hv send api \"run the tests\"",
				"git diff | hv send api -",
				"hv send -queue api \"now open a PR\"",
				"hv send -option \"Yes, I trust this folder\" api",
				"hv send -option \"Yes, I trust this repository\" api",
			},
			Exit: []exitDoc{
				{exitError, "the write failed, perhaps part-way"},
				{exitUsage, "missing text, or text with control characters"},
				{exitNotFound, "no such agent, an ambiguous name, or no daemon running"},
				{exitRefused, "the agent is not at rest, or the menu has no such option; nothing was typed"},
			},
		},
		{
			Name: "queue", Section: secScript, Run: runQueue,
			Args:    "[-json] [name|id...]",
			Summary: "messages held by send -queue until an agent is at rest",
			Long: `List the messages ` + "`hv send -queue`" + ` holds, per agent, and what became of the
last few: delivered, cancelled, undelivered, abandoned or failed.`,
			Exit: []exitDoc{
				{exitNotFound, "a named agent does not exist, or no daemon is running"},
			},
			Subs: []*command{
				{
					Name: "cancel", Run: runQueueCancel,
					Args:    "<name|id> <message-id | all>",
					Summary: "take back a held message",
					Long: `Take back one held message by its id (` + "`hv queue`" + ` lists them), or every
message held for the agent with all. A message already being typed cannot be
cancelled.`,
					Examples: []string{"hv queue cancel api a3b81737035f725d", "hv queue cancel api all"},
					Exit: []exitDoc{
						{exitNotFound, "no such agent, or that message is not held"},
					},
				},
			},
		},
		{
			Name: "wait", Section: secScript, Run: runWait,
			Args:    "[flags] [name|id...]",
			Summary: "sleep until an agent needs you or finishes",
			Long: `Block until one of the agents (every agent hv runs, when none is named)
meets the condition, print it, and exit 0. -edge ignores agents already in the
state when the wait starts. ctrl-c ends it.`,
			Examples: []string{
				"hv wait api",
				"hv wait -for waiting -timeout 30m",
				"hv send api \"run the tests\" && hv wait -for idle api",
			},
			Exit: []exitDoc{
				{exitNotFound, "no such agent, or no daemon running"},
				{exitTimeout, "-timeout passed before the condition held"},
			},
		},
		{
			Name: "record", Section: secScript,
			Summary: "record an agent's pane to an asciicast file, in the daemon",
			Long: `The daemon records, so a recording goes on with no Console open, until it is
stopped, the agent exits, or the file reaches its size limit ("record_max_mb",
default 256 MiB). Nothing is recorded unless asked; "record_all": true in
config.json records every pane the daemon starts. A recording holds
everything the agent prints, secrets included: it is created readable by
your account alone and never overwrites a file. Without -o it goes to hv's
cache directory (` + "`hv record ls`" + ` prints where). The file is asciicast v2:
it plays in ` + "`hv replay`" + `, asciinema and agg.`,
			Subs: []*command{
				{
					Name: "start", Run: runRecordStart,
					Args:     "[-o file.cast] <name|id>",
					Summary:  "start recording an agent's pane",
					Examples: []string{"hv record start api", "hv record start api -o ~/api-night.cast"},
					Exit: []exitDoc{
						{exitNotFound, "no such agent, an ambiguous name, or no daemon running"},
					},
				},
				{
					Name: "stop", Run: runRecordStop,
					Args:    "<name|id>",
					Summary: "stop recording, and print the file, its size and any gaps",
					Long: `A gap is a place where the agent printed faster than the file could be
written: the output there was dropped, never the agent slowed, and the file
has a marker event at that point.`,
					Examples: []string{"hv record stop api"},
					Exit: []exitDoc{
						{exitNotFound, "no such agent, or it is not being recorded"},
					},
				},
				{
					Name: "ls", Aliases: []string{"list"}, Run: runRecordList,
					Args:    "[-json]",
					Summary: "list the recordings in progress, and where new ones go",
				},
			},
		},
		{
			Name: "replay", Aliases: []string{"play"}, Section: secScript, Run: runReplay,
			Args:    "[-speed n] [-idle-limit d] <file.cast>",
			Summary: "play a recording in this terminal",
			Long: `Play an asciicast v2 file's output with its timing. -speed 4 plays four
times as fast; -idle-limit 2s cuts every pause to at most two seconds (the
default is the file's idle_time_limit, if it has one). Resize and marker
events are not shown: a player cannot resize the terminal it runs in, and it
says so when this terminal is smaller than the recording. ctrl+c stops it.`,
			Examples: []string{"hv replay api.cast", "hv replay -speed 4 -idle-limit 2s api.cast"},
		},
		{
			Name: "mcp", Section: secScript, Run: runMCP,
			Args:    "[-overseer]",
			Summary: "the same as an MCP server: claude mcp add hv -- hv mcp",
			Long: `Serve hv's agent commands as Model Context Protocol tools on stdin and
stdout, for an agent to drive other agents. stdout carries protocol messages
only; diagnostics go to stderr.`,
			Examples: []string{"claude mcp add hv -- hv mcp"},
		},

		{
			Name: "agent-hook", Hidden: true, Run: runAgentHook,
			Args:    "[-state-dir d] <harness> [event] [payload]",
			Summary: "invoked by Claude Code's hooks; not for humans",
			Long: `Records the state a Claude Code hook reports. It always exits 0 and prints
nothing, because a failing hook can block the user's tool call.`,
		},
		{
			Name: "overseer-gate", Hidden: true, Run: runOverseerGateCmd,
			Summary: "the overseer's PreToolUse hook; not for humans",
			Long: `Reads a tool call from stdin and answers whether the overseer's mode allows
it. Claude Code invokes it.`,
		},
		{
			Name: "gen-docs", Hidden: true, Run: runGenDocs,
			Args:    "[-md file] [-man dir] [-version v] [-check]",
			Summary: "write docs/CLI.md and the man pages from this list",
			Long: `Run from the repository root: go run ./cmd/hv gen-docs. -check writes
nothing and exits 1 if docs/CLI.md is not what it would write.`,
			Exit: []exitDoc{
				{exitError, "-check: the file is stale; otherwise a write failed"},
			},
		},
	}
	for _, c := range commands {
		link(c, nil)
	}
}

// link sets each subcommand's full name and parent.
func link(c, parent *command) {
	if parent != nil {
		c.parent = parent
		c.Name = parent.Name + " " + c.Name
	}
	for _, s := range c.Subs {
		link(s, c)
	}
}

// word is the last word of the command's name: "rm" for "worktree rm".
func (c *command) word() string {
	return c.Name[strings.LastIndex(c.Name, " ")+1:]
}

// path is how the command is typed: "hv worktree rm", or "hv" for the root.
func (c *command) path() string {
	if c.Name == "" {
		return "hv"
	}
	return "hv " + c.Name
}

// usageLines are the command's usage forms.
func (c *command) usageLines() []string {
	first := c.path()
	switch {
	case c.Run == nil && len(c.Subs) > 0:
		first += " <command>"
	case c.Args != "":
		first += " " + c.Args
	}
	lines := []string{first}
	for _, a := range c.Also {
		lines = append(lines, "hv "+a)
	}
	return lines
}

// matches reports whether word names c.
func (c *command) matches(word string) bool {
	return word == c.word() || slices.Contains(c.Aliases, word)
}

// findIn returns the command in list that word names, or nil.
func findIn(list []*command, word string) *command {
	for _, c := range list {
		if c.matches(word) {
			return c
		}
	}
	return nil
}

// lookup returns the command a full name names ("worktree rm", or "hv" for the
// root), or nil.
func lookup(name string) *command {
	if name == "hv" || name == "" {
		return rootCmd
	}
	words := strings.Fields(name)
	c := findIn(commands, words[0])
	for _, w := range words[1:] {
		if c == nil {
			return nil
		}
		c = findIn(c.Subs, w)
	}
	return c
}

// walk calls fn for every command and subcommand, in order.
func walk(list []*command, fn func(*command)) {
	for _, c := range list {
		fn(c)
		walk(c.Subs, fn)
	}
}

// runCommand runs c with the arguments after its name. A word naming one of
// its subcommands runs that instead; a group with no Run of its own answers
// -h, and refuses anything else with a suggestion.
func runCommand(c *command, args []string) int {
	if len(c.Subs) > 0 && len(args) > 0 {
		if s := findIn(c.Subs, args[0]); s != nil {
			return runCommand(s, args[1:])
		}
	}
	if c.Run != nil {
		return c.Run(args)
	}
	switch {
	case len(args) > 0 && isHelpArg(args[0]):
		writeHelp(cliOut, c, nil)
		return exitOK
	case len(args) == 0:
		fmt.Fprintf(cliErr, "hv: %s needs a subcommand: %s\n", c.Name, strings.Join(subWords(c), ", "))
	default:
		fmt.Fprintf(cliErr, "hv: unknown command %q for %s%s\n", args[0], c.path(), didYouMean(args[0], subWords(c)))
	}
	fmt.Fprintf(cliErr, "Run 'hv help %s' for usage.\n", c.Name)
	return exitUsage
}

// subWords are the words that name c's subcommands.
func subWords(c *command) []string {
	out := make([]string, 0, len(c.Subs))
	for _, s := range c.Subs {
		out = append(out, s.word())
	}
	return out
}

// topWords are the words that run a visible top-level command.
func topWords() []string {
	var out []string
	for _, c := range commands {
		if !c.Hidden {
			out = append(out, c.word())
		}
	}
	return out
}

func isHelpArg(a string) bool {
	return a == "-h" || a == "-help" || a == "--help"
}

// unknownCommand reports a first word that is not a command.
func unknownCommand(word string) int {
	fmt.Fprintf(cliErr, "hv: unknown command %q%s\n", word, didYouMean(word, topWords()))
	fmt.Fprintln(cliErr, "Run 'hv help' for the list.")
	return exitUsage
}

// didYouMean is " (did you mean "x"?)" for the closest of the candidates, or
// "" when none is close.
func didYouMean(word string, candidates []string) string {
	if s := closest(word, candidates); s != "" {
		return fmt.Sprintf(" (did you mean %q?)", s)
	}
	return ""
}

// closest returns the candidate nearest to word: one it is a prefix of, or one
// within a third of its length in edits (at least 1, at most 3). "" when none
// is near enough to be a fair guess.
func closest(word string, candidates []string) string {
	if word == "" {
		return ""
	}
	best, bestD := "", 0
	limit := max(1, min(3, len(word)/3))
	for _, c := range candidates {
		if strings.HasPrefix(c, word) && len(word) >= 2 {
			return c
		}
		if d := editDistance(word, c); d <= limit && (best == "" || d < bestD) {
			best, bestD = c, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance between a and b, counting a swap
// of two neighbouring letters as one edit.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev2 := make([]int, len(rb)+1)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				cur[j] = min(cur[j], prev2[j-2]+1)
			}
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[len(rb)]
}

// runOverseerGateCmd adapts the overseer's hook to the command table.
func runOverseerGateCmd([]string) int {
	return runOverseerGate(os.Stdin, os.Stdout, overseerMode(), overseerMayTouch)
}

// runOverseerModeCmd is `hv overseer mode`, with its -h.
func runOverseerModeCmd(args []string) int {
	fs := newFlagSet("overseer mode")
	pos, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	return runOverseerMode(pos, os.Stdout)
}

func runWorktreeLsCmd(args []string) int { return runWorktreeLs(args, os.Stdout) }
func runWorktreeRmCmd(args []string) int { return runWorktreeRm(args, os.Stdout) }
