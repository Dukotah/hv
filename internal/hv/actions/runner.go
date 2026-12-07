package actions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/hv/fleet"
)

// Sentinel errors. Every Runner method validates the session BEFORE shelling out,
// so the user gets one of these instead of Claude Code's raw "No job matching
// '<name>'" (or a bare ENOENT from a dead daemon socket). Callers may errors.Is
// them; implementations wrap with %w.
var (
	// ErrNotAttachable means the action is background-only and this session is not
	// a background session (or is a background session the Source marked
	// unattachable). `claude attach|logs|stop|respawn` all reject interactive
	// sessions, so we reject them first with an explanation.
	ErrNotAttachable = errors.New("session is not a background Claude Code session")

	// ErrNoTmuxTarget means Jump was asked to focus a session that was not found
	// inside a tmux pane, so there is nothing to focus.
	ErrNoTmuxTarget = errors.New("session has no tmux target to jump to")

	// ErrDaemonGone means the Claude Code background daemon that hosted this
	// session is no longer running: its control socket under
	// /tmp/cc-daemon-<uid>/<hash>/control.sock is gone, and the CLI fails with
	// "connect ENOENT ...". The session row is stale, not the tool broken.
	ErrDaemonGone = errors.New("claude background daemon is gone (control socket not listening)")
)

// CommandBuilder builds the process to run. It is the single exec boundary of
// this package: tests swap it so no real process is ever spawned.
type CommandBuilder func(ctx context.Context, name string, args ...string) *exec.Cmd

// CLIRunner implements Runner over the Claude Code CLI and tmux.
//
// The zero value is usable: it shells out to "claude" and "tmux" with
// exec.CommandContext and hands os.Stdin/Stdout/Stderr to Attach. Use NewCLIRunner
// for the same thing, explicitly.
type CLIRunner struct {
	// ClaudeBin is the Claude Code executable; "" means "claude".
	ClaudeBin string
	// TmuxBin is the tmux executable; "" means "tmux".
	TmuxBin string

	// Build is one half of the exec boundary: it decides what process to run.
	// nil means exec.CommandContext.
	Build CommandBuilder

	// Exec is the other half: it runs the built command and returns its combined
	// output. nil means runCaptured, i.e. actually run it. Tests replace this (and
	// assert on what Build was handed) so no real process is ever spawned.
	Exec func(*exec.Cmd) (string, error)

	// InTmuxClient reports whether we are ourselves running inside a tmux client,
	// which decides switch-client vs select-window. nil means $TMUX != "".
	InTmuxClient func() bool

	// Stdin/Stdout/Stderr are handed straight to the child on Attach. nil means the
	// real os streams. Attach is a HANDOFF: hv does not capture or emulate the
	// child's output, which is precisely why Phase 1 needs no terminal emulator.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// NewCLIRunner returns a CLIRunner wired to the real CLI and the real terminal.
func NewCLIRunner() *CLIRunner { return &CLIRunner{} }

var _ Runner = (*CLIRunner)(nil)

func (r *CLIRunner) claudeBin() string {
	if r.ClaudeBin != "" {
		return r.ClaudeBin
	}
	return "claude"
}

func (r *CLIRunner) tmuxBin() string {
	if r.TmuxBin != "" {
		return r.TmuxBin
	}
	return "tmux"
}

func (r *CLIRunner) build(ctx context.Context, name string, args ...string) *exec.Cmd {
	if r.Build != nil {
		return r.Build(ctx, name, args...)
	}
	return exec.CommandContext(ctx, name, args...)
}

func (r *CLIRunner) exec(cmd *exec.Cmd) (string, error) {
	if r.Exec != nil {
		return r.Exec(cmd)
	}
	return runCaptured(cmd)
}

func (r *CLIRunner) inTmuxClient() bool {
	if r.InTmuxClient != nil {
		return r.InTmuxClient()
	}
	return os.Getenv("TMUX") != ""
}

// requireBackground is the gate in front of attach/logs/stop/respawn.
func requireBackground(s fleet.Session, action string) error {
	if s.Kind != fleet.KindBackground {
		return fmt.Errorf("%s %q: %w: it is %s, owned by another terminal", action, sessionLabel(s), ErrNotAttachable, kindLabel(s.Kind))
	}
	if s.ID == "" {
		return fmt.Errorf("%s: %w: session has no id", action, ErrNotAttachable)
	}
	return nil
}

func kindLabel(k fleet.Kind) string {
	if k == "" {
		return "of unknown kind"
	}
	return string(k)
}

func sessionLabel(s fleet.Session) string {
	if s.Name != "" {
		return s.Name
	}
	if s.ID != "" {
		return s.ID
	}
	return "<unnamed>"
}

// Attach hands this terminal to the session and blocks until it exits.
func (r *CLIRunner) Attach(ctx context.Context, s fleet.Session) error {
	if err := requireBackground(s, "attach"); err != nil {
		return err
	}
	if !s.Attachable {
		return fmt.Errorf("attach %q: %w", sessionLabel(s), ErrNotAttachable)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	cmd := r.build(ctx, r.claudeBin(), "attach", s.ID)
	cmd.Stdin = orStdin(r.Stdin)
	cmd.Stdout = orWriter(r.Stdout, os.Stdout)
	cmd.Stderr = orWriter(r.Stderr, os.Stderr)
	// Handoff: no capture, no emulation. Exec is honoured only so tests can
	// observe the argv and the wired streams without spawning anything.
	var err error
	if r.Exec != nil {
		_, err = r.Exec(cmd)
	} else {
		err = cmd.Run()
	}
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return fmt.Errorf("attach %q: %w", sessionLabel(s), cerr)
		}
		// A handoff reports whether the handoff worked, not how the agent's own
		// process ended. The child owned the terminal and printed its own
		// diagnostics there, so an ExitError is the session's exit status, not an
		// hv failure: quitting an attached session with Ctrl-C exits 130, and
		// surfacing that as "attach failed" would put an error on the normal path
		// out. Anything else (the binary missing, a refused start) did break the
		// handoff and is returned.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil
		}
		return fmt.Errorf("attach %q: %w", sessionLabel(s), err)
	}
	return nil
}

