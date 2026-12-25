package record

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"
	"unicode/utf8"
)

// Version is the asciicast format version hv writes and plays.
const Version = 2

// Event codes of asciicast v2 (docs.asciinema.org/manual/asciicast/v2/).
const (
	CodeOutput = "o" // data printed to the terminal
	CodeInput  = "i" // data typed into it; hv never records input
	CodeMarker = "m" // a marker, whose data is its label
	CodeResize = "r" // the terminal was resized to "COLSxROWS"
)

// Header is an asciicast v2 header: the first line of the file.
type Header struct {
	Version int `json:"version"`
	Width   int `json:"width"`
	Height  int `json:"height"`
	// Timestamp is when the recording started, in Unix seconds.
	Timestamp     int64             `json:"timestamp,omitempty"`
	IdleTimeLimit float64           `json:"idle_time_limit,omitempty"`
	Command       string            `json:"command,omitempty"`
	Title         string            `json:"title,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
}

// ErrLimit is returned by a [Writer] once the file has reached its size
// limit. The writer has already written a marker saying so; nothing more is
// written.
var ErrLimit = errors.New("record: size limit reached")

// limitMarkerReserve is room kept under the size limit for the marker that
// says the limit was reached, so the file ends with the reason it ended.
const limitMarkerReserve = 256

// Writer writes one asciicast v2 stream. It buffers, and writes the buffer
// out on [Writer.Flush]; the recorder flushes whenever it has nothing queued,
// so a crash loses at most what was in flight.
//
// Not safe for concurrent use: one recorder goroutine owns it.
type Writer struct {
	w     *bufio.Writer
	max   int64 // 0 means no limit
	n     int64 // bytes written, header included
	last  time.Duration
	carry []byte // the start of a UTF-8 sequence split across two chunks
	buf   bytes.Buffer
	enc   *json.Encoder
	done  bool
}

// NewWriter writes h (Version is set to 2) and returns a writer for the
// events after it. max bounds the file's size in bytes; 0 means no bound.
func NewWriter(w io.Writer, h Header, max int64) (*Writer, error) {
	h.Version = Version
	if h.Width <= 0 || h.Height <= 0 {
		return nil, fmt.Errorf("record: header needs a size, got %dx%d", h.Width, h.Height)
	}
	cw := &Writer{w: bufio.NewWriterSize(w, 64<<10), max: max}
	cw.enc = json.NewEncoder(&cw.buf)
	cw.enc.SetEscapeHTML(false)
	if err := cw.enc.Encode(h); err != nil {
		return nil, err
	}
	if err := cw.emit(); err != nil {
		return nil, err
	}
	return cw, nil
}

// Size is how many bytes have been written so far, header included.
func (cw *Writer) Size() int64 { return cw.n }

// Output records bytes the program printed, at t since the start.
//
// asciicast stores output as a JSON string, which is UTF-8. A PTY read can end
// in the middle of a multi-byte character, so an incomplete sequence at the
// end of b is held back and prefixed to the next chunk rather than written as
// two replacement characters. Bytes that are not UTF-8 at all are written as
// U+FFFD, as asciinema's own recorder does.
func (cw *Writer) Output(t time.Duration, b []byte) error {
	if len(cw.carry) > 0 {
		b = append(cw.carry, b...)
		cw.carry = nil
	}
	b, rest := splitUTF8(b)
	if len(rest) > 0 {
		cw.carry = append([]byte(nil), rest...)
	}
	if len(b) == 0 {
		return nil
	}
	return cw.event(t, CodeOutput, string(b))
}

// Resize records that the terminal became cols x rows at t.
func (cw *Writer) Resize(t time.Duration, cols, rows int) error {
	return cw.event(t, CodeResize, strconv.Itoa(cols)+"x"+strconv.Itoa(rows))
}

// Marker records a marker labelled label at t.
func (cw *Writer) Marker(t time.Duration, label string) error {
	return cw.event(t, CodeMarker, label)
}

// Flush writes what is buffered to the underlying writer.
func (cw *Writer) Flush() error { return cw.w.Flush() }

// Close writes any held-back partial character (as U+FFFD) and flushes. It
// does not close the underlying writer.
func (cw *Writer) Close(t time.Duration) error {
	var err error
	if len(cw.carry) > 0 && !cw.done {
		rest := cw.carry
		cw.carry = nil
		err = cw.event(t, CodeOutput, string(rest))
	}
	if ferr := cw.Flush(); err == nil {
		err = ferr
	}
	return err
}

// event writes one event line: [time, code, data].
func (cw *Writer) event(t time.Duration, code, data string) error {
	if cw.done {
		return ErrLimit
	}
	// Times never go backwards: a player sleeps for the difference.
	if t < cw.last {
		t = cw.last
	}
	cw.line(t, code, data)
	if cw.max > 0 && cw.n+int64(cw.buf.Len()) > cw.max-limitMarkerReserve {
		cw.buf.Reset()
		cw.done = true
		cw.line(cw.last, CodeMarker, fmt.Sprintf("hv: recording stopped at its size limit (%d bytes)", cw.max))
		if err := cw.emit(); err != nil {
			return err
		}
		return ErrLimit
	}
	cw.last = t
	return cw.emit()
}

func (cw *Writer) line(t time.Duration, code, data string) {
	cw.buf.WriteByte('[')
	cw.buf.WriteString(strconv.FormatFloat(t.Seconds(), 'f', 6, 64))
	cw.buf.WriteString(`, "`)
	cw.buf.WriteString(code)
	cw.buf.WriteString(`", `)
	_ = cw.enc.Encode(data) // a string always encodes; Encode adds the newline
	b := cw.buf.Bytes()
	if n := len(b); n > 0 && b[n-1] == '\n' {
		cw.buf.Truncate(n - 1)
	}
	cw.buf.WriteString("]\n")
}

// emit moves the encoded line into the buffered writer.
func (cw *Writer) emit() error {
	n, err := cw.w.Write(cw.buf.Bytes())
	cw.n += int64(n)
	cw.buf.Reset()
	return err
}

// splitUTF8 splits b into what ends on a character boundary and a trailing,
// incomplete UTF-8 sequence (at most three bytes), which is held back.
func splitUTF8(b []byte) (complete, rest []byte) {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax+1; i-- {
		c := b[i]
		if c < utf8.RuneSelf {
			return b, nil
		}
		if utf8.RuneStart(c) {
			if utf8.FullRune(b[i:]) {
				return b, nil
			}
			return b[:i], b[i:]
		}
	}
	return b, nil
}
