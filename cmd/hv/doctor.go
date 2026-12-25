package main

// doctor.go is `hv doctor`: the one command to run when something is off.
//
// It looks at everything hv depends on — the daemon and its control channel,
// the config file, Claude Code's hooks, the agent CLIs, the cache directory,
// keep-awake, the terminal, WSL, notifications and the roster — and says for
// each one whether it is fine (✓), worth a look (!) or broken (✗), with the
// command that fixes it.
//
// It only looks. It never starts, stops, restarts or upgrades a daemon, never
// installs hooks, never writes the config: a fix is something it prints for
// the user to run. The one thing it writes is a probe file in the cache
// directory, removed at once, because "can hv write here" has no read-only
// answer. Exit 0 when nothing is broken, 1 when something is.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/awake"
	"github.com/Dukotah/hv/internal/buildinfo"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/hook"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/overseer"
	"github.com/Dukotah/hv/internal/platform"
	"github.com/Dukotah/hv/internal/roster"
	xterm "github.com/charmbracelet/x/term"
)

// doctorStatus is one check's verdict.
type doctorStatus string

const (
	doctorOK   doctorStatus = "ok"
	doctorWarn doctorStatus = "warn"
	doctorFail doctorStatus = "fail"
)

func (s doctorStatus) glyph() string {
	switch s {
	case doctorOK:
		return "✓"
	case doctorWarn:
		return "!"
	default:
		return "✗"
	}
}

// doctorCheck is one line of the report. -json prints these as they are.
type doctorCheck struct {
	ID      string       `json:"id"`
	Status  doctorStatus `json:"status"`
	Message string       `json:"message"`
	// Fix is a command (or the one thing to do) when Status is not ok.
	Fix    string   `json:"fix,omitempty"`
	Detail []string `json:"detail,omitempty"`
}

type doctorReport struct {
	Version  string        `json:"version"`
	Instance string        `json:"instance,omitempty"`
	OK       bool          `json:"ok"`
	Checks   []doctorCheck `json:"checks"`
}

// daemonProbe is what one handshake with an already-running daemon learned.
type daemonProbe struct {
	Running bool
	Hello   daemon.HelloResponse
	// Err is a failure other than "nothing is listening".
	Err error
}

// terminalInfo is what the terminal check reads, gathered by the caller so
// the check itself is pure.
type terminalInfo struct {
	TTY       bool
	Term      string
	ColorTerm string
	NoColor   bool
	// VTKnown and VT: whether this Windows console has virtual terminal
	// processing on. Unknown off Windows, or when stdout is not a console.
	VTKnown bool
	VT      bool
	// WindowsTerminal is $WT_SESSION being set.
	WindowsTerminal bool
	TermProgram     string
}

// doctorEnv is every outside fact the checks read. hostDoctorEnv fills it
// from the machine; tests fill it with fakes.
type doctorEnv struct {
	goos     string
	build    string
	instance string
	getenv   func(string) string

	endpoint     func() (daemon.Endpoint, error)
	probe        func(context.Context, daemon.Endpoint) daemonProbe
	inspect      func(daemon.Endpoint) daemon.EndpointReport
	daemonLogDir string

	configPath func() (string, error)
	readFile   func(string) ([]byte, error)
	loadConfig func() (config.Config, error)

	settingsPath func() (string, error)
	hooksStatus  func(settings string) (installed, current bool, err error)

	lookPath     func(string) (string, error)
	agentVersion func(ctx context.Context, path string) (string, error)

	cacheDir      func() (string, error)
	probeWritable func(dir string) error

	awakeState     func() (awake.Status, bool)
	awakeAvailable func() bool
	awakeDescribe  func() string

	isWSL func() bool
	stat  func(string) (os.FileInfo, error)

	notifyAvailable func() bool
	notifyFailed    func() (notify.StatusFile, bool)

	rosterInspect func(daemonRunning bool) (n int, live bool, file string, err error)

	terminal func() terminalInfo

	now func() time.Time
}

