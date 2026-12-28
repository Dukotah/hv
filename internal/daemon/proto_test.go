package daemon

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/pane"
)

// sampleRequests and sampleResponses hold one populated payload per verb. The
// test below asserts the table covers every verb, so adding a verb without a
// round-trip case fails the build rather than quietly shipping untested.
func sampleRequests() map[Verb]any {
	return map[Verb]any{
		VerbHello:            &HelloRequest{Proto: ProtoVersion, ClientName: "hv", ClientVersion: "2a"},
		VerbPing:             &PingRequest{},
		VerbSessionCreate:    &SessionCreateRequest{Name: "work", CWD: "/tmp", Command: []string{"claude"}, Env: []string{"A=1"}, Cols: 80, Rows: 24},
		VerbSessionList:      &SessionListRequest{},
		VerbSessionKill:      &SessionKillRequest{ID: "s1", Force: true},
		VerbSessionWorkspace: &SessionWorkspaceRequest{SessionID: "s1", Op: WorkspaceMove, Name: "main", Target: "build", PaneID: "p1"},
		VerbPaneCreate:       &PaneCreateRequest{SessionID: "s1", Command: []string{"bash"}, CWD: "/", Cols: 10, Rows: 5, SplitFrom: "p1", Direction: SplitVertical},
		VerbPaneWrite:        &PaneWriteRequest{SessionID: "s1", PaneID: "p1", Data: []byte("a\nb\nc"), Bracketed: true},
		VerbPaneInput:        &PaneInputRequest{SessionID: "s1", PaneID: "p1", Key: &pane.KeyEvent{Code: "enter", Mods: pane.ModCtrl, Press: true}},
		VerbPaneResize:       &PaneResizeRequest{SessionID: "s1", PaneID: "p1", Cols: 100, Rows: 40},
		VerbPaneClose:        &PaneCloseRequest{SessionID: "s1", PaneID: "p1", Force: true},
		VerbPaneFocus:        &PaneFocusRequest{SessionID: "s1", PaneID: "p1"},
		VerbPaneZoom:         &PaneZoomRequest{SessionID: "s1", PaneID: "p1", Zoom: true},
		VerbSplitRatio:       &SplitRatioRequest{SessionID: "s1", SplitID: "s~1", Ratio: 0.25},
		VerbAttach:           &AttachRequest{SessionID: "s1", Cols: 80, Rows: 24},
		VerbDetach:           &DetachRequest{AttachID: "a1"},
		VerbSnapshotFetch:    &SnapshotFetchRequest{SessionID: "s1", PaneID: "p1", ScrollbackLines: 200},
		VerbShutdown:         &ShutdownRequest{Force: true},

		VerbDaemonUpgrade: &DaemonUpgradeRequest{Reason: "hv 0.2.0"},

		VerbRecordStart: &RecordStartRequest{SessionID: "s1", PaneID: "p1", Path: "/tmp/a.cast"},
		VerbRecordStop:  &RecordStopRequest{SessionID: "s1", PaneID: "p1"},
		VerbRecordList:  &RecordListRequest{},
	}
}

func sampleResponses() map[Verb]any {
	now := time.Unix(1764000000, 0).UTC()
	rec := RecordingInfo{SessionID: "s1", PaneID: "p1", Path: "/tmp/a.cast", StartedAt: now, Bytes: 1200, Gaps: 1, Dropped: 3, Active: true}
	pi := PaneInfo{
		ID: "p1", SessionID: "s1", Title: "claude", CWD: "/tmp", PID: 42,
		Cols: 80, Rows: 24, State: fleet.StateNeedsInput, StateReason: "AskUserQuestion",
		Harness: "claude-code", CreatedAt: now, Exited: true, ExitCode: 2,
	}
	si := SessionInfo{ID: "s1", Name: "work", CWD: "/tmp", CreatedAt: now, Panes: []PaneInfo{pi}, Attached: 2, Layout: json.RawMessage(`{"split":"h"}`)}
	return map[Verb]any{
		VerbHello:            &HelloResponse{Proto: ProtoVersion, ServerVersion: "test", PID: 7, StartedAt: now, SnapshotVersion: int(pane.SnapshotVersion)},
		VerbPing:             &PingResponse{ServerTime: now, Sessions: 3},
		VerbSessionCreate:    &SessionCreateResponse{Session: si},
		VerbSessionList:      &SessionListResponse{Sessions: []SessionInfo{si}},
		VerbSessionKill:      &SessionKillResponse{ID: "s1", Killed: true},
		VerbSessionWorkspace: &SessionWorkspaceResponse{Session: si},
		VerbPaneCreate:       &PaneCreateResponse{Pane: pi},
		VerbPaneWrite:        &PaneWriteResponse{N: 5},
		VerbPaneInput:        &PaneInputResponse{},
		VerbPaneResize:       &PaneResizeResponse{Cols: 100, Rows: 40},
		VerbPaneClose:        &PaneCloseResponse{Closed: true},
		VerbPaneFocus:        &PaneFocusResponse{Focused: "p1"},
		VerbPaneZoom:         &PaneZoomResponse{Zoomed: true},
		VerbSplitRatio:       &SplitRatioResponse{},
		VerbAttach:           &AttachResponse{AttachID: "a1", Session: si},
		VerbDetach:           &DetachResponse{Detached: true},
		VerbSnapshotFetch:    &SnapshotFetchResponse{PaneID: "p1", Encoded: []byte{1, 2, 3}, Version: int(pane.SnapshotVersion)},
		VerbShutdown:         &ShutdownResponse{Accepted: true},

		VerbDaemonUpgrade: &DaemonUpgradeResponse{Accepted: true, PID: 4321, Sessions: 2},

		VerbRecordStart: &RecordStartResponse{Recording: rec},
		VerbRecordStop:  &RecordStopResponse{Recording: RecordingInfo{SessionID: "s1", PaneID: "p1", Path: "/tmp/a.cast", StartedAt: now, Bytes: 9, Reason: "stopped"}},
		VerbRecordList:  &RecordListResponse{Recordings: []RecordingInfo{rec}, Dir: "/tmp"},
	}
}

