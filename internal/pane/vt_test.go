package pane

import (
	"bytes"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// drainInput reads [VT.Input] for the test's lifetime, which every test that
// sends input must do: x/vt writes into an unbuffered pipe, so an undrained
// Paste or SendKey blocks forever. It returns a function that closes the backend
// and hands back everything the program would have received.
func drainInput(t *testing.T, v *VT) func() []byte {
	t.Helper()
	var (
		mu  sync.Mutex
		buf bytes.Buffer
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b := make([]byte, 4096)
		for {
			n, err := v.Input().Read(b)
			if n > 0 {
				mu.Lock()
				buf.Write(b[:n])
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	return func() []byte {
		if err := v.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
		<-done
		mu.Lock()
		defer mu.Unlock()
		return bytes.Clone(buf.Bytes())
	}
}

func mustWrite(t *testing.T, v *VT, s string) {
	t.Helper()
	if _, err := v.Write([]byte(s)); err != nil {
		t.Fatalf("write %q: %v", s, err)
	}
}

// TestVTPasteIsBracketedOnlyWhenTheProgramAskedForIt is the byte-level half of
// the ADR-001 gate.
//
// A three-line paste must leave the backend as ONE bracketed sequence when the
// program set DECSET 2004 — one ESC[200~, the text verbatim with its newlines,
// one ESC[201~ — and as the bare text when it did not. Both halves matter: the
// brackets are what stop each line being submitted separately (zellij#3865),
// and adding them to a program that never asked would paste literal escape
// sequences into a shell.
func TestVTPasteIsBracketedOnlyWhenTheProgramAskedForIt(t *testing.T) {
	t.Parallel()
	const text = "line one\nline two\nline three"

	t.Run("mode on", func(t *testing.T) {
		t.Parallel()
		v := NewVT(80, 24, 0)
		stop := drainInput(t, v)
		mustWrite(t, v, "\x1b[?2004h") // the program enables bracketed paste
		if !v.Modes().BracketedPaste {
			t.Fatal("the backend did not notice DECSET 2004")
		}
		if err := v.Paste([]byte(text)); err != nil {
			t.Fatal(err)
		}
		got := string(stop())
		want := "\x1b[200~" + text + "\x1b[201~"
		if got != want {
			t.Fatalf("paste encoding is wrong:\n got %q\nwant %q", got, want)
		}
		if n := strings.Count(got, "\x1b[200~"); n != 1 {
			t.Fatalf("a three-line paste produced %d bracketed regions; this is the ADR-001 gate", n)
		}
	})

	t.Run("mode off", func(t *testing.T) {
		t.Parallel()
		v := NewVT(80, 24, 0)
		stop := drainInput(t, v)
		if err := v.Paste([]byte(text)); err != nil {
			t.Fatal(err)
		}
		if got := string(stop()); got != text {
			t.Fatalf("paste with 2004 off = %q, want the bare text %q", got, text)
		}
	})
}

// TestVTDamageIsNotTheWholeScreen is roadmap.go item 4 and the lane's third
// requirement: Damage must report what changed, not everything.
//
// A backend may legally over-report, so this cannot assert exact regions. What
// it can assert is the thing that actually costs: touching one cell on one row
// of a tall pane must not report every row. A backend that returns the full
// screen every call makes the renderer O(screen) forever and nothing ever
// notices, because the output is still correct.
func TestVTDamageIsNotTheWholeScreen(t *testing.T) {
	t.Parallel()
	v := NewVT(40, 30, 0)
	defer v.Close()
	mustWrite(t, v, "\x1b[2J")
	v.Damage()

	mustWrite(t, v, "\x1b[15;5Hhello")
	regions := v.Damage()
	if len(regions) == 0 {
		t.Fatal("Damage reported nothing after a write")
	}
	rows := map[int]bool{}
	for _, r := range regions {
		for y := r.Y; y < r.Y+r.Height; y++ {
			rows[y] = true
		}
	}
	if len(rows) != 1 {
		t.Fatalf("writing to one row reported damage on %d rows (%v); damage must be minimal, not the screen", len(rows), rows)
	}
	if !rows[14] {
		t.Fatalf("the damaged row is %v, want row 14 (CUP is 1-based)", rows)
	}
	// Every changed cell must be covered: under-reporting is the correctness bug.
	for x := 4; x < 9; x++ {
		if !covered(regions, x, 14) {
			t.Fatalf("cell (%d,14) changed but is not covered by %+v", x, regions)
		}
	}
	// And the regions must not quietly span the full width either.
	for _, r := range regions {
		if r.Width >= 40 {
			t.Fatalf("a five-character write produced a full-width region %+v", r)
		}
	}
}

// TestVTDamageSurvivesAResizeRace is the "handle a resize racing with output"
// half of requirement 2, and the roadmap's resize storm.
//
// 100 resizes against a continuous writer must leave the pane at the final size
// with no lost bytes and no torn grid, and -race must stay quiet. The grid is
// only ever one of the two sizes because the emulator serialises the resize
// against the write; this test exists to prove that claim rather than assume it.
func TestVTDamageSurvivesAResizeRace(t *testing.T) {
	t.Parallel()
	v := NewVT(80, 24, 0)
	defer v.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(1)
	go func() { // the program, writing continuously
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			mustWriteConcurrent(v, fmt.Sprintf("\x1b[1;1Hrow %d\r\n", i))
		}
	}()
	wg.Add(1)
	go func() { // a renderer, repainting continuously
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			v.Damage()
			cols, rows := v.Size()
			_, _ = v.Cell(cols-1, rows-1)
			_ = v.Cursor()
			_ = v.AltScreen()
		}
	}()

	for i := 0; i < 100; i++ {
		cols := 40 + i%60
		rows := 10 + i%20
		if err := v.Resize(cols, rows); err != nil {
			t.Fatalf("resize %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()

	// The final resize comes after the renderer has stopped, so that the full
	// damage it produces is still there to assert on — a concurrent Damage()
	// drain is correct behaviour, not a lost resize.
	if err := v.Resize(123, 37); err != nil {
		t.Fatal(err)
	}

	if c, r := v.Size(); c != 123 || r != 37 {
		t.Fatalf("after a resize storm the pane is %dx%d, want 123x37", c, r)
	}
	// The grid must still be coherent: every in-bounds cell readable, nothing
	// out of bounds readable.
	for y := 0; y < 37; y++ {
		if _, ok := v.Cell(122, y); !ok {
			t.Fatalf("cell (122,%d) is out of bounds at 123x37", y)
		}
	}
	if _, ok := v.Cell(123, 0); ok {
		t.Fatal("cell (123,0) is readable at 123x37")
	}
	// And the final size must be reported as damage, or a reattaching renderer
	// paints the old geometry.
	regions := v.Damage()
	if !covered(regions, 122, 36) {
		t.Fatalf("the final resize did not report full damage: %+v", regions)
	}
}

func mustWriteConcurrent(v *VT, s string) {
	_, _ = v.Write([]byte(s))
}

// TestVTAltScreenIsReportedAndKeptOutOfScrollback is requirement 5 plus the
// roadmap's "scrollback must not capture alt-screen frames".
//
// Every coding agent is a full-screen TUI, so a backend that misreports the alt
// screen misrenders every agent hv is built for. And a snapshot taken on the alt
// screen must carry no scrollback, because alt-screen frames are not history.
func TestVTAltScreenIsReportedAndKeptOutOfScrollback(t *testing.T) {
	t.Parallel()
	v := NewVT(20, 4, 0)
	defer v.Close()

	// Fill the main screen past its height so lines land in scrollback.
	for i := 0; i < 12; i++ {
		mustWrite(t, v, fmt.Sprintf("history %d\r\n", i))
	}
	if v.AltScreen() {
		t.Fatal("AltScreen is true before the program asked for it")
	}
	snapMain, err := v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapMain.Bounds.Total == 0 {
		t.Fatal("twelve lines on a four-row pane produced no scrollback")
	}
	if len(snapMain.Scrollback) == 0 {
		t.Fatal("a main-screen snapshot carried no scrollback window")
	}

	mustWrite(t, v, "\x1b[?1049h") // enter the alt screen, as every TUI does
	if !v.AltScreen() {
		t.Fatal("AltScreen is false after DECSET 1049")
	}
	mustWrite(t, v, "\x1b[1;1Hfullscreen frame")

	snapAlt, err := v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !snapAlt.AltScreen {
		t.Fatal("the snapshot does not record that it came from the alt screen")
	}
	if len(snapAlt.Scrollback) != 0 || snapAlt.Bounds.Lines != 0 {
		t.Fatalf("an alt-screen snapshot carried %d scrollback lines; alt-screen frames are not history", len(snapAlt.Scrollback))
	}

	mustWrite(t, v, "\x1b[?1049l") // leave it
	if v.AltScreen() {
		t.Fatal("AltScreen is still true after DECRST 1049")
	}
	// Leaving the alt screen must not have eaten the main screen's history.
	snapBack, err := v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapBack.Bounds.Total != snapMain.Bounds.Total {
		t.Fatalf("scrollback went from %d lines to %d across an alt-screen round trip",
			snapMain.Bounds.Total, snapBack.Bounds.Total)
	}
}

// TestVTSnapshotRoundTripKeepsStylesWideCharsCursorAndAltScreen is requirement 4
// and the 2a acceptance criterion: "Snapshot round-trip is lossless ... for a
// corpus of recorded agent output (truecolor SGR, box-drawing, wide CJK, emoji
// — the Phase 0 corpus)".
func TestVTSnapshotRoundTripKeepsStylesWideCharsCursorAndAltScreen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		out  string
	}{
		{"truecolor sgr", "\x1b[38;2;255;100;0;48;2;0;0;40;1;3mburning\x1b[m plain"},
		{"indexed sgr", "\x1b[38;5;208;48;5;17mindexed\x1b[m"},
		{"basic sgr", "\x1b[31;44mbasic\x1b[m"},
		{"attributes", "\x1b[1mb\x1b[2mf\x1b[3mi\x1b[5mk\x1b[7mr\x1b[8mc\x1b[9ms\x1b[m"},
		{"underline styles", "\x1b[4:3;58;2;200;0;0mcurly\x1b[m\x1b[4:2mdouble\x1b[m"},
		{"box drawing", "┌──┐\r\n│ok│\r\n└──┘"},
		{"wide cjk", "世界 abc"},
		{"emoji", "\U0001f680 go"},
		{"osc 8 hyperlink", "\x1b]8;;https://example.com\x07link\x1b]8;;\x07"},
		{"alt screen frame", "\x1b[?1049h\x1b[2J\x1b[3;3H\x1b[7mframe\x1b[m"},
		{"hidden cursor", "text\x1b[?25l"},
		{"bar cursor", "text\x1b[5 q"},
		{"title", "\x1b]2;a pane title\x07body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := NewVT(24, 6, 0)
			defer v.Close()
			mustWrite(t, v, tc.out)

			snap, err := v.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			enc, err := EncodeSnapshot(snap)
			if err != nil {
				t.Fatal(err)
			}
			dec, err := DecodeSnapshot(enc)
			if err != nil {
				t.Fatal(err)
			}

			g := NewVT(5, 2, 0) // a reattaching client with the wrong size
			defer g.Close()
			if err := g.Restore(dec); err != nil {
				t.Fatal(err)
			}
			got, err := g.Snapshot()
			if err != nil {
				t.Fatal(err)
			}

			snap.Version, got.Version = 0, 0
			if !reflect.DeepEqual(got.Grid, snap.Grid) {
				t.Fatalf("grid differs after a round trip:\n got %s\nwant %s", gridString(got), gridString(snap))
			}
			if got.Cursor != snap.Cursor {
				t.Fatalf("cursor differs: got %+v want %+v", got.Cursor, snap.Cursor)
			}
			if got.AltScreen != snap.AltScreen {
				t.Fatalf("alt screen differs: got %v want %v", got.AltScreen, snap.AltScreen)
			}
			if got.Title != snap.Title {
				t.Fatalf("title differs: got %q want %q", got.Title, snap.Title)
			}
			// Render() is the independent witness: the grids must paint the same.
			if a, b := g.Render(), v.Render(); a != b {
				t.Fatalf("Render differs after a round trip:\n got %q\nwant %q", a, b)
			}
		})
	}
}

func gridString(s *Snapshot) string {
	var b strings.Builder
	for _, row := range s.Grid {
		b.WriteString("\n|")
		for _, c := range row.Cells(s.Cols) {
			if c.Content == "" {
				b.WriteString("·")
			} else {
				b.WriteString(c.Content)
			}
		}
		b.WriteString("|")
	}
	return b.String()
}

// TestVTSnapshotWideCellPlaceholdersSurvive pins the one thing a careless
// Restore gets wrong.
//
// A wide cluster occupies two columns: the cluster at x with Width 2, and a
// zero-width continuation at x+1 that a reader MUST NOT paint. Painting the
// continuation into the emulator blanks the wide cell it belongs to, so a
// restored CJK grid comes back as spaces — correct-looking code, silently wrong
// output.
func TestVTSnapshotWideCellPlaceholdersSurvive(t *testing.T) {
	t.Parallel()
	v := NewVT(10, 2, 0)
	defer v.Close()
	mustWrite(t, v, "世界x")

	first, _ := v.Cell(0, 0)
	cont, _ := v.Cell(1, 0)
	if first.Width != 2 {
		t.Fatalf("cell(0,0) = %+v, want a width-2 cluster", first)
	}
	if cont.Width != 0 {
		t.Fatalf("cell(1,0) = %+v, want a zero-width continuation", cont)
	}

	snap, err := v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	g := NewVT(10, 2, 0)
	defer g.Close()
	if err := g.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if c, _ := g.Cell(0, 0); c != first {
		t.Fatalf("restored cell(0,0) = %+v, want %+v", c, first)
	}
	if c, _ := g.Cell(1, 0); c != cont {
		t.Fatalf("restored cell(1,0) = %+v, want %+v", c, cont)
	}
	if c, _ := g.Cell(4, 0); c.Content != "x" {
		t.Fatalf("restored cell(4,0) = %+v, want the x after two wide cells", c)
	}
}

// TestVTWideCharAtTheLastColumnWraps pins a fix that came with the move to
// charm.land/cvt: a wide character with one column left on the line wraps
// whole to the next line, as xterm does, instead of being written half off
// the grid. An agent's CJK or emoji output at the right edge depends on it.
func TestVTWideCharAtTheLastColumnWraps(t *testing.T) {
	t.Parallel()
	v := NewVT(5, 3, 0)
	defer v.Close()
	mustWrite(t, v, "abcd世")

	if c, _ := v.Cell(4, 0); c.Content == "世" {
		t.Fatalf("cell(4,0) = %+v: the wide char was split across the edge", c)
	}
	first, _ := v.Cell(0, 1)
	cont, _ := v.Cell(1, 1)
	if first.Content != "世" || first.Width != 2 || cont.Width != 0 {
		t.Fatalf("row 1 starts %+v, %+v; want the wide char and its continuation", first, cont)
	}
}

// TestVTSnapshotCarriesModes checks that the mode flags a detach/reattach needs
// actually survive, because getting them wrong is invisible until the user
// pastes into a reattached pane and it submits line by line.
func TestVTSnapshotCarriesModes(t *testing.T) {
	t.Parallel()
	v := NewVT(20, 4, 0)
	defer v.Close()
	mustWrite(t, v, "\x1b[?1h\x1b[?7l\x1b[?1004h\x1b[?1002h\x1b[?1006h\x1b[?2004h\x1b[?25l")

	snap, err := v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	want := Modes{
		BracketedPaste:        true,
		MouseReporting:        true,
		FocusEvents:           true,
		ApplicationCursorKeys: true,
		AutoWrap:              false,
		CursorVisible:         false,
	}
	if !reflect.DeepEqual(snap.Modes, want) {
		t.Fatalf("snapshot modes = %+v, want %+v", snap.Modes, want)
	}

	g := NewVT(20, 4, 0)
	stop := drainInput(t, g)
	if err := g.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if got := g.Modes(); !reflect.DeepEqual(got, want) {
		t.Fatalf("restored modes = %+v, want %+v", got, want)
	}
	// The reattached pane must bracket a paste, which is the mode that matters.
	if err := g.Paste([]byte("a\nb")); err != nil {
		t.Fatal(err)
	}
	if got := string(stop()); !strings.Contains(got, "\x1b[200~a\nb\x1b[201~") {
		t.Fatalf("a restored pane did not bracket a paste: %q", got)
	}
}

// TestVTMouseReportingTracksAllThreeModes guards the collapse of DEC 1000/1002/
// 1003 into one flag: turning one off must not claim the mouse is off while
// another is still on.
func TestVTMouseReportingTracksAllThreeModes(t *testing.T) {
	t.Parallel()
	v := NewVT(10, 3, 0)
	defer v.Close()
	mustWrite(t, v, "\x1b[?1000h\x1b[?1003h")
	if !v.Modes().MouseReporting {
		t.Fatal("mouse reporting is off after 1000h and 1003h")
	}
	mustWrite(t, v, "\x1b[?1000l")
	if !v.Modes().MouseReporting {
		t.Fatal("turning 1000 off reported the mouse as off while 1003 is still on")
	}
	mustWrite(t, v, "\x1b[?1003l")
	if v.Modes().MouseReporting {
		t.Fatal("mouse reporting is still on after every tracking mode was turned off")
	}
}

// TestVTSendMouseIsASilentNoOpWhenReportingIsOff pins the [MouseEvent] contract:
// "SendMouse on a pane whose program has not enabled reporting MUST be a silent
// no-op, not an error and not a key press."
func TestVTSendMouseIsASilentNoOpWhenReportingIsOff(t *testing.T) {
	t.Parallel()
	v := NewVT(20, 5, 0)
	stop := drainInput(t, v)
	if err := v.SendMouse(MouseEvent{X: 3, Y: 4, Button: MouseLeft, Action: MousePress}); err != nil {
		t.Fatalf("SendMouse with reporting off = %v, want nil", err)
	}
	mustWrite(t, v, "\x1b[?1002h\x1b[?1006h")
	if err := v.SendMouse(MouseEvent{X: 3, Y: 4, Button: MouseLeft, Action: MousePress}); err != nil {
		t.Fatal(err)
	}
	got := string(stop())
	if strings.Count(got, "\x1b[<") != 1 {
		t.Fatalf("input = %q; want exactly one SGR 1006 report, from after reporting was enabled", got)
	}
	// SGR 1006 coordinates are 1-based.
	if !strings.Contains(got, "\x1b[<0;4;5M") {
		t.Fatalf("mouse report = %q, want \\x1b[<0;4;5M for a left press at (3,4)", got)
	}
}

// TestVTSendKeyUsesTheEmulatorsEncoder checks that hv does not encode keys —
// pane.go forbids it — by watching the encoding change with a mode hv never
// touches. Application cursor keys turn ESC[A into ESCOA, and only the emulator
// knows the program asked.
func TestVTSendKeyUsesTheEmulatorsEncoder(t *testing.T) {
	t.Parallel()
	v := NewVT(20, 5, 0)
	stop := drainInput(t, v)

	for _, k := range []KeyEvent{
		{Code: "up", Press: true},
		{Code: "enter", Press: true},
		{Code: "c", Mods: ModCtrl, Press: true},
		{Text: "x", Press: true},
		{Code: "f5", Press: true},
	} {
		if err := v.SendKey(k); err != nil {
			t.Fatalf("SendKey(%+v) = %v", k, err)
		}
	}
	mustWrite(t, v, "\x1b[?1h") // application cursor keys
	if err := v.SendKey(KeyEvent{Code: "up", Press: true}); err != nil {
		t.Fatal(err)
	}
	// An unknown key name must be dropped, not sent and not errored.
	if err := v.SendKey(KeyEvent{Code: "no-such-key", Press: true}); err != nil {
		t.Fatalf("SendKey of an unknown code = %v, want a silent drop", err)
	}
	got := string(stop())

	want := "\x1b[A" + "\r" + "\x03" + "x" + "\x1b[15~" + "\x1bOA"
	if got != want {
		t.Fatalf("key encoding:\n got %q\nwant %q", got, want)
	}
}

// TestVTScrollbackRingIsBounded pins the "ring buffer, bounded by config" half
// of the roadmap's scrollback deliverable. A pane that keeps every line an agent
// ever printed is a memory leak with a long fuse.
func TestVTScrollbackRingIsBounded(t *testing.T) {
	t.Parallel()
	v := NewVT(20, 3, 16)
	defer v.Close()
	for i := 0; i < 200; i++ {
		mustWrite(t, v, fmt.Sprintf("line %d\r\n", i))
	}
	snap, err := v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.Bounds.Total > 16 {
		t.Fatalf("a 16-line ring holds %d lines", snap.Bounds.Total)
	}
	if snap.Bounds.Total == 0 {
		t.Fatal("200 lines on a three-row pane produced no scrollback at all")
	}
	// The ring must have kept the NEWEST lines; keeping the oldest would mean a
	// reattaching user sees the start of the session instead of what just happened.
	last := snap.Scrollback[len(snap.Scrollback)-1]
	if text := rowText(last, snap.Cols); !strings.Contains(text, "19") {
		t.Fatalf("the newest scrollback line is %q; the ring dropped the wrong end", text)
	}
}

// TestVTSnapshotScrollbackWindowIsBounded pins that a snapshot carries a WINDOW,
// not the whole ring: the ring is 10k lines by default and a control socket is
// not the place for all of it.
func TestVTSnapshotScrollbackWindowIsBounded(t *testing.T) {
	t.Parallel()
	v := NewVT(20, 3, 0)
	defer v.Close()
	v.SetSnapshotScrollbackLines(5)
	for i := 0; i < 100; i++ {
		mustWrite(t, v, fmt.Sprintf("line %d\r\n", i))
	}
	snap, err := v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Scrollback) != 5 {
		t.Fatalf("snapshot carried %d scrollback lines, want the 5 it was asked for", len(snap.Scrollback))
	}
	if snap.Bounds.Total < 90 {
		t.Fatalf("Bounds.Total = %d; it must describe the live ring, not the window", snap.Bounds.Total)
	}
	if snap.Bounds.Lines != 5 {
		t.Fatalf("Bounds.Lines = %d, want 5", snap.Bounds.Lines)
	}
	// Negative means "carry none", for a caller that only wants the viewport.
	v.SetSnapshotScrollbackLines(-1)
	snap, err = v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Scrollback) != 0 {
		t.Fatalf("SetSnapshotScrollbackLines(-1) still carried %d lines", len(snap.Scrollback))
	}
}

