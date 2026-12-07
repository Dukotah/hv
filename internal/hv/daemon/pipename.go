package daemon

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// This file is deliberately platform-neutral: it holds the *naming and
// security policy* for the Windows control pipe, with none of the Win32 API
// that enforces it. The split is not cosmetic. The policy is the part that can
// be wrong in a way that matters (a world-writable control channel is a remote
// keyboard for the user's coding agents), and keeping it here means it is
// unit-tested on every platform the project builds on, including the Linux/WSL
// box most of hv's development happens on. transport_windows.go consumes these
// and does nothing clever with them.

// PipePrefix is the Win32 local named-pipe namespace. Pipes created under it
// live on the local machine only; hv never creates a `\\<host>\pipe\...`
// endpoint, and go-winio additionally sets FILE_PIPE_REJECT_REMOTE_CLIENTS on
// every instance, so an SMB client cannot reach the control channel even if a
// share is open.
const PipePrefix = `\\.\pipe\`

// pipeNameMax is the Win32 limit on the whole `\\.\pipe\<name>` string.
const pipeNameMax = 256

// wellKnownSystemSID is NT AUTHORITY\SYSTEM. It is in the DACL because a
// service-hosted or scheduled-task-hosted Overseer (Phase 5's keep-awake
// helper is the obvious future case) runs as SYSTEM and must be able to reach
// the daemon. It is not a weakening: SYSTEM can already open any object by
// taking ownership.
const wellKnownSystemSID = "SY"

// pipeNameFor returns the control-pipe name for an identity string.
//
// It is the Windows counterpart of the Unix socket path, and it is derived the
// same way on purpose: one endpoint per *user*, named after that user, so that
// two people logged into one box (RDP, fast user switching, a build agent)
// cannot collide and cannot be made to share a control channel. On Unix the
// discriminator is the uid, in `<tmp>/hv-<uid>/hv.sock`; here it is the
// account SID, in `\\.\pipe\hv-<sid>`, which is exactly what docs/ROADMAP.md
// §2a specifies.
//
// The SID, not the username, because a username is mutable, localisable, and
// may contain characters the pipe namespace forbids, while a SID is a stable
// machine-unique token in a character set that is already pipe-safe.
func pipeNameFor(id string) string {
	return PipePrefix + "hv-" + sanitizePipeID(id)
}

// sanitizePipeID makes an identity string safe to paste into a pipe name.
//
// A backslash would create a *subdirectory* in the pipe namespace rather than a
// name, which is how a hostile-but-plausible identity string could redirect the
// endpoint; control characters and whitespace make unreadable diagnostics. Both
// collapse to '_'. An empty or wholly-unusable id becomes "default" rather than
// producing `\\.\pipe\hv-`, because a predictable name is easier to reason
// about than an edge case.
func sanitizePipeID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "default"
	}
	var b strings.Builder
	b.Grow(len(id))
	for _, r := range id {
		switch {
		case r == '\\' || r == '/' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|':
			b.WriteByte('_')
		case r < 0x20 || r == 0x7f:
			b.WriteByte('_')
		case r == ' ':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	// Win32 strips trailing dots and spaces from a path component, so an
	// identity ending in one would alias onto a different endpoint: `hv-x.`
	// and `hv-x` are the same pipe to the kernel. SIDs never end in a dot, but
	// the USERNAME fallback in defaultEndpoint is not a SID, so fold them here
	// rather than relying on the caller.
	out := strings.TrimRight(b.String(), ". ")
	if strings.Trim(out, "_") == "" {
		return "default"
	}
	// Leave room for the prefix and the "hv-" tag. Truncate on a rune
	// boundary: cutting mid-sequence would put invalid UTF-8 into a kernel
	// object name and into every diagnostic that prints it.
	if max := pipeNameMax - len(PipePrefix) - len("hv-") - 1; len(out) > max {
		for max > 0 && !utf8.RuneStart(out[max]) {
			max--
		}
		out = strings.TrimRight(out[:max], ". ")
		if strings.Trim(out, "_") == "" {
			return "default"
		}
	}
	return out
}

// validatePipeName rejects anything that is not a local named pipe before it
// reaches Win32. The point is that a caller cannot talk a transport into
// opening some other kind of object: `\\.\pipe\` is checked explicitly, a
// remote `\\host\pipe\` form is refused, and a name containing a further
// backslash (a pipe "directory") is refused.
func validatePipeName(name string) error {
	if name == "" {
		return fmt.Errorf("daemon: empty endpoint")
	}
	if len(name) > pipeNameMax {
		return fmt.Errorf("daemon: pipe name is %d bytes, over the %d-byte limit", len(name), pipeNameMax)
	}
	if !strings.EqualFold(name[:min(len(name), len(PipePrefix))], PipePrefix) {
		return fmt.Errorf("daemon: %q is not a local named pipe (want a %s prefix)", name, PipePrefix)
	}
	leaf := name[len(PipePrefix):]
	if leaf == "" {
		return fmt.Errorf("daemon: pipe name %q has no leaf", name)
	}
	if strings.ContainsAny(leaf, `\/`) {
		return fmt.Errorf("daemon: pipe name %q must not contain a path separator", name)
	}
	return nil
}

// controlPipeSDDL is the security descriptor hv asks the kernel to stamp on the
// control pipe, in SDDL form.
//
// THIS IS THE SECURITY-PARITY DECISION. The Unix side chmods the socket to
// 0600 inside a 0700 directory, because whoever can write to the control
// channel can type into the user's coding agents — approve a tool call, send a
// prompt, read the screen. A named pipe's equivalent knob is its DACL, and the
// *default* one go-winio would otherwise install (RtlDefaultNpAcl) grants
// read access far more widely than that. So hv never takes the default; it
// passes this descriptor explicitly, and transport_windows.go refuses to listen
// at all if it cannot build one.
//
// Reading the SDDL:
//
//	D:              this is the DACL
//	P               PROTECTED — no ACE is inherited from the namespace, so a
//	                permissive parent cannot widen us
//	(A;;GA;;;<sid>) ALLOW GENERIC_ALL to this one account
//	(A;;GA;;;SY)    ALLOW GENERIC_ALL to NT AUTHORITY\SYSTEM
//
// What is deliberately absent is the whole point: no WD (Everyone), no BU
// (Users), no AU (Authenticated Users), no AN (Anonymous), and — on purpose —
// no BA (Administrators). Administrators are not granted because they do not
// need a grant: an admin can take ownership of any object. Leaving them out of
// the DACL means the pipe is not quietly usable by every elevated process on a
// shared machine, while costing an admin who genuinely wants in nothing but an
// audited ownership change.
//
// No owner (O:) or group (G:) is specified: the creating process becomes the
// owner, which is what we want, and asserting an owner we are not entitled to
// set would fail the create for no benefit.
func controlPipeSDDL(ownerSID string) string {
	return "D:P(A;;GA;;;" + ownerSID + ")(A;;GA;;;" + wellKnownSystemSID + ")"
}

// forbiddenPipeTrustees are the SDDL aliases that must never appear in the
// control pipe's DACL. It is exported to no one; it exists so that the policy
// and the test that enforces it cannot drift apart, and so the Windows runtime
// test (transport_windows_test.go) can check a *live* pipe against the same
// list this file promises.
var forbiddenPipeTrustees = []string{
	"WD", // Everyone
	"BU", // BUILTIN\Users
	"AU", // Authenticated Users
	"AN", // Anonymous Logon
	"IU", // Interactive Users
	"NU", // Network
	"WR", // Write Restricted
	"RC", // Restricted Code
	"LW", // Low mandatory level
	"GU", // Domain Guests
	"DG", // Domain Guests (alt)
}

// Status and error codes that mean "somebody already holds this pipe name".
//
// These live here, with the rest of the policy, because of a bug the first
// version of this lane shipped: the *classification* is the part that can be
// silently wrong, and it is also the part that needs no Win32 to test.
//
// The trap is that go-winio's create path reports an NTSTATUS, not a Win32
// error. ListenPipe → makeServerPipeHandle wraps
// `ntCreateNamedPipeFile(...).Err()`, whose concrete type is
// [golang.org/x/sys/windows.NTStatus]: a uint32 with an Error method, no Is
// method, and no relation to syscall.Errno. An isPipeTaken written only against
// windows.ERROR_ACCESS_DENIED therefore matches *nothing* on the single path
// that matters — a racing daemon that wins FILE_CREATE after our probe dial
// came back empty — and Listen returns a raw NTSTATUS string where the
// [Transport] contract requires [ErrAlreadyRunning]. Both vocabularies are
// listed below, and the classifier is unit-tested on every platform.
//
// Mixing the two numbering spaces in one uint32 is safe and deliberate: every
// NTSTATUS error is >= 0xC0000000 and every Win32 error code here is a small
// integer, so no value can be read as the wrong kind.
const (
	// NTSTATUS, as reported by ntCreateNamedPipeFile.
	statusAccessDenied         uint32 = 0xC0000022 // existing pipe whose DACL excludes us
	statusObjectNameCollision  uint32 = 0xC0000035 // FILE_CREATE on a name that exists
	statusSharingViolation     uint32 = 0xC0000043
	statusInstanceNotAvailable uint32 = 0xC00000AB
	statusPipeNotAvailable     uint32 = 0xC00000AC
	statusPipeBusy             uint32 = 0xC00000AE

	// Win32, in case a future winio release maps the status before returning
	// it, or a non-NT path (SddlToSecurityDescriptor, LocalAlloc) fails.
	errorAccessDenied  uint32 = 5
	errorFileExists    uint32 = 80
	errorAlreadyExists uint32 = 183
	errorPipeBusy      uint32 = 231
)

// pipeNameTakenCode reports whether an NTSTATUS or Win32 code means the control
// pipe name is held by something else, in which case Listen owes its caller
// [ErrAlreadyRunning] rather than a raw platform error. Both "it exists" and
// "it exists and refuses us" count: the second is a pipe this account did not
// create, which is a refusal the user must see, not a name to bind over.
func pipeNameTakenCode(code uint32) bool {
	switch code {
	case statusAccessDenied,
		statusObjectNameCollision,
		statusSharingViolation,
		statusInstanceNotAvailable,
		statusPipeNotAvailable,
		statusPipeBusy,
		errorAccessDenied,
		errorFileExists,
		errorAlreadyExists,
		errorPipeBusy:
		return true
	}
	return false
}
