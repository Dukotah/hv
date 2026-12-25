package input

import (
	"bytes"
	"io"
	"strings"
)

// Bracketed paste markers. Source: xterm ctlseqs, DECSET 2004 — when bracketed
// paste mode is set the terminal wraps pasted text in ESC [ 2 0 0 ~ and
// ESC [ 2 0 1 ~, so that the application can tell a paste from typing and
// therefore must NOT treat an embedded newline as a submit.
const (
	PasteStart = "\x1b[200~"
	PasteEnd   = "\x1b[201~"
)

// MaxPasteBytes is the default cap on one paste.
//
// 4 MiB is about 60k lines of code: far more than anybody pastes into an agent
// prompt on purpose, and small enough that a runaway clipboard cannot be turned
// into unbounded memory in the pane's writer. [PasteOptions].MaxBytes overrides
// it; zero means this default, and a negative value means uncapped, which a
// caller must choose explicitly.
const MaxPasteBytes = 4 << 20

// PasteOptions controls [EncodePaste].
//
// The zero value is the safe default: bracketed if the program asked for it,
// CRLF normalised, paste markers stripped from the payload, default size cap,
// escape sequences left alone.
type PasteOptions struct {
	// Bracketed is [Caps].BracketedPaste: whether the program set DECSET 2004.
	// It is passed explicitly rather than inferred, because only the pane's
	// backend knows, and guessing wrong is how a paste becomes N submits.
	Bracketed bool

	// MaxBytes caps the payload. 0 means [MaxPasteBytes]; negative means no
	// cap. Over the cap the payload is truncated on a rune boundary and
	// [PasteReport].Truncated is set — the paste is never silently dropped and
	// never silently split into two pastes.
	MaxBytes int

	// KeepCRLF leaves \r\n alone. By default \r\n and lone \r become \n,
	// because a pasted Windows file otherwise arrives in an agent prompt as
	// double-spaced text, and because \r inside a paste is the one byte most
	// likely to be read as a submit by a program that does not actually
	// implement 2004 correctly.
	KeepCRLF bool

	// StripControls removes every C0 control except tab and newline from the
	// payload. Off by default (pasted text with a form feed is still the text
	// the user meant to paste); on, it is the strictest setting hv offers for
	// pasting into an agent prompt.
	StripControls bool
}

// PasteReport says what [EncodePaste] had to do to the payload. It exists so
// the UI can tell the user "4 markers stripped, truncated at 4 MiB" instead of
// quietly changing what they pasted.
type PasteReport struct {
	// Markers is how many bracketed-paste markers were removed from the
	// payload. Anything above zero is either a nested paste or an injection
	// attempt; both are worth showing.
	Markers int
	// Controls is how many other control bytes were removed (only possible
	// with StripControls, plus NUL which is always removed).
	Controls int
	// Truncated reports that the payload hit the cap.
	Truncated bool
	// Bytes is the length of the payload after sanitising, excluding markers.
	Bytes int
}

// EncodePaste turns pasted text into the bytes to write to the pane's PTY.
//
// # THE GATE
//
// Zellij's native Windows port shipped with multi-line paste broken: each
// pasted line submitted separately (zellij#3865), which makes a multiplexer
// useless for agent work. ADR-001 made the opposite a permanent gate, and this
// function is where hv keeps it:
//
//   - Multi-line text produces ONE bracketed-paste sequence. One start marker,
//     the whole payload with its newlines intact, one end marker. Never N line
//     writes, never a marker per line.
//   - The result is returned as a single []byte so that the caller performs ONE
//     write; [WritePaste] is the helper that proves it, and
//     TestGateOneWriteOneSequence asserts the write count.
//
// # Guarding the payload
//
// Text that contains [PasteEnd] would, pasted verbatim, terminate its own
// paste: everything after the marker is then read as typed input, and a line
// ending in a newline is a submit. That is prompt injection into the agent by
// way of the clipboard, and it is reachable by anything that can put bytes on
// the clipboard. So both markers are REMOVED from the payload (not escaped —
// there is no escaping mechanism in DECSET 2004 to use), and the count is
// reported.
//
// NUL is also removed unconditionally: it cannot be typed, several terminals
// treat it as a string terminator, and no paste needs it.
//
// The strip runs to a FIXPOINT, and that is not belt-and-braces. Deleting a
// marker (or a NUL, or a stripped control byte) joins the bytes on either side
// of it, and those bytes can themselves spell a marker: "ESC[20" + ESC[200~ + "1~" strips to "ESC[201~", a live end
// marker that a single pass would hand straight to the pane. A single pass is
// therefore not a sanitiser, it is a marker ASSEMBLER, which is the injection
// this function exists to stop. Each pass that removes anything strictly
// shortens the payload, so the loop terminates.
//
// With Bracketed false the program never asked for 2004, so markers would be
// delivered as literal text. The payload is still sanitised, still capped, and
// still written once — but newlines in it WILL submit, because that is what the
// program asked for by not enabling 2004. Callers that must not submit should
// refuse to paste instead; see [PasteWillSubmit].
func EncodePaste(text []byte, opt PasteOptions) ([]byte, PasteReport) {
	payload, rep := sanitisePaste(text, opt)
	if !opt.Bracketed {
		return payload, rep
	}
	out := make([]byte, 0, len(payload)+len(PasteStart)+len(PasteEnd))
	out = append(out, PasteStart...)
	out = append(out, payload...)
	out = append(out, PasteEnd...)
	return out, rep
}

