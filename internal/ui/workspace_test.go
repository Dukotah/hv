package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/remote"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/testsock"
)

type uiSynthRunner struct {
	mu      sync.Mutex
	backend pane.PaneBackend
	cols    int
	rows    int
	exited  chan struct{}
}

func (r *uiSynthRunner) Backend() pane.PaneBackend { return r.backend }
func (r *uiSynthRunner) Resize(cols, rows int) error {
	r.mu.Lock()
	r.cols, r.rows = cols, rows
	r.mu.Unlock()
	return r.backend.Resize(cols, rows)
}
func (r *uiSynthRunner) Write(b []byte) (int, error) { return len(b), nil }
func (r *uiSynthRunner) Close() error                { return nil }
func (r *uiSynthRunner) Exited() <-chan struct{}     { return r.exited }
func (r *uiSynthRunner) ExitErr() error              { return nil }
func (r *uiSynthRunner) ExitCode() int               { return -1 }
func (r *uiSynthRunner) Pid() int                    { return 4242 }
func (r *uiSynthRunner) emit(s string)               { _, _ = r.backend.Write([]byte(s)) }

func newUISynthMux(t *testing.T) (*session.Mux, *[]*uiSynthRunner, *sync.Mutex) {
	t.Helper()
	var (
		mu      sync.Mutex
		runners []*uiSynthRunner
	)
	mux := session.NewWithOptions(session.Options{
		NewBackend: func(cols, rows, scrollback int) pane.PaneBackend {
			return pane.NewVT(cols, rows, scrollback)
		},
		Start: func(cfg pane.Config) (session.Runner, error) {
			r := &uiSynthRunner{
				backend: cfg.Backend,
				cols:    cfg.Cols,
				rows:    cfg.Rows,
				exited:  make(chan struct{}),
			}
			mu.Lock()
			runners = append(runners, r)
			mu.Unlock()
			return r, nil
		},
	})
	t.Cleanup(func() { _ = mux.Close() })
	return mux, &runners, &mu
}

// driveMsg executes a tea.Cmd (recursively unwrapping tea.BatchMsg) and feeds
// resulting paneMsg/paneSessionMsg back through m.Update synchronously.
func driveCmd(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	msg := cmd()
	if msg == nil {
		return
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			driveCmd(t, m, c)
		}
		return
	}
	switch msg.(type) {
	case paneMsg, paneSessionMsg, ownersMsg:
		_, next := m.Update(msg)
		driveCmd(t, m, next)
	}
}

func pressAndDrive(t *testing.T, m *model, key string) {
	t.Helper()
	_, cmd := m.Update(keyPress(key))
	driveCmd(t, m, cmd)
}

