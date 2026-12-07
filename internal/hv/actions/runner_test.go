package actions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/fleet"
)

// recorder is the test double for the exec boundary. It records what Build was
// asked to make and answers with canned output, so no process is ever spawned.
type recorder struct {
	out  string
	err  error
	cmds []*exec.Cmd
	ctxs []context.Context
	runs int
}

func (rec *recorder) wire(r *CLIRunner) *CLIRunner {
	r.Build = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		rec.ctxs = append(rec.ctxs, ctx)
		cmd := exec.Command(name, args...) // never run: Exec intercepts
		rec.cmds = append(rec.cmds, cmd)
		return cmd
	}
	r.Exec = func(cmd *exec.Cmd) (string, error) {
		rec.runs++
		return rec.out, rec.err
	}
	return r
}

func (rec *recorder) argv() []string {
	if len(rec.cmds) == 0 {
		return nil
	}
	return rec.cmds[len(rec.cmds)-1].Args
}

func bg(id string) fleet.Session {
	return fleet.Session{ID: id, Name: "bg-" + id, Kind: fleet.KindBackground, Attachable: true}
}

func interactive() fleet.Session {
	return fleet.Session{ID: "pid:4242", Name: "other-term", Kind: fleet.KindInteractive, PID: 4242}
}

func newRunner(rec *recorder) *CLIRunner {
	return rec.wire(&CLIRunner{
		ClaudeBin:    "claude",
		TmuxBin:      "tmux",
		InTmuxClient: func() bool { return false },
		Stdin:        strings.NewReader(""),
		Stdout:       &bytes.Buffer{},
		Stderr:       &bytes.Buffer{},
	})
}

// --- kind validation: every method must refuse before shelling out -----------

func TestRunnerRejectsWrongKind(t *testing.T) {
	cases := []struct {
		name string
		sess fleet.Session
		want error
		call func(*CLIRunner, fleet.Session) error
	}{
		{
			name: "attach interactive",
			sess: interactive(),
			want: ErrNotAttachable,
			call: func(r *CLIRunner, s fleet.Session) error { return r.Attach(context.Background(), s) },
		},
		{
			name: "attach background marked unattachable",
			sess: func() fleet.Session { s := bg("a1"); s.Attachable = false; return s }(),
			want: ErrNotAttachable,
			call: func(r *CLIRunner, s fleet.Session) error { return r.Attach(context.Background(), s) },
		},
		{
			name: "stop interactive",
			sess: interactive(),
			want: ErrNotAttachable,
			call: func(r *CLIRunner, s fleet.Session) error { return r.Stop(context.Background(), s) },
		},
		{
			name: "respawn interactive",
			sess: interactive(),
			want: ErrNotAttachable,
			call: func(r *CLIRunner, s fleet.Session) error { return r.Respawn(context.Background(), s) },
		},
		{
			name: "logs interactive",
			sess: interactive(),
			want: ErrNotAttachable,
			call: func(r *CLIRunner, s fleet.Session) error {
				_, err := r.Logs(context.Background(), s, 10)
				return err
			},
		},
		{
			name: "background with empty id",
			sess: fleet.Session{Kind: fleet.KindBackground, Attachable: true},
			want: ErrNotAttachable,
			call: func(r *CLIRunner, s fleet.Session) error { return r.Stop(context.Background(), s) },
		},
		{
			name: "jump without tmux target",
			sess: interactive(),
			want: ErrNoTmuxTarget,
			call: func(r *CLIRunner, s fleet.Session) error { return r.Jump(context.Background(), s) },
		},
		{
			name: "jump background without tmux target",
			sess: bg("a1"),
			want: ErrNoTmuxTarget,
			call: func(r *CLIRunner, s fleet.Session) error { return r.Jump(context.Background(), s) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{}
			r := newRunner(rec)
			err := tc.call(r, tc.sess)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want errors.Is %v", err, tc.want)
			}
			if rec.runs != 0 {
				t.Fatalf("shelled out %d times; validation must come first", rec.runs)
			}
		})
	}
}