// PasteWillSubmit reports whether pasting this text would submit it: true when
// the program has not enabled bracketed paste and the text contains a line
// break. The pane UI uses it to warn before pasting 200 lines into a prompt
// that is about to send each one.
func PasteWillSubmit(text []byte, opt PasteOptions) bool {
	if opt.Bracketed {
		return false
	}
	return bytes.ContainsAny(text, "\r\n")
}

// sanitisePaste applies the cap, the marker strip, the newline normalisation
// and the optional control strip, in that order. The cap comes first so that a
// hostile 1 GiB clipboard is not scanned byte by byte before being rejected.
//
// The marker strip repeats until a pass finds nothing. See [EncodePaste] for
// why one pass is not enough.
func sanitisePaste(text []byte, opt PasteOptions) ([]byte, PasteReport) {
	var rep PasteReport

	max := opt.MaxBytes
	if max == 0 {
		max = MaxPasteBytes
	}
	if max > 0 && len(text) > max {
		text = text[:truncateAtRune(text, max)]
		rep.Truncated = true
	}

	out := text
	for {
		next, markers, controls := stripPass(out, opt)
		rep.Markers += markers
		rep.Controls += controls
		out = next
		if markers == 0 && controls == 0 {
			// Any removal can join the bytes either side of it into a new
			// marker, a control byte's as much as a marker's: "ESC[20" NUL
			// "0~" loses its NUL and becomes ESC[200~. So only a pass that
			// removed nothing at all is the fixpoint. (An earlier version
			// stopped at the first pass with no MARKERS, on the belief that a
			// control removal could not assemble one, and handed that ESC[200~
			// to the pane; found by FuzzEncodePaste.)
			break
		}
		// Controls are stripped on the first pass already; later passes only
		// have to re-scan for markers the joins created.
		opt.StripControls = false
	}

	if !opt.KeepCRLF {
		out = normaliseNewlines(out)
	}
	rep.Bytes = len(out)
	return out, rep
}

// stripPass removes paste markers, NUL and (optionally) other C0 controls in
// one left-to-right pass, returning the result and the counts.
func stripPass(text []byte, opt PasteOptions) (out []byte, markers, controls int) {
	out = make([]byte, 0, len(text))
	for i := 0; i < len(text); {
		b := text[i]
		if b == PasteStart[0] && hasPrefixAt(text, i, PasteStart) {
			markers++
			i += len(PasteStart)
			continue
		}
		if b == PasteEnd[0] && hasPrefixAt(text, i, PasteEnd) {
			markers++
			i += len(PasteEnd)
			continue
		}
		switch {
		case b == 0x00:
			controls++
			i++
			continue
		case opt.StripControls && b < 0x20 && b != '\t' && b != '\n' && b != '\r':
			controls++
			i++
			continue
		}
		out = append(out, b)
		i++
	}
	return out, markers, controls
}

// hasPrefixAt is bytes.HasPrefix on a suffix without allocating the suffix.
func hasPrefixAt(b []byte, i int, s string) bool {
	return len(b)-i >= len(s) && string(b[i:i+len(s)]) == s
}

// normaliseNewlines folds \r\n and lone \r onto \n. See
// [PasteOptions].KeepCRLF for why.
func normaliseNewlines(b []byte) []byte {
	if !bytes.ContainsRune(b, '\r') {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == '\r' {
			if i+1 < len(b) && b[i+1] == '\n' {
				continue // let the \n through on the next iteration
			}
			out = append(out, '\n')
			continue
		}
		out = append(out, b[i])
	}
	return out
}

// truncateAtRune returns the largest length <= max that does not split a UTF-8
// sequence. Splitting one would hand the pane half a rune, which renders as a
// replacement character inside the user's pasted text.
func truncateAtRune(b []byte, max int) int {
	if max >= len(b) {
		return len(b)
	}
	// A UTF-8 sequence is at most 4 bytes, so walking back at most 3
	// continuation bytes is enough.
	for i := 0; i < 4 && max-i > 0; i++ {
		if b[max-i]&0xc0 != 0x80 {
			return max - i
		}
	}
	return max
}

// WritePaste encodes and writes a paste in exactly one Write call.
//
// The single write is the point, not a convenience: it is what makes the gate
// an assertion. A caller that encodes and then writes line by line has
// reintroduced zellij#3865 no matter what [EncodePaste] returned.
func WritePaste(w io.Writer, text []byte, opt PasteOptions) (PasteReport, error) {
	b, rep := EncodePaste(text, opt)
	if len(b) == 0 {
		return rep, nil
	}
	_, err := w.Write(b)
	return rep, err
}

// Lines counts the line breaks in a payload. Used by the UI's "pasted 37
// lines" confirmation, and by the gate test to assert that N lines still
// produced one sequence.
func Lines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	return strings.Count(string(b), "\n") + 1
}
