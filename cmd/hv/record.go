package main

// `hv record` and `hv replay` (issue #75): record an agent's pane to an
// asciicast v2 file, in the daemon, and play one back. internal/record has
// the format and the rules; this file is flags and output.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/record"
	"github.com/charmbracelet/x/term"
)

// recordPrivacyNote is said whenever a recording starts.
const recordPrivacyNote = "hv: a recording holds everything the agent prints, secrets included; only your account can read the file"

// recordClient dials the running daemon (recording needs an agent, so it
// never starts one) and resolves ref to its session.
func recordClient(ctx context.Context, ref string) (*daemon.Client, daemon.SessionInfo, error) {
	c, err := dialDaemon(ctx)
	if err != nil {
		return nil, daemon.SessionInfo{}, noDaemon(err, "no agent "+ref)
	}
	if !c.Hello().Has(daemon.FeatureRecord) {
		_ = c.Close()
		return nil, daemon.SessionInfo{}, errors.New("the running daemon predates recording; `hv upgrade` (or `hv restart`) loads this build")
	}
	if ref == "" {
		return c, daemon.SessionInfo{}, nil
	}
	list, err := c.ListSessions(ctx)
	if err != nil {
		_ = c.Close()
		return nil, daemon.SessionInfo{}, err
	}
	s, err := agentapi.Resolve(list, ref)
	if err != nil {
		_ = c.Close()
		return nil, daemon.SessionInfo{}, err
	}
	return c, s, nil
}

