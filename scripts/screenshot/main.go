//go:build unix

// Command screenshot runs a terminal program (hv) in a pseudo-terminal, feeds
// its output through the same terminal emulator hv uses for its panes
// (charmbracelet/x/vt), and writes the settled screen as an SVG: one <text> per
// run of same-styled cells on a fixed character grid. The README images are
// made with it; see run.sh next to this file for the demo setup.
//
//	go run ./scripts/screenshot -cols 100 -rows 28 -until "WAITING" -o console.svg -- hv
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"image/color"
	"io"
	"math"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"
	"github.com/charmbracelet/x/xpty"
)

func main() {
	cols := flag.Int("cols", 100, "terminal width")
	rows := flag.Int("rows", 28, "terminal height")
	until := flag.String("until", "", "wait until the screen contains this text")
	keys := flag.String("keys", "", "Go-quoted keys to send once -until matched, e.g. \"a\"")
	after := flag.String("after", "", "after -keys, wait until the screen contains this text")
	settle := flag.Duration("settle", 2*time.Second, "how long to let the screen settle before the snapshot")
	timeout := flag.Duration("timeout", 30*time.Second, "give up after this long")
	out := flag.String("o", "screen.svg", "SVG output")
	txt := flag.String("txt", "", "also write the plain-text screen here")
	title := flag.String("title", "hv", "window title")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: screenshot [flags] -- command [args...]")
		os.Exit(2)
	}

	em := vt.NewSafeEmulator(*cols, *rows)
	pty, err := xpty.NewPty(*cols, *rows)
	if err != nil {
		fatal(err)
	}
	cmd := exec.Command(flag.Arg(0), flag.Args()[1:]...)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := pty.Start(cmd); err != nil {
		fatal(err)
	}
	var mu sync.Mutex
	go func() { _, _ = io.Copy(em, pty) }()
	go func() { _, _ = io.Copy(pty, em) }() // the emulator's answers to terminal queries

	deadline := time.Now().Add(*timeout)
	waitFor := func(s string) {
		for s != "" && !strings.Contains(screenText(em), s) {
			if time.Now().After(deadline) {
				fmt.Fprintf(os.Stderr, "timed out waiting for %q; screen:\n%s\n", s, screenText(em))
				_ = cmd.Process.Kill()
				os.Exit(1)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitFor(*until)
	if *keys != "" {
		k, err := strconv.Unquote(`"` + *keys + `"`)
		if err != nil {
			fatal(err)
		}
		time.Sleep(*settle)
		mu.Lock()
		_, _ = pty.Write([]byte(k))
		mu.Unlock()
		waitFor(*after)
	}
	time.Sleep(*settle)

	svg := render(em, *cols, *rows, *title)
	if err := os.WriteFile(*out, svg, 0o644); err != nil {
		fatal(err)
	}
	if *txt != "" {
		_ = os.WriteFile(*txt, []byte(screenText(em)), 0o644)
	}

	_, _ = pty.Write([]byte("q"))
	done := make(chan struct{})
	go func() { _ = xpty.WaitProcess(context.Background(), cmd); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
	}
	_ = pty.Close()
	fmt.Printf("wrote %s (%d bytes)\n", *out, len(svg))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "screenshot:", err)
	os.Exit(1)
}

func screenText(em *vt.SafeEmulator) string {
	var b strings.Builder
	for y := 0; y < em.Height(); y++ {
		var line strings.Builder
		for x := 0; x < em.Width(); x++ {
			c := em.CellAt(x, y)
			if c == nil || c.Width == 0 {
				continue
			}
			if c.Content == "" {
				line.WriteByte(' ')
			} else {
				line.WriteString(c.Content)
			}
		}
		b.WriteString(strings.TrimRight(line.String(), " "))
		b.WriteByte('\n')
	}
	return b.String()
}

// --- SVG ------------------------------------------------------------------

const (
	cellW     = 8.4
	cellH     = 19.0
	fontSize  = 14.0
	padX      = 18.0
	padTop    = 44.0 // title bar + gap
	padBot    = 16.0
	fontStack = `ui-monospace, 'Cascadia Code', 'JetBrains Mono', Menlo, Consolas, monospace`
)

var (
	defFg = rgb(0xc9d1d9)
	defBg = rgb(0x0d1117)
	// GitHub's dark terminal palette for the sixteen base colours.
	base16 = [16]color.RGBA{
		rgb(0x484f58), rgb(0xff7b72), rgb(0x3fb950), rgb(0xd29922),
		rgb(0x58a6ff), rgb(0xbc8cff), rgb(0x39c5cf), rgb(0xb1bac4),
		rgb(0x6e7681), rgb(0xffa198), rgb(0x56d364), rgb(0xe3b341),
		rgb(0x79c0ff), rgb(0xd2a8ff), rgb(0x56d4dd), rgb(0xf0f6fc),
	}
)

func rgb(v uint32) color.RGBA {
	return color.RGBA{uint8(v >> 16), uint8(v >> 8), uint8(v), 0xff}
}

func resolve(c color.Color, def color.RGBA) color.RGBA {
	switch v := c.(type) {
	case nil:
		return def
	case ansi.BasicColor:
		return base16[int(v)&15]
	case ansi.IndexedColor:
		i := int(v)
		if i < 16 {
			return base16[i]
		}
		if i < 232 {
			i -= 16
			lv := func(n int) uint8 {
				if n == 0 {
					return 0
				}
				return uint8(55 + 40*n)
			}
			return color.RGBA{lv(i / 36), lv(i / 6 % 6), lv(i % 6), 0xff}
		}
		g := uint8(8 + 10*(i-232))
		return color.RGBA{g, g, g, 0xff}
	}
	r, g, b, _ := c.RGBA()
	return color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8), 0xff}
}