// --- argv construction -------------------------------------------------------

func TestRunnerBuildsArgv(t *testing.T) {
	cases := []struct {
		name     string
		out      string
		inTmux   bool
		call     func(*CLIRunner) error
		wantArgv []string
	}{
		{
			name:     "attach",
			call:     func(r *CLIRunner) error { return r.Attach(context.Background(), bg("ab12")) },
			wantArgv: []string{"claude", "attach", "ab12"},
		},
		{
			name:     "stop",
			call:     func(r *CLIRunner) error { return r.Stop(context.Background(), bg("ab12")) },
			wantArgv: []string{"claude", "stop", "ab12"},
		},
		{
			name:     "respawn",
			call:     func(r *CLIRunner) error { return r.Respawn(context.Background(), bg("ab12")) },
			wantArgv: []string{"claude", "respawn", "ab12"},
		},
		{
			name: "logs",
			out:  "hello\n",
			call: func(r *CLIRunner) error {
				_, err := r.Logs(context.Background(), bg("ab12"), 5)
				return err
			},
			wantArgv: []string{"claude", "logs", "ab12"},
		},
		{
			name: "new with prompt",
			out:  "ab12\n",
			call: func(r *CLIRunner) error {
				_, err := r.New(context.Background(), "/tmp", "fix the build")
				return err
			},
			wantArgv: []string{"claude", "--bg", "fix the build"},
		},
		{
			name: "new with empty prompt omits the arg",
			out:  "ab12\n",
			call: func(r *CLIRunner) error {
				_, err := r.New(context.Background(), "/tmp", "")
				return err
			},
			wantArgv: []string{"claude", "--bg"},
		},
		{
			name: "jump outside a tmux client selects the window",
			call: func(r *CLIRunner) error {
				s := interactive()
				s.TmuxTarget = "work:2.1"
				return r.Jump(context.Background(), s)
			},
			wantArgv: []string{"tmux", "select-window", "-t", "work:2.1"},
		},
		{
			name:   "jump inside a tmux client switches the client",
			inTmux: true,
			call: func(r *CLIRunner) error {
				s := interactive()
				s.TmuxTarget = "work:2.1"
				return r.Jump(context.Background(), s)
			},
			wantArgv: []string{"tmux", "switch-client", "-t", "work:2.1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{out: tc.out}
			r := newRunner(rec)
			r.InTmuxClient = func() bool { return tc.inTmux }

			if err := tc.call(r); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := rec.argv()
			if len(got) != len(tc.wantArgv) {
				t.Fatalf("argv = %q, want %q", got, tc.wantArgv)
			}
			for i := range got {
				if got[i] != tc.wantArgv[i] {
					t.Fatalf("argv = %q, want %q", got, tc.wantArgv)
				}
			}
		})
	}
}

func TestNewSetsWorkingDirectoryAndReturnsID(t *testing.T) {
	rec := &recorder{out: "starting...\n\x1b[32mab12\x1b[0m\n"}
	r := newRunner(rec)

	id, err := r.New(context.Background(), "/home/me/proj", "go")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if id != "ab12" {
		t.Fatalf("id = %q, want %q", id, "ab12")
	}
	if got := rec.cmds[0].Dir; got != "/home/me/proj" {
		t.Fatalf("cmd.Dir = %q, want %q", got, "/home/me/proj")
	}
}

func TestNewWithoutIDIsAnError(t *testing.T) {
	rec := &recorder{out: "   \n\n"}
	r := newRunner(rec)
	if _, err := r.New(context.Background(), "", ""); err == nil {
		t.Fatal("want an error when the CLI prints no id")
	}
}

func TestAttachHandsThroughTheRealStreams(t *testing.T) {
	rec := &recorder{}
	in := strings.NewReader("typed")
	var out, errb bytes.Buffer
	r := rec.wire(&CLIRunner{Stdin: in, Stdout: &out, Stderr: &errb})

	if err := r.Attach(context.Background(), bg("ab12")); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	cmd := rec.cmds[0]
	if cmd.Stdin != in {
		t.Error("Stdin was not handed to the child")
	}
	if cmd.Stdout != &out {
		t.Error("Stdout was not handed to the child")
	}
	if cmd.Stderr != &errb {
		t.Error("Stderr was not handed to the child")
	}
}

