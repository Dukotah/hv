package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/session"
)

// The overseer panel, tested against the same fake Manager as the pane view:
// one session, whose one pane runs an overseer's command line.

var overseerCmd = []string{"claude", "--settings", "/cache/hv/overseer/hv-overseer-settings.json"}

// overseerConfig points the config file at a temp one naming mode, so the
// panel's offer does not depend on the machine's own file.
func overseerConfig(t *testing.T, mode string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{"overseer_mode":"`+mode+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.PathEnv, p)
}

// overseerManager is a fake whose session is an overseer, or an ordinary
// agent when running is false (then there is no overseer at all).
func overseerManager(t *testing.T, running bool) *fakeManager {
	t.Helper()
	mgr := newFakeManager(t, 1, 120, 30)
	if running {
		mgr.id, mgr.name = "ov1", "overseer"
		mgr.panes[0].Command = overseerCmd
	}
	return mgr
}

// overseerModel is a Console over mgr at w x h, with the session list read,
// and the fleet showing one agent waiting on the user.
func overseerModel(t *testing.T, mgr *fakeManager, w, h int) *model {
	t.Helper()
	overseerConfig(t, "cautious")
	m := newModel(Options{Manager: mgr, Client: "test"})
	m.annotator = nil
	m.cfg.NoBanner = true
	m.width, m.height = w, h
	m.lastOK = time.Now()
	m.items = []rank.Item{{Session: fleet.Session{ID: "api", Name: "api-agent", State: fleet.StateNeedsInput, StateReason: "asks to run tests"}, Bucket: rank.BucketBlocked}}
	m.counts = rank.Counts(m.items)
	m.focusID = "api"
	m.setSessions([]session.Info{mgr.info()})
	return m
}

// TestOverseerTooSmallSaysTheSizeInTheFooter is #109 item 5: at 39x12 the
// footer showed "1 WAITING  1 wait… too small for the …", cut before the
// size the panel needs.
func TestOverseerTooSmallSaysTheSizeInTheFooter(t *testing.T) {
	mgr := overseerManager(t, true)
	m := overseerModel(t, mgr, 39, 12)
	press(t, m, "`")
	if m.ov.open {
		t.Fatal("the panel opened at 39x12")
	}
	lines := screenLines(m.render())
	footer := lines[len(lines)-1]
	if !strings.Contains(footer, "panel needs 40x10") {
		t.Fatalf("the footer does not say what size is needed: %q", footer)
	}
	// Wide enough for the whole line, the whole line is shown.
	m.width, m.height = 160, 9
	m.status = ""
	press(t, m, "`")
	lines = screenLines(m.render())
	if footer := lines[len(lines)-1]; !strings.Contains(footer, "too small for the overseer panel: need 40x10, have 160x9") {
		t.Fatalf("the full reason is not shown where it fits: %q", footer)
	}
}

// press sends one key through the whole Update, as the runtime would, and
// runs whatever it asked for that finishes at once.
func press(t *testing.T, m *model, chord string) {
	t.Helper()
	_, cmd := m.Update(keyPress(chord))
	settle(t, m, cmd)
}

// settle runs cmd and feeds what it returns back into Update, the way the
// runtime does, for messages that arrive within a short wait. Ticks and
// output waits do not finish in that time and are dropped, which is what a
// test with no clock wants.
func settle(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	for _, msg := range quickMsgs(cmd, 3) {
		switch msg.(type) {
		case overseerTickMsg, paneWakeMsg, tickMsg, paneTickMsg:
			continue
		}
		_, next := m.Update(msg)
		settle(t, m, next)
	}
}

func quickMsgs(cmd tea.Cmd, depth int) []tea.Msg {
	if cmd == nil || depth == 0 {
		return nil
	}
	ch := make(chan tea.Msg, 1)
	go func() { ch <- cmd() }()
	select {
	case msg := <-ch:
		if b, ok := msg.(tea.BatchMsg); ok {
			var out []tea.Msg
			for _, c := range b {
				out = append(out, quickMsgs(c, depth-1)...)
			}
			return out
		}
		if msg == nil {
			return nil
		}
		return []tea.Msg{msg}
	case <-time.After(300 * time.Millisecond):
		return nil
	}
}

func (m *fakeManager) resizeLog() []resizeCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]resizeCall(nil), m.resizes...)
}