func hostDoctorEnv() doctorEnv {
	return doctorEnv{
		goos:         runtime.GOOS,
		build:        buildinfo.String(),
		instance:     strings.TrimSpace(os.Getenv(daemon.InstanceEnv)),
		getenv:       os.Getenv,
		endpoint:     daemon.LookupEndpoint,
		probe:        probeDaemon,
		inspect:      daemon.InspectEndpoint,
		daemonLogDir: cacheHVDir(),
		configPath:   config.Path,
		readFile:     os.ReadFile,
		loadConfig:   config.Load,
		settingsPath: func() (string, error) { return resolveSettingsPath("") },
		hooksStatus: func(settings string) (bool, bool, error) {
			return hook.Installer{Dir: hook.DefaultDir()}.Status(settings)
		},
		lookPath:        exec.LookPath,
		agentVersion:    agentVersion,
		cacheDir:        func() (string, error) { return cacheHVDir(), nil },
		probeWritable:   probeWritable,
		awakeState:      func() (awake.Status, bool) { return awake.ReadState(awake.StatePath()) },
		awakeAvailable:  awake.Available,
		awakeDescribe:   func() string { return awake.Describe(awake.Config{}) },
		isWSL:           platform.IsWSL,
		stat:            os.Stat,
		notifyAvailable: notify.Available,
		notifyFailed:    func() (notify.StatusFile, bool) { return notify.ReadStatus(notify.StatusPath()) },
		rosterInspect:   roster.Inspect,
		terminal:        hostTerminal,
		now:             time.Now,
	}
}

// cacheHVDir is <user cache dir>/hv, where hv keeps its logs, state and roster.
func cacheHVDir() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "hv")
}

// doctorProbeTimeout bounds the handshake with a daemon that may be wedged,
// as `hv version` does.
const doctorProbeTimeout = 2 * time.Second

// agentVersionTimeout bounds one `<agent> --version`. Some agent CLIs are
// Node or Python programs that take a while to start cold: aider on Windows
// took more than the 5 s this used to be, so the text report said "version
// unknown" while a warm `hv doctor -json` run straight after had it (#109).
// One that takes longer still is reported as not answering in time, not
// waited on.
const agentVersionTimeout = 15 * time.Second

func runDoctor(args []string) int {
	fs := newFlagSet("doctor")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if code, done := parseNoArgs(fs, args); done {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rep := diagnose(ctx, hostDoctorEnv())
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return exitError
		}
	} else {
		writeDoctor(os.Stdout, rep)
	}
	if !rep.OK {
		return exitError
	}
	return exitOK
}

// diagnose runs every check. They are independent of one another apart from
// sharing the one daemon handshake and the one config read.
func diagnose(ctx context.Context, env doctorEnv) doctorReport {
	rep := doctorReport{Version: env.build, Instance: env.instance, OK: true}

	ep, epErr := env.endpoint()
	var probe daemonProbe
	if epErr == nil {
		pctx, cancel := context.WithTimeout(ctx, doctorProbeTimeout)
		probe = env.probe(pctx, ep)
		cancel()
	}
	cfg, cfgErr := env.loadConfig()

	rep.Checks = []doctorCheck{
		checkVersion(env, probe, epErr),
		checkDaemon(env, ep, epErr, probe),
		checkConfig(env, cfg, cfgErr),
		checkHooks(env),
	}
	rep.Checks = append(rep.Checks, checkAgents(ctx, env, cfg)...)
	rep.Checks = append(rep.Checks,
		checkCache(env),
		checkKeepAwake(env),
		checkTerminal(env),
		checkWSL(env),
		checkNotifications(env, cfg),
		checkRoster(env, probe.Running),
	)
	for _, c := range rep.Checks {
		if c.Status == doctorFail {
			rep.OK = false
		}
	}
	return rep
}

// probeDaemon says hello to a daemon that is already running and hangs up.
// It never starts one, and it is handed the endpoint so that dialling does
// not create or chmod the socket directory as DefaultEndpoint would.
func probeDaemon(ctx context.Context, ep daemon.Endpoint) daemonProbe {
	c, err := daemon.Dial(ctx, daemon.ClientOptions{Endpoint: ep, Name: clientName(), Version: buildinfo.String()})
	if err != nil {
		if errors.Is(err, daemon.ErrNotRunning) {
			return daemonProbe{}
		}
		return daemonProbe{Err: err}
	}
	h := c.Hello()
	_ = c.Close()
	return daemonProbe{Running: true, Hello: h}
}