// --- context -----------------------------------------------------------------

func TestRunnerHonoursContextCancellation(t *testing.T) {
	cases := []struct {
		name string
		call func(*CLIRunner, context.Context) error
	}{
		{"attach", func(r *CLIRunner, ctx context.Context) error { return r.Attach(ctx, bg("ab12")) }},
		{"stop", func(r *CLIRunner, ctx context.Context) error { return r.Stop(ctx, bg("ab12")) }},
		{"respawn", func(r *CLIRunner, ctx context.Context) error { return r.Respawn(ctx, bg("ab12")) }},
		{"logs", func(r *CLIRunner, ctx context.Context) error {
			_, err := r.Logs(ctx, bg("ab12"), 5)
			return err
		}},
		{"new", func(r *CLIRunner, ctx context.Context) error {
			_, err := r.New(ctx, "", "go")
			return err
		}},
		{"jump", func(r *CLIRunner, ctx context.Context) error {
			s := interactive()
			s.TmuxTarget = "work:1.0"
			return r.Jump(ctx, s)
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{out: "ab12\n"}
			r := newRunner(rec)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			if err := tc.call(r, ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if rec.runs != 0 {
				t.Fatalf("shelled out %d times on a cancelled context", rec.runs)
			}
		})
	}
}

func TestRunnerPassesContextToTheBuilder(t *testing.T) {
	rec := &recorder{out: "line\n"}
	r := newRunner(rec)
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "marker")

	if _, err := r.Logs(ctx, bg("ab12"), 1); err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if len(rec.ctxs) != 1 || rec.ctxs[0].Value(key{}) != "marker" {
		t.Fatal("the caller's context was not handed to the command builder")
	}
}

// --- CLI failure classification ---------------------------------------------

func TestClassifiesCLIFailures(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want error
	}{
		{
			name: "dead daemon socket",
			out:  "Error: connect ENOENT /tmp/cc-daemon-1000/9f2/control.sock\n",
			want: ErrDaemonGone,
		},
		{
			name: "control socket named without ENOENT",
			out:  "failed to reach control.sock\n",
			want: ErrDaemonGone,
		},
		{
			name: "no job matching",
			out:  "No job matching 'bg-ab12'. Run 'claude agents' to list running sessions.\n",
			want: ErrNotAttachable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{out: tc.out, err: errors.New("exit status 1")}
			r := newRunner(rec)

			_, err := r.Logs(context.Background(), bg("ab12"), 10)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want errors.Is %v", err, tc.want)
			}
			if !strings.Contains(err.Error(), "logs") {
				t.Fatalf("error %q should name the action", err)
			}
		})
	}
}

func TestUnclassifiedFailureKeepsTheCLIMessage(t *testing.T) {
	rec := &recorder{out: "\x1b[31msomething else went wrong\x1b[0m\n", err: errors.New("exit status 2")}
	r := newRunner(rec)

	err := r.Stop(context.Background(), bg("ab12"))
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(err.Error(), "something else went wrong") {
		t.Fatalf("error %q should carry the CLI message", err)
	}
	if strings.Contains(err.Error(), "\x1b[") {
		t.Fatalf("error %q should be ANSI stripped", err)
	}
	if !errors.Is(err, rec.err) {
		t.Fatalf("error %v should wrap the underlying exec error", err)
	}
}

// --- log post-processing ------------------------------------------------------