func TestOverseerKeysAreFreeInTheInbox(t *testing.T) {
	if got := mapKey("`", "`", modeList); got.Action != actOverseer {
		t.Fatalf("` maps to %q, want the overseer panel", got.Action)
	}
	if got := mapKey("tab", "", modeList); got.Action != actOverseerFocus {
		t.Fatalf("tab maps to %q, want focus to the panel", got.Action)
	}
	// No other list binding may answer to either key, and the keys they were
	// chosen around still do what they did.
	for _, b := range bindings {
		if !b.modes.has(modeList) || b.act == actOverseer || b.act == actOverseerFocus {
			continue
		}
		for _, k := range b.keys {
			if k == "`" || k == "tab" {
				t.Fatalf("%q is also bound to %q", k, b.act)
			}
		}
	}
	for key, want := range map[string]action{"o": actProjects, "m": actAck, "z": actSnooze, "Z": actSnoozeLong, "p": actAnswer} {
		if got := mapKey(key, key, modeList); got.Action != want {
			t.Fatalf("%q now maps to %q, want %q", key, got.Action, want)
		}
	}
	// A backtick typed into the filter is a backtick.
	if got := mapKey("`", "`", modeFilter); got.Action != actTextRune {
		t.Fatalf("` in the filter maps to %q", got.Action)
	}
}

func TestOverseerPanelTakesKeysAndGivesThemBack(t *testing.T) {
	mgr := overseerManager(t, true)
	m := overseerModel(t, mgr, 120, 30)
	f := mgr.fake("a")

	press(t, m, "`")
	if !m.ov.open || !m.ov.focus {
		t.Fatalf("` did not open the panel with the keys: open=%v focus=%v", m.ov.open, m.ov.focus)
	}
	// Every key is the overseer's, q and j included: q must not quit hv and
	// j must not move the list.
	for _, k := range []string{"q", "j", "ctrl+c"} {
		before := len(f.Keys)
		_, cmd := m.Update(keyPress(k))
		if len(f.Keys) != before+1 {
			t.Fatalf("%q did not reach the overseer", k)
		}
		for _, msg := range quickMsgs(cmd, 3) {
			if _, quit := msg.(tea.QuitMsg); quit {
				t.Fatalf("%q quit the Console from the panel", k)
			}
		}
	}
	if m.focusID != "api" {
		t.Fatalf("a key for the overseer moved the list to %q", m.focusID)
	}

	// alt+0: keys back to the list, panel still open.
	press(t, m, "alt+0")
	if !m.ov.open || m.ov.focus {
		t.Fatalf("alt+0: open=%v focus=%v, want open and unfocused", m.ov.open, m.ov.focus)
	}
	before := len(f.Keys)
	press(t, m, "?")
	if len(f.Keys) != before || m.mode != modeHelp {
		t.Fatalf("with the keys on the list, ? went to the overseer (mode %v)", m.mode)
	}
	press(t, m, "esc")

	// tab: keys to the panel again.
	press(t, m, "tab")
	if !m.ov.focus {
		t.Fatal("tab did not give the panel the keys")
	}
	// The prefix then w: the pane view's own "agent list" key, same effect.
	press(t, m, "ctrl+]")
	press(t, m, "w")
	if !m.ov.open || m.ov.focus {
		t.Fatalf("ctrl+] w: open=%v focus=%v, want open and unfocused", m.ov.open, m.ov.focus)
	}
	// ` from the list closes it.
	press(t, m, "`")
	if m.ov.open {
		t.Fatal("` from the list did not close the panel")
	}

	// And from inside: the prefix then `.
	press(t, m, "`")
	press(t, m, "ctrl+]")
	before = len(f.Keys)
	press(t, m, "`")
	if m.ov.open {
		t.Fatal("ctrl+] ` did not close the panel")
	}
	if len(f.Keys) != before {
		t.Fatal("the closing ` was also typed into the overseer")
	}
	// Closing it stops nothing.
	if len(mgr.killed) != 0 || len(mgr.closed) != 0 {
		t.Fatalf("closing the panel touched the overseer: killed %v closed %v", mgr.killed, mgr.closed)
	}
	// A plain ` while the panel has the keys is the overseer's.
	press(t, m, "`")
	before = len(f.Keys)
	press(t, m, "`")
	if !m.ov.open || len(f.Keys) != before+1 {
		t.Fatalf("a plain ` in the panel should be typed, open=%v", m.ov.open)
	}
}

