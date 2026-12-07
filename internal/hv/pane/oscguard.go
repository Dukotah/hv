package pane

import (
	"bytes"
	"unicode/utf8"
)

// oscGuard stands between a program's output and the emulator, and exists for
// one byte: 0x9C.
//
// 0x9C is the 8-bit String Terminator, and x/ansi's parser ends an OSC string
// on it wherever it appears. But 0x9C is also an ordinary UTF-8 continuation
// byte, and Claude Code sets its window title to "✳ Claude Code" — U+2733,
// encoded E2 9C B3. So the parser read the title as one broken byte, ended the
// string there, and printed the rest (" Claude Code") into the pane as text,
// on top of whatever the agent had drawn. Every hv pane running Claude Code
// showed a "�" title and a stray "Claude Code" over its prompt line.
//
// The guard reads OSC strings with UTF-8 in mind: a 0x9C that is the
// continuation of a multi-byte character is text, not a terminator. A string
// with no such byte is forwarded untouched, so the emulator keeps handling
// everything it handled before. One that has it is either a title — delivered
// straight to the title callback, which is all the emulator would have done
// with it — or is forwarded with the offending characters replaced, so nothing
// the parser sees can end the string early.
//
// It is a streaming filter: a sequence may be split across writes at any byte,
// and the state survives between calls.
type oscGuard struct {
	state guardState
	buf   []byte // OSC payload collected so far (without the introducer)
	need  int    // UTF-8 continuation bytes still expected
	out   []byte // reused output buffer
}

type guardState uint8

const (
	guardGround  guardState = iota
	guardEsc                // saw ESC, deciding
	guardOSC                // inside an OSC payload, buffering
	guardOSCEsc             // saw ESC inside a buffered OSC payload
	guardPass               // inside an oversized OSC, forwarding as-is
	guardPassEsc            // saw ESC inside a forwarded OSC
)

// guardMax bounds the buffered payload. An OSC 52 clipboard write can be large;
// past this the guard stops buffering and forwards, because holding megabytes
// to protect a title is the wrong trade.
const guardMax = 64 << 10

const (
	bEsc = 0x1b
	bBel = 0x07
	bST  = 0x9c
	bCan = 0x18
	bSub = 0x1a
)

// filter returns the bytes to hand the emulator for p. The result is only valid
// until the next call. title is called for a title the guard had to deliver
// itself.
func (g *oscGuard) filter(p []byte, title func(string)) []byte {
	// The common case by a wide margin: no escape in flight and none in p.
	if g.state == guardGround && bytes.IndexByte(p, bEsc) < 0 {
		return p
	}
	out := g.out[:0]
	for _, c := range p {
		switch g.state {
		case guardGround:
			if c == bEsc {
				g.state = guardEsc
			} else {
				out = append(out, c)
			}

		case guardEsc:
			switch c {
			case ']':
				g.state, g.buf, g.need = guardOSC, g.buf[:0], 0
			case bEsc:
				out = append(out, bEsc) // the first ESC is spent; this one is pending
			default:
				out = append(out, bEsc, c)
				g.state = guardGround
			}

		case guardOSC:
			if g.need > 0 && c >= 0x80 && c <= 0xbf {
				g.buf = append(g.buf, c)
				g.need--
				continue
			}
			g.need = 0
			switch {
			case c == bBel:
				out = g.finish(out, []byte{bBel}, title)
			case c == bST:
				out = g.finish(out, []byte{bST}, title)
			case c == bEsc:
				g.state = guardOSCEsc
			case c == bCan || c == bSub:
				// Cancelled: let the parser see it cancelled, exactly as sent.
				out = append(append(append(out, bEsc, ']'), g.buf...), c)
				g.state = guardGround
			default:
				switch {
				case c >= 0xc2 && c <= 0xdf:
					g.need = 1
				case c >= 0xe0 && c <= 0xef:
					g.need = 2
				case c >= 0xf0 && c <= 0xf4:
					g.need = 3
				}
				g.buf = append(g.buf, c)
				if len(g.buf) > guardMax {
					out = append(append(out, bEsc, ']'), g.buf...)
					g.state = guardPass
				}
			}

		case guardOSCEsc:
			if c == '\\' {
				out = g.finish(out, []byte{bEsc, '\\'}, title)
				continue
			}
			// ESC not followed by a backslash aborts the string and starts a
			// new sequence. Hand over what was collected and re-decide on c.
			out = append(append(out, bEsc, ']'), g.buf...)
			switch c {
			case ']':
				out = append(out, bEsc) // terminate the old string for the parser
				g.state, g.buf, g.need = guardOSC, g.buf[:0], 0
			case bEsc:
				out = append(out, bEsc)
				g.state = guardEsc
			default:
				out = append(out, bEsc, c)
				g.state = guardGround
			}

		case guardPass:
			out = append(out, c)
			switch c {
			case bBel, bCan, bSub:
				g.state = guardGround
			case bEsc:
				g.state = guardPassEsc
			}

		case guardPassEsc:
			out = append(out, c)
			if c == bEsc {
				continue
			}
			g.state = guardGround
		}
	}
	g.out = out
	return out
}

// finish ends a buffered OSC string and decides what the emulator gets.
func (g *oscGuard) finish(out, term []byte, title func(string)) []byte {
	g.state = guardGround
	payload := g.buf
	if bytes.IndexByte(payload, bST) < 0 {
		out = append(append(out, bEsc, ']'), payload...)
		return append(out, term...)
	}
	// The payload carries a 0x9C the parser would stop on.
	if cmd, rest, ok := bytes.Cut(payload, []byte{';'}); ok {
		switch string(cmd) {
		case "0", "2":
			if title != nil {
				title(string(bytes.ToValidUTF8(rest, []byte("�"))))
			}
			return out
		case "1":
			return out // icon name: nothing in hv shows it
		}
	}
	// Anything else: keep the sequence, lose only the characters that cannot
	// pass through this parser.
	out = append(out, bEsc, ']')
	for len(payload) > 0 {
		r, size := utf8.DecodeRune(payload)
		if bytes.IndexByte(payload[:size], bST) >= 0 || (r == utf8.RuneError && size == 1) {
			out = append(out, '?')
		} else {
			out = append(out, payload[:size]...)
		}
		payload = payload[size:]
	}
	return append(out, term...)
}