func runRecordStart(args []string) int {
	fs := newFlagSet("record start")
	out := fs.String("o", "", "the file to write (must not exist); default: a new file in hv's recordings directory")
	refs, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if len(refs) != 1 {
		fmt.Fprintln(os.Stderr, "hv: record start needs exactly one agent name or id")
		return exitUsage
	}
	path := ""
	if *out != "" {
		abs, err := filepath.Abs(*out)
		if err != nil {
			return exitFor(err)
		}
		path = abs
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, s, err := recordClient(ctx, refs[0])
	if err != nil {
		return exitFor(err)
	}
	defer c.Close()
	rec, err := c.StartRecording(ctx, daemon.RecordStartRequest{SessionID: s.ID, Path: path})
	if err != nil {
		return exitFor(err)
	}
	fmt.Printf("hv: recording %s (%s) to %s\n", s.ID, s.Name, rec.Path)
	fmt.Fprintln(os.Stderr, recordPrivacyNote)
	fmt.Fprintf(os.Stderr, "hv: it goes on with no Console open; `hv record stop %s` ends it\n", s.Name)
	return exitOK
}

func runRecordStop(args []string) int {
	fs := newFlagSet("record stop")
	refs, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if len(refs) != 1 {
		fmt.Fprintln(os.Stderr, "hv: record stop needs exactly one agent name or id")
		return exitUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, s, err := recordClient(ctx, refs[0])
	if err != nil {
		return exitFor(err)
	}
	defer c.Close()
	rec, err := c.StopRecording(ctx, daemon.RecordStopRequest{SessionID: s.ID})
	if err != nil {
		var pe *daemon.Error
		if errors.As(err, &pe) && pe.Code == daemon.CodeNotFound {
			fmt.Fprintf(os.Stderr, "hv: %s is not being recorded\n", s.Name)
			return exitNotFound
		}
		return exitFor(err)
	}
	fmt.Printf("hv: recording of %s (%s) stopped: %s, %s\n", s.ID, s.Name, rec.Path, humanBytes(rec.Bytes))
	if rec.Gaps > 0 {
		fmt.Printf("hv: it has %d gap(s), marked in the file, where output came faster than it could be written\n", rec.Gaps)
	}
	fmt.Printf("hv: play it with: hv replay %s\n", quoteArg(rec.Path))
	return exitOK
}

func runRecordList(args []string) int {
	fs := newFlagSet("record ls")
	asJSON := fs.Bool("json", false, "print JSON")
	if code, done := parseNoArgs(fs, args); done {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, _, err := recordClient(ctx, "")
	if err != nil {
		return exitFor(err)
	}
	defer c.Close()
	got, err := c.ListRecordings(ctx)
	if err != nil {
		return exitFor(err)
	}
	if *asJSON {
		if got.Recordings == nil {
			got.Recordings = []daemon.RecordingInfo{}
		}
		if err := writeJSON(os.Stdout, got); err != nil {
			return exitFor(err)
		}
		return exitOK
	}
	if len(got.Recordings) == 0 {
		fmt.Println("no recordings in progress")
	} else {
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "SESSION\tPANE\tSINCE\tSIZE\tGAPS\tFILE")
		for _, r := range got.Recordings {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", r.SessionID, r.PaneID, r.StartedAt.Local().Format("15:04:05"),
				humanBytes(r.Bytes), r.Gaps, r.Path)
		}
		_ = tw.Flush()
	}
	if got.Dir != "" {
		fmt.Printf("recordings without -o go to %s\n", got.Dir)
	}
	return exitOK
}

// runReplay implements `hv replay <file>` (and `hv play`).
func runReplay(args []string) int {
	fs := newFlagSet("replay")
	speed := fs.Float64("speed", 1, "playback speed: 2 is twice as fast")
	idle := fs.Duration("idle-limit", 0, "cap every pause at this long (e.g. 2s); default: the file's idle_time_limit, else none")
	files, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if len(files) != 1 {
		fmt.Fprintln(os.Stderr, "hv: replay needs exactly one .cast file")
		return exitUsage
	}
	if *speed <= 0 || *speed > record.MaxSpeed {
		fmt.Fprintf(os.Stderr, "hv: -speed must be above 0 and at most %d\n", record.MaxSpeed)
		return exitUsage
	}
	if *idle < 0 {
		fmt.Fprintln(os.Stderr, "hv: -idle-limit cannot be negative")
		return exitUsage
	}
	f, err := os.Open(files[0])
	if err != nil {
		return exitFor(err)
	}
	defer f.Close()

	// Read the header first, to warn about a terminal too small for it.
	h, err := record.NewDecoder(f).Header()
	if err != nil {
		return exitFor(err)
	}
	if cols, rows, err := term.GetSize(os.Stdout.Fd()); err == nil && (cols < h.Width || rows < h.Height) {
		fmt.Fprintf(os.Stderr, "hv: this was recorded at %dx%d and this terminal is %dx%d; it may not look right\n",
			h.Width, h.Height, cols, rows)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return exitFor(err)
	}
	ctx, stop := signalContext()
	defer stop()
	_, err = record.Play(ctx, f, os.Stdout, record.PlayOptions{Speed: *speed, IdleLimit: *idle})
	// Leave the terminal as it was found: attributes reset, cursor shown,
	// main screen.
	fmt.Print("\x1b[0m\x1b[?25h\x1b[?1049l\r\n")
	if errors.Is(err, context.Canceled) {
		return exitOK
	}
	if err != nil {
		return exitFor(err)
	}
	return exitOK
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// quoteArg quotes a path with spaces in it, in the one way bash, zsh,
// PowerShell and cmd all read.
func quoteArg(s string) string {
	if strings.ContainsAny(s, " \t") {
		return `"` + s + `"`
	}
	return s
}

// recordSummary is `hv config`'s recording line.
func recordSummary(cfg config.Config) string {
	max, _ := cfg.RecordMaxBytes()
	dir := cfg.RecordDir
	if dir == "" {
		dir = record.DefaultDir()
	}
	if !cfg.RecordAll {
		return fmt.Sprintf("off unless asked (hv record start); files go to %s, at most %s each", dir, humanBytes(max))
	}
	return fmt.Sprintf("EVERY new pane, to %s, at most %s each", dir, humanBytes(max))
}
