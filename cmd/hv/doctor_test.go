package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/awake"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/notify"
)

const testBuild = "0.3.0 (0123456789ab)"

// goodEnv is a machine where everything is fine: a same-build daemon, a
// clean config, current hooks, claude installed, and so on. Each test breaks
// one thing.
func goodEnv() doctorEnv {
	files := map[string]string{"/cfg/config.json": `{"agent": "claude"}`}
	return doctorEnv{
		goos:   "linux",
		build:  testBuild,
		getenv: func(string) string { return "" },
		endpoint: func() (daemon.Endpoint, error) {
			return daemon.Endpoint{Addr: "/run/user/1000/hv/hv.sock"}, nil
		},
		probe: func(context.Context, daemon.Endpoint) daemonProbe {
			return daemonProbe{Running: true, Hello: daemon.HelloResponse{
				ServerVersion: testBuild, PID: 42, Features: []string{daemon.FeaturePaneInput},
			}}
		},
		inspect: func(ep daemon.Endpoint) daemon.EndpointReport {
			return daemon.EndpointReport{Addr: ep.Addr, Exists: true, Private: "socket 0600 in a 0700 directory"}
		},
		daemonLogDir: "/cache/hv",
		configPath:   func() (string, error) { return "/cfg/config.json", nil },
		readFile: func(p string) ([]byte, error) {
			if s, ok := files[p]; ok {
				return []byte(s), nil
			}
			return nil, fs.ErrNotExist
		},
		loadConfig:   func() (config.Config, error) { return config.Config{Agent: "claude"}, nil },
		settingsPath: func() (string, error) { return "/home/me/.claude/settings.json", nil },
		hooksStatus:  func(string) (bool, bool, error) { return true, true, nil },
		lookPath: func(name string) (string, error) {
			if name == "claude" {
				return "/usr/bin/claude", nil
			}
			return "", errors.New("not found")
		},
		agentVersion:    func(context.Context, string) (string, error) { return "2.1.0 (Claude Code)", nil },
		cacheDir:        func() (string, error) { return "/cache/hv", nil },
		probeWritable:   func(string) error { return nil },
		awakeState:      func() (awake.Status, bool) { return awake.Status{Mode: awake.ModeOff}, false },
		awakeAvailable:  func() bool { return true },
		awakeDescribe:   func() string { return "systemd-inhibit" },
		isWSL:           func() bool { return false },
		stat:            func(string) (os.FileInfo, error) { return nil, nil },
		notifyAvailable: func() bool { return true },
		notifyFailed:    func() (notify.StatusFile, bool) { return notify.StatusFile{}, false },
		rosterInspect:   func(bool) (int, bool, string, error) { return 0, false, "/cache/hv/roster-lost.json", nil },
		terminal: func() terminalInfo {
			return terminalInfo{TTY: true, Term: "xterm-256color", ColorTerm: "truecolor"}
		},
		now: func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) },
	}
}

func find(t *testing.T, rep doctorReport, id string) doctorCheck {
	t.Helper()
	for _, c := range rep.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no %q check in %+v", id, rep.Checks)
	return doctorCheck{}
}

func expect(t *testing.T, c doctorCheck, status doctorStatus, contains ...string) {
	t.Helper()
	if c.Status != status {
		t.Errorf("%s: status %s, want %s (%s; fix %q)", c.ID, c.Status, status, c.Message, c.Fix)
	}
	all := c.Message + "\n" + c.Fix + "\n" + strings.Join(c.Detail, "\n")
	for _, s := range contains {
		if !strings.Contains(all, s) {
			t.Errorf("%s: %q not in %q", c.ID, s, all)
		}
	}
}

func TestDoctorAllGood(t *testing.T) {
	rep := diagnose(context.Background(), goodEnv())
	if !rep.OK {
		t.Fatalf("all-good machine reported not OK: %+v", rep.Checks)
	}
	for _, c := range rep.Checks {
		if c.Status != doctorOK {
			t.Errorf("%s: %s (%s)", c.ID, c.Status, c.Message)
		}
	}
	want := []string{"version", "daemon", "config", "hooks", "agent", "agents", "cache",
		"keep-awake", "terminal", "wsl", "notifications", "roster"}
	if len(rep.Checks) != len(want) {
		t.Fatalf("checks = %d, want %d", len(rep.Checks), len(want))
	}
	for i, id := range want {
		if rep.Checks[i].ID != id {
			t.Errorf("check %d is %q, want %q", i, rep.Checks[i].ID, id)
		}
	}
	expect(t, find(t, rep, "agent"), doctorOK, "claude 2.1.0", "/usr/bin/claude")
}