func TestVerbTableIsComplete(t *testing.T) {
	t.Parallel()
	reqs, resps := sampleRequests(), sampleResponses()
	for v := range Verbs {
		if _, ok := reqs[v]; !ok {
			t.Errorf("verb %q has no sample request in the round-trip test", v)
		}
		if _, ok := resps[v]; !ok {
			t.Errorf("verb %q has no sample response in the round-trip test", v)
		}
	}
	for v := range reqs {
		if !KnownVerb(v) {
			t.Errorf("sample request for unknown verb %q", v)
		}
	}
	if KnownVerb("nope") {
		t.Error("KnownVerb accepted a bogus verb")
	}
}

func TestVerbPayloadRoundTrip(t *testing.T) {
	t.Parallel()
	reqs, resps := sampleRequests(), sampleResponses()
	for v, spec := range Verbs {
		t.Run(string(v), func(t *testing.T) {
			// Request: payload -> frame -> wire -> frame -> payload.
			for _, c := range []struct {
				dir   string
				in    any
				fresh func() any
			}{
				{"request", reqs[v], spec.NewRequest},
				{"response", resps[v], spec.NewResponse},
			} {
				raw, err := MarshalPayload(c.in)
				if err != nil {
					t.Fatalf("%s: marshal: %v", c.dir, err)
				}
				ft, ok := FrameResponse, c.dir == "response"
				if !ok {
					ft = FrameRequest
				}
				f := &Frame{Proto: ProtoVersion, Type: ft, ID: "x1", Verb: v, OK: true, Payload: raw}

				var buf bytes.Buffer
				if err := NewEncoder(&buf).Encode(f); err != nil {
					t.Fatalf("%s: encode: %v", c.dir, err)
				}
				if n := bytes.Count(buf.Bytes(), []byte("\n")); n != 1 {
					t.Fatalf("%s: frame contains %d newlines; the codec is line-delimited", c.dir, n)
				}
				got, err := NewDecoder(&buf).Decode()
				if err != nil {
					t.Fatalf("%s: decode: %v", c.dir, err)
				}
				if got.Proto != ProtoVersion || got.Verb != v || got.ID != "x1" || got.Type != ft {
					t.Fatalf("%s: envelope lost: %+v", c.dir, got)
				}
				out := c.fresh()
				if err := UnmarshalPayload(got.Payload, out); err != nil {
					t.Fatalf("%s: unmarshal: %v", c.dir, err)
				}
				if !reflect.DeepEqual(out, c.in) {
					t.Fatalf("%s: payload differs:\n got %+v\nwant %+v", c.dir, out, c.in)
				}
			}
		})
	}
}