// reloadFix is the command that moves a running daemon onto this build, with
// what it costs. On Windows a daemon from before the ConPTY handoff refuses
// `hv upgrade`, so restart is named as the way that always works.
func reloadFix(goos string) string {
	if goos == "windows" {
		return "`hv upgrade` (agents keep running; a daemon older than the Windows handoff refuses it), " +
			"or `hv restart` (stops every agent and starts it again, continuing its conversation)"
	}
	return "`hv upgrade` (agents keep running), or `hv restart` (stops every agent and starts it again, continuing its conversation)"
}

func checkVersion(env doctorEnv, p daemonProbe, epErr error) doctorCheck {
	c := doctorCheck{ID: "version"}
	switch {
	case epErr != nil || p.Err != nil:
		c.Status, c.Message = doctorWarn, "hv "+env.build+"; the daemon's version is unknown (it could not be asked; see the daemon check)"
	case !p.Running:
		c.Status, c.Message = doctorOK, "hv "+env.build+"; no daemon running to compare with"
	case p.Hello.ServerVersion != "" && p.Hello.ServerVersion == env.build:
		c.Status, c.Message = doctorOK, "hv "+env.build+", and the daemon (pid "+itoa(p.Hello.PID)+") is the same build"
	case !p.Hello.Has(daemon.FeaturePaneInput):
		c.Status = doctorFail
		c.Message = "the daemon (pid " + itoa(p.Hello.PID) + ", " + versionOrUnknown(p.Hello.ServerVersion) +
			") is from an older build: typing into agents does not work with it"
		c.Fix = "`hv restart` — it stops every agent and starts it again, continuing its conversation"
	default:
		c.Status = doctorWarn
		c.Message = "the daemon (pid " + itoa(p.Hello.PID) + ") runs " + versionOrUnknown(p.Hello.ServerVersion) +
			", this hv is " + env.build
		c.Fix = reloadFix(env.goos)
	}
	return c
}

func checkDaemon(env doctorEnv, ep daemon.Endpoint, epErr error, p daemonProbe) doctorCheck {
	c := doctorCheck{ID: "daemon"}
	if epErr != nil {
		c.Status, c.Message = doctorFail, "no control endpoint: "+epErr.Error()
		if env.goos != "windows" {
			c.Fix = "set XDG_RUNTIME_DIR or TMPDIR to a short directory you own"
		}
		return c
	}
	r := env.inspect(ep)
	logPath := filepath.Join(env.daemonLogDir, daemonLogName(env.instance))
	switch {
	case len(r.Problems) > 0:
		c.Status = doctorFail
		c.Message = "the control channel " + ep.Addr + " is not private: whoever can open it can type into your agents"
		c.Detail = r.Problems
		if env.goos == "windows" {
			c.Fix = "stop the daemon that owns it (`hv kill-daemon`; `hv restore` brings agents back) — a new one creates the pipe with hv's own DACL"
		} else {
			c.Fix = "chmod 700 " + shellQuote(filepath.Dir(ep.Addr))
			if r.Exists {
				c.Fix += " && chmod 600 " + shellQuote(ep.Addr)
			}
		}
	case p.Err != nil:
		c.Status = doctorFail
		c.Message = "a daemon is on " + ep.Addr + " but did not answer: " + p.Err.Error()
		c.Fix = "read the daemon's log: " + logPath
	case p.Running:
		c.Status = doctorOK
		c.Message = "running, pid " + itoa(p.Hello.PID) + ", on " + ep.Addr
		if r.Private != "" {
			c.Message += " (" + r.Private + ")"
		}
	case r.Exists && env.goos != "windows":
		c.Status = doctorWarn
		c.Message = "not running, and a daemon that died left its socket at " + ep.Addr
		c.Fix = "nothing to do: the next daemon start (`hv`, `hv new`) removes it; `hv restore` brings back agents it was running"
	default:
		c.Status = doctorOK
		c.Message = "not running; `hv` or `hv new` starts it (endpoint " + ep.Addr + ")"
	}
	return c
}