func TestWorkspacePickerCreateRenameSwitchMoveClose(t *testing.T) {
	mux, runners, rmu := newUISynthMux(t)
	ctx := context.Background()
	si, err := mux.Create(ctx, session.CreateSpec{
		Name: "api", Cols: 80, Rows: 24,
		First: &session.PaneSpec{Command: []string{"agent"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p1 := si.Panes[0].ID

	m := newModel(Options{Manager: mux, PaneCommand: []string{"agent"}})
	m.annotator = nil
	m.width, m.height = 80, 24
	m.setSessions([]session.Info{si})
	m.enterPanes(si.ID)
	t.Cleanup(m.panes.watch.close)
	m.render()

	// Open workspace picker: ctrl+] t.
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")
	if m.panes.ws == nil {
		t.Fatal("ctrl+] t did not open the workspace picker")
	}
	pickerFrame := ansi.Strip(m.render())
	noJargon(t, "workspace picker", pickerFrame)
	if !strings.Contains(pickerFrame, "main") {
		t.Fatalf("picker does not list main:\n%s", pickerFrame)
	}

	// Create workspace "build" via n -> "build" -> enter.
	pressAndDrive(t, m, "n")
	for _, ch := range []string{"b", "u", "i", "l", "d"} {
		pressAndDrive(t, m, ch)
	}
	pressAndDrive(t, m, "enter")
	if m.panes.info.Workspace != "build" || len(m.panes.info.Workspaces) != 2 {
		t.Fatalf("after create build: ws=%q list=%+v status=%q", m.panes.info.Workspace, m.panes.info.Workspaces, m.panes.status)
	}

	// Empty workspace screen is clear and jargon-free.
	emptyFrame := ansi.Strip(m.render())
	noJargon(t, "empty workspace", emptyFrame)
	if !strings.Contains(emptyFrame, "build") {
		t.Fatalf("empty workspace screen does not name build:\n%s", emptyFrame)
	}

	// Split in the empty workspace starts a pane there.
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "|")
	if len(m.panes.info.Panes) != 1 {
		t.Fatalf("split in empty workspace produced %d panes, want 1", len(m.panes.info.Panes))
	}
	p2 := m.panes.info.Panes[0].ID

	// Rename active workspace "build" -> "logs" via ctrl+] t, r, ctrl+u, "logs", enter.
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")
	pressAndDrive(t, m, "r")
	pressAndDrive(t, m, "ctrl+u")
	for _, ch := range []string{"l", "o", "g", "s"} {
		pressAndDrive(t, m, ch)
	}
	pressAndDrive(t, m, "enter")
	if m.panes.info.Workspace != "logs" {
		t.Fatalf("after rename: ws=%q status=%q", m.panes.info.Workspace, m.panes.status)
	}

	// While on "logs", p1 in inactive "main" writes new output.
	rmu.Lock()
	(*runners)[0].emit("MAIN_FRESH_OUTPUT")
	rmu.Unlock()

	// Switch back to workspace 1 ("main") by number: ctrl+] t, 1.
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")
	pressAndDrive(t, m, "1")
	if m.panes.info.Workspace != "main" || m.panes.focused() != p1 {
		t.Fatalf("switch by number 1: ws=%q focused=%q", m.panes.info.Workspace, m.panes.focused())
	}
	// Switching back shows current screen of p1 (no stale screen).
	backFrame := ansi.Strip(m.render())
	if !strings.Contains(backFrame, "MAIN_FRESH_OUTPUT") {
		t.Fatalf("switching back to main did not paint p1's current screen:\n%s", backFrame)
	}

	// Next / previous workspace via ] and [ inside picker.
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")
	pressAndDrive(t, m, "]")
	if m.panes.info.Workspace != "logs" || m.panes.focused() != p2 {
		t.Fatalf("next workspace ]: ws=%q focused=%q", m.panes.info.Workspace, m.panes.focused())
	}
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")
	pressAndDrive(t, m, "[")
	if m.panes.info.Workspace != "main" || m.panes.focused() != p1 {
		t.Fatalf("prev workspace [: ws=%q focused=%q", m.panes.info.Workspace, m.panes.focused())
	}

	// Closing non-empty workspace "logs" is refused with an actionable message
	// and does not lose p2.
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")
	pressAndDrive(t, m, "j") // highlight "logs"
	pressAndDrive(t, m, "x")
	if len(m.panes.info.Workspaces) != 2 {
		t.Fatalf("non-empty workspace was closed: %+v", m.panes.info.Workspaces)
	}
	if !strings.Contains(strings.ToLower(m.panes.status), "move") || !strings.Contains(strings.ToLower(m.panes.status), "close") {
		t.Fatalf("non-empty close refusal is not actionable: %q", m.panes.status)
	}
	noJargon(t, "non-empty close status", m.panes.status)
	if row := ansi.Strip(m.panes.renderTabs()); !strings.Contains(row, "move or close panes") {
		t.Fatalf("80-column status row cuts off the suggested action: %q", row)
	}

	// Switch to "logs" and move p2 back to "main" via ctrl+] t, m, 1.
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")
	pressAndDrive(t, m, "2")
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")
	pressAndDrive(t, m, "m")
	pressAndDrive(t, m, "1")
	if len(m.panes.info.Panes) != 0 || m.panes.info.Workspaces[0].Panes != 2 {
		t.Fatalf("after moving p2 to main: panes=%d ws=%+v status=%q", len(m.panes.info.Panes), m.panes.info.Workspaces, m.panes.status)
	}

	// Now "logs" is empty; closing it via ctrl+] t, x succeeds and returns to "main".
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")
	pressAndDrive(t, m, "x")
	if m.panes.info.Workspace != "main" || len(m.panes.info.Workspaces) != 1 || len(m.panes.info.Panes) != 2 {
		t.Fatalf("after closing empty logs: ws=%q list=%+v panes=%d status=%q",
			m.panes.info.Workspace, m.panes.info.Workspaces, len(m.panes.info.Panes), m.panes.status)
	}
}

func TestClosingLastPaneInWorkspaceDoesNotKillOtherWorkspaces(t *testing.T) {
	mux, _, _ := newUISynthMux(t)
	ctx := context.Background()
	si, err := mux.Create(ctx, session.CreateSpec{
		Name: "api", Cols: 80, Rows: 24,
		First: &session.PaneSpec{Command: []string{"agent"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mux.CreateWorkspace(ctx, si.ID, "build"); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.NewPane(ctx, si.ID, session.PaneSpec{Command: []string{"agent"}}); err != nil {
		t.Fatal(err)
	}

	m := newModel(Options{Manager: mux, PaneCommand: []string{"agent"}})
	m.annotator = nil
	m.width, m.height = 80, 24
	m.setSessions([]session.Info{si})
	m.enterPanes(si.ID)
	t.Cleanup(m.panes.watch.close)
	m.render()

	// Active workspace "build" has 1 pane, while "main" still has 1 pane.
	// Closing the pane in "build" must NOT kill the session!
	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "x")

	if m.mode != modePanes {
		t.Fatalf("closing last pane of one workspace left modePanes (mode=%v); session was killed", m.mode)
	}
	got, err := mux.Get(ctx, si.ID)
	if err != nil {
		t.Fatalf("session was killed even though main still had a pane: %v", err)
	}
	if got.Workspaces[0].Panes != 1 || got.Workspaces[1].Panes != 0 {
		t.Fatalf("unexpected workspace pane counts: %+v", got.Workspaces)
	}
}

func TestWorkspaceKeysAgainstOlderDaemonExplainWhyAndSendNoVerb(t *testing.T) {
	// Start a real daemon.Server over a Manager that does NOT implement
	// session.Workspacer (so HelloResponse omits FeatureWorkspaces, modelling
	// an older daemon).
	legacyMgr := newFakeManager(t, 1, 80, 24)
	var ep daemon.Endpoint
	if runtime.GOOS != "windows" {
		ep = daemon.Endpoint{Addr: testsock.Path(t, "legacy.sock")}
	} else {
		ep = daemon.Endpoint{Addr: fmt.Sprintf(`\\.\pipe\hv-ui-legacy-%d`, os.Getpid())}
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport:        daemon.DefaultTransport(),
		Endpoint:         ep,
		Logger:           quiet,
		Version:          "0.3.0-old",
		HandshakeTimeout: 5 * time.Second,
		WriteTimeout:     5 * time.Second,
		Manager:          legacyMgr,
	})
	var wsCalls int
	var wsMu sync.Mutex
	srv.Replace(daemon.VerbSessionWorkspace, func(context.Context, *daemon.Conn, json.RawMessage) (any, error) {
		wsMu.Lock()
		wsCalls++
		wsMu.Unlock()
		return nil, &daemon.Error{Code: daemon.CodeUnknownVerb, Message: "unknown"}
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	sctx, scancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(sctx) }()
	t.Cleanup(func() {
		shctx, shcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shcancel()
		_ = srv.Shutdown(shctx)
		scancel()
		<-done
	})

	cli, err := daemon.Dial(context.Background(), daemon.ClientOptions{Endpoint: ep, Name: "ui-legacy-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	rm := remote.New(cli, remote.Options{Name: "ui-legacy-test", Logger: quiet})
	t.Cleanup(func() { _ = rm.Close() })

	m := newModel(Options{Manager: rm})
	m.annotator = nil
	m.width, m.height = 80, 24
	m.enterPanes("s1")
	t.Cleanup(m.panes.watch.close)
	m.panes.tabs = []paneTab{{sid: "s1", name: "hv-test"}}
	m.panes.setSize(80, 24)

	pressAndDrive(t, m, input.DefaultPrefix)
	pressAndDrive(t, m, "t")

	if m.panes.ws != nil {
		t.Fatal("workspace picker opened against an older daemon")
	}
	if !strings.Contains(strings.ToLower(m.panes.status), "restart") {
		t.Fatalf("status did not explain why workspaces are unavailable: %q", m.panes.status)
	}
	noJargon(t, "older daemon workspace status", m.panes.status)
	if row := ansi.Strip(m.panes.renderTabs()); !strings.Contains(row, "restart hv") {
		t.Fatalf("80-column status row cuts off the suggested action: %q", row)
	}
	wsMu.Lock()
	gotCalls := wsCalls
	wsMu.Unlock()
	if gotCalls != 0 {
		t.Fatalf("older daemon received %d %s calls; want 0", gotCalls, daemon.VerbSessionWorkspace)
	}

	// Plain fakeManager (not implementing session.Workspacer) also remains
	// compatible and explains cleanly.
	pv := openView(t, legacyMgr, 80, 24)
	pv.key(keyPress(input.DefaultPrefix))
	pv.key(keyPress("t"))
	if pv.ws != nil || pv.status == "" {
		t.Fatalf("plain fakeManager: ws=%v status=%q", pv.ws, pv.status)
	}
	noJargon(t, "plain fakeManager workspace status", pv.status)
}

func TestStatusRowShowsWorkspacesWithoutCrowdingAgentTabsAt80Cols(t *testing.T) {
	// Case 1: 2 agents + 3 workspaces at 80 cols -> both agent tabs and all
	// workspaces fit, with active workspace clearly marked even without color.
	pv := newPaneView(nil, "test")
	pv.setSize(80, 24)
	pv.sid = "s1"
	pv.tabs = []paneTab{
		{sid: "s1", name: "api"},
		{sid: "s2", name: "web"},
	}
	pv.info = session.Info{
		ID:        "s1",
		Name:      "api",
		Workspace: "build",
		Workspaces: []session.WorkspaceInfo{
			{Name: "main", Panes: 1},
			{Name: "build", Panes: 2},
			{Name: "logs", Panes: 1},
		},
	}
	out := ansi.Strip(pv.renderTabs())
	if got := displayWidth(out); got > 80 {
		t.Fatalf("80-col status row overflowed (%d cells): %q", got, out)
	}
	for _, want := range []string{" 1 api ", " 2 web ", "1:main", "[2:build]", "3:logs"} {
		if !strings.Contains(out, want) {
			t.Fatalf("80-col status row missing %q: %q", want, out)
		}
	}
	noJargon(t, "80-col workspace status row", out)

	// Case 2: 12 agents + 3 workspaces across narrow-to-wide widths: current
	// agent tab is NEVER crowded out, active workspace indicator stays visible,
	// and width never exceeds w.
	for _, w := range []int{40, 60, 80, 100, 120} {
		for _, cur := range []int{1, 6, 12} {
			pv := newPaneView(nil, "test")
			pv.setSize(w, 24)
			for i := 1; i <= 12; i++ {
				pv.tabs = append(pv.tabs, paneTab{
					sid:  session.ID(fmt.Sprintf("s%d", i)),
					name: fmt.Sprintf("proj%02d", i),
				})
			}
			pv.sid = session.ID(fmt.Sprintf("s%d", cur))
			pv.info = session.Info{
				ID:        pv.sid,
				Name:      fmt.Sprintf("proj%02d", cur),
				Workspace: "build",
				Workspaces: []session.WorkspaceInfo{
					{Name: "main", Panes: 1},
					{Name: "build", Panes: 1},
					{Name: "logs", Panes: 0},
				},
			}
			line := ansi.Strip(pv.renderTabs())
			if got := displayWidth(line); got > w {
				t.Fatalf("w=%d cur=%d: status row is %d cells: %q", w, cur, got, line)
			}
			wantTab := fmt.Sprintf(" %d proj%02d ", cur, cur)
			if !strings.Contains(line, wantTab) {
				t.Fatalf("w=%d cur=%d: workspaces crowded out current agent tab %q: %q", w, cur, wantTab, line)
			}
			if w >= 60 && !strings.Contains(line, "build") && !strings.Contains(line, "2/3") {
				t.Fatalf("w=%d cur=%d: status row lost active workspace indicator: %q", w, cur, line)
			}
		}
	}
}

func TestPaneHelpAndDocsIncludeWorkspaces(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 24)
	pv := openView(t, mgr, 80, 24)
	pv.help = true
	frame := ansi.Strip(pv.render())
	noJargon(t, "pane help with workspaces", frame)
	if !strings.Contains(frame, "workspace") {
		t.Fatalf("pane help does not mention workspaces:\n%s", frame)
	}
	if !strings.Contains(frame, "in workspaces:") {
		t.Fatalf("pane help does not list workspace submode keys:\n%s", frame)
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "HV.md"))
	if err != nil {
		t.Skipf("docs/HV.md not readable: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "| `t` | workspaces") {
		t.Fatal("docs/HV.md pane command-mode key table does not document `t` for workspaces")
	}
}

func TestWorkspaceSyncDropsInactiveSlotsBeforeRepaint(t *testing.T) {
	mux, _, _ := newUISynthMux(t)
	ctx := context.Background()
	si, err := mux.Create(ctx, session.CreateSpec{
		Name: "api", Cols: 80, Rows: 24,
		First: &session.PaneSpec{Command: []string{"agent"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pv := newPaneView(mux, "test")
	t.Cleanup(pv.watch.close)
	pv.open(si.ID)
	pv.setSize(80, 24)
	pv.sync(ctx)
	pv.render()
	if pv.backend() == nil {
		t.Fatal("missing initial pane backend")
	}

	// Another client switches while this view is showing help. Between
	// sync and repaint the old slots must not direct input to a hidden pane.
	if _, err := mux.CreateWorkspace(ctx, si.ID, "logs"); err != nil {
		t.Fatal(err)
	}
	other, err := mux.NewPane(ctx, si.ID, session.PaneSpec{Command: []string{"agent"}})
	if err != nil {
		t.Fatal(err)
	}
	pv.sync(ctx)
	if got := pv.focused(); got != other.ID {
		t.Fatalf("focus before repaint = %q, want %q", got, other.ID)
	}
	pv.render()
	if pv.backend() == nil {
		t.Fatal("new pane missing after repaint")
	}
	if !pv.cur.visible {
		t.Fatal("expected the cursor of the newly focused pane")
	}
	pv.key(keyPress(input.DefaultPrefix))
	pv.key(keyPress("["))
	if pv.copy == nil {
		t.Fatal("expected scrollback on the pane being moved")
	}
	if _, err := mux.MovePaneToWorkspace(ctx, si.ID, other.ID, "main"); err != nil {
		t.Fatal(err)
	}
	pv.sync(ctx)
	if pv.focused() != "" || pv.backend() != nil {
		t.Fatal("empty workspace still targets a moved pane")
	}
	if pv.copy != nil || pv.dispFor != "" || pv.mode() != input.ModePassthrough {
		t.Fatal("empty workspace retained the moved pane's scrollback or key binding")
	}
	pv.render()
	if pv.cur.visible {
		t.Fatal("empty workspace still shows the moved pane's cursor")
	}
}

func TestWorkspaceWakeUpdatesFocusBeforeTheNextTick(t *testing.T) {
	for _, populated := range []bool{false, true} {
		t.Run(fmt.Sprintf("populated=%t", populated), func(t *testing.T) {
			ctx := context.Background()
			mux, _, _ := newUISynthMux(t)
			si, err := mux.Create(ctx, session.CreateSpec{
				Name: "api", Cols: 80, Rows: 24,
				First: &session.PaneSpec{Command: []string{"agent"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mux.CreateWorkspace(ctx, si.ID, "logs"); err != nil {
				t.Fatal(err)
			}
			var want session.PaneID
			if populated {
				other, err := mux.NewPane(ctx, si.ID, session.PaneSpec{Command: []string{"agent"}})
				if err != nil {
					t.Fatal(err)
				}
				want = other.ID
			}
			if _, err := mux.SwitchWorkspace(ctx, si.ID, "main"); err != nil {
				t.Fatal(err)
			}
			pv := newPaneView(mux, "test")
			t.Cleanup(pv.watch.close)
			pv.open(si.ID)
			pv.setSize(80, 24)
			pv.sync(ctx)
			pv.render()
			pv.bindTarget()
			if pv.dispFor == "" {
				t.Fatal("no initial input target")
			}

			// A second client switches workspaces. Deliver only the wake, with
			// no periodic tick or repaint before binding the next keystroke.
			if _, err := mux.SwitchWorkspace(ctx, si.ID, "logs"); err != nil {
				t.Fatal(err)
			}
			awaitWake(t, pv)
			m := &model{mode: modePanes, panes: pv, width: 80, height: 24}
			m.Update(paneWakeMsg{})
			pv.bindTarget()
			if pv.info.Workspace != "logs" || pv.dispFor != want {
				t.Fatalf("workspace %q, key target %q, want logs/%q", pv.info.Workspace, pv.dispFor, want)
			}
		})
	}
}

func TestWorkspaceCloseUsesCurrentPaneCounts(t *testing.T) {
	for _, add := range []bool{true, false} {
		t.Run(fmt.Sprintf("added=%t", add), func(t *testing.T) {
			ctx := context.Background()
			mux, _, _ := newUISynthMux(t)
			spec := session.PaneSpec{Command: []string{"agent"}}
			si, err := mux.Create(ctx, session.CreateSpec{Name: "api", Cols: 80, Rows: 24, First: &spec})
			if err != nil {
				t.Fatal(err)
			}
			first := si.Panes[0].ID
			if _, err := mux.CreateWorkspace(ctx, si.ID, "logs"); err != nil {
				t.Fatal(err)
			}
			active, err := mux.NewPane(ctx, si.ID, spec)
			if err != nil {
				t.Fatal(err)
			}
			if add {
				if err := mux.ClosePane(ctx, si.ID, first); err != nil {
					t.Fatal(err)
				}
			}
			pv := newPaneView(mux, "test")
			t.Cleanup(pv.watch.close)
			pv.open(si.ID)
			pv.sync(ctx)
			closePane := pv.closeCmd(si.ID, active.ID)

			// A second client changes main before the close command runs.
			if add {
				if _, err := mux.SwitchWorkspace(ctx, si.ID, "main"); err != nil {
					t.Fatal(err)
				}
				if _, err := mux.NewPane(ctx, si.ID, spec); err != nil {
					t.Fatal(err)
				}
				if _, err := mux.SwitchWorkspace(ctx, si.ID, "logs"); err != nil {
					t.Fatal(err)
				}
			} else if err := mux.ClosePane(ctx, si.ID, first); err != nil {
				t.Fatal(err)
			}

			msg := closePane().(paneMsg)
			if msg.Err != nil {
				t.Fatal(msg.Err)
			}
			info, err := mux.Get(ctx, si.ID)
			if add {
				if msg.Ended != "" || err != nil || totalPanes(info) != 1 {
					t.Fatalf("lost the other client's pane: %+v, %v", msg, err)
				}
			} else if msg.Ended != si.ID || !errors.Is(err, session.ErrNoSession) {
				t.Fatalf("empty session left behind: %+v, %v", msg, err)
			}
		})
	}
}

func TestWorkspaceMoveWhileGridHelpIsOpen(t *testing.T) {
	ctx := context.Background()
	mux, _, _ := newUISynthMux(t)
	si, err := mux.Create(ctx, session.CreateSpec{
		Name: "api", Cols: 80, Rows: 24,
		First: &session.PaneSpec{Command: []string{"agent"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mux.CreateWorkspace(ctx, si.ID, "logs"); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.SwitchWorkspace(ctx, si.ID, "main"); err != nil {
		t.Fatal(err)
	}
	pv := newPaneView(mux, "test")
	t.Cleanup(pv.watch.close)
	pv.openGrid(si.ID)
	pv.setSize(80, 24)
	pv.sync(ctx)
	pv.render()
	pv.bindTarget()
	if _, id := pv.target(); id != si.Panes[0].ID || pv.dispFor == "" {
		t.Fatal("grid did not bind the initial pane")
	}

	// Help prevents a paint of the grid while another client moves the pane.
	pv.help = true
	if _, err := mux.MovePaneToWorkspace(ctx, si.ID, si.Panes[0].ID, "logs"); err != nil {
		t.Fatal(err)
	}
	pv.sync(ctx)
	if _, id := pv.target(); id != "" || pv.dispFor != "" {
		t.Fatalf("grid retained hidden pane %q, binding %q", id, pv.dispFor)
	}
}

func TestWorkspaceSwitchClearsScrollbackAndResolvesZoomBeforePaint(t *testing.T) {
	ctx := context.Background()
	mux, _, _ := newUISynthMux(t)
	spec := session.PaneSpec{Command: []string{"agent"}}
	si, err := mux.Create(ctx, session.CreateSpec{Name: "api", Cols: 80, Rows: 24, First: &spec})
	if err != nil {
		t.Fatal(err)
	}
	visible := si.Panes[0].ID
	if err := mux.Zoom(ctx, si.ID, visible, true); err != nil {
		t.Fatal(err)
	}
	// Splitting behind a zoom moves tree focus without changing the visible pane.
	spec.Target = visible
	if _, err := mux.NewPane(ctx, si.ID, spec); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.CreateWorkspace(ctx, si.ID, "logs"); err != nil {
		t.Fatal(err)
	}
	spec.Target = ""
	if _, err := mux.NewPane(ctx, si.ID, spec); err != nil {
		t.Fatal(err)
	}
	pv := newPaneView(mux, "test")
	t.Cleanup(pv.watch.close)
	pv.open(si.ID)
	pv.setSize(80, 24)
	pv.sync(ctx)
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	pv.key(keyPress("["))
	if pv.copy == nil || pv.mode() != input.ModeCopy {
		t.Fatal("did not enter scrollback")
	}
	// A rename leaves the reader on the same pane.
	if _, err := mux.RenameWorkspace(ctx, si.ID, "logs", "build"); err != nil {
		t.Fatal(err)
	}
	pv.sync(ctx)
	if pv.copy == nil || pv.mode() != input.ModeCopy {
		t.Fatal("renaming the workspace closed scrollback")
	}
	// A second client switches back while this client is reading history.
	if _, err := mux.SwitchWorkspace(ctx, si.ID, "main"); err != nil {
		t.Fatal(err)
	}
	pv.sync(ctx)
	if pv.copy != nil || pv.mode() != input.ModePassthrough {
		t.Error("scrollback survived a workspace switch")
	}
	if got := pv.focused(); got != visible {
		t.Errorf("before paint, got pane %q, want zoomed pane %q", got, visible)
	}
	if tile, ok := gridPane(pv.info); !ok || tile.ID != visible {
		t.Errorf("grid targets %q, want the same zoomed pane %q", tile.ID, visible)
	}
}

func TestWorkspaceDelayedResizeAfterSwitch(t *testing.T) {
	ctx := context.Background()
	mux, _, _ := newUISynthMux(t)
	spec := session.PaneSpec{Command: []string{"agent"}}
	si, err := mux.Create(ctx, session.CreateSpec{Name: "api", Cols: 80, Rows: 24, First: &spec})
	if err != nil {
		t.Fatal(err)
	}
	spec.Target, spec.Split = si.Panes[0].ID, layout.Columns
	if _, err := mux.NewPane(ctx, si.ID, spec); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.CreateWorkspace(ctx, si.ID, "logs"); err != nil {
		t.Fatal(err)
	}
	pv := newPaneView(mux, "test")
	t.Cleanup(pv.watch.close)
	pv.open(si.ID)
	pv.setSize(120, 36)
	pv.sync(ctx)
	m := &model{mode: modePanes, panes: pv, width: 120, height: 36}
	// The window resize was measured before the remote switch. Deliver it
	// after the resize that accounts for the extra divider on main.
	stale := m.resizeCmd(m.width, m.height)
	if _, err := mux.SwitchWorkspace(ctx, si.ID, "main"); err != nil {
		t.Fatal(err)
	}
	pv.sync(ctx)
	driveCmd(t, m, m.resizeIfReshaped())
	driveCmd(t, m, stale)
	if len(pv.slots) != 2 {
		t.Fatal("expected two visible panes")
	}
	for _, slot := range pv.slots {
		b, ok := mux.Backend(si.ID, slot.id)
		if !ok {
			t.Fatalf("missing backend for %s", slot.id)
		}
		if cols, _ := b.Size(); cols > slot.content.Width {
			t.Errorf("pane %s has %d columns but only %d are visible", slot.id, cols, slot.content.Width)
		}
	}
}

func TestWorkspacePickerTracksSelectionWhenEarlierRowCloses(t *testing.T) {
	ctx := context.Background()
	mux, _, _ := newUISynthMux(t)
	si, err := mux.Create(ctx, session.CreateSpec{Name: "api", Cols: 80, Rows: 24,
		First: &session.PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"scratch", "review", "logs"} {
		if _, err := mux.CreateWorkspace(ctx, si.ID, name); err != nil {
			t.Fatal(err)
		}
	}
	pv := newPaneView(mux, "test")
	t.Cleanup(pv.watch.close)
	pv.open(si.ID)
	pv.sync(ctx)
	pv.openWorkspacePicker()
	pv.wsKey(keyPress("k")) // logs -> review
	if _, err := mux.CloseWorkspace(ctx, si.ID, "scratch"); err != nil {
		t.Fatal(err)
	}
	pv.sync(ctx)
	_, switchTo := pv.wsKey(keyPress("enter"))
	driveCmd(t, &model{mode: modePanes, panes: pv}, switchTo)
	if got := pv.info.Workspace; got != "review" {
		t.Fatalf("enter selected %q, want review", got)
	}
}

func TestWorkspaceGridRebindsWhenReturningBeforePaint(t *testing.T) {
	ctx := context.Background()
	mux, _, _ := newUISynthMux(t)
	create := func(name string) session.Info {
		in, err := mux.Create(ctx, session.CreateSpec{
			Name: name, Cols: 80, Rows: 24,
			First: &session.PaneSpec{Command: []string{"agent"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	api, web := create("api"), create("web")
	if _, err := mux.CreateWorkspace(ctx, api.ID, "logs"); err != nil {
		t.Fatal(err)
	}
	if _, err := mux.SwitchWorkspace(ctx, api.ID, "main"); err != nil {
		t.Fatal(err)
	}
	pv := newPaneView(mux, "test")
	t.Cleanup(pv.watch.close)
	pv.openGrid(api.ID)
	pv.setSize(120, 36)
	pv.sync(ctx)
	pv.render()
	pv.bindTarget()

	// A second client empties the tile that no longer has focus. Help
	// can hide the grid until after the next switch and keystroke.
	pv.help = true
	pv.gridFocus(web.ID)
	if _, err := mux.MovePaneToWorkspace(ctx, api.ID, api.Panes[0].ID, "logs"); err != nil {
		t.Fatal(err)
	}
	pv.sync(ctx)
	pv.gridFocus(api.ID)
	if sid, id := pv.target(); sid != api.ID || id != "" || pv.dispFor != "" {
		t.Fatalf("returning to empty tile targeted %q/%q, binding %q", sid, id, pv.dispFor)
	}
}