func TestEventPayloadRoundTrip(t *testing.T) {
	t.Parallel()
	cases := []struct {
		kind EventKind
		in   any
		out  any
	}{
		{EventPaneOutput, &PaneOutputEvent{SessionID: "s", PaneID: "p", Seq: 9,
			Damage: []pane.Region{{X: 1, Y: 2, Width: 3, Height: 4}}}, new(PaneOutputEvent)},
		{EventPaneExit, &PaneExitEvent{SessionID: "s", PaneID: "p", ExitCode: 130}, new(PaneExitEvent)},
		{EventPaneState, &PaneStateEvent{SessionID: "s", PaneID: "p", State: fleet.StateNeedsInput, Reason: "waiting"}, new(PaneStateEvent)},
		{EventSessionClosed, &SessionClosedEvent{SessionID: "s"}, new(SessionClosedEvent)},
		{EventShuttingDown, &ShuttingDownEvent{Reason: "bye"}, new(ShuttingDownEvent)},
	}
	for _, tc := range cases {
		t.Run(string(tc.kind), func(t *testing.T) {
			raw, err := MarshalPayload(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			if err := NewEncoder(&buf).Encode(&Frame{Proto: ProtoVersion, Type: FrameEvent, Event: tc.kind, Payload: raw}); err != nil {
				t.Fatal(err)
			}
			f, err := NewDecoder(&buf).Decode()
			if err != nil {
				t.Fatal(err)
			}
			if f.Event != tc.kind || f.Type != FrameEvent {
				t.Fatalf("event envelope lost: %+v", f)
			}
			if err := UnmarshalPayload(f.Payload, tc.out); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(tc.out, tc.in) {
				t.Fatalf("got %+v want %+v", tc.out, tc.in)
			}
		})
	}
}

func TestCodecEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("eof", func(t *testing.T) {
		if _, err := NewDecoder(strings.NewReader("")).Decode(); err != io.EOF {
			t.Fatalf("err = %v, want io.EOF", err)
		}
	})
	t.Run("blank lines skipped", func(t *testing.T) {
		d := NewDecoder(strings.NewReader("\n\n{\"proto\":1,\"type\":\"req\",\"verb\":\"ping\"}\n"))
		f, err := d.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if f.Verb != VerbPing {
			t.Fatalf("verb = %q", f.Verb)
		}
	})
	t.Run("final line without newline", func(t *testing.T) {
		d := NewDecoder(strings.NewReader(`{"proto":1,"type":"req","verb":"ping"}`))
		if _, err := d.Decode(); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Decode(); err != io.EOF {
			t.Fatalf("second decode err = %v, want io.EOF", err)
		}
	})
	t.Run("garbage", func(t *testing.T) {
		if _, err := NewDecoder(strings.NewReader("not json\n")).Decode(); err == nil {
			t.Fatal("expected a decode error")
		}
	})
	t.Run("large payload crosses the buffer", func(t *testing.T) {
		big := bytes.Repeat([]byte("z"), 300<<10)
		raw, _ := MarshalPayload(&PaneWriteRequest{SessionID: "s", PaneID: "p", Data: big})
		var buf bytes.Buffer
		if err := NewEncoder(&buf).Encode(&Frame{Proto: ProtoVersion, Type: FrameRequest, ID: "1", Verb: VerbPaneWrite, Payload: raw}); err != nil {
			t.Fatal(err)
		}
		f, err := NewDecoder(&buf).Decode()
		if err != nil {
			t.Fatal(err)
		}
		var got PaneWriteRequest
		if err := UnmarshalPayload(f.Payload, &got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Data, big) {
			t.Fatal("large payload corrupted")
		}
	})
	t.Run("absent payload leaves the zero value", func(t *testing.T) {
		var req PaneWriteRequest
		if err := UnmarshalPayload(nil, &req); err != nil {
			t.Fatal(err)
		}
		if req.PaneID != "" {
			t.Fatal("zero value disturbed")
		}
	})
	t.Run("nil payload marshals to nothing", func(t *testing.T) {
		raw, err := MarshalPayload(nil)
		if err != nil || raw != nil {
			t.Fatalf("raw = %q err = %v", raw, err)
		}
	})
}

func TestEncoderIsConcurrencySafe(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	enc := NewEncoder(&buf)
	var wg sync.WaitGroup
	const n = 200
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = enc.Encode(&Frame{Proto: ProtoVersion, Type: FrameEvent, Event: EventPaneExit})
		}()
	}
	wg.Wait()
	dec := NewDecoder(bytes.NewReader(buf.Bytes()))
	count := 0
	for {
		f, err := dec.Decode()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("frame %d: %v", count, err)
		}
		if f.Event != EventPaneExit {
			t.Fatalf("frame %d interleaved: %+v", count, f)
		}
		count++
	}
	if count != n {
		t.Fatalf("decoded %d frames, want %d", count, n)
	}
}

func TestErrorString(t *testing.T) {
	t.Parallel()
	e := &Error{Code: CodeNotFound, Message: "no such pane"}
	if got := e.Error(); got != "not_found: no such pane" {
		t.Fatalf("got %q", got)
	}
	var nilErr *Error
	if got := nilErr.Error(); got != "<nil>" {
		t.Fatalf("got %q", got)
	}
}
