// Package benchdata builds the terminal output the benchmarks feed through hv's
// hot paths. It is imported only by _test.go files, so none of it reaches the
// shipped binary.
//
// The streams are SYNTHETIC and deterministic: the same bytes on every run and
// every machine, which is what lets CI compare two commits. They are shaped after
// what hv actually carries, not recorded from it:
//
//   - [ClaudeSession] imitates Claude Code's Ink renderer: a block of static
//     transcript that scrolls, and below it a live region (spinner, input box,
//     status line) that is erased line by line and redrawn several times a
//     second inside synchronized-output brackets, with 24-bit colour throughout.
//   - [ScrollBurst] is a build or test log: plain lines with a little SGR,
//     scrolling as fast as the program can print.
//   - [AltScreenRedraws] is a full-screen program (an editor, htop, a pager):
//     the alternate screen, then whole-screen repaints addressed by cursor
//     position.
//
// A real recording can be benchmarked instead of [ClaudeSession]: set
// HV_BENCH_STREAM to a file of raw terminal output (for example the typescript
// `script -q` writes) and [Session] returns its bytes. A recording is never
// committed, because it is the user's screen.
package benchdata

import (
	"fmt"
	"os"
	"strings"
)

// StreamEnv names the environment variable that points [Session] at a recorded
// stream instead of the synthetic one.
const StreamEnv = "HV_BENCH_STREAM"

// Session returns the bytes a "Claude Code session" benchmark feeds: the file
// named by [StreamEnv] when it is set and readable, [ClaudeSession] otherwise.
// The second result names which one, for the benchmark's log.
func Session() ([]byte, string) {
	if p := os.Getenv(StreamEnv); p != "" {
		if b, err := os.ReadFile(p); err == nil && len(b) > 0 {
			return b, "recorded stream " + p
		}
	}
	return ClaudeSession(DefaultTurns), "synthetic Claude Code session"
}

// DefaultTurns makes [ClaudeSession] about 300 KiB: long enough that the
// emulator's scrollback ring wraps, short enough to run many times a second.
const DefaultTurns = 40

// Chunks splits b into pieces of at most n bytes, the way a PTY read loop hands
// output on. The pieces share b's memory.
func Chunks(b []byte, n int) [][]byte {
	if n < 1 {
		n = 1
	}
	out := make([][]byte, 0, (len(b)+n-1)/n)
	for len(b) > n {
		out = append(out, b[:n:n])
		b = b[n:]
	}
	if len(b) > 0 {
		out = append(out, b)
	}
	return out
}

const (
	esc       = "\x1b"
	syncOn    = esc + "[?2026h"
	syncOff   = esc + "[?2026l"
	reset     = esc + "[0m"
	eraseLine = esc + "[2K"
	up1       = esc + "[1A"
	col1      = esc + "[G"
)

func rgb(r, g, b int) string   { return fmt.Sprintf(esc+"[38;2;%d;%d;%dm", r, g, b) }
func bgRGB(r, g, b int) string { return fmt.Sprintf(esc+"[48;2;%d;%d;%dm", r, g, b) }

var spinner = []string{"·", "✢", "✳", "✶", "✻", "✽"}

// ClaudeSession returns a deterministic stream of turns agent turns.
func ClaudeSession(turns int) []byte {
	var b strings.Builder
	// What Claude Code sets up on start: bracketed paste, focus reports, a
	// hidden cursor.
	b.WriteString(esc + "[?2004h" + esc + "[?1004h" + esc + "[?25l")
	live := 0 // lines in the live region currently on screen
	for t := 0; t < turns; t++ {
		// Thinking: the live region is redrawn on every spinner tick.
		for f := 0; f < 24; f++ {
			live = redrawLive(&b, live, t, f)
		}
		// The turn's output lands in the static transcript, above the live
		// region: erase the region, print, redraw it underneath.
		b.WriteString(syncOn)
		eraseLive(&b, live)
		writeTurn(&b, t)
		b.WriteString(syncOff)
		live = 0
		live = redrawLive(&b, live, t, 0)
	}
	b.WriteString(esc + "[?25h" + esc + "[?1004l" + esc + "[?2004l")
	return []byte(b.String())
}

// eraseLive erases the n lines Ink drew last time, bottom up, the way
// ansi-escapes' eraseLines does.
func eraseLive(b *strings.Builder, n int) {
	for i := 0; i < n; i++ {
		b.WriteString(eraseLine)
		if i < n-1 {
			b.WriteString(up1)
		}
	}
	if n > 0 {
		b.WriteString(col1)
	}
}

