package main

import (
	"fmt"
	"os"
	"strings"
)

// completionSubcommands are the words completed in first position: every
// subcommand main() dispatches (aliases like -v aside) plus "completion"
// itself. TestCompletionScriptsMatchMain keeps this tied to main.go's switch,
// so a new subcommand cannot be forgotten here.
var completionSubcommands = []string{
	"ack", "agent-hook", "attach", "completion", "config", "daemon", "doctor", "help",
	"hooks", "keep-awake", "kill", "kill-daemon", "ls", "mcp", "new",
	"open", "overseer", "overseer-gate", "peek", "queue", "restore", "restart", "send", "snooze", "status", "unsnooze", "upgrade", "usage",
	"version", "wait", "worktree",
}

// completionAgentCommands are the subcommands whose first argument is an agent
// name or id: completing them asks `hv ls`, which never starts a daemon.
var completionAgentCommands = []string{"attach", "kill", "status", "peek", "queue", "send", "wait"}

// completionShells are the shells `hv completion` writes a script for.
var completionShells = []string{"powershell", "bash", "zsh", "fish"}

// runCompletion implements `hv completion <shell>`.
func runCompletion(args []string) int {
	fs := newFlagSet("completion")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "hv: completion needs a shell: %s\n", strings.Join(completionShells, ", "))
		return 2
	}
	script, ok := completionScript(fs.Arg(0))
	if !ok {
		fmt.Fprintf(os.Stderr, "hv: no completion script for %q: %s\n", fs.Arg(0), strings.Join(completionShells, ", "))
		return 2
	}
	fmt.Print(script)
	return 0
}

// completionScript returns the completion script for shell, and whether the
// shell is known. The scripts are plain shell text: hv has no shell framework,
// so this is where they live.
func completionScript(shell string) (string, bool) {
	switch shell {
	case "bash":
		return fmt.Sprintf(bashCompletion, strings.Join(completionSubcommands, " "), strings.Join(completionAgentCommands, "|")), true
	case "zsh":
		return fmt.Sprintf(zshCompletion, strings.Join(completionSubcommands, " "), strings.Join(completionAgentCommands, "|")), true
	case "fish":
		return fmt.Sprintf(fishCompletion, strings.Join(completionSubcommands, " "), strings.Join(completionAgentCommands, " ")), true
	case "powershell":
		quoted := make([]string, len(completionSubcommands))
		for i, c := range completionSubcommands {
			quoted[i] = "'" + c + "'"
		}
		agents := make([]string, len(completionAgentCommands))
		for i, c := range completionAgentCommands {
			agents[i] = "'" + c + "'"
		}
		return fmt.Sprintf(powershellCompletion, strings.Join(quoted, ", "), strings.Join(agents, ", ")), true
	}
	return "", false
}

// The agent names come from `hv ls` (never starting a daemon), skipping its
// header line; the NAME column is the first field of each row.

const bashCompletion = `_hv() {
    local cur="${COMP_WORDS[COMP_CWORD]}"
    if [ "$COMP_CWORD" -eq 1 ]; then
        COMPREPLY=($(compgen -W '%s' -- "$cur"))
        return
    fi
    case "${COMP_WORDS[1]}" in
    %s)
        local names
        names=$(hv ls 2>/dev/null | awk 'NR > 1 { print $1 }')
        COMPREPLY=($(compgen -W "$names" -- "$cur"))
        ;;
    completion)
        COMPREPLY=($(compgen -W 'powershell bash zsh fish' -- "$cur"))
        ;;
    worktree)
        [ "$COMP_CWORD" -eq 2 ] && COMPREPLY=($(compgen -W 'ls rm' -- "$cur"))
        ;;
    esac
}
complete -F _hv hv
`

const zshCompletion = `#compdef hv
_hv() {
    local -a cmds names
    if (( CURRENT == 2 )); then
        cmds=(%s)
        compadd -- $cmds
        return
    fi
    case $words[2] in
    (%s)
        names=(${(f)"$(hv ls 2>/dev/null | awk 'NR > 1 { print $1 }')"})
        compadd -- $names
        ;;
    (completion)
        compadd -- powershell bash zsh fish
        ;;
    (worktree)
        (( CURRENT == 3 )) && compadd -- ls rm
        ;;
    esac
}
if [ "$funcstack[1]" = "_hv" ]; then
    _hv "$@"
else
    compdef _hv hv
fi
`

const fishCompletion = `complete -c hv -f
complete -c hv -n '__fish_use_subcommand' -a '%s'
complete -c hv -n '__fish_seen_subcommand_from %s' -a '(hv ls 2>/dev/null | awk "NR > 1 { print \$1 }")'
complete -c hv -n '__fish_seen_subcommand_from completion' -a 'powershell bash zsh fish'
complete -c hv -n '__fish_seen_subcommand_from worktree; and not __fish_seen_subcommand_from ls rm' -a 'ls rm'
`

// The PowerShell completer works out WHICH word is being completed from the
// cursor, not from how many words there are: after "hv attach " the word being
// completed is the third, empty one, and counting the two typed words would
// offer subcommands there. Only the first argument of an agent command gets
// agent names; a message after the name gets nothing.
const powershellCompletion = `Register-ArgumentCompleter -Native -CommandName hv -ScriptBlock {
    param($wordToComplete, $commandAst, $cursorPosition)
    $before = @($commandAst.CommandElements | Where-Object { $_.Extent.EndOffset -le $cursorPosition })
    $position = $before.Count
    if ($wordToComplete -ne '') { $position-- }
    $results = if ($position -le 1) {
        @(%s)
    } elseif ($position -gt 2) {
        @()
    } else {
        switch ($commandAst.CommandElements[1].Value) {
            { $_ -in @(%s) } {
                hv ls 2>$null | Select-Object -Skip 1 | ForEach-Object { ($_ -split '\s+')[0] }
                break
            }
            'completion' {
                @('powershell', 'bash', 'zsh', 'fish')
                break
            }
            'worktree' {
                @('ls', 'rm')
                break
            }
            default { @() }
        }
    }
    $results | Where-Object { $_ -like "$wordToComplete*" } | ForEach-Object {
        [System.Management.Automation.CompletionResult]::new($_, $_, 'ParameterValue', $_)
    }
}
`