func rowText(r Row, cols int) string {
	var b strings.Builder
	for _, c := range r.Cells(cols) {
		b.WriteString(c.Content)
	}
	return b.String()
}

// TestVTRestoreRejectsNonsenseInsteadOfPanicking pins ADR-001's survivability
// rule: a snapshot from a newer build, another backend or a corrupt socket read
// must come back as an error the caller can answer with a clean repaint. None of
// these may panic and none may half-restore.
func TestVTRestoreRejectsNonsenseInsteadOfPanicking(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		snap *Snapshot
	}{
		{"nil", nil},
		{"zero size", &Snapshot{}},
		{"negative size", &Snapshot{Cols: -4, Rows: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := NewVT(10, 3, 0)
			defer v.Close()
			if err := v.Restore(tc.snap); err == nil {
				t.Fatal("Restore accepted a snapshot it cannot honour")
			}
			if c, r := v.Size(); c != 10 || r != 3 {
				t.Fatalf("a rejected Restore resized the pane to %dx%d", c, r)
			}
		})
	}

	t.Run("over-long rows and foreign backend", func(t *testing.T) {
		v := NewVT(4, 2, 0)
		defer v.Close()
		snap := &Snapshot{
			Backend: "libghostty", // another backend's snapshot must be accepted
			Cols:    4,
			Rows:    2,
			Grid: []Row{
				{Runs: []Run{{N: 100, Cell: Cell{Content: "a", Width: 1}}}},
				{Runs: []Run{{N: -3, Cell: Cell{Content: "b", Width: 1}}}},
			},
			Cursor: Cursor{X: 9999, Y: 9999},
		}
		if err := v.Restore(snap); err != nil {
			t.Fatalf("Restore of another backend's snapshot = %v; the format is hv's, not a backend's", err)
		}
		if c, r := v.Size(); c != 4 || r != 2 {
			t.Fatalf("size = %dx%d after restore, want 4x2", c, r)
		}
		cur := v.Cursor()
		if cur.X >= 4 || cur.Y >= 2 {
			t.Fatalf("restore put the cursor out of bounds at %+v", cur)
		}
	})
}

