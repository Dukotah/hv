package agentapitest

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The fake agent is the test binary itself, copied under one of these names.
// TestMain (via [Main]) looks at the name it was started under and, if it is
// one of these, plays the agent instead of running the tests. A copy, not a
// script, so it runs wherever the test binary does — Windows included, where a
// pane is a ConPTY and a POSIX script is not a program it can start — and no
// toolchain is needed at test time.
const (
	// fakeAgentName is identified by FakeAgentManifest.
	fakeAgentName = "fakeagent"
	// plainAgentName behaves identically but no manifest names it, so hv
	// cannot classify its screen: the "unidentified agent" case.
	plainAgentName = "plainagent"
)

// mainInstalled records that the package's TestMain is [Main]. Without it a
// copy of the test binary would not become the agent: it would run the whole
// test suite again, inside a pane, recursively.
var mainInstalled atomic.Bool

// Main is the TestMain of every package that uses [FakeAgent]:
//
//	func TestMain(m *testing.M) { agentapitest.Main(m) }
//
// It runs the fake agent when this process was started as one, and the tests
// otherwise.
func Main(m *testing.M) {
	if code, ok := runIfFakeAgent(); ok {
		os.Exit(code)
	}
	mainInstalled.Store(true)
	os.Exit(m.Run())
}

func runIfFakeAgent() (int, bool) {
	name := strings.ToLower(filepath.Base(os.Args[0]))
	name = strings.TrimSuffix(name, ".exe")
	if name != fakeAgentName && name != plainAgentName {
		return 0, false
	}
	return fakeAgent(os.Stdin, os.Stdout), true
}

// fakeAgent is the "coding agent". It clears its screen on every state change,
// so exactly one state's words are ever on it:
//
//	READY>                               idle, waiting for a task
//	working on: X  (esc to interrupt)    working, for one second
//	done: X  READY>                      idle again
//	"ask"  -> Do you want to proceed? 1. Yes 2. No   needs_input until a line
//	"exit" -> exits with status 7
//
// It never switches bracketed paste on, which is what lets the end-to-end test
// prove the paste gate refuses a multi-line send.
//
// Every line ends in an explicit CRLF: a Unix PTY would turn LF into CRLF
// (ONLCR), but a Windows console only does so in some output modes, and a bare
// LF there leaves the next line starting mid-row.
func fakeAgent(in io.Reader, out io.Writer) int {
	enableVirtualTerminal()
	say := func(lines ...string) {
		// Clear and home, then the state's text, in one write so the screen
		// never shows half of a state. A failed write is not worth handling: the
		// test reading the screen reports what it did not see.
		_, _ = io.WriteString(out, "\x1b[2J\x1b[H"+strings.Join(lines, "\r\n"))
	}
	say("fake agent", "READY> ")

	r := bufio.NewReader(in)
	readLine := func() (string, bool) {
		line, err := r.ReadString('\n')
		if err != nil && line == "" {
			return "", false
		}
		// A Unix tty in canonical mode hands over "x\n" (ICRNL turned the
		// typed CR into LF); a Windows console in line mode hands over "x\r\n".
		return strings.TrimRight(line, "\r\n"), true
	}
	for {
		line, ok := readLine()
		if !ok {
			return 0
		}
		switch line {
		case "ask":
			say("Do you want to proceed?", " 1. Yes", " 2. No", "choice: ")
			ans, ok := readLine()
			if !ok {
				return 0
			}
			say("answered: "+ans, "READY> ")
		case "exit":
			say("bye", "")
			return 7
		default:
			say("working on: "+line, "(esc to interrupt)", "")
			time.Sleep(time.Second)
			say("done: "+line, "READY> ")
		}
	}
}

// copyTestBinary puts a copy of the running test binary at dir/name (plus
// .exe on Windows). Off Windows it hard-links when it can, because a test
// binary is tens of megabytes. On Windows it always copies: a hard link to
// the image of a process that is still running (this test binary) cannot be
// deleted, so t.TempDir's cleanup would fail.
func copyTestBinary(t testing.TB, dir, name string) string {
	t.Helper()
	if !mainInstalled.Load() {
		t.Fatal("agentapitest: this package's TestMain must be agentapitest.Main, or the fake agent would re-run the tests")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("agentapitest: find the test binary: %v", err)
	}
	dst := filepath.Join(dir, name+exeSuffix)
	if runtime.GOOS != "windows" {
		if err := os.Link(self, dst); err == nil {
			return dst
		}
	}
	src, err := os.Open(self)
	if err != nil {
		t.Fatalf("agentapitest: open the test binary: %v", err)
	}
	defer src.Close()
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		t.Fatalf("agentapitest: create the fake agent: %v", err)
	}
	if _, err := io.Copy(f, src); err != nil {
		f.Close()
		t.Fatalf("agentapitest: copy the fake agent: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("agentapitest: write the fake agent: %v", err)
	}
	return dst
}

// UnidentifiedAgent returns a command that behaves like the fake agent but
// that no manifest identifies, so its screen can never be classified.
func UnidentifiedAgent(t testing.TB) []string {
	t.Helper()
	return []string{copyTestBinary(t, t.TempDir(), plainAgentName)}
}