// daemonLogName mirrors daemonLog's file name for an instance.
func daemonLogName(instance string) string {
	if instance != "" {
		return "daemon-" + filepath.Base(instance) + ".log"
	}
	return "daemon.log"
}

func checkConfig(env doctorEnv, cfg config.Config, loadErr error) doctorCheck {
	c := doctorCheck{ID: "config"}
	path, err := env.configPath()
	if err != nil {
		c.Status, c.Message = doctorFail, err.Error()
		return c
	}
	raw, rerr := env.readFile(path)
	switch {
	case loadErr != nil:
		c.Status = doctorFail
		c.Message = loadErr.Error() + " — hv is using the defaults"
		c.Fix = "fix or move aside " + path + "; `hv config` shows what is in effect"
		return c
	case errors.Is(rerr, os.ErrNotExist):
		c.Message = "no config file at " + path + "; hv is using the defaults"
	case rerr != nil:
		c.Status, c.Message = doctorFail, "cannot read "+path+": "+rerr.Error()
		return c
	default:
		c.Message = path + " parses"
		if unknown, err := config.UnknownKeys(raw); err == nil && len(unknown) > 0 {
			c.Detail = append(c.Detail, "keys hv does not read (misspelt?): "+strings.Join(unknown, ", "))
		}
	}
	if _, ok := cfg.NotifyMode(); !ok {
		c.Detail = append(c.Detail, `"notify" (or $`+config.NotifyEnv+`) is not one of off, bell, desktop, both; using the default`)
	}
	if _, err := cfg.AgentCommand(""); err != nil {
		c.Detail = append(c.Detail, "default agent: "+err.Error())
	}
	if cfg.OverseerMode != "" {
		if _, err := overseer.Parse(cfg.OverseerMode); err != nil {
			c.Detail = append(c.Detail, `"overseer_mode": `+err.Error())
		}
	}
	if _, ok := cfg.RecordMaxBytes(); !ok {
		c.Detail = append(c.Detail, `"record_max_mb" is negative; using the default`)
	}
	c.Status = doctorOK
	if len(c.Detail) > 0 {
		c.Status = doctorWarn
		c.Fix = "edit " + path + " (keys are listed in docs/HV.md, \"Projects and configuration\")"
	}
	return c
}

func checkHooks(env doctorEnv) doctorCheck {
	c := doctorCheck{ID: "hooks"}
	settings, err := env.settingsPath()
	if err != nil {
		c.Status, c.Message = doctorWarn, err.Error()
		return c
	}
	installed, current, err := env.hooksStatus(settings)
	_, claudeErr := env.lookPath("claude")
	switch {
	case err != nil:
		c.Status = doctorFail
		c.Message = "cannot read Claude Code's settings: " + err.Error()
		c.Fix = "fix the JSON in " + settings + "; Claude Code reads it too"
	case !installed && claudeErr != nil:
		c.Status, c.Message = doctorOK, "not installed (Claude Code is not on PATH either)"
	case !installed:
		c.Status = doctorWarn
		c.Message = "not installed in " + settings + ": Claude Code's state is read off the screen, which is coarser"
		c.Fix = "`hv hooks install` (`hv hooks diff` shows the change first)"
	case !current:
		c.Status = doctorWarn
		c.Message = "installed in " + settings + ", but out of date"
		c.Fix = "`hv hooks install`, then restart running Claude Code sessions to pick it up"
	default:
		c.Status, c.Message = doctorOK, "installed and current in "+settings
	}
	return c
}