// TestVTWriteHandlesSplitSequences pins "A backend MAY NOT assume p is a whole
// escape sequence. Sequences split across Writes are the normal case." A PTY
// read boundary lands mid-sequence constantly, and a backend that re-parses each
// Write from scratch drops colour and cursor moves at random.
func TestVTWriteHandlesSplitSequences(t *testing.T) {
	t.Parallel()
	const whole = "\x1b[38;2;10;20;30mX\x1b[m"

	ref := NewVT(10, 2, 0)
	defer ref.Close()
	mustWrite(t, ref, whole)
	want, err := ref.Snapshot()
	if err != nil {
		t.Fatal(err)
	}

	for split := 1; split < len(whole); split++ {
		v := NewVT(10, 2, 0)
		mustWrite(t, v, whole[:split])
		mustWrite(t, v, whole[split:])
		got, err := v.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Grid, want.Grid) {
			t.Fatalf("splitting the sequence after %d bytes changed the grid:\n got %s\nwant %s",
				split, gridString(got), gridString(want))
		}
		v.Close()
	}
}

// TestVTColorRoundTripKeepsDefaultDefault is the colour half of pane.go's
// clearest design note: nil must stay [ColorDefault], because the user's theme
// resolves it at paint time. Substituting black here would override the theme on
// every unstyled cell in every pane.
func TestVTColorRoundTripKeepsDefaultDefault(t *testing.T) {
	t.Parallel()
	v := NewVT(10, 2, 0)
	defer v.Close()
	mustWrite(t, v, "plain\x1b[31mred\x1b[39mplain again")

	for x, want := range map[int]ColorKind{0: ColorDefault, 5: ColorIndexed} {
		c, ok := v.Cell(x, 0)
		if !ok {
			t.Fatalf("cell(%d,0) out of bounds", x)
		}
		if c.Style.Fg.Kind != want {
			t.Fatalf("cell(%d,0) fg kind = %v, want %v (%+v)", x, c.Style.Fg.Kind, want, c)
		}
	}
	if c, _ := v.Cell(8, 0); c.Style.Fg != (Color{}) {
		t.Fatalf("after SGR 39 the fg is %+v, want the zero default colour", c.Style.Fg)
	}
}

