package record

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
)

var resizeData = regexp.MustCompile(`^[1-9][0-9]*x[1-9][0-9]*$`)

// castLine is one decoded line of a cast file, for assertions.
type castLine struct {
	Time float64
	Code string
	Data string
}

// checkCast validates b against the asciicast v2 spec
// (docs.asciinema.org/manual/asciicast/v2/) independently of [Decoder]: a
// header object with version 2 and an integer width and height, then one
// three-element array per line whose time is a non-negative number that never
// decreases, whose code is one of the four the spec defines, and whose data
// is a string ("COLSxROWS" for a resize). It returns the header and events.
func checkCast(t *testing.T, b []byte) (map[string]any, []castLine) {
	t.Helper()
	if !bytes.HasSuffix(b, []byte("\n")) {
		t.Fatalf("cast does not end in a newline: %q", tail(b))
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, MaxLine)
	if !sc.Scan() {
		t.Fatal("cast has no header line")
	}
	var h map[string]any
	dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
	dec.UseNumber()
	if err := dec.Decode(&h); err != nil {
		t.Fatalf("header is not a JSON object: %v: %s", err, sc.Bytes())
	}
	if v, _ := h["version"].(json.Number); v.String() != "2" {
		t.Fatalf("header version = %v, want 2", h["version"])
	}
	for _, k := range []string{"width", "height"} {
		n, ok := h[k].(json.Number)
		if _, err := n.Int64(); !ok || err != nil {
			t.Fatalf("header %s = %v, want an integer", k, h[k])
		}
	}
	if ts, ok := h["timestamp"]; ok {
		if _, err := ts.(json.Number).Int64(); err != nil {
			t.Fatalf("header timestamp = %v, want an integer", ts)
		}
	}
	var out []castLine
	last := -1.0
	for n := 2; sc.Scan(); n++ {
		var raw []json.RawMessage
		if err := json.Unmarshal(sc.Bytes(), &raw); err != nil || len(raw) != 3 {
			t.Fatalf("line %d is not a 3-element array: %s", n, sc.Bytes())
		}
		var l castLine
		if err := json.Unmarshal(raw[0], &l.Time); err != nil || l.Time < 0 {
			t.Fatalf("line %d: time %s is not a non-negative number", n, raw[0])
		}
		if l.Time < last {
			t.Fatalf("line %d: time %v goes back from %v", n, l.Time, last)
		}
		last = l.Time
		if err := json.Unmarshal(raw[1], &l.Code); err != nil || !strings.Contains("oimr", l.Code) || len(l.Code) != 1 {
			t.Fatalf("line %d: code %s is not one of o, i, m, r", n, raw[1])
		}
		if err := json.Unmarshal(raw[2], &l.Data); err != nil {
			t.Fatalf("line %d: data %s is not a string", n, raw[2])
		}
		if l.Code == CodeResize && !resizeData.MatchString(l.Data) {
			t.Fatalf("line %d: resize data %q is not COLSxROWS", n, l.Data)
		}
		out = append(out, l)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return h, out
}

func tail(b []byte) []byte {
	if len(b) > 40 {
		return b[len(b)-40:]
	}
	return b
}

func TestWriterFormat(t *testing.T) {
	var buf bytes.Buffer
	w, err := NewWriter(&buf, Header{Width: 120, Height: 40, Timestamp: 1766588645, Title: "api", Command: "claude",
		Env: map[string]string{"TERM": "xterm-256color"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	steps := []error{
		w.Output(0, []byte("hello \x1b[1mworld\x1b[0m\r\n")),
		w.Output(1500*time.Millisecond, []byte(`<a & "b">`)),
		w.Resize(2*time.Second, 100, 30),
		w.Marker(3*time.Second, "gap"),
		w.Output(time.Second, []byte("late")), // earlier than the last: clamped
		w.Close(4 * time.Second),
	}
	for i, err := range steps {
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	h, evs := checkCast(t, buf.Bytes())
	if h["title"] != "api" || h["command"] != "claude" {
		t.Fatalf("header = %v", h)
	}
	if env, _ := h["env"].(map[string]any); env["TERM"] != "xterm-256color" {
		t.Fatalf("header env = %v, want TERM", h["env"])
	}
	want := []castLine{
		{0, "o", "hello \x1b[1mworld\x1b[0m\r\n"},
		{1.5, "o", `<a & "b">`},
		{2, "r", "100x30"},
		{3, "m", "gap"},
		{3, "o", "late"},
	}
	if len(evs) != len(want) {
		t.Fatalf("events = %v, want %v", evs, want)
	}
	for i := range want {
		if evs[i] != want[i] {
			t.Fatalf("event %d = %+v, want %+v", i, evs[i], want[i])
		}
	}
	// The exact bytes of one line, as asciinema writes them.
	if !strings.Contains(buf.String(), "[2.000000, \"r\", \"100x30\"]\n") {
		t.Fatalf("resize line not in the expected form:\n%s", buf.String())
	}
	if int64(buf.Len()) != w.Size() {
		t.Fatalf("Size() = %d, file is %d bytes", w.Size(), buf.Len())
	}
}

func TestWriterHoldsBackSplitUTF8(t *testing.T) {
	var buf bytes.Buffer
	w, err := NewWriter(&buf, Header{Width: 80, Height: 24}, 0)
	if err != nil {
		t.Fatal(err)
	}
	s := []byte("a→b✓") // → and ✓ are three bytes each
	for i := range s {
		if err := w.Output(time.Duration(i)*time.Millisecond, s[i:i+1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(time.Second); err != nil {
		t.Fatal(err)
	}
	_, evs := checkCast(t, buf.Bytes())
	var got strings.Builder
	for _, e := range evs {
		got.WriteString(e.Data)
	}
	if got.String() != string(s) || strings.ContainsRune(got.String(), '\uFFFD') {
		t.Fatalf("output = %q, want %q", got.String(), s)
	}
}

func TestWriterIncompleteTailAtClose(t *testing.T) {
	var buf bytes.Buffer
	w, _ := NewWriter(&buf, Header{Width: 80, Height: 24}, 0)
	_ = w.Output(0, []byte{'x', 0xe2, 0x86}) // "x" and two bytes of →
	if err := w.Close(time.Second); err != nil {
		t.Fatal(err)
	}
	_, evs := checkCast(t, buf.Bytes())
	if len(evs) != 2 || evs[0].Data != "x" || !strings.ContainsRune(evs[1].Data, '\uFFFD') {
		t.Fatalf("events = %+v, want x then the dangling bytes as U+FFFD", evs)
	}
}

func TestWriterSizeLimit(t *testing.T) {
	var buf bytes.Buffer
	const max = 2048
	w, err := NewWriter(&buf, Header{Width: 80, Height: 24}, max)
	if err != nil {
		t.Fatal(err)
	}
	var hit error
	for i := 0; i < 1000 && hit == nil; i++ {
		hit = w.Output(time.Duration(i)*time.Millisecond, []byte(strings.Repeat("x", 50)))
	}
	if !errors.Is(hit, ErrLimit) {
		t.Fatalf("writing past the limit returned %v, want ErrLimit", hit)
	}
	if err := w.Output(time.Hour, []byte("more")); !errors.Is(err, ErrLimit) {
		t.Fatalf("a write after the limit returned %v, want ErrLimit", err)
	}
	_ = w.Close(time.Hour)
	if buf.Len() > max {
		t.Fatalf("file is %d bytes, over its %d-byte limit", buf.Len(), max)
	}
	_, evs := checkCast(t, buf.Bytes())
	lastEv := evs[len(evs)-1]
	if lastEv.Code != CodeMarker || !strings.Contains(lastEv.Data, "size limit") {
		t.Fatalf("last event = %+v, want the size-limit marker", lastEv)
	}
}

func TestWriterRefusesNoSize(t *testing.T) {
	if _, err := NewWriter(&bytes.Buffer{}, Header{}, 0); err == nil {
		t.Fatal("a header with no size was accepted")
	}
}

func TestFileName(t *testing.T) {
	at := time.Date(2026, 12, 24, 15, 4, 5, 0, time.UTC)
	if got := FileName("my api/../x", "s3", "p1", at); got != "my_api____x-s3-p1-20261224T150405.cast" {
		t.Fatalf("FileName = %q", got)
	}
	if got := FileName("api", "s3", "s3.p2", at); got != "api-s3-p2-20261224T150405.cast" {
		t.Fatalf("FileName with a daemon pane id = %q", got)
	}
	if got := FileName("", "s3", "p1", at); got != "s3-p1-20261224T150405.cast" {
		t.Fatalf("FileName with no name = %q", got)
	}
}
