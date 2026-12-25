package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Fuzz targets for the control channel (issue #73). Every byte here arrives
// from a local socket, so a frame is untrusted input: decoding one must end in
// an error or a value, never a panic, a hang or an unbounded allocation.
//
// Run one locally with, for example:
//
//	go test -run='^$' -fuzz='^FuzzDecoder$' -fuzztime=60s ./internal/daemon

// sortedVerbs is the verb table in a fixed order, so a fuzz input's verb byte
// picks the same verb on every run and a saved crasher replays.
func sortedVerbs() []Verb {
	vs := make([]Verb, 0, len(Verbs))
	for v := range Verbs {
		vs = append(vs, v)
	}
	sort.Slice(vs, func(i, j int) bool { return vs[i] < vs[j] })
	return vs
}

// seedFrames is one well-formed request line per verb, from the round-trip
// samples, plus the handshake a real client sends first.
func seedFrames(t testing.TB) [][]byte {
	var out [][]byte
	for v, req := range sampleRequests() {
		raw, err := MarshalPayload(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(&Frame{Proto: ProtoVersion, Type: FrameRequest, ID: "1", Verb: v, Payload: raw})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, append(b, '\n'))
	}
	return out
}

// FuzzDecoder feeds arbitrary bytes to the frame decoder, as the daemon's
// connection loop does. Properties:
//   - it terminates: a stream of n bytes yields at most n frames, then an error;
//   - every frame it returns re-encodes, and the re-encoding decodes to a frame
//     that encodes to the same bytes (the encoder is a fixpoint after one pass);
//   - a payload that decoded as part of a frame also decodes into every verb's
//     request type without panicking.
func FuzzDecoder(f *testing.F) {
	frames := seedFrames(f)
	for _, b := range frames {
		f.Add(b)
	}
	f.Add(bytes.Join(frames, nil))
	f.Add([]byte("\n\n  \r\n"))
	f.Add([]byte(`{"proto":1,"type":"request","id":"x","verb":"hello","payload":{"proto":1}}`)) // no newline
	f.Add([]byte(`{"proto":1,"type":"request","payload":null}` + "\n"))
	f.Add([]byte(`{"proto":1,"type":"event","event":"pane.output","payload":{"data":"AAEC"}}` + "\n"))
	f.Add([]byte(`{"proto":"1"}` + "\n" + `[` + "\n"))
	f.Add([]byte("{\"id\":\"\xff\xfe\"}\n"))

	verbs := sortedVerbs()
	f.Fuzz(func(t *testing.T, data []byte) {
		dec := NewDecoder(bytes.NewReader(data))
		for n := 0; ; n++ {
			if n > len(data) {
				t.Fatalf("decoder returned %d frames from %d bytes", n, len(data))
			}
			fr, err := dec.Decode()
			if err != nil {
				if fr != nil {
					t.Fatalf("Decode returned a frame AND an error: %v", err)
				}
				return
			}
			var buf bytes.Buffer
			if err := NewEncoder(&buf).Encode(fr); err != nil {
				// A frame the decoder accepted is at most MaxFrameBytes of
				// JSON, and re-encoding cannot grow it past the cap by more
				// than the escaping of invalid UTF-8, so this is a bug unless
				// it is that cap.
				if errors.Is(err, ErrFrameTooLarge) {
					continue
				}
				t.Fatalf("re-encoding a decoded frame failed: %v", err)
			}
			again, err := NewDecoder(bytes.NewReader(buf.Bytes())).Decode()
			if err != nil {
				t.Fatalf("a re-encoded frame does not decode: %v\n%s", err, buf.Bytes())
			}
			var buf2 bytes.Buffer
			if err := NewEncoder(&buf2).Encode(again); err != nil {
				t.Fatalf("second encode: %v", err)
			}
			if !bytes.Equal(buf.Bytes(), buf2.Bytes()) {
				t.Fatalf("encoding is not stable:\n%s\n%s", buf.Bytes(), buf2.Bytes())
			}
			for _, v := range verbs {
				_ = UnmarshalPayload(fr.Payload, Verbs[v].NewRequest())
			}
		}
	})
}

// FuzzUnmarshalPayload decodes arbitrary bytes as the payload of one verb, in
// both directions (a request is what the daemon reads; a response is what a
// client reads). Properties: no panic, and a payload that decodes re-marshals
// to JSON that decodes again to the same re-marshalled bytes.
func FuzzUnmarshalPayload(f *testing.F) {
	verbs := sortedVerbs()
	for i, v := range verbs {
		req, _ := MarshalPayload(sampleRequests()[v])
		f.Add(uint8(i), false, []byte(req))
		resp, _ := MarshalPayload(sampleResponses()[v])
		f.Add(uint8(i), true, []byte(resp))
	}
	f.Add(uint8(0), false, []byte(`null`))
	f.Add(uint8(1), false, []byte(`{"cols":-1,"rows":1e309}`))
	f.Add(uint8(2), true, []byte(`{"session":{"panes":[{"createdAt":"not a time"}]}}`))

	f.Fuzz(func(t *testing.T, which uint8, response bool, raw []byte) {
		spec := Verbs[verbs[int(which)%len(verbs)]]
		mk := spec.NewRequest
		if response {
			mk = spec.NewResponse
		}
		v := mk()
		if err := UnmarshalPayload(raw, v); err != nil {
			return
		}
		b, err := MarshalPayload(v)
		if err != nil {
			// time.Time refuses to marshal a year outside [0,9999], which a
			// decoded RFC 3339 string cannot produce; anything else is a bug.
			if strings.Contains(err.Error(), "year outside of range") {
				return
			}
			t.Fatalf("re-marshal of a decoded payload failed: %v", err)
		}
		w := mk()
		if err := UnmarshalPayload(b, w); err != nil {
			t.Fatalf("re-marshalled payload does not decode: %v\n%s", err, b)
		}
		b2, err := MarshalPayload(w)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b, b2) {
			t.Fatalf("payload is not stable after one round trip:\n%s\n%s", b, b2)
		}
	})
}

