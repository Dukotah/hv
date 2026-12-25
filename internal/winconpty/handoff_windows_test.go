//go:build windows

package winconpty

// These tests are the spike for issue #55, kept as tests so the finding stays
// true on every Windows CI run rather than in a one-off log.
//
// Each test plays three real processes, because the claim is about a process
// EXITING and a test cannot exit itself:
//
//	the test ──starts──▶ creator ──CreatePseudoConsole, starts──▶ agent (cmd.exe)
//	                       │
//	                       └──starts, handing it handles──▶ successor
//	                       then exits without ClosePseudoConsole
//
// The creator stands in for the old daemon and the successor for the new one.
// The agent is cmd.exe, which stays alive waiting for input and echoes what it
// runs, so liveness, input, output and resize can all be checked.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	roleEnv   = "HV_WINCONPTY_ROLE"
	modeEnv   = "HV_WINCONPTY_MODE"
	resultEnv = "HV_WINCONPTY_RESULT"
	parentEnv = "HV_WINCONPTY_CREATOR"
)

// What the creator hands over.
const (
	handFull  = "full"  // data pipes + signal pipe + reference + conhost
	handPipes = "pipes" // data pipes only: the control case
)

func TestMain(m *testing.M) {
	switch os.Getenv(roleEnv) {
	case "creator":
		os.Exit(runCreator())
	case "successor":
		os.Exit(runSuccessor())
	}
	os.Exit(m.Run())
}

// successorResult is what the successor reports after the creator has gone.
type successorResult struct {
	Echo    bool   `json:"echo"`    // a command typed after the handoff ran
	Resized bool   `json:"resized"` // `mode con` reported the new width
	Err     string `json:"err,omitempty"`
}

// TestAgentSurvivesItsCreatorWhenTheSignalPipeIsHandedOn is the result: the
// agent outlives the process that created its pseudoconsole, and the successor
// can type into it, read it and resize it.
//
// It then kills the successor and requires the agent to die: a holder that is
// killed must never leave an orphaned agent behind.
func TestAgentSurvivesItsCreatorWhenTheSignalPipeIsHandedOn(t *testing.T) {
	agent, conhost, successor, result := runScenario(t, handFull)

	// The creator has exited. The agent must still be the same live process.
	if !alive(agent) {
		t.Fatal("the agent died with the process that created its pseudoconsole")
	}
	res := waitResult(t, result)
	if res.Err != "" {
		t.Fatalf("successor: %s", res.Err)
	}
	if !res.Echo {
		t.Error("a command typed by the successor after the handoff never ran")
	}
	if !res.Resized {
		t.Error("a resize through the signal pipe did not reach the console")
	}
	if !alive(agent) {
		t.Fatal("the agent died while the successor held its pseudoconsole")
	}

	if err := windows.TerminateProcess(successor, 1); err != nil {
		t.Fatalf("kill successor: %v", err)
	}
	if !exitsWithin(agent, 15*time.Second) {
		t.Fatal("the agent outlived the last holder of its signal pipe: an orphan")
	}
	if !exitsWithin(conhost, 15*time.Second) {
		t.Fatal("conhost outlived the last holder of its signal pipe")
	}
}

// TestAgentDiesWithItsCreatorWhenOnlyTheDataPipesAreHandedOn is the control.
// Without it the test above could pass because cmd.exe simply ignores its
// console going away; this shows that the signal pipe, not the data pipes, is
// what keeps conhost and the agent alive.
func TestAgentDiesWithItsCreatorWhenOnlyTheDataPipesAreHandedOn(t *testing.T) {
	agent, conhost, _, _ := runScenario(t, handPipes)
	if !exitsWithin(agent, 15*time.Second) {
		t.Fatal("the agent survived its creator with no signal pipe handed on; " +
			"the finding in this package's doc comment no longer holds")
	}
	if !exitsWithin(conhost, 15*time.Second) {
		t.Fatal("conhost survived with no holder of its signal pipe")
	}
}

// TestInspectRefusesWhatIsNotAPseudoconsole: the layout check is the guard
// against a Windows build that changed the struct, so it must say no to
// handles that are not the three it expects.
func TestInspectRefusesWhatIsNotAPseudoconsole(t *testing.T) {
	if _, err := Inspect(0); err == nil {
		t.Fatal("Inspect(0) succeeded")
	}
	// A real struct of three handles of the wrong kinds: an event, a pipe, us.
	ev, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(ev)
	var r, w windows.Handle
	if err := windows.CreatePipe(&r, &w, nil, 0); err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(r)
	defer windows.CloseHandle(w)
	self := windows.CurrentProcess()
	for _, pc := range []pseudoConsole{
		{signal: ev, reference: r, conhost: w},   // signal is not a pipe
		{signal: w, reference: r, conhost: self}, // conhost is not conhost.exe
		{signal: w, reference: w, conhost: self}, // not distinct
	} {
		if err := check(Handles{Signal: pc.signal, Reference: pc.reference, Conhost: pc.conhost}); err == nil {
			t.Errorf("check(%+v) accepted handles that are not a pseudoconsole", pc)
		}
	}
}