func TestStripANSI(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain text untouched", "hello world", "hello world"},
		{"colour codes", "\x1b[31mred\x1b[0m", "red"},
		{"bold and reset", "\x1b[1mbold\x1b[22m text", "bold text"},
		{"cursor movement", "a\x1b[2Kb", "ab"},
		{"osc hyperlink", "\x1b]8;;http://x\x07link\x1b]8;;\x07", "link"},
		{"newlines kept", "a\n\x1b[32mb\x1b[0m\n", "a\nb\n"},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripANSI(tc.in); got != tc.want {
				t.Fatalf("StripANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestTailLines(t *testing.T) {
	cases := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"fewer lines than asked", "a\nb\n", 10, "a\nb\n"},
		{"exactly n", "a\nb\nc\n", 3, "a\nb\nc\n"},
		{"trims to the last n", "a\nb\nc\nd\ne\n", 2, "d\ne\n"},
		{"no trailing newline", "a\nb\nc", 2, "b\nc"},
		{"single line", "only", 1, "only"},
		{"n of one", "a\nb\nc\n", 1, "c\n"},
		{"zero means everything", "a\nb\nc\n", 0, "a\nb\nc\n"},
		{"negative means everything", "a\nb\nc\n", -5, "a\nb\nc\n"},
		{"empty input", "", 5, ""},
		{"blank interior lines are kept", "a\n\nb\n", 2, "\nb\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TailLines(tc.in, tc.n); got != tc.want {
				t.Fatalf("TailLines(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}

func TestLogsStripsAndTails(t *testing.T) {
	rec := &recorder{out: "\x1b[2J\x1b[32mone\x1b[0m\ntwo\n\x1b[1mthree\x1b[0m\nfour\n"}
	r := newRunner(rec)

	got, err := r.Logs(context.Background(), bg("ab12"), 2)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if got != "three\nfour\n" {
		t.Fatalf("Logs = %q, want %q", got, "three\nfour\n")
	}
}

func TestDefaultBinariesAndLabels(t *testing.T) {
	rec := &recorder{out: "ab12\n"}
	r := rec.wire(&CLIRunner{InTmuxClient: func() bool { return false }})

	if _, err := r.New(context.Background(), "", ""); err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := rec.argv()[0]; got != "claude" {
		t.Fatalf("default claude binary = %q", got)
	}

	s := interactive()
	s.TmuxTarget = "a:0.0"
	if err := r.Jump(context.Background(), s); err != nil {
		t.Fatalf("Jump: %v", err)
	}
	if got := rec.argv()[0]; got != "tmux" {
		t.Fatalf("default tmux binary = %q", got)
	}

	// An unnamed session still produces a readable message.
	err := r.Stop(context.Background(), fleet.Session{Kind: fleet.KindInteractive})
	if err == nil || !strings.Contains(err.Error(), "<unnamed>") {
		t.Fatalf("err = %v, want a label fallback", err)
	}
}

// --- cancellation that lands mid-run ------------------------------------------

// A context cancelled BEFORE the call is caught by the ctx.Err() guard. This is the
// other half: cancellation while the child is already running. exec.CommandContext
// kills it and the OS reports "signal: killed", which must still reach the caller as
// a cancellation, or the UI shows a CLI error for work it abandoned itself.
func TestCancellationDuringTheRunSurfacesAsCancellation(t *testing.T) {
	cases := []struct {
		name string
		call func(*CLIRunner, context.Context) error
	}{
		{"logs", func(r *CLIRunner, ctx context.Context) error {
			_, err := r.Logs(ctx, bg("ab12"), 5)
			return err
		}},
		{"stop", func(r *CLIRunner, ctx context.Context) error { return r.Stop(ctx, bg("ab12")) }},
		{"respawn", func(r *CLIRunner, ctx context.Context) error { return r.Respawn(ctx, bg("ab12")) }},
		{"new", func(r *CLIRunner, ctx context.Context) error {
			_, err := r.New(ctx, "", "go")
			return err
		}},
		{"jump", func(r *CLIRunner, ctx context.Context) error {
			s := interactive()
			s.TmuxTarget = "work:1.0"
			return r.Jump(ctx, s)
		}},
		{"attach", func(r *CLIRunner, ctx context.Context) error { return r.Attach(ctx, bg("ab12")) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			rec := &recorder{}
			r := newRunner(rec)
			// Stand in for the child being killed by the context.
			r.Exec = func(*exec.Cmd) (string, error) {
				cancel()
				return "signal: killed\n", errors.New("signal: killed")
			}

			err := tc.call(r, ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want errors.Is context.Canceled", err)
			}
		})
	}
}

func TestDeadlineDuringTheRunSurfacesAsDeadlineExceeded(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	rec := &recorder{}
	r := newRunner(rec)
	r.Exec = func(*exec.Cmd) (string, error) { return "", errors.New("signal: killed") }

	// The pre-flight guard catches this one, but it must still be the deadline error.
	if _, err := r.Logs(ctx, bg("ab12"), 5); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

// Cancellation must win over a classifiable CLI message: if we killed the child, the
// daemon is not what went wrong.
func TestCancellationOutranksCLIClassification(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rec := &recorder{}
	r := newRunner(rec)
	r.Exec = func(*exec.Cmd) (string, error) {
		cancel()
		return "connect ENOENT /tmp/cc-daemon-1000/9f2/control.sock\n", errors.New("exit status 1")
	}

	_, err := r.Logs(ctx, bg("ab12"), 5)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrDaemonGone) {
		t.Fatalf("err = %v should not blame the daemon for our own cancellation", err)
	}
}

// --- Attach is a handoff, not a job runner ------------------------------------

func TestAttachDoesNotReportTheChildsExitStatus(t *testing.T) {
	rec := &recorder{}
	r := newRunner(rec)
	// What cmd.Run() returns when the attached agent exits non-zero, e.g. 130 after
	// Ctrl-C. The handoff itself worked, so this is not an hv error.
	r.Exec = func(*exec.Cmd) (string, error) {
		return "", &exec.ExitError{ProcessState: &os.ProcessState{}}
	}

	if err := r.Attach(context.Background(), bg("ab12")); err != nil {
		t.Fatalf("Attach = %v, want nil: a non-zero child exit is the session's, not ours", err)
	}
}

func TestAttachReportsAFailedHandoff(t *testing.T) {
	rec := &recorder{}
	r := newRunner(rec)
	r.Exec = func(*exec.Cmd) (string, error) { return "", exec.ErrNotFound }

	err := r.Attach(context.Background(), bg("ab12"))
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("err = %v, want errors.Is exec.ErrNotFound", err)
	}
	if !strings.Contains(err.Error(), "attach") {
		t.Fatalf("error %q should name the action", err)
	}
}

// --- short-id parsing ---------------------------------------------------------

func TestParseSessionID(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"bare id", "ab12\n", "ab12"},
		{"id after a banner line", "Starting...\nab12\n", "ab12"},
		{"labelled id", "Started background session ab12\n", "ab12"},
		{"labelled with a full stop", "Started session ab12.\n", "ab12"},
		{"quoted id", "Started session 'ab12'\n", "ab12"},
		{"parenthesised id", "session (ab12)\n", "ab12"},
		{"hyphens and underscores kept", "id: bg_ab-12\n", "bg_ab-12"},
		{"trailing blank lines ignored", "ab12\n\n   \n", "ab12"},
		{"no id at all", "   \n\n", ""},
		{"nothing parseable on the line", "...\n", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseSessionID(tc.in); got != tc.want {
				t.Fatalf("parseSessionID(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestNewParsesALabelledID(t *testing.T) {
	rec := &recorder{out: "\x1b[2mStarted background session\x1b[0m \x1b[1mab12\x1b[0m\n"}
	r := newRunner(rec)

	id, err := r.New(context.Background(), "", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if id != "ab12" {
		t.Fatalf("id = %q, want %q: a sentence handed back as an id breaks every later action", id, "ab12")
	}
}

func TestNewWithoutIDQuotesWhatItSaw(t *testing.T) {
	rec := &recorder{out: "...\n"}
	r := newRunner(rec)
	_, err := r.New(context.Background(), "", "")
	if err == nil {
		t.Fatal("want an error when nothing on the line is an id")
	}
	if !strings.Contains(err.Error(), "...") {
		t.Fatalf("error %q should quote the output it could not parse", err)
	}
}