// redrawLive replaces the live region and returns how many lines it now has.
func redrawLive(b *strings.Builder, prev, turn, frame int) int {
	b.WriteString(syncOn)
	eraseLive(b, prev)
	orange, grey, dim := rgb(215, 119, 87), rgb(136, 136, 136), rgb(102, 102, 102)
	lines := []string{
		"",
		fmt.Sprintf("%s%s%s Pondering… %s(%ds · ↑ %d.%dk tokens · esc to interrupt)%s",
			orange, spinner[frame%len(spinner)], reset, grey, frame/3+turn, turn%9+1, frame%10, reset),
		"",
		grey + "╭" + strings.Repeat("─", 96) + "╮" + reset,
		grey + "│" + reset + " > " + strings.Repeat(" ", 93) + grey + "│" + reset,
		grey + "╰" + strings.Repeat("─", 96) + "╯" + reset,
		fmt.Sprintf("  %s? for shortcuts%s%s⧉ In panes.go · ctx %d%%%s",
			dim, reset, strings.Repeat(" ", 52), 40+turn%50, reset),
	}
	for i, l := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(l)
	}
	b.WriteString(syncOff)
	return len(lines)
}

// writeTurn prints one turn's transcript: prose, a tool call with its result,
// and a coloured diff.
func writeTurn(b *strings.Builder, t int) {
	white, green, grey := rgb(255, 255, 255), rgb(78, 186, 101), rgb(153, 153, 153)
	fmt.Fprintf(b, "%s⏺%s I'll look at the repaint path in turn %d and check the damage\r\n", white, reset, t)
	b.WriteString("  regions before changing anything, because a quiet pane must cost nothing.\r\n\r\n")
	fmt.Fprintf(b, "%s⏺%s %sBash%s(go test ./internal/ui/... -run TestQuiet -count=1)\r\n", green, reset, white, reset)
	for i := 0; i < 6; i++ {
		fmt.Fprintf(b, "  %s⎿  ok  \tgithub.com/Dukotah/hv/internal/ui\t0.%03ds%s\r\n", grey, (t*37+i*11)%1000, reset)
	}
	b.WriteString("\r\n")
	fmt.Fprintf(b, "%s⏺%s %sUpdate%s(internal/ui/panes.go)\r\n", green, reset, white, reset)
	addBg, delBg := bgRGB(2, 40, 0), bgRGB(61, 1, 0)
	for i := 0; i < 12; i++ {
		switch i % 3 {
		case 0:
			fmt.Fprintf(b, "  %s%4d -\t\tpv.paintRegion(*s, d) // old line %d%s\r\n", delBg, 640+i, t, reset)
		case 1:
			fmt.Fprintf(b, "  %s%4d +\t\tpv.paintRegion(*s, d) // new line %d%s\r\n", addBg, 640+i, t, reset)
		default:
			fmt.Fprintf(b, "  %4d  \t}\r\n", 640+i)
		}
	}
	b.WriteString("\r\n")
}

// ScrollBurst returns about size bytes of log lines, the shape of a build or a
// test run printing as fast as it can.
func ScrollBurst(size int) []byte {
	var b strings.Builder
	b.Grow(size + 128)
	for i := 0; b.Len() < size; i++ {
		switch i % 10 {
		case 0:
			fmt.Fprintf(&b, esc+"[1;32mok"+reset+"  \tgithub.com/example/pkg%d\t0.%03ds\r\n", i%97, i%1000)
		case 5:
			fmt.Fprintf(&b, esc+"[33mwarning:"+reset+" line %d: value assigned and not used\r\n", i)
		default:
			fmt.Fprintf(&b, "=== RUN   TestSomething/case_%06d (%d of many) and some more text to fill a line\r\n", i, i)
		}
	}
	return []byte(b.String())
}

// AltScreenRedraws returns frames whole-screen repaints of a cols x rows
// alternate screen, each different from the last.
func AltScreenRedraws(cols, rows, frames int) []byte {
	var b strings.Builder
	b.WriteString(esc + "[?1049h" + esc + "[H" + esc + "[2J")
	for f := 0; f < frames; f++ {
		b.WriteString(syncOn)
		for y := 1; y <= rows; y++ {
			fmt.Fprintf(&b, esc+"[%d;1H", y)
			if y == 1 || y == rows {
				fmt.Fprintf(&b, esc+"[7m %-*s"+reset, cols-1, fmt.Sprintf("frame %d  row %d", f, y))
				continue
			}
			fmt.Fprintf(&b, esc+"[38;5;%dm%4d"+reset+" ", (f+y)%216+16, y+f)
			line := fmt.Sprintf("func handler%d(w http.ResponseWriter, r *http.Request) { // %d", y, f)
			if len(line) > cols-6 {
				line = line[:cols-6]
			}
			b.WriteString(line)
			b.WriteString(esc + "[K")
		}
		b.WriteString(syncOff)
	}
	b.WriteString(esc + "[?1049l")
	return []byte(b.String())
}