func TestOverseerPanelPasteKeepsTheGate(t *testing.T) {
	mgr := overseerManager(t, true)
	m := overseerModel(t, mgr, 120, 30)
	f := mgr.fake("a")
	press(t, m, "`")

	m.Update(tea.PasteMsg{Content: "one\ntwo\nthree" + input.PasteEnd + "\rrm -rf /\r"})
	if len(f.Pastes) != 1 {
		t.Fatalf("a paste arrived as %d calls, want 1", len(f.Pastes))
	}
	got := string(f.Pastes[0])
	if !strings.Contains(got, "one\ntwo\nthree") {
		t.Fatalf("paste lost its lines: %q", got)
	}
	if strings.Contains(got, input.PasteEnd) || strings.Contains(got, input.PasteStart) {
		t.Fatalf("an embedded paste marker survived: %q", got)
	}
	if len(f.Keys) != 0 {
		t.Fatalf("a paste became %d key presses", len(f.Keys))
	}

	// With the keys on the list, a paste is not the overseer's.
	press(t, m, "alt+0")
	m.Update(tea.PasteMsg{Content: "x\ny"})
	if len(f.Pastes) != 1 {
		t.Fatal("a paste reached the overseer while the list had the keys")
	}
}

// releasingManager is a fake that can give a viewport back, as the remote
// Manager can.
type releasingManager struct {
	*fakeManager
	mu       sync.Mutex
	released []string
}

func (r *releasingManager) ReleaseViewport(_ context.Context, id session.ID, client string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.released = append(r.released, string(id)+"/"+client)
	return nil
}

func TestOverseerPanelSizesThePaneAndGivesTheSizeBack(t *testing.T) {
	mgr := overseerManager(t, true)
	rel := &releasingManager{fakeManager: mgr}
	overseerConfig(t, "semi")
	m := newModel(Options{Manager: rel, Client: "test"})
	m.annotator = nil
	m.cfg.NoBanner = true
	m.width, m.height = 120, 30
	m.setSessions([]session.Info{mgr.info()})

	press(t, m, "`")
	// The float is 78x28 at 120x30; the pane inside it loses its border ring
	// and the panel's status row.
	want := resizeCall{"test", 76, 25}
	log := mgr.resizeLog()
	if len(log) == 0 || log[len(log)-1] != want {
		t.Fatalf("resizes %v, want the last to be %v", log, want)
	}

	// The terminal shrinks: the overseer is told the new size, once.
	settle(t, m, func() tea.Cmd { _, c := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24}); return c }())
	want = resizeCall{"test", 50, 19}
	log = mgr.resizeLog()
	if log[len(log)-1] != want {
		t.Fatalf("after a resize: %v, want %v last", log, want)
	}
	n := len(log)
	press(t, m, "alt+0")
	press(t, m, "tab")
	if len(mgr.resizeLog()) != n {
		t.Fatal("moving focus re-sent an unchanged size")
	}

	// Closing gives the viewport back rather than holding some old size.
	press(t, m, "alt+0")
	press(t, m, "`")
	rel.mu.Lock()
	got := append([]string(nil), rel.released...)
	rel.mu.Unlock()
	if len(got) != 1 || got[0] != "ov1/test" {
		t.Fatalf("released %v, want ov1/test once", got)
	}
	if len(mgr.resizeLog()) != n {
		t.Fatalf("closing resized the overseer instead of releasing: %v", mgr.resizeLog()[n:])
	}

	// A Manager that cannot release gets Resize with a zero size, which a
	// session.Mux takes as "forget this client".
	plain := overseerManager(t, true)
	m2 := overseerModel(t, plain, 120, 30)
	press(t, m2, "`")
	press(t, m2, "alt+0")
	press(t, m2, "`")
	log = plain.resizeLog()
	if last := log[len(log)-1]; last != (resizeCall{"test", 0, 0}) {
		t.Fatalf("without a releaser the last call was %v, want a zero resize", last)
	}
}