// checkAgents is two checks: the agent a new pane runs, which must be on
// PATH, and every other agent CLI hv knows, which may or may not be.
func checkAgents(ctx context.Context, env doctorEnv, cfg config.Config) []doctorCheck {
	type found struct {
		name, path, version string
		err                 error
		timedOut            bool
	}
	def := cfg.PaneCommand()
	defName := cfg.DefaultAgentName()
	if defName == "" && len(def) > 0 {
		defName = agents.ExeBase(def[0])
	}

	// Look everything up first, then ask each found CLI its version at once:
	// ten sequential `--version` calls of a Node CLI are ten seconds.
	var list []*found
	defPath := ""
	var defErr error
	if len(def) > 0 {
		defPath, defErr = env.lookPath(def[0])
	} else {
		defErr = errors.New("no command")
	}
	defFound := &found{name: defName, path: defPath, err: defErr}
	if defErr == nil {
		list = append(list, defFound)
	}
	var others []*found
	var missing []string
	for _, a := range agents.All() {
		if strings.EqualFold(a.Name, defName) {
			continue
		}
		var hit string
		for _, exe := range a.Exe {
			if p, err := env.lookPath(exe); err == nil {
				hit = p
				break
			}
		}
		if hit == "" {
			missing = append(missing, a.Name)
			continue
		}
		f := &found{name: a.Name, path: hit}
		others = append(others, f)
		list = append(list, f)
	}
	var wg sync.WaitGroup
	for _, f := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vctx, cancel := context.WithTimeout(ctx, agentVersionTimeout)
			defer cancel()
			f.version, f.err = env.agentVersion(vctx, f.path)
			f.timedOut = errors.Is(f.err, context.DeadlineExceeded) || errors.Is(vctx.Err(), context.DeadlineExceeded)
		}()
	}
	wg.Wait()

	describe := func(f *found) string {
		if f.timedOut && f.version == "" {
			return f.name + " at " + f.path + " (version unknown: `--version` did not answer within " + agentVersionTimeout.String() + ")"
		}
		if f.err != nil || f.version == "" {
			return f.name + " at " + f.path + " (version unknown)"
		}
		return f.name + " " + f.version + " (" + f.path + ")"
	}

	first := doctorCheck{ID: "agent"}
	if defErr != nil {
		first.Status = doctorFail
		first.Message = "the default agent `" + strings.Join(def, " ") + "` is not on PATH: new agents will fail to start"
		first.Fix = `install it, or pick an installed one in the config ("agent": "codex"); ` + "`hv config` lists what is found"
	} else {
		first.Status, first.Message = doctorOK, "default: "+describe(defFound)
	}

	rest := doctorCheck{ID: "agents", Status: doctorOK}
	if len(others) == 0 {
		rest.Message = "no other agent CLI found on PATH"
	} else {
		names := make([]string, 0, len(others))
		for _, f := range others {
			names = append(names, f.name)
			rest.Detail = append(rest.Detail, describe(f))
		}
		rest.Message = "also on PATH: " + strings.Join(names, ", ")
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		rest.Detail = append(rest.Detail, "not found: "+strings.Join(missing, ", "))
	}
	return []doctorCheck{first, rest}
}

// agentVersion runs `<path> --version` and keeps the first line it prints.
func agentVersion(ctx context.Context, path string) (string, error) {
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", err
	}
	return firstLine(string(out), 60), nil
}

func firstLine(s string, max int) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if r := []rune(line); len(r) > max {
				line = string(r[:max-1]) + "…"
			}
			return line
		}
	}
	return ""
}

func checkCache(env doctorEnv) doctorCheck {
	c := doctorCheck{ID: "cache"}
	dir, err := env.cacheDir()
	if err != nil {
		c.Status, c.Message = doctorFail, err.Error()
		return c
	}
	target := dir
	if _, err := env.stat(dir); errors.Is(err, os.ErrNotExist) {
		// Not created yet: the question is whether hv will be able to.
		target = filepath.Dir(dir)
	}
	if err := env.probeWritable(target); err != nil {
		c.Status = doctorFail
		c.Message = target + " is not writable: hook state, the agent list and the daemon log cannot be saved (" + err.Error() + ")"
		if env.goos == "windows" {
			c.Fix = "icacls " + shellQuote(target) + " — give your account write access"
		} else {
			c.Fix = "ls -ld " + shellQuote(target) + " — it must be yours and writable"
		}
		return c
	}
	c.Status = doctorOK
	if target != dir {
		c.Message = dir + " does not exist yet; " + target + " is writable"
	} else {
		c.Message = dir + " is writable"
	}
	return c
}

// probeWritable creates and removes a file in dir.
func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".hv-doctor-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