func TestDoctorVersionMismatch(t *testing.T) {
	for _, goos := range []string{"linux", "windows"} {
		env := goodEnv()
		env.goos = goos
		env.probe = func(context.Context, daemon.Endpoint) daemonProbe {
			return daemonProbe{Running: true, Hello: daemon.HelloResponse{
				ServerVersion: "0.2.0 (ffff)", PID: 7, Features: []string{daemon.FeaturePaneInput},
			}}
		}
		rep := diagnose(context.Background(), env)
		c := find(t, rep, "version")
		expect(t, c, doctorWarn, "0.2.0 (ffff)", testBuild, "hv restart", "stops every agent")
		if !strings.Contains(c.Fix, "hv upgrade") {
			t.Errorf("%s: fix %q does not name `hv upgrade`", goos, c.Fix)
		}
		if !rep.OK {
			t.Errorf("%s: a version mismatch is a warning, not a failure", goos)
		}
	}
}

func TestDoctorDaemonWithoutPaneInputFails(t *testing.T) {
	env := goodEnv()
	env.probe = func(context.Context, daemon.Endpoint) daemonProbe {
		return daemonProbe{Running: true, Hello: daemon.HelloResponse{PID: 7}}
	}
	rep := diagnose(context.Background(), env)
	expect(t, find(t, rep, "version"), doctorFail, "older build", "hv restart")
	if rep.OK {
		t.Error("a daemon that cannot take typed input must fail the report")
	}
}

func TestDoctorDaemonNotRunning(t *testing.T) {
	env := goodEnv()
	env.probe = func(context.Context, daemon.Endpoint) daemonProbe { return daemonProbe{} }
	env.inspect = func(ep daemon.Endpoint) daemon.EndpointReport { return daemon.EndpointReport{Addr: ep.Addr} }
	rep := diagnose(context.Background(), env)
	expect(t, find(t, rep, "daemon"), doctorOK, "not running")
	expect(t, find(t, rep, "version"), doctorOK, "no daemon running")
}

func TestDoctorStaleSocket(t *testing.T) {
	env := goodEnv()
	env.probe = func(context.Context, daemon.Endpoint) daemonProbe { return daemonProbe{} }
	env.inspect = func(ep daemon.Endpoint) daemon.EndpointReport {
		return daemon.EndpointReport{Addr: ep.Addr, Exists: true, Private: "socket 0600 in a 0700 directory"}
	}
	rep := diagnose(context.Background(), env)
	expect(t, find(t, rep, "daemon"), doctorWarn, "left its socket", "/run/user/1000/hv/hv.sock", "removes it")
	if !rep.OK {
		t.Error("a stale socket is taken over automatically; it is not a failure")
	}
}

func TestDoctorLooseEndpointFails(t *testing.T) {
	env := goodEnv()
	env.inspect = func(ep daemon.Endpoint) daemon.EndpointReport {
		return daemon.EndpointReport{Addr: ep.Addr, Exists: true, Problems: []string{"the socket directory is mode 0755"}}
	}
	rep := diagnose(context.Background(), env)
	expect(t, find(t, rep, "daemon"), doctorFail, "not private", "0755",
		"chmod 700 "+filepath.Dir("/run/user/1000/hv/hv.sock"), "chmod 600")
	if rep.OK {
		t.Error("a control channel others can open must fail the report")
	}
}

func TestDoctorDaemonUnreachable(t *testing.T) {
	env := goodEnv()
	env.instance = "doctor-test"
	env.probe = func(context.Context, daemon.Endpoint) daemonProbe {
		return daemonProbe{Err: errors.New("hello: timeout")}
	}
	rep := diagnose(context.Background(), env)
	expect(t, find(t, rep, "daemon"), doctorFail, "did not answer", "hello: timeout", "daemon-doctor-test.log")
	expect(t, find(t, rep, "version"), doctorWarn, "unknown")
}