func orStdin(in io.Reader) io.Reader {
	if in != nil {
		return in
	}
	return os.Stdin
}

func orWriter(w io.Writer, def io.Writer) io.Writer {
	if w != nil {
		return w
	}
	return def
}

// New starts a background session in cwd and returns the short id the CLI prints.
// An empty prompt is valid and means "start it waiting for input".
func (r *CLIRunner) New(ctx context.Context, cwd, prompt string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	args := []string{"--bg"}
	if prompt != "" {
		args = append(args, prompt)
	}
	cmd := r.build(ctx, r.claudeBin(), args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	out, err := r.exec(cmd)
	if err != nil {
		return "", fmt.Errorf("start background session: %w", classify(ctx, err, out))
	}
	id := parseSessionID(StripANSI(out))
	if id == "" {
		return "", fmt.Errorf("start background session: %w: output was %q", errSessionIDMissing, firstNonEmptyLine(StripANSI(out)))
	}
	return id, nil
}

// Stop stops a running background session; its conversation survives for resume.
func (r *CLIRunner) Stop(ctx context.Context, s fleet.Session) error {
	return r.simple(ctx, s, "stop")
}

// Respawn restarts a background session on the current Claude Code version.
func (r *CLIRunner) Respawn(ctx context.Context, s fleet.Session) error {
	return r.simple(ctx, s, "respawn")
}

func (r *CLIRunner) simple(ctx context.Context, s fleet.Session, verb string) error {
	if err := requireBackground(s, verb); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := r.build(ctx, r.claudeBin(), verb, s.ID)
	out, err := r.exec(cmd)
	if err != nil {
		return fmt.Errorf("%s %q: %w", verb, sessionLabel(s), classify(ctx, err, out))
	}
	return nil
}

// Logs returns at most the last `lines` lines of a background session's output,
// ANSI stripped for the plain-text preview pane. lines <= 0 returns everything.
func (r *CLIRunner) Logs(ctx context.Context, s fleet.Session, lines int) (string, error) {
	if err := requireBackground(s, "logs"); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmd := r.build(ctx, r.claudeBin(), "logs", s.ID)
	out, err := r.exec(cmd)
	if err != nil {
		return "", fmt.Errorf("logs %q: %w", sessionLabel(s), classify(ctx, err, out))
	}
	return TailLines(StripANSI(out), lines), nil
}

// Jump focuses an interactive session's tmux pane.
func (r *CLIRunner) Jump(ctx context.Context, s fleet.Session) error {
	if s.TmuxTarget == "" {
		return fmt.Errorf("jump %q: %w", sessionLabel(s), ErrNoTmuxTarget)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	verb := "select-window"
	if r.inTmuxClient() {
		verb = "switch-client"
	}
	cmd := r.build(ctx, r.tmuxBin(), verb, "-t", s.TmuxTarget)
	out, err := r.exec(cmd)
	if err != nil {
		return fmt.Errorf("jump %q (tmux %s %s): %w", sessionLabel(s), verb, s.TmuxTarget, classify(ctx, err, out))
	}
	return nil
}

// runCaptured runs cmd with stdout and stderr merged into one buffer, so a CLI
// message can be classified and shown to the user.
func runCaptured(cmd *exec.Cmd) (string, error) {
	var buf bytes.Buffer
	if cmd.Stdout == nil {
		cmd.Stdout = &buf
	}
	if cmd.Stderr == nil {
		cmd.Stderr = &buf
	}
	err := cmd.Run()
	return buf.String(), err
}

// classify turns a CLI failure into an explained error: a cancelled context, a dead
// daemon socket and a "No job matching" rejection all become something callers can
// errors.Is, anything else keeps the CLI's own (trimmed) message so it is at least
// readable.
//
// The ctx check comes first and is not optional. exec.CommandContext kills the child
// when the context ends, and the kernel's "signal: killed" says nothing about why:
// without this, a Logs call the UI cancelled on its way to the next frame would
// surface as a CLI failure instead of a cancellation, and the UI would show an error
// for work it abandoned itself. Honouring the context means reporting it, too.
func classify(ctx context.Context, err error, out string) error {
	plain := StripANSI(out)
	if cerr := ctx.Err(); cerr != nil {
		if msg := firstNonEmptyLine(plain); msg != "" {
			return fmt.Errorf("%w: %s", cerr, msg)
		}
		return cerr
	}
	switch {
	case strings.Contains(plain, "connect ENOENT"), strings.Contains(plain, "control.sock"):
		return fmt.Errorf("%w: %s", ErrDaemonGone, firstNonEmptyLine(plain))
	case strings.Contains(plain, "No job matching"):
		return fmt.Errorf("%w: %s", ErrNotAttachable, firstNonEmptyLine(plain))
	}
	if msg := firstNonEmptyLine(plain); msg != "" {
		return fmt.Errorf("%w: %s", err, msg)
	}
	return err
}

// StripANSI removes escape sequences so the preview pane renders plain text.
func StripANSI(s string) string { return ansi.Strip(s) }

// TailLines returns at most the last n lines of s, keeping their order. n <= 0
// returns s unchanged. A trailing newline is not counted as an extra empty line.
func TailLines(s string, n int) string {
	if n <= 0 || s == "" {
		return s
	}
	trailing := strings.HasSuffix(s, "\n")
	body := strings.TrimSuffix(s, "\n")
	lines := strings.Split(body, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if trailing {
		out += "\n"
	}
	return out
}

func firstNonEmptyLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			return t
		}
	}
	return ""
}