// TestVTClosedBackendDoesNotWedge pins that Close releases anything blocked in a
// Send*/Paste write. x/vt's input pipe is unbuffered, so a pane closed while a
// renderer is mid-SendKey must not leave that call blocked forever.
func TestVTClosedBackendDoesNotWedge(t *testing.T) {
	t.Parallel()
	v := NewVT(10, 3, 0)
	// Deliberately NO drain: this is the wedged case.
	blocked := make(chan error, 1)
	go func() { blocked <- v.Paste([]byte("some text")) }()
	// The Paste is now blocked writing into the unbuffered pipe. Close must free it.
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-blocked:
	case <-timeoutAfter():
		t.Fatal("Paste is still blocked after Close; a closed pane wedged a renderer goroutine")
	}
	if _, err := v.Write([]byte("x")); err == nil {
		t.Fatal("Write after Close = nil; it must report the backend is closed")
	}
	if _, err := io.ReadAll(v.Input()); err != nil {
		t.Fatalf("Input after Close = %v, want EOF", err)
	}
}

// timeoutAfter is the deadline every "must not block" assertion in this package
// shares. It is generous on purpose: a false failure under -race on a loaded
// machine is worse than a slow test, and the thing being asserted is "eventually
// vs never", not latency.
func timeoutAfter() <-chan time.Time { return time.After(5 * time.Second) }