func mix(a, b color.RGBA, t float64) color.RGBA {
	f := func(x, y uint8) uint8 { return uint8(float64(x)*(1-t) + float64(y)*t + 0.5) }
	return color.RGBA{f(a.R, b.R), f(a.G, b.G), f(a.B, b.B), 0xff}
}

func hex(c color.RGBA) string { return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B) }

type look struct {
	fg, bg                      color.RGBA
	bold, italic, under, strike bool
}

func lookOf(c *uv.Cell) look {
	s := c.Style
	fg, bg := resolve(s.Fg, defFg), resolve(s.Bg, defBg)
	if s.Attrs&uv.AttrReverse != 0 {
		fg, bg = bg, fg
	}
	if s.Attrs&uv.AttrFaint != 0 {
		fg = mix(fg, bg, 0.45)
	}
	if s.Attrs&uv.AttrConceal != 0 {
		fg = bg
	}
	return look{
		fg: fg, bg: bg,
		bold:   s.Attrs&uv.AttrBold != 0,
		italic: s.Attrs&uv.AttrItalic != 0,
		under:  s.Underline != 0,
		strike: s.Attrs&uv.AttrStrikethrough != 0,
	}
}

// blocks are drawn as rectangles rather than glyphs, so block art stays solid
// whatever font the viewer has: x0, y0, x1, y1 as fractions of the cell.
var blocks = map[string][4]float64{
	"█": {0, 0, 1, 1}, "▀": {0, 0, 1, .5}, "▄": {0, .5, 1, 1},
	"▌": {0, 0, .5, 1}, "▐": {.5, 0, 1, 1},
}

