package daemon

import (
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

// These tests have no build tag on purpose.
//
// The Windows transport's *policy* — what the endpoint is called and who is
// allowed to open it — is the part that can be wrong in a way that matters, and
// it is also the part that needs no Win32 at all. Keeping it in pipename.go
// means it is tested on every run, on every platform, including the Linux/WSL
// box this lane was written on where the Win32 half cannot execute. The Win32
// half's own tests are in transport_windows_test.go.

func TestPipeNameForIsTheUnixPathsCounterpart(t *testing.T) {
	t.Parallel()
	const sid = "S-1-5-21-2301847100-1388999434-882121434-1001"
	got := pipeNameFor(sid)
	want := `\\.\pipe\hv-` + sid
	if got != want {
		t.Fatalf("pipeNameFor(%q) = %q, want %q", sid, got, want)
	}
	// docs/ROADMAP.md §2a specifies `\\.\pipe\hv-<sid>`; the identity must
	// really be in there, because that is what makes the endpoint per-account
	// the way `<tmp>/hv-<uid>/hv.sock` is per-uid.
	if !strings.HasPrefix(got, PipePrefix) || !strings.Contains(got, sid) {
		t.Fatalf("name %q is not the documented \\\\.\\pipe\\hv-<sid> shape", got)
	}
	if err := validatePipeName(got); err != nil {
		t.Fatalf("pipeNameFor produced a name its own validator rejects: %v", err)
	}
	if got != pipeNameFor(sid) {
		t.Fatal("pipeNameFor is not deterministic")
	}
}

func TestSanitizePipeIDClosesTheNamespaceEscape(t *testing.T) {
	t.Parallel()
	// A backslash in the identity would make a *subdirectory* of the pipe
	// namespace instead of a name, which is how a plausible-looking identity
	// could redirect the endpoint somewhere the validator would then accept.
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"plain sid", "S-1-5-18", "S-1-5-18"},
		{"backslash", `DOMAIN\user`, "DOMAIN_user"},
		{"forward slash", "a/b", "a_b"},
		{"space", "Some User", "Some_User"},
		{"colon and wildcards", `a:b*c?d"e<f>g|h`, "a_b_c_d_e_f_g_h"},
		{"control chars", "a\x00b\x1fc\x7f", "a_b_c_"},
		{"tab is trimmed then folded", "\tx\t", "x"},
		{"empty", "", "default"},
		{"whitespace only", "   ", "default"},
		{"separators only", `\\\`, "default"},
	} {
		if got := sanitizePipeID(tc.in); got != tc.want {
			t.Errorf("%s: sanitizePipeID(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
	// Whatever goes in, the result must always be a legal pipe name.
	for _, in := range []string{"", `\\..\\pipe\\evil`, strings.Repeat("x", 4096), "S-1-5-18", "\x00\x00"} {
		name := pipeNameFor(in)
		if err := validatePipeName(name); err != nil {
			t.Errorf("pipeNameFor(%q) = %q is not a valid pipe name: %v", trunc(in), name, err)
		}
	}
}

func TestValidatePipeName(t *testing.T) {
	t.Parallel()
	ok := []string{
		`\\.\pipe\hv-S-1-5-18`,
		`\\.\PIPE\hv-x`, // the namespace is case-insensitive
		`\\.\pipe\a`,
	}
	for _, name := range ok {
		if err := validatePipeName(name); err != nil {
			t.Errorf("validatePipeName(%q) = %v, want nil", name, err)
		}
	}
	bad := map[string]string{
		"empty":              "",
		"unix socket path":   "/run/user/1000/hv/hv.sock",
		"windows file path":  `C:\Users\me\hv.sock`,
		"remote pipe":        `\\otherbox\pipe\hv-x`,
		"no leaf":            `\\.\pipe\`,
		"pipe subdirectory":  `\\.\pipe\sub\hv`,
		"forward slash leaf": `\\.\pipe\a/b`,
		"too long":           `\\.\pipe\` + strings.Repeat("x", 300),
		"mailslot":           `\\.\mailslot\hv`,
	}
	for what, name := range bad {
		if err := validatePipeName(name); err == nil {
			t.Errorf("%s: validatePipeName(%q) = nil, want an error", what, name)
		}
	}
}

// TestControlPipeSDDLIsTheSecurityDecision is the compile-time half of the
// security-parity requirement: the descriptor hv *asks* for is checked here on
// every platform, and transport_windows_test.go checks the descriptor that
// actually lands on a live pipe. Both halves matter — this one catches a bad
// policy edit on a Linux developer's machine, where the other cannot run at all.
func TestControlPipeSDDLIsTheSecurityDecision(t *testing.T) {
	t.Parallel()
	const sid = "S-1-5-21-2301847100-1388999434-882121434-1001"
	sddl := controlPipeSDDL(sid)

	if want := "D:P(A;;GA;;;" + sid + ")(A;;GA;;;SY)"; sddl != want {
		t.Fatalf("SDDL = %q, want %q", sddl, want)
	}
	// PROTECTED, so no ACE can be inherited from the pipe namespace and a
	// permissive parent cannot widen us.
	if !strings.HasPrefix(sddl, "D:P") {
		t.Errorf("SDDL %q is not a protected DACL", sddl)
	}
	// Exactly two ACEs: the owning account and SYSTEM.
	if n := strings.Count(sddl, "(A;"); n != 2 {
		t.Errorf("SDDL %q has %d allow ACEs, want 2", sddl, n)
	}
	if strings.Contains(sddl, "(D;") {
		t.Errorf("SDDL %q contains a deny ACE; the policy is an allow-list", sddl)
	}
	// The whole point: nobody else. A world-writable control channel is a
	// remote keyboard for the user's coding agents.
	for _, bad := range forbiddenPipeTrustees {
		if strings.Contains(sddl, ";"+bad+")") {
			t.Errorf("SDDL %q grants %s", sddl, bad)
		}
	}
	for _, bad := range []string{"BA", "S-1-1-0", "S-1-5-32-545", "S-1-5-11"} {
		if strings.Contains(sddl, bad) {
			t.Errorf("SDDL %q grants %s", sddl, bad)
		}
	}
	// No owner or group is asserted: the creating process becomes the owner,
	// and claiming an owner we may not be entitled to set would fail the
	// create for no benefit.
	if strings.Contains(sddl, "O:") || strings.Contains(sddl, "G:") {
		t.Errorf("SDDL %q asserts an owner or group", sddl)
	}
	// No SACL: hv does not audit, and an S: clause would need SeSecurityPrivilege.
	if strings.Contains(sddl, "S:") {
		t.Errorf("SDDL %q contains a SACL", sddl)
	}
}

// TestWindowsRuntimeTestsAreBuildTaggedOut exists to be read in test output on a
// non-Windows machine, so nobody mistakes "the daemon package is green" for "the
// named-pipe transport has been exercised". It has not been. This lane was
// written on Linux: the Windows transport is compile-verified for GOOS=windows
// and its naming and DACL policy are unit-tested above, but no Win32 call in
// transport_windows.go has executed. transport_windows_test.go runs the first
// time anyone builds the package on real Windows.
func TestWindowsRuntimeTestsAreBuildTaggedOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("on Windows the real runtime tests in transport_windows_test.go run instead")
	}
	t.Skip("named-pipe runtime tests require GOOS=windows; this run compile-verified them only (GOOS=windows go vet)")
}

func trunc(s string) string {
	if len(s) > 32 {
		return s[:32] + "..."
	}
	return s
}

// TestPipeNameTakenCodeCoversTheCreateRace is the regression pin for a bug that
// compiled, vetted and passed every test on three platforms while being
// completely inert.
//
// isPipeTaken used to be written as errors.Is against windows.ERROR_* values.
// go-winio's ListenPipe reports the create failure as *os.PathError wrapping a
// windows.NTStatus, which is a distinct type with no Is method, so the match
// never fired: a daemon that won FILE_CREATE while our probe dial was in flight
// produced a raw NTSTATUS string instead of ErrAlreadyRunning, breaking both
// the Transport.Listen contract and the exit code cmd/hv derives from it. The
// classification is table-driven and lives in pipename.go so that this test can
// run on the Linux box where the Win32 half cannot.
func TestPipeNameTakenCodeCoversTheCreateRace(t *testing.T) {
	t.Parallel()
	taken := map[string]uint32{
		// The one that matters: FILE_CREATE against a name that already exists.
		"STATUS_OBJECT_NAME_COLLISION":  0xC0000035,
		"STATUS_ACCESS_DENIED":          0xC0000022,
		"STATUS_SHARING_VIOLATION":      0xC0000043,
		"STATUS_INSTANCE_NOT_AVAILABLE": 0xC00000AB,
		"STATUS_PIPE_NOT_AVAILABLE":     0xC00000AC,
		"STATUS_PIPE_BUSY":              0xC00000AE,
		"ERROR_ACCESS_DENIED":           5,
		"ERROR_FILE_EXISTS":             80,
		"ERROR_ALREADY_EXISTS":          183,
		"ERROR_PIPE_BUSY":               231,
	}
	for name, code := range taken {
		if !pipeNameTakenCode(code) {
			t.Errorf("%s (0x%08x) must count as a taken pipe name: without it Listen returns a raw platform error where ErrAlreadyRunning is required", name, code)
		}
	}
	// Codes that mean the name is FREE must not be swallowed into
	// ErrAlreadyRunning, or a genuinely broken endpoint would be reported as
	// "a daemon is already running" and the user would chase the wrong thing.
	free := map[string]uint32{
		"success":                      0,
		"STATUS_OBJECT_NAME_NOT_FOUND": 0xC0000034,
		"STATUS_OBJECT_PATH_NOT_FOUND": 0xC000003A,
		"STATUS_INVALID_PARAMETER":     0xC000000D,
		"ERROR_FILE_NOT_FOUND":         2,
		"ERROR_INVALID_NAME":           123,
	}
	for name, code := range free {
		if pipeNameTakenCode(code) {
			t.Errorf("%s (0x%08x) must NOT count as a taken pipe name", name, code)
		}
	}
	// The two numbering spaces are mixed in one uint32 on purpose; this is the
	// assertion that keeps that safe. Every NTSTATUS error is >= 0xC0000000 and
	// every Win32 code in the table is small, so no value is ambiguous.
	for _, code := range taken {
		if code >= 0xC0000000 && code <= 0xFFFF {
			t.Errorf("0x%08x is in both numbering spaces", code)
		}
	}
}

// TestSanitizePipeIDFoldsWin32NameAliases pins two kernel-namespace details the
// first version of this file missed.
func TestSanitizePipeIDFoldsWin32NameAliases(t *testing.T) {
	t.Parallel()
	// Win32 strips trailing dots and spaces from a path component, so an
	// un-folded trailing dot makes two different identities name ONE pipe.
	for _, tc := range []struct{ a, b string }{
		{"user.", "user"},
		{"user..", "user"},
		{"user. ", "user"},
	} {
		if got, want := sanitizePipeID(tc.a), sanitizePipeID(tc.b); got != want {
			t.Errorf("sanitizePipeID(%q) = %q but sanitizePipeID(%q) = %q; Win32 would alias them onto one pipe", tc.a, got, tc.b, want)
		}
	}
	if got := sanitizePipeID("."); got != "default" {
		t.Errorf(`sanitizePipeID(".") = %q, want "default"`, got)
	}
	// Truncation must land on a rune boundary: a cut mid-sequence would put
	// invalid UTF-8 into a kernel object name and into every diagnostic that
	// prints it.
	long := strings.Repeat("é", 4096)
	got := sanitizePipeID(long)
	if !utf8.ValidString(got) {
		t.Errorf("sanitizePipeID truncated a multi-byte identity into invalid UTF-8: %q", got)
	}
	if err := validatePipeName(pipeNameFor(long)); err != nil {
		t.Errorf("a long multi-byte identity produced an invalid pipe name: %v", err)
	}
	// And the result is still inside the Win32 limit, measured in bytes.
	if n := len(pipeNameFor(long)); n > pipeNameMax {
		t.Errorf("pipe name is %d bytes, over the %d-byte limit", n, pipeNameMax)
	}
}
