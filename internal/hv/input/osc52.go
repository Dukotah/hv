package input

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// OSC 52 errors.
var (
	// ErrClipboardTooLarge is the documented refusal: hv will not emit an
	// unbounded OSC 52 payload. See [EncodeOSC52Set].
	ErrClipboardTooLarge = errors.New("input: clipboard payload exceeds the OSC 52 cap")
	// ErrOSC52Syntax is returned by [DecodeOSC52] for input that is not an
	// OSC 52 sequence.
	ErrOSC52Syntax = errors.New("input: not an OSC 52 sequence")
	// ErrClipboardSelection is returned for a selection character outside the
	// documented set.
	ErrClipboardSelection = errors.New("input: unknown OSC 52 selection")
)

// MaxClipboardBytes is the default cap on the DECODED clipboard payload.
//
// # The documented refusal
//
// OSC 52 is a clipboard WRITE primitive reachable by anything that can put
// bytes on a pane's output stream — including the agent, including whatever the
// agent just ran. The roadmap's mitigation for that is this cap plus an opt-out
// plus no read-back by default, and this constant is the cap.
//
// 64 KiB is chosen to be useful (a whole file of code copied out of a pane) and
// useless as a weapon: it is under the 100 KiB that terminals commonly truncate
// at, it cannot be used to make hv allocate without bound, and it cannot be
// used to push megabytes through hv's own terminal's escape parser. hv REFUSES
// over the cap rather than truncating, because a silently truncated clipboard
// is worse than a clipboard that did not change: the user pastes the first half
// of what they copied and does not find out until later.
//
// [ClipboardOptions].MaxBytes overrides it. A negative value means uncapped,
// which exists only because a user with a 10 MB paste and a local terminal has
// the right to shoot their own foot; it is never hv's default and is not
// reachable without setting it.
const MaxClipboardBytes = 64 << 10

// maxOSC52Slack is how much non-payload a sequence may carry: ESC ] 5 2 ;
// <selection> ; and the ST or BEL terminator, plus padding. 32 bytes is more
// than twice what any legal sequence needs.
const maxOSC52Slack = 32

// Clipboard selections. Source: xterm ctlseqs, "Operating System Commands",
// OSC 52: the parameter is zero or more of c (clipboard), p (primary),
// q (secondary), s (select), and 0-7 (cut buffers). An empty parameter means
// s0, which xterm maps onto the configured default.
const (
	ClipboardSystem    = "c"
	ClipboardPrimary   = "p"
	ClipboardSecondary = "q"
	ClipboardSelect    = "s"
)

// ClipboardOptions controls the OSC 52 encoders.
//
// The zero value is the shipped default: system clipboard, [MaxClipboardBytes]
// cap, ST terminator, writes allowed, reads NOT allowed.
type ClipboardOptions struct {
	// Selection is one of the Clipboard* constants, or "" for
	// [ClipboardSystem]. Cut buffers ("0".."7") are accepted but hv never
	// chooses one.
	Selection string

	// MaxBytes caps the decoded payload: 0 means [MaxClipboardBytes], negative
	// means uncapped. See [MaxClipboardBytes] for why the cap refuses rather
	// than truncates.
	MaxBytes int

	// BEL terminates the sequence with BEL (0x07) instead of ST (ESC \).
	// Both are legal (xterm accepts either); ST is correct and is the default,
	// BEL exists for the handful of terminals that only ever implemented BEL.
	BEL bool

	// AllowRead permits [EncodeOSC52Query]. Off by default: a query makes the
	// terminal send the user's clipboard INTO the pane, where the agent reads
	// it. That is a read of the user's clipboard by a program hv is supervising,
	// so it is opt-in per the roadmap's "no read-back by default".
	AllowRead bool
}

func (o ClipboardOptions) selection() (string, error) {
	s := o.Selection
	if s == "" {
		s = ClipboardSystem
	}
	if len(s) != 1 || !strings.Contains("cpqs01234567", s) {
		return "", fmt.Errorf("%w: %q", ErrClipboardSelection, o.Selection)
	}
	return s, nil
}

func (o ClipboardOptions) terminator() string {
	if o.BEL {
		return "\x07"
	}
	return "\x1b\\"
}

func (o ClipboardOptions) cap() int {
	if o.MaxBytes == 0 {
		return MaxClipboardBytes
	}
	return o.MaxBytes
}

// EncodeOSC52Set builds the sequence that sets the terminal's clipboard:
//
//	OSC 52 ; <selection> ; <base64 of data> ST
//
// Source: xterm ctlseqs, OSC 52 — "manipulate selection data", with the data
// base64-encoded (standard alphabet, padded) and "?" reserved for a query.
//
// It returns [ErrClipboardTooLarge] when the DECODED payload is over the cap.
// The cap is on the decoded length rather than the encoded length because the
// decoded length is what the user copied; see [MaxClipboardBytes].
func EncodeOSC52Set(data []byte, opt ClipboardOptions) ([]byte, error) {
	sel, err := opt.selection()
	if err != nil {
		return nil, err
	}
	if c := opt.cap(); c >= 0 && len(data) > c {
		return nil, fmt.Errorf("%w: %d bytes > %d", ErrClipboardTooLarge, len(data), c)
	}
	var b strings.Builder
	b.WriteString("\x1b]52;")
	b.WriteString(sel)
	b.WriteByte(';')
	b.WriteString(base64.StdEncoding.EncodeToString(data))
	b.WriteString(opt.terminator())
	return []byte(b.String()), nil
}