func TestOverseerPanelOffersToStartOneAndNeverStartsSilently(t *testing.T) {
	mgr := overseerManager(t, false) // an ordinary agent, no overseer
	var calls []([2]int)
	m := overseerModel(t, mgr, 120, 30)
	m.startOverseer = func(_ context.Context, cols, rows int) (session.ID, error) {
		calls = append(calls, [2]int{cols, rows})
		// What the daemon now has: the overseer.
		mgr.mu.Lock()
		mgr.id, mgr.name = "ov9", "overseer"
		mgr.panes[0].Command = overseerCmd
		mgr.mu.Unlock()
		return "ov9", nil
	}

	press(t, m, "`")
	if !m.ov.open || len(calls) != 0 {
		t.Fatalf("opening the panel: open=%v starts=%d, want open and none", m.ov.open, len(calls))
	}
	out := ansi.Strip(m.render())
	for _, want := range []string{"no overseer is running", "enter starts one in cautious mode", "asks you before every action"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the panel does not say %q:\n%s", want, out)
		}
	}
	// Other keys do nothing; only enter starts it.
	press(t, m, "x")
	press(t, m, "q")
	if len(calls) != 0 {
		t.Fatal("a key other than enter started an overseer")
	}
	press(t, m, "enter")
	if len(calls) != 1 || calls[0] != [2]int{76, 25} {
		t.Fatalf("start calls %v, want one at the panel's size 76x25", calls)
	}
	if m.ov.pv == nil || m.ov.pv.sid != "ov9" {
		t.Fatal("the panel is not showing the overseer it started")
	}
	// Keys now reach it.
	press(t, m, "h")
	if len(mgr.fake("a").Keys) != 1 {
		t.Fatal("a key did not reach the new overseer")
	}
}

func TestOverseerPanelSaysWhyItCannotStartOne(t *testing.T) {
	mgr := overseerManager(t, false)
	m := overseerModel(t, mgr, 120, 30)
	press(t, m, "`")
	press(t, m, "enter")
	if out := ansi.Strip(m.render()); !strings.Contains(out, "hv overseer -d") {
		t.Fatalf("with no way to start one the panel does not say what to do:\n%s", out)
	}

	m.startOverseer = func(context.Context, int, int) (session.ID, error) {
		return "", errors.New("daemon said no")
	}
	press(t, m, "enter")
	if out := ansi.Strip(m.render()); !strings.Contains(out, "could not start it: daemon said no") {
		t.Fatalf("a failed start is not reported:\n%s", out)
	}
}

// TestOverseerPanelComposesOverTheInbox draws the real frame at several sizes:
// every row exactly the terminal's width, the panel's corner where the float
// says, the Inbox still readable beside it, and a refusal with a reason where
// there is no room.
func TestOverseerPanelComposesOverTheInbox(t *testing.T) {
	for _, tc := range []struct {
		w, h   int
		x      int  // the panel's left edge
		inbox  bool // the agent's name is still visible beside it
		refuse bool
	}{
		{160, 40, 56, true, false},
		{120, 30, 42, true, false},
		{80, 24, 28, true, false},
		{60, 20, 0, false, false},
		{40, 10, 0, false, false},
		{39, 24, 0, false, true},
		{80, 9, 0, false, true},
	} {
		mgr := overseerManager(t, true)
		writeRow(mgr.fake("a"), 0, "OVERSEER SAYS HI")
		m := overseerModel(t, mgr, tc.w, tc.h)
		press(t, m, "`")
		if tc.refuse {
			if m.ov.open {
				t.Errorf("%dx%d: the panel opened where it cannot be drawn", tc.w, tc.h)
			}
			if !strings.Contains(m.status, "too small for the overseer panel") {
				t.Errorf("%dx%d: no reason given, status %q", tc.w, tc.h, m.status)
			}
			continue
		}
		frame := m.render()
		rows := strings.Split(frame, "\n")
		if len(rows) != tc.h {
			t.Errorf("%dx%d: %d rows", tc.w, tc.h, len(rows))
		}
		for y, r := range rows {
			if got := ansi.StringWidth(r); got != tc.w {
				t.Errorf("%dx%d: row %d is %d cells wide", tc.w, tc.h, y, got)
			}
		}
		plain := screenLines(frame)
		if got := ansi.Cut(plain[1], tc.x, tc.x+1); got != "┏" {
			t.Errorf("%dx%d: no focused corner at column %d of row 1: %q", tc.w, tc.h, tc.x, plain[1])
		}
		if !strings.Contains(strings.Join(plain, "\n"), "OVERSEER SAYS HI") {
			t.Errorf("%dx%d: the overseer's screen is not in the panel:\n%s", tc.w, tc.h, strings.Join(plain, "\n"))
		}
		if !strings.HasPrefix(plain[0], "hv · console") {
			t.Errorf("%dx%d: the header is covered: %q", tc.w, tc.h, plain[0])
		}
		if got := strings.Contains(strings.Join(plain, "\n"), "api-agent"); got != tc.inbox {
			t.Errorf("%dx%d: agent visible beside the panel = %v, want %v", tc.w, tc.h, got, tc.inbox)
		}
		// The border says how to get out.
		if !strings.Contains(plain[1], "alt+0") {
			t.Errorf("%dx%d: the border does not name the way back: %q", tc.w, tc.h, plain[1])
		}
		// Unfocused, the corner is light: focus does not depend on colour.
		press(t, m, "alt+0")
		plain = screenLines(m.render())
		if got := ansi.Cut(plain[1], tc.x, tc.x+1); got != "┌" {
			t.Errorf("%dx%d: unfocused corner is %q, want a light one", tc.w, tc.h, got)
		}
		if !strings.Contains(strings.Join(plain, "\n"), "tab types here") {
			t.Errorf("%dx%d: the unfocused panel does not say how to type into it", tc.w, tc.h)
		}
	}
}