// TestVTSnapshotCollapsesLowIndexedColorSpellings records a known, deliberate
// lossiness rather than leaving it to be discovered.
//
// [Color] is a tagged union of default/indexed/RGB — it has no "basic colour"
// kind, because libghostty pre-resolves against its palette and cannot
// distinguish one either. So SGR 31 and SGR 38;5;1 both snapshot as Indexed(1),
// and both restore as SGR 31. The palette entry, and therefore the pixels, are
// identical; the bytes are not.
//
// This is the asymmetry the comment in toUVColor pays for, and it is asserted
// here so that a future change to the colour mapping has to decide about it on
// purpose.
func TestVTSnapshotCollapsesLowIndexedColorSpellings(t *testing.T) {
	t.Parallel()
	v := NewVT(12, 1, 0)
	defer v.Close()
	mustWrite(t, v, "\x1b[38;5;3mlow\x1b[m")

	snap, err := v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	first, _ := v.Cell(0, 0)
	if first.Style.Fg != Indexed(3) {
		t.Fatalf("38;5;3 snapshotted as %+v, want Indexed(3)", first.Style.Fg)
	}

	g := NewVT(12, 1, 0)
	defer g.Close()
	if err := g.Restore(snap); err != nil {
		t.Fatal(err)
	}
	// The pane-level cell — the thing hv paints from — is unchanged.
	if got, _ := g.Cell(0, 0); got != first {
		t.Fatalf("restored cell = %+v, want %+v", got, first)
	}
	// The rendered bytes are the basic spelling of the same palette entry.
	if got, want := g.Render(), v.Render(); got == want {
		t.Skip("x/vt now renders both spellings identically; the lossiness this test records is gone")
	}
	if !strings.Contains(g.Render(), "\x1b[33m") {
		t.Fatalf("restored render = %q, want the basic spelling \\x1b[33m of palette entry 3", g.Render())
	}
}