func TestResizeRejectsImpossibleSizes(t *testing.T) {
	for _, sz := range [][2]int{{0, 10}, {10, 0}, {-1, 5}, {0x8000, 5}} {
		if err := Resize(windows.InvalidHandle, sz[0], sz[1]); err == nil {
			t.Errorf("Resize(%d, %d) accepted", sz[0], sz[1])
		}
	}
}

// runScenario starts a creator in the given mode, waits for it to exit, and
// returns handles to the agent, its conhost and the successor, plus the path
// the successor reports to. Everything is killed at cleanup.
func runScenario(t *testing.T, mode string) (agent, conhost, successor windows.Handle, result string) {
	t.Helper()
	result = filepath.Join(t.TempDir(), "result.json")
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), roleEnv+"=creator", modeEnv+"="+mode, resultEnv+"="+result)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("creator: %v\n%s", err, stderr.String())
	}
	pids := map[string]int{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(v)
		if err == nil {
			pids[k] = n
		}
	}
	open := func(name string) windows.Handle {
		pid, ok := pids[name]
		if !ok {
			t.Fatalf("creator did not report a %s pid; stdout %q, stderr %q", name, out, stderr.String())
		}
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, uint32(pid))
		if err != nil {
			// Gone already. A handle that can never be opened reads as exited,
			// which is what the checks below want to know.
			return 0
		}
		t.Cleanup(func() {
			_ = windows.TerminateProcess(h, 1)
			_ = windows.CloseHandle(h)
		})
		return h
	}
	// Opened in this order so the agent, the one whose survival is the
	// question, is looked at first.
	agent = open("agent")
	conhost = open("conhost")
	successor = open("successor")
	return agent, conhost, successor, result
}

func alive(h windows.Handle) bool {
	if h == 0 {
		return false
	}
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

func exitsWithin(h windows.Handle, d time.Duration) bool {
	if h == 0 {
		return true
	}
	ev, err := windows.WaitForSingleObject(h, uint32(d.Milliseconds()))
	return err == nil && ev == windows.WAIT_OBJECT_0
}

func waitResult(t *testing.T, path string) successorResult {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil && len(b) > 0 {
			var r successorResult
			if err := json.Unmarshal(b, &r); err == nil {
				return r
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the successor never reported")
	return successorResult{}
}

// ---------------------------------------------------------------------------
// The creator: the old daemon.
// ---------------------------------------------------------------------------

func runCreator() int {
	fail := func(f string, a ...any) int {
		fmt.Fprintf(os.Stderr, "creator: "+f+"\n", a...)
		return 2
	}
	var inR, inW, outR, outW windows.Handle
	if err := windows.CreatePipe(&inR, &inW, nil, 0); err != nil {
		return fail("pipe: %v", err)
	}
	if err := windows.CreatePipe(&outR, &outW, nil, 0); err != nil {
		return fail("pipe: %v", err)
	}
	var hpc windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: 80, Y: 25}, inR, outW, 0, &hpc); err != nil {
		return fail("CreatePseudoConsole: %v", err)
	}
	// conhost has its own copies; ours would keep the pipes open after it dies.
	_ = windows.CloseHandle(inR)
	_ = windows.CloseHandle(outW)

	h, err := Inspect(hpc)
	if err != nil {
		return fail("%v", err)
	}

	agent, err := startInConsole(hpc, `C:\Windows\System32\cmd.exe`)
	if err != nil {
		return fail("start agent: %v", err)
	}
	// Drain, as a daemon would: conhost blocks when its output pipe is full.
	go func() {
		buf := make([]byte, 4096)
		for {
			var n uint32
			if windows.ReadFile(outR, buf, &n, nil) != nil {
				return
			}
		}
	}()
	time.Sleep(time.Second)

	var inherit []syscall.Handle
	env := append(os.Environ(), roleEnv+"=successor", parentEnv+"="+strconv.Itoa(os.Getpid()))
	hand := func(name string, x windows.Handle) error {
		var d windows.Handle
		p := windows.CurrentProcess()
		if err := windows.DuplicateHandle(p, x, p, &d, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return fmt.Errorf("duplicate %s: %w", name, err)
		}
		inherit = append(inherit, syscall.Handle(d))
		env = append(env, "HV_WINCONPTY_H_"+name+"="+strconv.FormatUint(uint64(d), 10))
		return nil
	}
	handles := map[string]windows.Handle{"IN": inW, "OUT": outR}
	if os.Getenv(modeEnv) == handFull {
		handles["SIGNAL"], handles["REF"], handles["CONHOST"] = h.Signal, h.Reference, h.Conhost
	}
	for name, x := range handles {
		if err := hand(name, x); err != nil {
			return fail("%v", err)
		}
	}
	succ := exec.Command(os.Args[0], "-test.run=^$")
	succ.Env = env
	succ.SysProcAttr = &syscall.SysProcAttr{
		AdditionalInheritedHandles: inherit,
		// Its own process group and no console, so nothing about the test's
		// console or the creator's exit reaches it except through the handles.
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	if err := succ.Start(); err != nil {
		return fail("start successor: %v", err)
	}
	conhostPID, _ := windows.GetProcessId(h.Conhost)
	fmt.Printf("agent=%d\nconhost=%d\nsuccessor=%d\n", agent, conhostPID, succ.Process.Pid)
	// Exit WITHOUT ClosePseudoConsole, as a daemon that has handed over would.
	return 0
}

// startInConsole starts cmdline attached to the pseudoconsole hpc.
func startInConsole(hpc windows.Handle, cmdline string) (uint32, error) {
	al, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return 0, err
	}
	defer al.Delete()
	// The attribute's value is the HPCON itself, not a pointer to it. Reading
	// the variable's storage as an unsafe.Pointer says that without a
	// uintptr-to-pointer conversion.
	if err := al.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&hpc)), unsafe.Sizeof(hpc)); err != nil {
		return 0, err
	}
	si := windows.StartupInfoEx{ProcThreadAttributeList: al.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	// Without STARTF_USESTDHANDLES the child inherits OUR standard handles and
	// writes to them instead of to the pseudoconsole.
	si.Flags = windows.STARTF_USESTDHANDLES
	cl, err := windows.UTF16PtrFromString(cmdline)
	if err != nil {
		return 0, err
	}
	var pi windows.ProcessInformation
	if err := windows.CreateProcess(nil, cl, nil, nil, false,
		windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT,
		nil, nil, &si.StartupInfo, &pi); err != nil {
		return 0, err
	}
	_ = windows.CloseHandle(pi.Thread)
	_ = windows.CloseHandle(pi.Process)
	return pi.ProcessId, nil
}