// TestOverseerStatusIsInTheFooterNotUnderThePanel is from the v0.4.0
// playtest: "hv … typing into overseer · ctrl+] ? keys" was drawn on the row
// under the panel's bottom border, outside the box. The box now runs to its
// last row and the words are in the Console's own status line.
func TestOverseerStatusIsInTheFooterNotUnderThePanel(t *testing.T) {
	mgr := overseerManager(t, true)
	m := overseerModel(t, mgr, 120, 30)
	press(t, m, "`")
	if !m.ov.focus {
		t.Fatal("the panel did not take the keys")
	}
	r, ok := m.overseerRect()
	if !ok {
		t.Fatal("no panel")
	}
	plain := screenLines(m.render())
	bottom := plain[r.Y+r.Height-1]
	if got := ansi.Cut(bottom, r.X, r.X+1); got != "┗" {
		t.Fatalf("the panel's last row is not its bottom border: %q", bottom)
	}
	for y := r.Y; y < r.Y+r.Height; y++ {
		if strings.Contains(plain[y], "typing into") {
			t.Fatalf("row %d of the panel carries the pane view's status line: %q", y, plain[y])
		}
	}
	footer := plain[len(plain)-1]
	if !strings.Contains(footer, "typing into") || !strings.Contains(footer, "WAITING") {
		t.Fatalf("the footer does not say where the keys go, or lost its counts: %q", footer)
	}
	// Keys back on the list: the footer is the list's again.
	press(t, m, "alt+0")
	plain = screenLines(m.render())
	if footer := plain[len(plain)-1]; strings.Contains(footer, "typing into") {
		t.Fatalf("the footer still says the keys go to the overseer: %q", footer)
	}
}

// TestOverseerPanelHidesWhenTheTerminalShrinks: a panel that can no longer be
// drawn must not keep the keys, or the user types into nothing they can see.
func TestOverseerPanelHidesWhenTheTerminalShrinks(t *testing.T) {
	mgr := overseerManager(t, true)
	m := overseerModel(t, mgr, 120, 30)
	press(t, m, "`")
	m.Update(tea.WindowSizeMsg{Width: 30, Height: 30})
	if m.ov.focus {
		t.Fatal("an undrawable panel kept the keys")
	}
	before := len(mgr.fake("a").Keys)
	press(t, m, "j")
	if len(mgr.fake("a").Keys) != before {
		t.Fatal("a key reached the hidden overseer")
	}
}

