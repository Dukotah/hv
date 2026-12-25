package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"sync"

	"github.com/Dukotah/hv/internal/record"
	"github.com/Dukotah/hv/internal/session"
)

// Recording panes to asciicast files (issue #75), held by the daemon.
//
// The daemon is the one place that sees every byte a pane prints whether or
// not a Console is open, so the recorder lives here and keeps recording while
// nobody watches. A recorder is one more subscriber to the session's events
// and is bound by the same rule as an attachment: it never blocks the pane
// (internal/record explains how a slow disk becomes a gap marker instead).
//
// Nothing is recorded unless asked: record.start, or RecordOptions.All for
// every pane this daemon starts. Recordings are in memory only as far as the
// daemon is concerned: a daemon that stops (or is upgraded in place) closes
// its files with a marker saying why, and does not resume them.

// RecordOptions configure recording.
type RecordOptions struct {
	// Dir is where a recording goes when no path is given. Empty means
	// [record.DefaultDir].
	Dir string
	// MaxBytes bounds each file; 0 means [record.DefaultMaxBytes].
	MaxBytes int64
	// All records every pane: those running when the daemon starts serving
	// and every one started after, one file each in Dir.
	All bool
	// Term is the TERM a pane's program runs with, for the file's header.
	Term string
}

// recordings is the daemon's set of live recorders, by pane.
type recordings struct {
	mu  sync.Mutex
	mgr session.Manager
	m   map[string]*record.Recorder // by heldKey(session, pane)
}

func (r *recordings) manager() session.Manager {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mgr
}

// recordingInfo turns a recorder's status into the protocol's form.
func recordingInfo(st record.Status) RecordingInfo {
	return RecordingInfo{
		SessionID: st.SessionID, PaneID: st.PaneID, Path: st.Path, StartedAt: st.Started,
		Bytes: st.Bytes, Gaps: st.Gaps, Dropped: st.Dropped, Active: !st.Done, Reason: st.Reason,
	}
}

// startRecording records one pane: the session's first when pid is empty.
// path empty means a new file in the configured directory.
func (s *Server) startRecording(ctx context.Context, sid session.ID, pid session.PaneID, path string) (RecordingInfo, error) {
	mgr := s.rec.manager()
	if mgr == nil {
		return RecordingInfo{}, &Error{Code: CodeUnimplemented, Message: "this daemon serves no panes"}
	}
	info, err := mgr.Get(ctx, sid)
	if err != nil {
		return RecordingInfo{}, protoError(err)
	}
	if pid == "" {
		if len(info.Panes) == 0 {
			return RecordingInfo{}, &Error{Code: CodeNotFound, Message: fmt.Sprintf("session %s has no pane", sid)}
		}
		pid = info.Panes[0].ID
	}
	key := heldKey(string(sid), string(pid))
	s.rec.mu.Lock()
	if cur, ok := s.rec.m[key]; ok {
		s.rec.mu.Unlock()
		return RecordingInfo{}, &Error{Code: CodeBadRequest,
			Message: fmt.Sprintf("pane %s of session %s is already being recorded to %s", pid, sid, cur.Status().Path)}
	}
	s.rec.mu.Unlock()

	o := s.opts.Record
	if path == "" {
		dir := o.Dir
		if dir == "" {
			dir = record.DefaultDir()
		}
		if err := record.MkdirPrivate(dir); err != nil {
			return RecordingInfo{}, &Error{Code: CodeInternal, Message: fmt.Sprintf("cannot make the recordings directory: %v", err)}
		}
		path = filepath.Join(dir, record.FileName(info.Name, string(sid), string(pid), s.opts.Now()))
	} else if !filepath.IsAbs(path) {
		// The daemon's working directory is not the caller's.
		return RecordingInfo{}, &Error{Code: CodeBadRequest, Message: "a recording path must be absolute: " + path}
	}
	rec, err := record.Start(ctx, mgr, sid, pid, record.Options{
		Path: path, MaxBytes: o.MaxBytes, Term: o.Term, Title: info.Name,
	})
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrExist):
			return RecordingInfo{}, &Error{Code: CodeBadRequest, Message: "will not overwrite " + path + ": it exists"}
		case errors.Is(err, session.ErrNoSession):
			return RecordingInfo{}, protoError(err)
		}
		return RecordingInfo{}, &Error{Code: CodeBadRequest, Message: err.Error()}
	}
	s.rec.mu.Lock()
	if _, ok := s.rec.m[key]; ok {
		// Lost a race with another start for the same pane: keep the first.
		s.rec.mu.Unlock()
		rec.Stop("a second recording of the same pane was refused")
		return RecordingInfo{}, &Error{Code: CodeBadRequest, Message: fmt.Sprintf("pane %s of session %s is already being recorded", pid, sid)}
	}
	if s.rec.m == nil {
		s.rec.m = map[string]*record.Recorder{}
	}
	s.rec.m[key] = rec
	s.rec.mu.Unlock()
	s.log.Info("hv daemon: recording a pane", "session", sid, "pane", pid, "path", path)

	go func() {
		<-rec.Done()
		s.rec.mu.Lock()
		if s.rec.m[key] == rec {
			delete(s.rec.m, key)
		}
		s.rec.mu.Unlock()
		st := rec.Status()
		s.log.Info("hv daemon: recording ended", "session", sid, "pane", pid, "path", st.Path,
			"reason", st.Reason, "bytes", st.Bytes, "gaps", st.Gaps)
	}()
	return recordingInfo(rec.Status()), nil
}