func render(em *vt.SafeEmulator, cols, rows int, title string) []byte {
	w := padX*2 + float64(cols)*cellW
	h := padTop + float64(rows)*cellH + padBot
	var b bytes.Buffer
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s">`+"\n", w, h, w, h, esc(title))
	fmt.Fprintf(&b, `<rect x="0.5" y="0.5" width="%.0f" height="%.0f" rx="10" fill="%s" stroke="#30363d"/>`+"\n", w-1, h-1, hex(defBg))
	// Title bar.
	fmt.Fprintf(&b, `<path d="M10.5 0.5h%.0fa10 10 0 0 1 10 10v20h-%.0fv-20a10 10 0 0 1 10-10z" fill="#161b22"/>`+"\n", w-21, w-1)
	fmt.Fprintf(&b, `<line x1="0.5" y1="30.5" x2="%.0f" y2="30.5" stroke="#30363d"/>`+"\n", w-0.5)
	for i, c := range []string{"#ff5f57", "#febc2e", "#28c840"} {
		fmt.Fprintf(&b, `<circle cx="%d" cy="15.5" r="6" fill="%s"/>`+"\n", 20+i*20, c)
	}
	fmt.Fprintf(&b, `<text x="%.1f" y="20" fill="#8b949e" font-family="%s" font-size="13" text-anchor="middle">%s</text>`+"\n", w/2, fontStack, esc(title))

	fmt.Fprintf(&b, `<g font-family="%s" font-size="%.0f" xml:space="preserve">`+"\n", fontStack, fontSize)
	var segs []seg
	for y := 0; y < rows; y++ {
		top := padTop + float64(y)*cellH
		base := top + cellH*0.75
		// Backgrounds and block glyphs.
		for x := 0; x < cols; {
			c := em.CellAt(x, y)
			if c == nil {
				x++
				continue
			}
			l := lookOf(c)
			if l.bg == defBg {
				x++
				continue
			}
			x0 := x
			for x < cols {
				d := em.CellAt(x, y)
				if d == nil || lookOf(d).bg != l.bg {
					break
				}
				x++
			}
			fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s"/>`+"\n",
				padX+float64(x0)*cellW, top, float64(x-x0)*cellW+0.3, cellH+0.3, hex(l.bg))
		}
		for x := 0; x < cols; x++ {
			c := em.CellAt(x, y)
			if c == nil {
				continue
			}
			if r, ok := blocks[c.Content]; ok {
				l := lookOf(c)
				fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s"/>`+"\n",
					padX+(float64(x)+r[0])*cellW, top+r[1]*cellH, (r[2]-r[0])*cellW+0.2, (r[3]-r[1])*cellH+0.2, hex(l.fg))
			}
			if bx, ok := boxes[c.Content]; ok {
				segs = boxSegments(segs, &b, bx, padX+float64(x)*cellW, top, hex(lookOf(c).fg))
			}
		}
		// Text runs.
		for x := 0; x < cols; {
			c := em.CellAt(x, y)
			if c == nil || c.Width == 0 || isBlank(c) {
				x++
				continue
			}
			l := lookOf(c)
			x0 := x
			var run strings.Builder
			span := 0
			for x < cols {
				d := em.CellAt(x, y)
				if d == nil {
					break
				}
				if d.Width == 0 {
					x++
					continue
				}
				if lookOf(d) != l {
					break
				}
				// Two blanks end a run: the gap is positioned, not typed.
				if isBlank(d) {
					if n := em.CellAt(x+1, y); n == nil || isBlank(n) {
						break
					}
				}
				if d.Content == "" || isBlock(d) {
					run.WriteByte(' ')
				} else {
					run.WriteString(d.Content)
				}
				span += max(d.Width, 1)
				x += max(d.Width, 1)
			}
			text := strings.TrimRight(run.String(), " ")
			if text == "" {
				continue
			}
			span -= len(run.String()) - len(text)
			attrs := fmt.Sprintf(` fill="%s"`, hex(l.fg))
			if l.bold {
				attrs += ` font-weight="700"`
			}
			if l.italic {
				attrs += ` font-style="italic"`
			}
			if l.under && l.strike {
				attrs += ` text-decoration="underline line-through"`
			} else if l.under {
				attrs += ` text-decoration="underline"`
			} else if l.strike {
				attrs += ` text-decoration="line-through"`
			}
			fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" textLength="%.1f" lengthAdjust="spacingAndGlyphs"%s>%s</text>`+"\n",
				padX+float64(x0)*cellW, base, float64(span)*cellW, attrs, esc(text))
		}
	}
	b.WriteString("</g>\n")
	writeSegments(&b, segs)
	b.WriteString("</svg>\n")
	return b.Bytes()
}

func isBlock(c *uv.Cell) bool {
	if _, ok := blocks[c.Content]; ok {
		return true
	}
	_, ok := boxes[c.Content]
	return ok
}

func isBlank(c *uv.Cell) bool {
	return (c.Content == "" || c.Content == " " || isBlock(c)) && c.Style.Underline == 0 && c.Style.Attrs&uv.AttrStrikethrough == 0
}

// Box-drawing characters are drawn as strokes from the cell centre to its
// edges, so lines meet across cells and rows with no font-dependent gaps.
// arms: up, down, left, right; 1 light, 2 heavy. round marks ╭╮╰╯.
type box struct {
	arms  [4]int
	round bool
}