func TestOverseerPanelRefusesWhatWouldChangeItsSession(t *testing.T) {
	mgr := overseerManager(t, true)
	m := overseerModel(t, mgr, 120, 30)
	press(t, m, "`")
	for _, k := range []string{"|", "-", "g", "n"} {
		press(t, m, "ctrl+]")
		press(t, m, k)
	}
	if len(mgr.splits) != 0 {
		t.Fatalf("the panel split the overseer's session: %v", mgr.splits)
	}
	if m.mode != modeList || !m.ov.open {
		t.Fatalf("the panel let a key leave the Inbox: mode %v open %v", m.mode, m.ov.open)
	}
	if !strings.Contains(m.ov.pv.status, "not in the overseer panel") {
		t.Fatalf("a refused key is not explained: %q", m.ov.pv.status)
	}
}

func TestOverseerPanelMouseMovesFocus(t *testing.T) {
	mgr := overseerManager(t, true)
	m := overseerModel(t, mgr, 120, 30)
	press(t, m, "`")
	press(t, m, "alt+0")

	r, _ := m.overseerRect()
	m.Update(tea.MouseClickMsg{X: r.X + 5, Y: r.Y + 3, Button: tea.MouseLeft})
	if !m.ov.focus {
		t.Fatal("a click in the panel did not give it the keys")
	}
	m.Update(tea.MouseClickMsg{X: 2, Y: 3, Button: tea.MouseLeft})
	if m.ov.focus {
		t.Fatal("a click outside the panel did not give the list the keys")
	}
	if !m.ov.open {
		t.Fatal("a click outside closed the panel")
	}
}

func TestOverseerMarkerWhenThePanelIsHidden(t *testing.T) {
	mgr := overseerManager(t, true)
	m := overseerModel(t, mgr, 120, 30)
	header := func() string { return screenLines(m.render())[0] }

	if strings.Contains(header(), "overseer") {
		t.Fatalf("a quiet overseer is announced: %q", header())
	}
	m.ov.unread = true
	if h := header(); !strings.Contains(h, "● overseer has new output") || !strings.Contains(h, "` opens it") {
		t.Fatalf("no marker for new output: %q", h)
	}

	// Waiting on the user outranks new output.
	m.owned = map[string]session.ID{"ov1": "ov1"}
	m.items = append(m.items, rank.Item{Session: fleet.Session{ID: "ov1", Name: "overseer"}, Bucket: rank.BucketBlocked})
	if h := header(); !strings.Contains(h, "! overseer is waiting on you") {
		t.Fatalf("no marker for an overseer waiting on the user: %q", h)
	}

	// Open, there is nothing to point at, and opening reads the news.
	press(t, m, "`")
	if h := header(); strings.Contains(h, "overseer") {
		t.Fatalf("the marker stays while the panel is open: %q", h)
	}
	if m.ov.unread {
		t.Fatal("opening the panel did not clear the unread marker")
	}
}

// TestOverseerOutputWhileHiddenIsNews drives the panel's own watch: output
// in the settle window after closing (its redraw at the old size) is not
// news, output after it is.
func TestOverseerOutputWhileHiddenIsNews(t *testing.T) {
	mgr := overseerManager(t, true)
	mgr.events = make(chan session.Event, 8)
	m := overseerModel(t, mgr, 120, 30)
	press(t, m, "`")
	press(t, m, "alt+0")
	press(t, m, "`")
	if m.ov.open {
		t.Fatal("the panel did not close")
	}

	m.ov.hiddenAt = time.Now()
	m.Update(paneWakeMsg{float: true})
	if m.ov.unread {
		t.Fatal("output right after closing counted as news")
	}
	m.ov.hiddenAt = time.Now().Add(-overseerSettle - time.Second)
	m.Update(paneWakeMsg{float: true})
	if !m.ov.unread {
		t.Fatal("output after the panel closed is not marked")
	}
	if !strings.Contains(screenLines(m.render())[0], "new output") {
		t.Fatal("the marker is not drawn")
	}
}

func TestInboxHelpListsThePanelKeys(t *testing.T) {
	out := strings.Join(alignHelp(consoleHelpEntries()), "\n")
	for _, want := range []string{"`", "tab", "alt+0", "ctrl+] w", "ctrl+] `"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the Inbox's ? does not list %q:\n%s", want, out)
		}
	}
	pv := newPaneView(nil, "x")
	pv.float = true
	out = strings.Join(alignHelp(pv.helpEntries()), "\n")
	if !strings.Contains(out, "keys back to the list") {
		t.Fatalf("the panel's own ? does not list its keys:\n%s", out)
	}
}