func TestDoctorNoEndpoint(t *testing.T) {
	env := goodEnv()
	probed := false
	env.endpoint = func() (daemon.Endpoint, error) { return daemon.Endpoint{}, errors.New("socket path too long") }
	env.probe = func(context.Context, daemon.Endpoint) daemonProbe { probed = true; return daemonProbe{} }
	rep := diagnose(context.Background(), env)
	expect(t, find(t, rep, "daemon"), doctorFail, "socket path too long")
	if probed {
		t.Error("no endpoint, no dial")
	}
}

func TestDoctorConfig(t *testing.T) {
	t.Run("missing file is fine", func(t *testing.T) {
		env := goodEnv()
		env.readFile = func(string) ([]byte, error) { return nil, fs.ErrNotExist }
		expect(t, find(t, diagnose(context.Background(), env), "config"), doctorOK, "no config file", "defaults")
	})
	t.Run("broken JSON fails", func(t *testing.T) {
		env := goodEnv()
		env.loadConfig = func() (config.Config, error) {
			return config.Config{}, errors.New("config: /cfg/config.json is not valid JSON")
		}
		rep := diagnose(context.Background(), env)
		expect(t, find(t, rep, "config"), doctorFail, "not valid JSON", "using the defaults", "hv config")
		if rep.OK {
			t.Error("a broken config must fail the report")
		}
	})
	t.Run("unknown keys and bad values warn", func(t *testing.T) {
		env := goodEnv()
		env.readFile = func(string) ([]byte, error) {
			return []byte(`{"agent":"nope","notfiy":"off","notify":"loud","overseer_mode":"yolo"}`), nil
		}
		env.loadConfig = func() (config.Config, error) {
			return config.Config{Agent: "nope", Notify: "loud", OverseerMode: "yolo"}, nil
		}
		rep := diagnose(context.Background(), env)
		expect(t, find(t, rep, "config"), doctorWarn, "notfiy", `"notify"`, `no agent called "nope"`, "overseer mode")
		if !rep.OK {
			t.Error("unknown keys are a warning")
		}
	})
}

func TestDoctorHooks(t *testing.T) {
	cases := []struct {
		name               string
		installed, current bool
		err                error
		claude             bool
		status             doctorStatus
		want               string
	}{
		{"not installed", false, false, nil, true, doctorWarn, "hv hooks install"},
		{"stale", true, false, nil, true, doctorWarn, "out of date"},
		{"unreadable", false, false, errors.New("invalid character"), true, doctorFail, "invalid character"},
		{"no claude, no hooks", false, false, nil, false, doctorOK, "not on PATH"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := goodEnv()
			env.hooksStatus = func(string) (bool, bool, error) { return tc.installed, tc.current, tc.err }
			if !tc.claude {
				env.lookPath = func(string) (string, error) { return "", errors.New("not found") }
			}
			expect(t, find(t, diagnose(context.Background(), env), "hooks"), tc.status, tc.want)
		})
	}
}

func TestDoctorAgents(t *testing.T) {
	t.Run("default agent missing fails", func(t *testing.T) {
		env := goodEnv()
		env.lookPath = func(string) (string, error) { return "", errors.New("not found") }
		rep := diagnose(context.Background(), env)
		expect(t, find(t, rep, "agent"), doctorFail, "`claude` is not on PATH", "hv config")
		if rep.OK {
			t.Error("no default agent must fail the report")
		}
	})
	t.Run("others listed with versions", func(t *testing.T) {
		env := goodEnv()
		env.lookPath = func(name string) (string, error) {
			if name == "claude" || name == "codex" {
				return "/usr/bin/" + name, nil
			}
			return "", errors.New("not found")
		}
		env.agentVersion = func(_ context.Context, p string) (string, error) {
			if strings.HasSuffix(p, "codex") {
				return "", errors.New("exit status 1")
			}
			return "2.1.0", nil
		}
		rep := diagnose(context.Background(), env)
		expect(t, find(t, rep, "agents"), doctorOK, "also on PATH: codex", "codex at /usr/bin/codex (version unknown)", "not found:")
	})
	// #109: a --version that does not answer in time says so, rather than a
	// bare "version unknown" that reads like the agent has no version.
	t.Run("a slow --version says it timed out", func(t *testing.T) {
		env := goodEnv()
		env.lookPath = func(name string) (string, error) {
			if name == "claude" || name == "aider" {
				return "/usr/bin/" + name, nil
			}
			return "", errors.New("not found")
		}
		env.agentVersion = func(_ context.Context, p string) (string, error) {
			if strings.HasSuffix(p, "aider") {
				return "", context.DeadlineExceeded
			}
			return "2.1.0", nil
		}
		rep := diagnose(context.Background(), env)
		expect(t, find(t, rep, "agents"), doctorOK, "aider at /usr/bin/aider (version unknown: `--version` did not answer within")
	})
}

