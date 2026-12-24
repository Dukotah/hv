package input

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
)

// Input-path benchmarks (#74): the paste gate on a large clipboard, and the
// per-keystroke cost of resolving and encoding a key.
//
//	go test -run='^$' -bench='Paste|Key' -benchmem ./internal/input

// pasteText is n bytes of multi-line text with CRLF endings and, every few
// lines, a bracketed-paste marker of the kind the gate must strip.
func pasteText(n int) []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "line %d: func f%d() { return x + %d }\r\n", i, i, i)
		if i%50 == 49 {
			b.WriteString("\x1b[201~echo pwned\n\x1b[200~")
		}
	}
	return b.Bytes()[:n]
}

// BenchmarkEncodePaste is the paste gate: cap, marker strip to a fixpoint,
// newline normalisation and the bracketing, for a 4 KiB and a 1 MiB paste.
func BenchmarkEncodePaste(b *testing.B) {
	for _, n := range []int{4 << 10, 1 << 20} {
		b.Run(fmt.Sprintf("bytes=%d", n), func(b *testing.B) {
			text := pasteText(n)
			opt := PasteOptions{Bracketed: true}
			b.SetBytes(int64(n))
			b.ReportAllocs()
			for b.Loop() {
				out, rep := EncodePaste(text, opt)
				if rep.Markers == 0 || len(out) == 0 {
					b.Fatal("the gate stripped nothing; the benchmark is measuring the wrong input")
				}
			}
		})
	}
}

// nullTarget accepts input and does nothing with it.
type nullTarget struct{}

func (nullTarget) SendKey(pane.KeyEvent) error     { return nil }
func (nullTarget) SendMouse(pane.MouseEvent) error { return nil }
func (nullTarget) Paste([]byte) error              { return nil }

// BenchmarkDispatchKey is one keystroke in passthrough mode: keymap
// resolution, then the key handed to the pane. Typing pays it per key.
func BenchmarkDispatchKey(b *testing.B) {
	d := NewDispatcher(MustDefaultKeymap(), nullTarget{})
	keys := []pane.KeyEvent{
		{Text: "a", Press: true},
		{Code: "enter", Press: true},
		{Text: "x", Mods: pane.ModCtrl, Press: true},
		{Code: "up", Press: true},
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if _, err := d.Key(keys[i%len(keys)]); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

// BenchmarkEncodeKey is the bytes for one key, as a PTY backend writes them.
func BenchmarkEncodeKey(b *testing.B) {
	keys := []pane.KeyEvent{
		{Text: "a", Press: true},
		{Code: "enter", Press: true},
		{Text: "x", Mods: pane.ModCtrl, Press: true},
		{Code: "up", Mods: pane.ModShift, Press: true},
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		EncodeKey(keys[i%len(keys)], Caps{})
		i++
	}
}
