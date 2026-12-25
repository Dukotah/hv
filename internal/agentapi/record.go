package agentapi

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/Dukotah/hv/internal/daemon"
)

// recordingConn is the slice of [daemon.Client] recording needs. It is not
// part of [Conn], so a Conn that cannot record (a test fake, an older
// client) still satisfies Conn and is told so here.
type recordingConn interface {
	StartRecording(ctx context.Context, req daemon.RecordStartRequest) (daemon.RecordingInfo, error)
	StopRecording(ctx context.Context, req daemon.RecordStopRequest) (daemon.RecordingInfo, error)
}

var _ recordingConn = (*daemon.Client)(nil)

// Recording is the JSON document `start_recording` and `stop_recording`
// answer with.
type Recording struct {
	Schema    int                  `json:"schema"`
	Agent     string               `json:"agent"`
	Recording daemon.RecordingInfo `json:"recording"`
}

func (a *API) recorder() (recordingConn, error) {
	rc, ok := a.Conn.(recordingConn)
	if !ok {
		return nil, errors.New("this connection cannot record panes")
	}
	if h, ok := a.Conn.(interface{ Hello() daemon.HelloResponse }); ok && !h.Hello().Has(daemon.FeatureRecord) {
		return nil, errors.New("the running hv daemon predates recording; `hv upgrade` loads the installed build")
	}
	return rc, nil
}

// StartRecording records the agent's pane to an asciicast file, in the
// daemon, until [API.StopRecording] or the agent exits. path is absolute, or
// empty for a new file in the daemon's recordings directory; an existing
// file is never overwritten.
func (a *API) StartRecording(ctx context.Context, ref, path string) (Recording, error) {
	rc, err := a.recorder()
	if err != nil {
		return Recording{}, err
	}
	if path != "" && !filepath.IsAbs(path) {
		return Recording{}, fmt.Errorf("%w: the recording path must be absolute: %s", ErrBadInput, path)
	}
	list, err := a.Conn.ListSessions(ctx)
	if err != nil {
		return Recording{}, err
	}
	s, err := Resolve(list, ref)
	if err != nil {
		return Recording{}, err
	}
	info, err := rc.StartRecording(ctx, daemon.RecordStartRequest{SessionID: s.ID, Path: path})
	if err != nil {
		return Recording{}, err
	}
	return Recording{Schema: Schema, Agent: s.Name, Recording: info}, nil
}

// StopRecording ends the agent's recording and returns it, closed.
func (a *API) StopRecording(ctx context.Context, ref string) (Recording, error) {
	rc, err := a.recorder()
	if err != nil {
		return Recording{}, err
	}
	list, err := a.Conn.ListSessions(ctx)
	if err != nil {
		return Recording{}, err
	}
	s, err := Resolve(list, ref)
	if err != nil {
		return Recording{}, err
	}
	info, err := rc.StopRecording(ctx, daemon.RecordStopRequest{SessionID: s.ID})
	if err != nil {
		var pe *daemon.Error
		if errors.As(err, &pe) && pe.Code == daemon.CodeNotFound {
			return Recording{}, fmt.Errorf("%w: %s is not being recorded", ErrNotFound, s.Name)
		}
		return Recording{}, err
	}
	return Recording{Schema: Schema, Agent: s.Name, Recording: info}, nil
}
