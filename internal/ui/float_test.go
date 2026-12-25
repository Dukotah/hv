package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/pane"
)

func TestFloatPlaceAnchorsAndDegrades(t *testing.T) {
	spec := floatSpec{anchor: floatRight, pct: 65, top: 1, bottom: 1, keep: 24, minW: 40, minH: 8}
	for _, tc := range []struct {
		w, h int
		want pane.Region
		ok   bool
	}{
		// Roomy: 65% of the width, flush right, between header and footer.
		{120, 30, pane.Region{X: 42, Y: 1, Width: 78, Height: 28}, true},
		// 80 columns: 65% would leave the list 28, which is more than keep.
		{80, 24, pane.Region{X: 28, Y: 1, Width: 52, Height: 22}, true},
		// 60 columns: keeping 24 would leave a 36-wide float, under minW, so
		// the float takes the whole width rather than be too small to use.
		{60, 20, pane.Region{X: 0, Y: 1, Width: 60, Height: 18}, true},
		// The smallest that fits at all.
		{40, 10, pane.Region{X: 0, Y: 1, Width: 40, Height: 8}, true},
		// Too narrow, too short: nothing is drawn.
		{39, 24, pane.Region{}, false},
		{80, 9, pane.Region{}, false},
	} {
		got, ok := spec.place(tc.w, tc.h)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%dx%d: got %+v %v, want %+v %v", tc.w, tc.h, got, ok, tc.want, tc.ok)
		}
	}

	bottom := floatSpec{anchor: floatBottom, pct: 50, top: 1, bottom: 1, keep: 4, minW: 20, minH: 6}
	if got, ok := bottom.place(80, 26); !ok || got != (pane.Region{X: 0, Y: 13, Width: 80, Height: 12}) {
		t.Errorf("bottom anchor: got %+v %v", got, ok)
	}
}

// TestOverlayKeepsEveryRowTheScreenWide: a row one cell too wide wraps and
// shifts the whole screen, so the composition must be exact in cells, styles
// included, and a wide cluster straddling the float's edge must not push it.
func TestOverlayKeepsEveryRowTheScreenWide(t *testing.T) {
	const w, h = 20, 5
	base := []string{
		"\x1b[1mbold text that runs right across\x1b[0m",
		"short",
		"漢字漢字漢字漢字漢字",
		strings.Repeat("x", w),
		"",
	}
	over := "┏━━━━━━┓\n┃ hi   ┃\n┗━━━━━━┛"
	r := pane.Region{X: 9, Y: 1, Width: 8, Height: 3}
	out := strings.Split(overlay(strings.Join(base, "\n"), w, h, over, r), "\n")
	if len(out) != h {
		t.Fatalf("got %d rows, want %d", len(out), h)
	}
	if out[0] != base[0] {
		t.Fatalf("a row outside the float changed: %q", out[0])
	}
	for y := r.Y; y < r.Y+r.Height; y++ {
		if got := ansi.StringWidth(out[y]); got != w {
			t.Errorf("row %d is %d cells, want %d: %q", y, got, w, ansi.Strip(out[y]))
		}
		plain := ansi.Strip(out[y])
		if got := ansi.Cut(plain, r.X, r.X+1); got != "┏" && got != "┃" && got != "┗" {
			t.Errorf("row %d: the float's edge is not at column %d: %q", y, r.X, plain)
		}
	}
	if !strings.HasPrefix(ansi.Strip(out[3]), "xxxxxxxxx┗") || !strings.HasSuffix(ansi.Strip(out[3]), "┛xxx") {
		t.Errorf("the frame underneath is not kept on both sides: %q", ansi.Strip(out[3]))
	}
}