func checkKeepAwake(env doctorEnv) doctorCheck {
	c := doctorCheck{ID: "keep-awake"}
	st, live := env.awakeState()
	if live {
		c.Message = st.Line()
		switch {
		case st.Degraded:
			c.Status, c.Fix = doctorWarn, st.Fix
		case st.Wanted && !st.Held:
			c.Status = doctorWarn
			c.Fix = "stop and start `hv keep-awake " + string(st.Mode) + "` again"
		default:
			c.Status = doctorOK
		}
		return c
	}
	c.Status = doctorOK
	c.Message = "off (no `hv keep-awake` is running)"
	if env.awakeAvailable() {
		c.Message += "; a hold here would use " + env.awakeDescribe()
	} else {
		c.Message += "; no hold can be taken here: " + env.awakeDescribe()
	}
	return c
}

func checkTerminal(env doctorEnv) doctorCheck {
	t := env.terminal()
	c := doctorCheck{ID: "terminal", Status: doctorOK}
	var parts []string
	if !t.TTY {
		parts = append(parts, "stdout is not a terminal (fine for -json and scripts; the Console needs one)")
	}
	switch {
	case t.Term != "":
		parts = append(parts, "TERM="+t.Term)
	case env.goos != "windows":
		parts = append(parts, "TERM is not set")
	}
	if t.ColorTerm != "" {
		parts = append(parts, "COLORTERM="+t.ColorTerm)
	}
	if t.NoColor {
		parts = append(parts, "NO_COLOR is set (no colour; states are still written out)")
	}
	if env.goos == "windows" {
		host := "conhost or another console"
		if t.WindowsTerminal {
			host = "Windows Terminal"
		} else if t.TermProgram != "" {
			host = t.TermProgram
		}
		parts = append(parts, host)
		if t.VTKnown {
			if t.VT {
				parts = append(parts, "VT processing on")
			} else {
				parts = append(parts, "VT processing off until hv turns it on")
			}
		}
	} else if t.TermProgram != "" {
		parts = append(parts, t.TermProgram)
	}
	if t.TTY && t.Term == "dumb" {
		c.Status = doctorWarn
		c.Fix = "run hv in a terminal emulator; TERM=dumb has no cursor control for the Console"
	}
	c.Message = strings.Join(parts, ", ")
	return c
}

func checkWSL(env doctorEnv) doctorCheck {
	c := doctorCheck{ID: "wsl", Status: doctorOK}
	if !env.isWSL() {
		c.Message = "not under WSL"
		return c
	}
	helper := strings.TrimSpace(env.getenv(awake.HelperEnv))
	fix := "put hv-awake.exe (in the Windows release archive, or `GOOS=windows go build ./cmd/hv-awake`) on the Windows side and " +
		"`export " + awake.HelperEnv + "=/mnt/c/Users/<you>/bin/hv-awake.exe`"
	if helper == "" {
		c.Status = doctorWarn
		c.Message = "under WSL with no Windows keep-awake helper: Windows can sleep while agents work"
		c.Fix = fix
		return c
	}
	p := platform.TranslatePath(helper)
	if _, err := env.stat(p); err != nil {
		c.Status = doctorWarn
		c.Message = "under WSL; $" + awake.HelperEnv + " is " + p + ", which cannot be read: " + err.Error()
		c.Fix = fix
		return c
	}
	c.Message = "under WSL; keep-awake helper " + p
	return c
}

func checkNotifications(env doctorEnv, cfg config.Config) doctorCheck {
	c := doctorCheck{ID: "notifications", Status: doctorOK}
	mode, _ := cfg.NotifyMode()
	switch mode {
	case config.NotifyOff:
		c.Message = "off"
		return c
	case config.NotifyBell:
		c.Message = "terminal bell only"
		return c
	}
	if !env.notifyAvailable() {
		c.Status = doctorWarn
		c.Message = "mode " + mode + ", but this machine has no desktop notifier hv can use"
		switch {
		case env.goos == "darwin":
			c.Fix = "osascript is missing from PATH"
		case env.goos == "windows" || env.isWSL():
			c.Fix = "powershell.exe must be reachable (Windows PowerShell 5.1)"
		default:
			c.Fix = "install notify-send (Debian/Ubuntu: `sudo apt install libnotify-bin`), or set \"notify\": \"bell\""
		}
		return c
	}
	if st, failed := env.notifyFailed(); failed {
		c.Status = doctorWarn
		by := ""
		if st.By != "" {
			by = " by the " + st.By
		}
		c.Message = "mode " + mode + "; the last desktop notification" + by + " failed " + agoAt(st.At, env.now()) + ": " + st.Error
		c.Fix = "check the system's notification settings for Windows PowerShell / notify-send / osascript"
		return c
	}
	c.Message = "mode " + mode + "; a desktop notifier is available"
	return c
}