var boxes = map[string]box{
	"─": {[4]int{0, 0, 1, 1}, false}, "│": {[4]int{1, 1, 0, 0}, false},
	"┌": {[4]int{0, 1, 0, 1}, false}, "┐": {[4]int{0, 1, 1, 0}, false},
	"└": {[4]int{1, 0, 0, 1}, false}, "┘": {[4]int{1, 0, 1, 0}, false},
	"├": {[4]int{1, 1, 0, 1}, false}, "┤": {[4]int{1, 1, 1, 0}, false},
	"┬": {[4]int{0, 1, 1, 1}, false}, "┴": {[4]int{1, 0, 1, 1}, false},
	"┼": {[4]int{1, 1, 1, 1}, false},
	"━": {[4]int{0, 0, 2, 2}, false}, "┃": {[4]int{2, 2, 0, 0}, false},
	"┏": {[4]int{0, 2, 0, 2}, false}, "┓": {[4]int{0, 2, 2, 0}, false},
	"┗": {[4]int{2, 0, 0, 2}, false}, "┛": {[4]int{2, 0, 2, 0}, false},
	"┣": {[4]int{2, 2, 0, 2}, false}, "┫": {[4]int{2, 2, 2, 0}, false},
	"┳": {[4]int{0, 2, 2, 2}, false}, "┻": {[4]int{2, 0, 2, 2}, false},
	"╋": {[4]int{2, 2, 2, 2}, false},
	"╭": {[4]int{0, 1, 0, 1}, true}, "╮": {[4]int{0, 1, 1, 0}, true},
	"╰": {[4]int{1, 0, 0, 1}, true}, "╯": {[4]int{1, 0, 1, 0}, true},
}

type seg struct {
	x1, y1, x2, y2 float64
	color          string
	weight         int
}

func boxSegments(segs []seg, b *bytes.Buffer, bx box, x, top float64, color string) []seg {
	cx, cy := x+cellW/2, top+cellH/2
	if bx.round {
		// One quarter curve from the edge of one arm to the edge of the other.
		var p1, p2 [2]float64
		if bx.arms[0] > 0 {
			p1 = [2]float64{cx, top}
		} else {
			p1 = [2]float64{cx, top + cellH}
		}
		if bx.arms[2] > 0 {
			p2 = [2]float64{x, cy}
		} else {
			p2 = [2]float64{x + cellW, cy}
		}
		fmt.Fprintf(b, `<path d="M%.1f %.1fQ%.1f %.1f %.1f %.1f" fill="none" stroke="%s" stroke-width="%.1f"/>`+"\n",
			p1[0], p1[1], cx, cy, p2[0], p2[1], color, strokeW(1))
		return segs
	}
	ends := [4][2]float64{{cx, top}, {cx, top + cellH}, {x, cy}, {x + cellW, cy}}
	for i, w := range bx.arms {
		if w == 0 {
			continue
		}
		s := seg{cx, cy, ends[i][0], ends[i][1], color, w}
		if s.x2 < s.x1 || s.y2 < s.y1 {
			s.x1, s.y1, s.x2, s.y2 = s.x2, s.y2, s.x1, s.y1
		}
		segs = append(segs, s)
	}
	return segs
}

func strokeW(weight int) float64 {
	if weight == 2 {
		return 2.4
	}
	return 1.2
}

// writeSegments joins touching collinear strokes of one colour and weight, so
// a 100-cell rule is one <line>, not a hundred.
func writeSegments(b *bytes.Buffer, segs []seg) {
	sort.Slice(segs, func(i, j int) bool {
		a, c := segs[i], segs[j]
		ah, ch := a.y1 == a.y2, c.y1 == c.y2
		if ah != ch {
			return ah
		}
		if a.color != c.color {
			return a.color < c.color
		}
		if a.weight != c.weight {
			return a.weight < c.weight
		}
		if ah {
			if a.y1 != c.y1 {
				return a.y1 < c.y1
			}
			return a.x1 < c.x1
		}
		if a.x1 != c.x1 {
			return a.x1 < c.x1
		}
		return a.y1 < c.y1
	})
	var merged []seg
	for _, s := range segs {
		if n := len(merged); n > 0 {
			m := &merged[n-1]
			if m.color == s.color && m.weight == s.weight {
				if m.y1 == m.y2 && s.y1 == s.y2 && m.y1 == s.y1 && s.x1 <= m.x2+0.05 {
					m.x2 = math.Max(m.x2, s.x2)
					continue
				}
				if m.x1 == m.x2 && s.x1 == s.x2 && m.x1 == s.x1 && s.y1 <= m.y2+0.05 {
					m.y2 = math.Max(m.y2, s.y2)
					continue
				}
			}
		}
		merged = append(merged, s)
	}
	b.WriteString(`<g stroke-linecap="square">` + "\n")
	for _, s := range merged {
		fmt.Fprintf(b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="%.1f"/>`+"\n",
			s.x1, s.y1, s.x2, s.y2, s.color, strokeW(s.weight))
	}
	b.WriteString("</g>\n")
}

func esc(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		default:
			if r < 0x20 {
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}