// ---------------------------------------------------------------------------
// The successor: the new daemon.
// ---------------------------------------------------------------------------

// columns100 matches `mode con` reporting 100 columns. conhost may render the
// run of spaces as a cursor-forward sequence, so either is accepted.
var columns100 = regexp.MustCompile(`Columns:(?:\s|\x1b\[\d*C)*100\b`)

func runSuccessor() int {
	envH := func(name string) windows.Handle {
		n, _ := strconv.ParseUint(os.Getenv("HV_WINCONPTY_H_"+name), 10, 64)
		return windows.Handle(n)
	}
	in, out, signal := envH("IN"), envH("OUT"), envH("SIGNAL")
	report := func(r successorResult) {
		b, _ := json.Marshal(r)
		_ = os.WriteFile(os.Getenv(resultEnv), b, 0o600)
	}

	var (
		mu  sync.Mutex
		got bytes.Buffer
	)
	go func() {
		buf := make([]byte, 4096)
		for {
			var n uint32
			if windows.ReadFile(out, buf, &n, nil) != nil {
				return
			}
			mu.Lock()
			got.Write(buf[:n])
			mu.Unlock()
		}
	}()
	saw := func(match func(string) bool, d time.Duration) bool {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			mu.Lock()
			s := got.String()
			mu.Unlock()
			if match(s) {
				return true
			}
		}
		return false
	}

	// Wait for the creator to be gone: the whole point is what happens after.
	if pid, err := strconv.Atoi(os.Getenv(parentEnv)); err == nil {
		if p, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)); err == nil {
			_, _ = windows.WaitForSingleObject(p, 30_000)
			_ = windows.CloseHandle(p)
		}
	}
	time.Sleep(500 * time.Millisecond)

	var res successorResult
	write := func(s string) error {
		var w uint32
		return windows.WriteFile(in, []byte(s), &w, nil)
	}
	// %OS% is expanded only if cmd RUNS the line, so the echo of the typed
	// text cannot satisfy the check by itself.
	if err := write("echo AFTER-%OS%\r"); err != nil {
		res.Err = "write: " + err.Error()
	} else {
		res.Echo = saw(func(s string) bool { return strings.Contains(s, "AFTER-Windows_NT") }, 20*time.Second)
	}
	if signal != 0 && res.Err == "" {
		if err := Resize(signal, 100, 30); err != nil {
			res.Err = err.Error()
		} else {
			time.Sleep(300 * time.Millisecond)
			if err := write("mode con\r"); err != nil {
				res.Err = "write: " + err.Error()
			} else {
				res.Resized = saw(columns100.MatchString, 20*time.Second)
			}
		}
	}
	report(res)
	// Hold the pseudoconsole until the test kills us, as a daemon would.
	time.Sleep(2 * time.Minute)
	return 0
}
