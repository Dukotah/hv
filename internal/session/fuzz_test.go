package session

import (
	"bytes"
	"testing"

	"github.com/Dukotah/hv/internal/layout"
)

// FuzzDecodeHandoff feeds arbitrary bytes to the upgrade handoff decoder
// (issue #73). The handoff crosses an exec from an hv build that may be older
// or newer than this one. Properties, for every handoff that decodes: each
// session's layout is a valid layout document, and the handoff re-encodes to
// bytes that decode and re-encode to themselves.
//
//	go test -run='^$' -fuzz='^FuzzDecodeHandoff$' -fuzztime=60s ./internal/session
func FuzzDecodeHandoff(f *testing.F) {
	lay, err := layout.NewSet("main", layout.DefaultConstraints).Encode()
	if err != nil {
		f.Fatal(err)
	}
	h := &Handoff{PID: 42, Sessions: []HandoffSession{{ID: "s1", Name: "work", Layout: lay, Panes: []HandoffPane{{ID: "p1", Command: []string{"claude"}, Cols: 80, Rows: 24, MasterFD: 3, SlaveFD: 4}}}}}
	b, err := EncodeHandoff(h)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add([]byte(`{"v":1}`))
	f.Add([]byte(`{"v":2,"sessions":[{}]}`))
	f.Add([]byte(`{"v":1,"sessions":[{"id":"s","layout":null}]}`))
	f.Add([]byte(`{"v":1,"sessions":[{"id":"s","layout":{"v":1}}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		h, err := DecodeHandoff(b)
		if err != nil {
			if h != nil {
				t.Fatal("DecodeHandoff returned a handoff AND an error")
			}
			return
		}
		for _, s := range h.Sessions {
			if _, err := layout.Decode(s.Layout); err != nil {
				t.Fatalf("an accepted handoff carries a bad layout for %s: %v", s.ID, err)
			}
		}
		enc, err := EncodeHandoff(h)
		if err != nil {
			t.Fatalf("re-encode: %v", err)
		}
		h2, err := DecodeHandoff(enc)
		if err != nil {
			t.Fatalf("a re-encoded handoff does not decode: %v\n%s", err, enc)
		}
		enc2, err := EncodeHandoff(h2)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(enc, enc2) {
			t.Fatalf("handoff encoding is not stable:\n%s\n%s", enc, enc2)
		}
	})
}
