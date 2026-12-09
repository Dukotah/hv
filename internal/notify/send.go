package notify

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Dukotah/hv/internal/platform"
)

// BellSeq is the terminal bell. A terminal turns it into a sound, a flash of
// the window, or a taskbar/dock badge, as its user configured.
const BellSeq = "\a"

// ErrUnavailable means this machine has no way hv knows to show a desktop
// notification (no notify-send on a Linux desktop, say).
var ErrUnavailable = errors.New("no desktop notifier on this machine")

// sendTimeout bounds one notification. Windows PowerShell takes about a second
// to start; anything near this long is a wedged notifier, not a slow one.
const sendTimeout = 15 * time.Second

// Send shows n as a desktop notification and waits for the notifier to
// return. It is safe to call from any goroutine; callers that must not wait
// (the Console, the daemon's poll) run it in one of their own.
func Send(ctx context.Context, n Notification) error {
	name, args, err := command(hostTarget(), n.Title(), body(n))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("notify: %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Available reports whether [Send] has something to run here.
func Available() bool {
	_, _, err := command(hostTarget(), "", "")
	return err == nil
}

// target is what command needs to know about the machine, so the choice is
// testable on any machine.
type target struct {
	goos     string
	wsl      bool
	lookPath func(string) (string, error)
	exists   func(string) bool
}

func hostTarget() target {
	return target{
		goos:     runtime.GOOS,
		wsl:      platform.IsWSL(),
		lookPath: exec.LookPath,
		exists:   func(p string) bool { _, err := os.Stat(p); return err == nil },
	}
}

// wslPowerShell is where Windows PowerShell lives, seen from WSL, for a
// distribution whose PATH does not include the Windows directories.
const wslPowerShell = "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"

// command picks the notifier and its arguments.
//
// Windows PowerShell (powershell.exe), not PowerShell 7: the toast goes
// through WinRT, whose projection 5.1 has built in and 7 dropped. It is on
// every Windows 10 and 11 machine, which is why it needs no dependency. Under
// WSL it is the same program, reached through interop — a Linux desktop
// notifier inside WSL usually has no notification daemon to talk to.
func command(t target, title, body string) (string, []string, error) {
	switch {
	case t.goos == "windows" || t.wsl:
		ps := ""
		if p, err := t.lookPath("powershell.exe"); err == nil {
			ps = p
		} else if t.wsl && t.exists(wslPowerShell) {
			ps = wslPowerShell
		}
		if ps == "" {
			if t.wsl {
				return linuxCommand(t, title, body)
			}
			return "", nil, ErrUnavailable
		}
		return ps, []string{
			"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
			"-WindowStyle", "Hidden", "-EncodedCommand", encodePS(toastScript(title, body)),
		}, nil
	case t.goos == "darwin":
		p, err := t.lookPath("osascript")
		if err != nil {
			return "", nil, ErrUnavailable
		}
		return p, []string{"-e", fmt.Sprintf("display notification %s with title %s", appleString(body), appleString(title))}, nil
	default:
		return linuxCommand(t, title, body)
	}
}

func linuxCommand(t target, title, body string) (string, []string, error) {
	p, err := t.lookPath("notify-send")
	if err != nil {
		return "", nil, ErrUnavailable
	}
	return p, []string{"--app-name=hv", "--", title, body}, nil
}

// powerShellAppID is Windows PowerShell's own AppUserModelID. A toast must
// name a registered app to be shown; borrowing PowerShell's needs no install
// step, at the cost of the toast being labelled "Windows PowerShell".
const powerShellAppID = `{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe`

// toastScript is the PowerShell that shows one toast. Title and body are
// XML-escaped, which also removes every single quote, so they cannot end the
// PowerShell string they sit in.
func toastScript(title, body string) string {
	xml := `<toast><visual><binding template="ToastGeneric"><text>` + xmlEscape(title) +
		`</text><text>` + xmlEscape(body) + `</text></binding></visual></toast>`
	return strings.Join([]string{
		`$ErrorActionPreference = 'Stop'`,
		`[void][Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime]`,
		`[void][Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType = WindowsRuntime]`,
		`$x = New-Object Windows.Data.Xml.Dom.XmlDocument`,
		`$x.LoadXml('` + xml + `')`,
		`$t = New-Object Windows.UI.Notifications.ToastNotification $x`,
		`[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier('` + powerShellAppID + `').Show($t)`,
	}, "\n")
}

// encodePS is -EncodedCommand's form: base64 of UTF-16LE. It carries any
// text through any shell or argv quoting unchanged.
func encodePS(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func xmlEscape(s string) string {
	return strings.NewReplacer(
		"&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;",
	).Replace(clean(s))
}

// appleString is s as an AppleScript string literal.
func appleString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(clean(s)) + `"`
}

// clean drops control characters (an agent's why can carry a stray escape)
// and caps the length: a notification is a pointer back to hv, not a report.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 180 {
		s = string(r[:179]) + "…"
	}
	return s
}

// body is a notification's second line.
func body(n Notification) string {
	if n.Why != "" {
		return n.Why
	}
	if n.Status == StatusFinished {
		return "Ready for its next task."
	}
	return "It is blocked until you answer."
}