// sizeWatch wraps a Manager and records the largest viewport any handler asked
// it for. The fake manager allocates nothing per cell, but the real one sizes a
// terminal emulator from these numbers, so they are an allocation request made
// on a client's say-so.
type sizeWatch struct {
	session.Manager
	mu      sync.Mutex
	maxCols int
	maxRows int
}

func (w *sizeWatch) see(cols, rows int) {
	w.mu.Lock()
	w.maxCols, w.maxRows = max(w.maxCols, cols), max(w.maxRows, rows)
	w.mu.Unlock()
}

func (w *sizeWatch) Create(ctx context.Context, spec session.CreateSpec) (session.Info, error) {
	w.see(spec.Cols, spec.Rows)
	return w.Manager.Create(ctx, spec)
}

func (w *sizeWatch) Resize(ctx context.Context, id session.ID, client string, cols, rows int) error {
	w.see(cols, rows)
	return w.Manager.Resize(ctx, id, client, cols, rows)
}

// fuzzableVerbs are the manager-backed verbs a single request can drive to
// completion. Attach is left out because it starts goroutines that outlive the
// call by design, and upgrade/shutdown act on the process itself.
var fuzzableVerbs = []Verb{
	VerbSessionCreate, VerbSessionList, VerbSessionKill,
	VerbPaneCreate, VerbPaneWrite, VerbPaneInput, VerbPaneResize, VerbPaneClose,
	VerbPaneFocus, VerbPaneZoom, VerbSplitRatio, VerbDetach, VerbSnapshotFetch,
}

// FuzzManagerHandlers sends one arbitrary payload to one manager-backed verb on
// a daemon whose manager holds a single session with one pane ("s1"/"p2"), as a
// connected client would. Properties:
//   - no handler panics (dispatch would recover, but a panic is still a bug);
//   - a refusal is a protocol *Error, which is what reaches the client;
//   - the manager is never asked for a viewport larger than
//     [pane.MaxDimension] in either direction.
func FuzzManagerHandlers(f *testing.F) {
	idx := map[Verb]int{}
	for i, v := range fuzzableVerbs {
		idx[v] = i
	}
	reqs := sampleRequests()
	for _, v := range fuzzableVerbs {
		raw, _ := MarshalPayload(reqs[v])
		f.Add(uint8(idx[v]), []byte(raw))
	}
	f.Add(uint8(idx[VerbPaneResize]), []byte(`{"sessionId":"s1","paneId":"p2","cols":100000,"rows":100000}`))
	f.Add(uint8(idx[VerbSessionCreate]), []byte(`{"name":"x","cols":2147483647,"rows":3}`))
	f.Add(uint8(idx[VerbPaneWrite]), []byte(`{"sessionId":"s1","paneId":"p2","data":"G1syMDB+","bracketed":false}`))
	f.Add(uint8(idx[VerbSplitRatio]), []byte(`{"sessionId":"s1","splitId":"@1","ratio":-1e308}`))

	f.Fuzz(func(t *testing.T, which uint8, payload []byte) {
		fake := newFakeManager()
		w := &sizeWatch{Manager: fake}
		srv := NewServer(ServerOptions{Logger: quietLogger(), Manager: w})
		if _, err := fake.Create(context.Background(), session.CreateSpec{Name: "s", First: &session.PaneSpec{}}); err != nil {
			t.Fatal(err)
		}
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		go func() { _, _ = io.Copy(io.Discard, b) }()
		conn := &Conn{ID: "fuzz", srv: srv, raw: a, enc: NewEncoder(a), done: make(chan struct{}), attached: map[string]string{}}
		conn.hello = &HelloRequest{Proto: ProtoVersion}

		v := fuzzableVerbs[int(which)%len(fuzzableVerbs)]
		h := srv.handlers[v]
		if h == nil {
			t.Fatalf("no handler for %s", v)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, err := h(ctx, conn, json.RawMessage(payload))
		if err != nil {
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("%s refused with %T (%v), not a protocol error", v, err, err)
			}
		}
		if w.maxCols > pane.MaxDimension || w.maxRows > pane.MaxDimension {
			t.Fatalf("%s handed the manager a %dx%d viewport (cap %d)", v, w.maxCols, w.maxRows, pane.MaxDimension)
		}
	})
}