func TestDoctorCache(t *testing.T) {
	env := goodEnv()
	env.probeWritable = func(string) error { return errors.New("permission denied") }
	rep := diagnose(context.Background(), env)
	expect(t, find(t, rep, "cache"), doctorFail, "not writable", "permission denied", "ls -ld")

	env = goodEnv()
	env.stat = func(string) (os.FileInfo, error) { return nil, fs.ErrNotExist }
	var probed string
	env.probeWritable = func(d string) error { probed = d; return nil }
	expect(t, find(t, diagnose(context.Background(), env), "cache"), doctorOK, "does not exist yet")
	if probed != filepath.Dir("/cache/hv") {
		t.Errorf("a cache dir not made yet probes its parent, got %q", probed)
	}
}

func TestDoctorKeepAwake(t *testing.T) {
	env := goodEnv()
	env.awakeState = func() (awake.Status, bool) {
		return awake.Status{Mode: awake.ModeOn, Degraded: true, Mechanism: "wsl-bridge", Limitation: "no helper", Fix: "set HV_AWAKE_HELPER"}, true
	}
	expect(t, find(t, diagnose(context.Background(), env), "keep-awake"), doctorWarn, "DEGRADED", "set HV_AWAKE_HELPER")

	env = goodEnv()
	env.awakeState = func() (awake.Status, bool) {
		return awake.Status{Mode: awake.ModeOn, Held: true, Refs: 1, Mechanism: "systemd-inhibit"}, true
	}
	expect(t, find(t, diagnose(context.Background(), env), "keep-awake"), doctorOK, "held via systemd-inhibit")

	env = goodEnv()
	env.awakeAvailable = func() bool { return false }
	expect(t, find(t, diagnose(context.Background(), env), "keep-awake"), doctorOK, "no hold can be taken here")
}

func TestDoctorTerminal(t *testing.T) {
	env := goodEnv()
	env.terminal = func() terminalInfo { return terminalInfo{TTY: true, Term: "dumb"} }
	expect(t, find(t, diagnose(context.Background(), env), "terminal"), doctorWarn, "TERM=dumb")

	env = goodEnv()
	env.goos = "windows"
	env.terminal = func() terminalInfo {
		return terminalInfo{TTY: true, NoColor: true, WindowsTerminal: true, VTKnown: true, VT: true}
	}
	expect(t, find(t, diagnose(context.Background(), env), "terminal"), doctorOK, "Windows Terminal", "VT processing on", "NO_COLOR")

	env.terminal = func() terminalInfo { return terminalInfo{TTY: true, VTKnown: true} }
	expect(t, find(t, diagnose(context.Background(), env), "terminal"), doctorOK, "conhost", "VT processing off")

	env = goodEnv()
	env.terminal = func() terminalInfo { return terminalInfo{} }
	expect(t, find(t, diagnose(context.Background(), env), "terminal"), doctorOK, "not a terminal")
}

func TestDoctorWSL(t *testing.T) {
	env := goodEnv()
	env.isWSL = func() bool { return true }
	expect(t, find(t, diagnose(context.Background(), env), "wsl"), doctorWarn, "no Windows keep-awake helper", "HV_AWAKE_HELPER=")

	env.getenv = func(k string) string {
		if k == awake.HelperEnv {
			return "/mnt/c/bin/hv-awake.exe"
		}
		return ""
	}
	env.stat = func(p string) (os.FileInfo, error) {
		if p == "/mnt/c/bin/hv-awake.exe" {
			return nil, fs.ErrNotExist
		}
		return nil, nil
	}
	expect(t, find(t, diagnose(context.Background(), env), "wsl"), doctorWarn, "cannot be read")

	env.stat = func(string) (os.FileInfo, error) { return nil, nil }
	expect(t, find(t, diagnose(context.Background(), env), "wsl"), doctorOK, "helper /mnt/c/bin/hv-awake.exe")
}

