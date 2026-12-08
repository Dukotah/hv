//go:build unix

// Command fakeagent stands in for claude, codex and gemini in the README
// screenshots. Installed under those names, it draws the screen the real CLI
// shows in one state (working, idle or an approval prompt), in the shapes of
// the tuios.dev/harness screen corpus, so hv classifies it with its bundled
// rules exactly as it would the real agent. The state is picked by the folder
// it runs in; see run.sh.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"
)

const (
	reset = "\x1b[0m"
	dim   = "\x1b[2m"
	bold  = "\x1b[1m"
	green = "\x1b[32m"
	blue  = "\x1b[34m"
	cyan  = "\x1b[36m"
	mag   = "\x1b[35m"
	gray  = "\x1b[90m"
	amber = "\x1b[33m"
)

func main() {
	name := filepath.Base(os.Args[0])
	if len(os.Args) > 1 && os.Args[1] == "agents" { // claude agents --json --all
		fmt.Println("[]")
		return
	}
	dir, _ := os.Getwd()
	proj := filepath.Base(dir)
	fmt.Print("\x1b[?25l") // the real CLIs draw their own cursor, or none
	start := time.Now()
	for {
		w, _, err := term.GetSize(os.Stdout.Fd())
		if err != nil || w < 20 {
			w = 100
		}
		secs := int(time.Since(start).Seconds())
		fmt.Print("\x1b[H\x1b[2J" + strings.Join(screen(name, proj, w, secs), "\r\n"))
		time.Sleep(time.Second)
	}
}

// footer puts right at the right edge of a w-wide line, after left.
func footer(left, right string, w int) string {
	gap := w - len([]rune(left)) - len([]rune(right)) - 2
	if gap < 1 {
		return left
	}
	return left + strings.Repeat(" ", gap) + right
}

func rule(w int) string { return gray + strings.Repeat("─", w) + reset }

func screen(name, proj string, w, s int) []string {
	switch name + "/" + proj {
	case "claude/billing": // needs input: a permission prompt
		return []string{
			green + "⏺" + reset + " I'll add the migration for the invoice_items table, then apply it.",
			"",
			green + "⏺" + reset + " " + bold + "Write" + reset + "(migrations/0042_invoice_items.sql)",
			"  ⎿  Wrote 38 lines to migrations/0042_invoice_items.sql",
			"",
			rule(w),
			" " + bold + blue + "Bash command" + reset,
			"",
			"   npm run db:migrate",
			"   " + dim + "Apply pending database migrations" + reset,
			"",
			" Do you want to proceed?",
			" " + blue + "❯ 1. Yes" + reset,
			"   2. Yes, and don't ask again for: npm run db:migrate:*",
			"   3. No, and tell Claude what to do differently (esc)",
			rule(w),
		}
	case "claude/web": // working
		return []string{
			green + "⏺" + reset + " " + bold + "Update" + reset + "(src/components/Checkout.tsx)",
			"  ⎿  Updated src/components/Checkout.tsx with 14 additions and 3 removals",
			"",
			green + "⏺" + reset + " Running the component tests against the new layout.",
			"",
			amber + "✻" + reset + amber + " Thinking…" + reset + dim + fmt.Sprintf(" (%ds · ↑ 3.1k tokens)", 41+s) + reset,
			"",
			rule(w),
			"❯ ",
			rule(w),
			dim + "  ⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt" + reset,
		}
	case "claude/mobile": // idle: the turn is over, the box is empty
		return []string{
			green + "⏺" + reset + " Done. The settings screen now remembers the last tab you opened,",
			"  and the snapshot tests are updated.",
			"",
			rule(w),
			"❯ ",
			rule(w),
			dim + "  ⏵⏵ auto mode on (shift+tab to cycle)" + reset,
		}
	case "codex/api", "codex/search": // working
		ran, ok, task, t0 := "go test ./internal/handlers/", "ok   ./internal/handlers   0.214s", "Add rate limiting to the public endpoints", 12
		if proj == "search" {
			ran, ok, task, t0 = "cargo build --release", "Finished release target in 38.2s", "Rebuild the index with the new tokenizer", 95
		}
		return []string{
			"• Ran " + ran,
			dim + "  └ " + ok + reset,
			"",
			"• " + bold + "Working" + reset + dim + fmt.Sprintf(" (%ds • esc to interrupt)", t0+s) + reset,
			"",
			bold + "›" + reset + " " + task,
			"",
			dim + footer("  ? for shortcuts", "96% context left", w) + reset,
		}
	case "codex/infra": // idle: the turn is over
		return []string{
			"• Ran terraform validate",
			dim + "  └ Success! The configuration is valid." + reset,
			"",
			"• The plan is ready: 3 to add, 1 to change, 0 to destroy.",
			"",
			bold + "›" + reset + dim + " Ask Codex to do anything" + reset,
			"",
			dim + footer("  ? for shortcuts", "100% context left", w) + reset,
		}
	case "gemini/docs": // working
		spin := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}[s%10]
		bw := min(w, 80)
		return []string{
			mag + spin + reset + " Rewriting the quickstart guide" + dim + fmt.Sprintf(" (esc to cancel, %ds)", 4+s) + reset,
			"",
			gray + "╭" + strings.Repeat("─", bw-2) + "╮" + reset,
			gray + "│" + reset + " " + mag + ">" + reset + "   " + dim + "Type your message or @path/to/file" + reset + strings.Repeat(" ", max(bw-41, 0)) + gray + "│" + reset,
			gray + "╰" + strings.Repeat("─", bw-2) + "╯" + reset,
			cyan + "~/projects/docs (main*)" + reset + dim + footer("", "gemini-2.5-pro (97%)", bw-23) + reset,
		}
	}
	return []string{name + " in " + proj}
}