func agoAt(t, now time.Time) string {
	if t.IsZero() {
		return "at an unknown time"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func checkRoster(env doctorEnv, daemonRunning bool) doctorCheck {
	c := doctorCheck{ID: "roster"}
	n, live, file, err := env.rosterInspect(daemonRunning)
	switch {
	case err != nil:
		c.Status = doctorWarn
		c.Message = "the list of agents to restore cannot be read (" + file + "): " + err.Error()
		c.Fix = "remove it (`hv restore -forget`); it only offers agents back after a crash"
		if live {
			c.Fix = "remove it; the daemon writes it again as agents start, and it only offers agents back after a crash"
		}
	case n > 0 && live:
		c.Status = doctorWarn
		c.Message = fmt.Sprintf("%d agent(s) were running when the daemon stopped; `hv restore` brings them back", n)
		c.Fix = "`hv restore` (or `hv restore -forget` to drop the list)"
	case n > 0:
		c.Status = doctorWarn
		c.Message = fmt.Sprintf("%d agent(s) were running when hv last stopped and can be brought back", n)
		c.Fix = "`hv restore` (or `hv restore -forget` to drop the list)"
	default:
		c.Status, c.Message = doctorOK, "readable; no agents waiting to be restored"
	}
	return c
}

// writeDoctor renders the human form: one line per check, its detail and
// fix indented under it, and a verdict.
func writeDoctor(w io.Writer, rep doctorReport) {
	head := "hv doctor — hv " + rep.Version
	if rep.Instance != "" {
		head += ", instance " + rep.Instance + " ($" + daemon.InstanceEnv + ")"
	}
	fmt.Fprintln(w, head)
	width := 0
	for _, c := range rep.Checks {
		width = max(width, len(c.ID))
	}
	pad := strings.Repeat(" ", width+6)
	var warns, fails int
	for _, c := range rep.Checks {
		fmt.Fprintf(w, "  %s %-*s  %s\n", c.Status.glyph(), width, c.ID, c.Message)
		for _, d := range c.Detail {
			fmt.Fprintf(w, "%s%s\n", pad, d)
		}
		if c.Fix != "" {
			fmt.Fprintf(w, "%sfix: %s\n", pad, c.Fix)
		}
		switch c.Status {
		case doctorWarn:
			warns++
		case doctorFail:
			fails++
		}
	}
	switch {
	case fails > 0:
		fmt.Fprintf(w, "%d problem(s), %d warning(s)\n", fails, warns)
	case warns > 0:
		fmt.Fprintf(w, "no problems, %d warning(s)\n", warns)
	default:
		fmt.Fprintln(w, "no problems")
	}
}

func itoa(n int) string { return fmt.Sprint(n) }

// shellQuote quotes a path for a fix line when it has a space in it. Double
// quotes, because they mean the same to sh and PowerShell for a plain path.
func shellQuote(s string) string {
	if strings.ContainsAny(s, " \t") {
		return `"` + s + `"`
	}
	return s
}

// hostTerminal reads this process's terminal.
func hostTerminal() terminalInfo {
	_, noColor := os.LookupEnv("NO_COLOR")
	t := terminalInfo{
		TTY:             xterm.IsTerminal(os.Stdout.Fd()),
		Term:            os.Getenv("TERM"),
		ColorTerm:       os.Getenv("COLORTERM"),
		NoColor:         noColor && os.Getenv("NO_COLOR") != "",
		WindowsTerminal: os.Getenv("WT_SESSION") != "",
		TermProgram:     os.Getenv("TERM_PROGRAM"),
	}
	t.VT, t.VTKnown = consoleVT()
	return t
}
