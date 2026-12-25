package record

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// FuzzPlay feeds arbitrary bytes to the cast decoder and player (`hv replay`
// opens files from anywhere). Properties: it returns, with an error or
// without, and never panics; with a clock that never waits it writes no more
// than the input holds once decoded.
//
//	go test -run='^$' -fuzz='^FuzzPlay$' -fuzztime=60s ./internal/record
func FuzzPlay(f *testing.F) {
	f.Add([]byte(sample))
	f.Add([]byte(`{"version": 2, "width": 1, "height": 1, "idle_time_limit": -5}` + "\n[0, \"o\", \"\\u001b[0m\"]\n"))
	f.Add([]byte(`{"version": 2, "width": 80, "height": 24}` + "\n\n[1e9, \"r\", \"1x1\"]\n[\"x\", 1, 2]\n"))
	f.Add([]byte("{}\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		var out bytes.Buffer
		_, _ = Play(context.Background(), bytes.NewReader(in), &out, PlayOptions{Speed: MaxSpeed, Clock: &fakeClock{}})
		// A JSON string decodes to at most three bytes per input byte (an
		// invalid byte becomes U+FFFD).
		if out.Len() > 3*len(in) {
			t.Fatalf("played %d bytes from %d bytes of input", out.Len(), len(in))
		}
	})
}

// FuzzWriterRoundTrip writes arbitrary output, split at an arbitrary point
// (often inside a UTF-8 sequence), and checks that the file is valid
// asciicast v2 and that valid UTF-8 plays back unchanged.
//
//	go test -run='^$' -fuzz='^FuzzWriterRoundTrip$' -fuzztime=60s ./internal/record
func FuzzWriterRoundTrip(f *testing.F) {
	f.Add([]byte("hello \u2500 world"), uint(7))
	f.Add([]byte("\x1b[31m\xe2\x9c\x93\x1b[0m"), uint(6))
	f.Add([]byte{0xff, 0xe2, 0x86}, uint(1))
	f.Fuzz(func(t *testing.T, data []byte, cut uint) {
		at := int(cut % uint(len(data)+1))
		var file bytes.Buffer
		w, err := NewWriter(&file, Header{Width: 80, Height: 24}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Output(0, data[:at]); err != nil {
			t.Fatal(err)
		}
		if err := w.Output(time.Millisecond, data[at:]); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(time.Second); err != nil {
			t.Fatal(err)
		}
		if file.Len() > 0 {
			checkCast(t, file.Bytes())
		}
		var out strings.Builder
		if _, err := Play(context.Background(), &file, &out, PlayOptions{Clock: &fakeClock{}}); err != nil {
			t.Fatalf("the writer's own file did not play: %v", err)
		}
		if utf8.Valid(data) && out.String() != string(data) {
			t.Fatalf("played %q, wrote %q", out.String(), data)
		}
	})
}