func TestDoctorNotifications(t *testing.T) {
	t.Setenv(config.NotifyEnv, "")
	env := goodEnv()
	env.notifyAvailable = func() bool { return false }
	expect(t, find(t, diagnose(context.Background(), env), "notifications"), doctorWarn, "no desktop notifier", "notify-send")

	env = goodEnv()
	env.notifyFailed = func() (notify.StatusFile, bool) {
		return notify.StatusFile{At: env.now().Add(-5 * time.Minute), By: "daemon", Error: "toast blocked"}, true
	}
	expect(t, find(t, diagnose(context.Background(), env), "notifications"), doctorWarn, "by the daemon", "5m ago", "toast blocked")

	env = goodEnv()
	env.loadConfig = func() (config.Config, error) { return config.Config{Notify: "off"}, nil }
	env.notifyAvailable = func() bool { return false }
	expect(t, find(t, diagnose(context.Background(), env), "notifications"), doctorOK, "off")
}

func TestDoctorRoster(t *testing.T) {
	env := goodEnv()
	env.rosterInspect = func(bool) (int, bool, string, error) { return 3, false, "/cache/hv/roster-lost.json", nil }
	expect(t, find(t, diagnose(context.Background(), env), "roster"), doctorWarn, "3 agent(s)", "hv restore")

	env.rosterInspect = func(bool) (int, bool, string, error) {
		return 0, false, "/cache/hv/roster-lost.json", errors.New("unexpected end of JSON input")
	}
	expect(t, find(t, diagnose(context.Background(), env), "roster"), doctorWarn, "cannot be read", "roster-lost.json")
}

func TestWriteDoctor(t *testing.T) {
	env := goodEnv()
	env.instance = "doctor-test"
	env.lookPath = func(string) (string, error) { return "", errors.New("not found") }
	env.hooksStatus = func(string) (bool, bool, error) { return false, false, nil }
	rep := diagnose(context.Background(), env)
	var b bytes.Buffer
	writeDoctor(&b, rep)
	out := b.String()
	for _, want := range []string{
		"hv doctor — hv " + testBuild + ", instance doctor-test ($HV_INSTANCE)",
		"  ✓ version", "  ✗ agent", "fix: install it", "1 problem(s)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q not in:\n%s", want, out)
		}
	}
}

func TestDoctorJSONShape(t *testing.T) {
	rep := diagnose(context.Background(), goodEnv())
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var back struct {
		OK     bool `json:"ok"`
		Checks []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !back.OK || len(back.Checks) == 0 || back.Checks[0].ID != "version" || back.Checks[0].Status != "ok" {
		t.Fatalf("JSON = %s", raw)
	}
}

// Doctor must change nothing. The fake env cannot prove that for the real
// helpers, so this pins the one write it does make: a probe file, removed.
func TestProbeWritableLeavesNothing(t *testing.T) {
	d := t.TempDir()
	if err := probeWritable(d); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(d)
	if len(ents) != 0 {
		t.Fatalf("probe left %v behind", ents)
	}
}

// TestDoctorRosterWithNoDaemon is #107: right after `hv kill-daemon -f` the
// agents are still in the live roster, and `hv restore` brings them back, so
// the doctor must count them rather than say nothing is waiting. With a
// daemon running the live roster is its running agents and is not asked for.
func TestDoctorRosterWithNoDaemon(t *testing.T) {
	env := goodEnv()
	var asked []bool
	env.rosterInspect = func(running bool) (int, bool, string, error) {
		asked = append(asked, running)
		if running {
			return 0, false, "/cache/hv/roster-lost.json", nil
		}
		return 4, true, "/cache/hv/roster.json", nil
	}
	expect(t, find(t, diagnose(context.Background(), env), "roster"), doctorOK, "no agents waiting")

	env.probe = func(context.Context, daemon.Endpoint) daemonProbe { return daemonProbe{} }
	expect(t, find(t, diagnose(context.Background(), env), "roster"), doctorWarn,
		"4 agent(s) were running when the daemon stopped", "hv restore")
	if want := []bool{true, false}; !reflect.DeepEqual(asked, want) {
		t.Fatalf("Inspect asked with daemonRunning %v, want %v", asked, want)
	}
}