// errSessionIDMissing is returned when `claude --bg` succeeded but printed nothing
// that could be a session id. It is unexported: callers only need the message.
var errSessionIDMissing = errors.New("claude printed no session id")

// idToken is a Claude Code short id: the CLI's own ids are short alphanumeric
// strings, and every Action passes them back verbatim, so a mis-parse is not a
// cosmetic bug — it silently breaks stop/logs/attach on the session just started.
var idToken = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// parseSessionID pulls the short id out of what `claude --bg` printed. The id is on
// the last non-empty line. The CLI's exact banner is not pinned here, so a bare
// "ab12" and a labelled "Started background session ab12" must both yield "ab12":
// we take the last token on that line that looks like an id, after trimming the
// punctuation a sentence would end with. Returns "" when nothing qualifies, which
// New turns into an error rather than handing a sentence back as an id.
func parseSessionID(out string) string {
	line := lastNonEmptyLine(out)
	if line == "" {
		return ""
	}
	fields := strings.Fields(line)
	for i := len(fields) - 1; i >= 0; i-- {
		tok := strings.Trim(fields[i], ".,:;!?\"'`()[]{}<>")
		if tok != "" && idToken.MatchString(tok) {
			return tok
		}
	}
	return ""
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			return t
		}
	}
	return ""
}