// EncodeOSC52Clear builds the sequence that empties the selection: an OSC 52
// set with an empty payload, which xterm documents as clearing it.
func EncodeOSC52Clear(opt ClipboardOptions) ([]byte, error) {
	return EncodeOSC52Set(nil, opt)
}

// EncodeOSC52Query builds the read request, OSC 52 ; <selection> ; ? ST.
//
// It returns an error unless [ClipboardOptions].AllowRead is set. The refusal is
// the point: see AllowRead.
func EncodeOSC52Query(opt ClipboardOptions) ([]byte, error) {
	sel, err := opt.selection()
	if err != nil {
		return nil, err
	}
	if !opt.AllowRead {
		return nil, fmt.Errorf("input: OSC 52 clipboard read refused: ClipboardOptions.AllowRead is false")
	}
	return []byte("\x1b]52;" + sel + ";?" + opt.terminator()), nil
}

// DecodeOSC52 parses an OSC 52 sequence: the selection, the decoded data, and
// whether it was a query ("?").
//
// hv decodes as well as encodes because a pane's program emits OSC 52 at hv,
// and hv must decide whether to honour it — which means parsing it, capping it,
// and refusing it, not forwarding bytes it has not looked at.
func DecodeOSC52(b []byte) (selection string, data []byte, query bool, err error) {
	s := string(b)
	const pfx = "\x1b]52;"
	if !strings.HasPrefix(s, pfx) {
		return "", nil, false, fmt.Errorf("%w: bad prefix", ErrOSC52Syntax)
	}
	body := s[len(pfx):]
	switch {
	case strings.HasSuffix(body, "\x1b\\"):
		body = body[:len(body)-2]
	case strings.HasSuffix(body, "\x07"):
		body = body[:len(body)-1]
	default:
		return "", nil, false, fmt.Errorf("%w: unterminated", ErrOSC52Syntax)
	}
	sel, payload, ok := strings.Cut(body, ";")
	if !ok {
		return "", nil, false, fmt.Errorf("%w: missing payload field", ErrOSC52Syntax)
	}
	if sel == "" {
		sel = ClipboardSelect // xterm: an empty parameter means s0.
	}
	if payload == "?" {
		return sel, nil, true, nil
	}
	dec, derr := base64.StdEncoding.DecodeString(payload)
	if derr != nil {
		return "", nil, false, fmt.Errorf("%w: %v", ErrOSC52Syntax, derr)
	}
	return sel, dec, false, nil
}

// AcceptOSC52 is the inbound policy: decode a sequence a pane emitted and
// decide whether hv honours it.
//
// It returns the data to put on the real clipboard, or an error. A query from
// inside a pane is ALWAYS refused here regardless of
// [ClipboardOptions].AllowRead, because AllowRead governs hv asking the user's
// terminal for the clipboard on the user's behalf — not the agent asking hv for
// it. Those are different trust directions and conflating them would hand the
// clipboard to whatever the agent ran.
func AcceptOSC52(b []byte, opt ClipboardOptions) (selection string, data []byte, err error) {
	// Refuse on the ENCODED length before decoding anything.
	//
	// This is not redundant with the decoded-length check below. The bytes here
	// came off a pane's output stream, which means a program the agent ran
	// chose them; decoding first would have hv base64-decode an attacker-sized
	// payload into a fresh allocation and only then refuse it, so a 400 MB
	// OSC 52 would cost ~700 MB of hv's memory to reject. [MaxClipboardBytes]
	// claims this cannot be used to make hv allocate without bound, and this
	// check is what makes that claim true. base64 is 4 bytes out per 3 in, so
	// the largest legal sequence is 4*ceil(cap/3) plus the fixed prefix,
	// selection, separator and terminator; maxOSC52Slack covers those with
	// room to spare rather than being exact, because the exact bound is only
	// interesting to within a few bytes and an off-by-one here would reject a
	// legal clipboard.
	if c := opt.cap(); c >= 0 && len(b) > 4*(c/3+1)+maxOSC52Slack {
		return "", nil, fmt.Errorf("%w: %d encoded bytes for a %d byte cap",
			ErrClipboardTooLarge, len(b), c)
	}
	sel, data, query, err := DecodeOSC52(b)
	if err != nil {
		return "", nil, err
	}
	if query {
		return "", nil, fmt.Errorf("input: OSC 52 read from inside a pane refused")
	}
	if c := opt.cap(); c >= 0 && len(data) > c {
		return "", nil, fmt.Errorf("%w: %d bytes > %d", ErrClipboardTooLarge, len(data), c)
	}
	return sel, data, nil
}