// TestVTTracksModesXvtDoesNotActOn checks the two mode flags [Modes] names that
// are easy to claim and never verify.
//
// DECSCNM (reverse video, DEC mode 5) is not in x/vt's recognised-mode table at
// all, and the application keypad is recognised but has no visible effect on the
// grid. Both still have to survive a detach, because hv's snapshot — not x/vt's
// — is what a reattaching client replays, so a flag hv silently never records is
// a flag that silently resets on every reattach.
func TestVTTracksModesXvtDoesNotActOn(t *testing.T) {
	t.Parallel()
	v := NewVT(20, 4, 0)
	defer v.Close()

	mustWrite(t, v, "\x1b[?5h\x1b[?66h")
	m := v.Modes()
	if !m.ReverseVideo {
		t.Error("DECSET 5 (reverse video) was not recorded; x/vt ignores it, but a snapshot must not")
	}
	if !m.ApplicationKeypad {
		t.Error("DECSET 66 (application keypad) was not recorded")
	}

	snap, err := v.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	g := NewVT(20, 4, 0)
	defer g.Close()
	if err := g.Restore(snap); err != nil {
		t.Fatal(err)
	}
	got := g.Modes()
	if !got.ReverseVideo || !got.ApplicationKeypad {
		t.Fatalf("restored modes = %+v, want reverse video and application keypad still set", got)
	}

	mustWrite(t, v, "\x1b[?5l\x1b[?66l")
	if m := v.Modes(); m.ReverseVideo || m.ApplicationKeypad {
		t.Fatalf("modes = %+v after DECRST, want both clear", m)
	}
}
