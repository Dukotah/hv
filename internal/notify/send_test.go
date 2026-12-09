package notify

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"unicode/utf16"
)

func fakeTarget(goos string, wsl bool, have ...string) target {
	set := map[string]bool{}
	for _, h := range have {
		set[h] = true
	}
	return target{
		goos: goos, wsl: wsl,
		lookPath: func(name string) (string, error) {
			if set[name] {
				return "/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
		exists: func(p string) bool { return set[p] },
	}
}

func decodePS(t *testing.T, enc string) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(b)%2 != 0 {
		t.Fatalf("bad -EncodedCommand: %v", err)
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

func TestCommandPerPlatform(t *testing.T) {
	for _, tc := range []struct {
		name    string
		t       target
		want    string
		wantErr bool
	}{
		{"windows", fakeTarget("windows", false, "powershell.exe"), "/bin/powershell.exe", false},
		{"windows without powershell", fakeTarget("windows", false), "", true},
		{"wsl through interop", fakeTarget("linux", true, "powershell.exe", "notify-send"), "/bin/powershell.exe", false},
		{"wsl without interop on PATH", fakeTarget("linux", true, wslPowerShell), wslPowerShell, false},
		{"wsl with no windows side", fakeTarget("linux", true, "notify-send"), "/bin/notify-send", false},
		{"linux", fakeTarget("linux", false, "notify-send"), "/bin/notify-send", false},
		{"linux without notify-send", fakeTarget("linux", false), "", true},
		{"macos", fakeTarget("darwin", false, "osascript"), "/bin/osascript", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, _, err := command(tc.t, "a", "b")
			if (err != nil) != tc.wantErr || name != tc.want {
				t.Fatalf("command = %q, %v", name, err)
			}
			if tc.wantErr && !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err = %v, want ErrUnavailable", err)
			}
		})
	}
}

// TestToastCannotBeInjected: an agent's name and why are someone else's text.
// Whatever they hold stays inside the XML and inside the PowerShell string.
func TestToastCannotBeInjected(t *testing.T) {
	evil := `x'); Remove-Item C:\ -Recurse; ('<text>&"`
	_, args, err := command(fakeTarget("windows", false, "powershell.exe"), evil, evil+"\x1b[31m\nline")
	if err != nil {
		t.Fatal(err)
	}
	script := decodePS(t, args[len(args)-1])
	load := ""
	for _, line := range strings.Split(script, "\n") {
		if strings.HasPrefix(line, "$x.LoadXml(") {
			load = line
		}
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(load, "$x.LoadXml('"), "')")
	if strings.Contains(inner, "'") {
		t.Fatalf("a quote survived into the PowerShell string: %s", inner)
	}
	if strings.Count(inner, "<text>") != 2 || strings.Contains(inner, "\x1b") || strings.Contains(inner, "\n") {
		t.Fatalf("the text escaped its element: %s", inner)
	}
	if !strings.Contains(inner, "Remove-Item C:\\ -Recurse") {
		t.Fatalf("the text itself was lost: %s", inner)
	}
}

func TestAppleScriptString(t *testing.T) {
	_, args, _ := command(fakeTarget("darwin", false, "osascript"), `say "hi"`, `back\slash`)
	if want := `display notification "back\\slash" with title "say \"hi\""`; args[1] != want {
		t.Fatalf("got %s\nwant %s", args[1], want)
	}
}

func TestNotifySendArgs(t *testing.T) {
	_, args, _ := command(fakeTarget("linux", false, "notify-send"), "-title", "body")
	if strings.Join(args, "|") != "--app-name=hv|--|-title|body" {
		t.Fatalf("args = %q", args)
	}
}

func TestCleanCapsLength(t *testing.T) {
	if got := []rune(clean(strings.Repeat("x", 500))); len(got) != 180 {
		t.Fatalf("len = %d", len(got))
	}
}