// stopRecording ends one pane's recording.
func (s *Server) stopRecording(sid session.ID, pid session.PaneID) (RecordingInfo, error) {
	s.rec.mu.Lock()
	var rec *record.Recorder
	if pid != "" {
		rec = s.rec.m[heldKey(string(sid), string(pid))]
	} else {
		// No pane named: the session's only recording, if it has one.
		for _, r := range s.rec.m {
			if r.Status().SessionID == string(sid) {
				if rec != nil {
					s.rec.mu.Unlock()
					return RecordingInfo{}, &Error{Code: CodeBadRequest,
						Message: fmt.Sprintf("session %s has more than one pane recording; name the pane", sid)}
				}
				rec = r
			}
		}
	}
	s.rec.mu.Unlock()
	if rec == nil {
		return RecordingInfo{}, &Error{Code: CodeNotFound, Message: fmt.Sprintf("session %s is not being recorded", sid)}
	}
	return recordingInfo(rec.Stop(record.ReasonStopped)), nil
}

// listRecordings is every live recording, oldest first.
func (s *Server) listRecordings() []RecordingInfo {
	s.rec.mu.Lock()
	out := make([]RecordingInfo, 0, len(s.rec.m))
	for _, r := range s.rec.m {
		out = append(out, recordingInfo(r.Status()))
	}
	s.rec.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].SessionID+out[i].PaneID < out[j].SessionID+out[j].PaneID
	})
	return out
}

// stopAllRecordings closes every file, each with a marker giving reason. It
// waits for them together, so a slow disk costs one bounded wait, not one
// per file.
func (s *Server) stopAllRecordings(reason string) {
	s.rec.mu.Lock()
	recs := make([]*record.Recorder, 0, len(s.rec.m))
	for _, r := range s.rec.m {
		recs = append(recs, r)
	}
	s.rec.mu.Unlock()
	var wg sync.WaitGroup
	for _, r := range recs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Stop(reason)
		}()
	}
	wg.Wait()
}

// autoRecord starts a recording of a new pane when RecordOptions.All is set.
// A failure is logged, never returned: it must not fail the pane's start.
func (s *Server) autoRecord(sid session.ID, pid session.PaneID) {
	if !s.opts.Record.All || s.rec.manager() == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), managerQueryGrace)
	defer cancel()
	if _, err := s.startRecording(ctx, sid, pid, ""); err != nil {
		var pe *Error
		if errors.As(err, &pe) && pe.Code == CodeBadRequest {
			return // already recording it
		}
		s.log.Warn("hv daemon: could not start recording a new pane", "session", sid, "pane", pid, "err", err)
	}
}

// recordExisting starts recording every live pane, when RecordOptions.All
// is set. Serve calls it once it is listening, which covers the panes an
// upgraded daemon inherited.
func (s *Server) recordExisting() {
	mgr := s.rec.manager()
	if !s.opts.Record.All || mgr == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), managerQueryGrace)
	infos, err := mgr.List(ctx)
	cancel()
	if err != nil {
		s.log.Warn("hv daemon: could not list panes to record", "err", err)
		return
	}
	for _, in := range infos {
		for _, p := range in.Panes {
			if !p.Exited {
				s.autoRecord(in.ID, p.ID)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Verbs
// ---------------------------------------------------------------------------

func (h *managerHandlers) recordStart(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req RecordStartRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "record.start needs a sessionId"}
	}
	info, err := h.srv.startRecording(ctx, session.ID(req.SessionID), session.PaneID(req.PaneID), req.Path)
	if err != nil {
		return nil, err
	}
	return &RecordStartResponse{Recording: info}, nil
}

func (h *managerHandlers) recordStop(_ context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req RecordStopRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "record.stop needs a sessionId"}
	}
	info, err := h.srv.stopRecording(session.ID(req.SessionID), session.PaneID(req.PaneID))
	if err != nil {
		return nil, err
	}
	return &RecordStopResponse{Recording: info}, nil
}

func (h *managerHandlers) recordList(_ context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req RecordListRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	return &RecordListResponse{Recordings: h.srv.listRecordings(), Dir: h.srv.recordDir()}, nil
}

// recordDir is where recordings go when no path is given.
func (s *Server) recordDir() string {
	if s.opts.Record.Dir != "" {
		return s.opts.Record.Dir
	}
	return record.DefaultDir()
}
