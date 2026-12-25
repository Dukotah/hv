package record

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/Dukotah/hv/internal/pane"
)

// MaxLine bounds one line of a cast file. hv writes events far smaller than
// this; the bound is so that a corrupt or hostile file cannot make the reader
// allocate without limit.
const MaxLine = 8 << 20

// maxEventSeconds bounds an event's time (about 31 years), so it always fits
// a time.Duration.
const maxEventSeconds = 1e9

// Event is one event of a cast file.
type Event struct {
	// Time is since the start of the recording.
	Time time.Duration
	Code string
	Data string
}

// Decoder reads an asciicast v2 file. It is a parser of untrusted bytes: it
// returns an error or a value, never a panic, and allocates at most
// [MaxLine] for a line.
type Decoder struct {
	r    *bufio.Reader
	line int
	last time.Duration
}

// NewDecoder reads from r.
func NewDecoder(r io.Reader) *Decoder { return &Decoder{r: bufio.NewReaderSize(r, 64<<10)} }

// Header reads the header. Call it once, first.
func (d *Decoder) Header() (Header, error) {
	b, err := d.next()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return Header{}, errors.New("record: empty file, no asciicast header")
		}
		return Header{}, err
	}
	var h Header
	if err := json.Unmarshal(b, &h); err != nil {
		return Header{}, fmt.Errorf("record: line %d: not an asciicast header: %w", d.line, err)
	}
	if h.Version != Version {
		return Header{}, fmt.Errorf("record: asciicast version %d; hv plays version %d", h.Version, Version)
	}
	if h.Width <= 0 || h.Height <= 0 || h.Width > pane.MaxDimension || h.Height > pane.MaxDimension {
		return Header{}, fmt.Errorf("record: header size %dx%d is out of range", h.Width, h.Height)
	}
	if h.IdleTimeLimit < 0 || math.IsNaN(h.IdleTimeLimit) || h.IdleTimeLimit > maxEventSeconds {
		h.IdleTimeLimit = 0
	}
	return h, nil
}

// Next reads the next event, or returns io.EOF at the end. A time earlier
// than the one before it is read as the one before it.
func (d *Decoder) Next() (Event, error) {
	b, err := d.next()
	if err != nil {
		return Event{}, err
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil || len(raw) != 3 {
		return Event{}, fmt.Errorf("record: line %d: not an asciicast event", d.line)
	}
	var (
		secs float64
		ev   Event
	)
	if json.Unmarshal(raw[0], &secs) != nil || json.Unmarshal(raw[1], &ev.Code) != nil || json.Unmarshal(raw[2], &ev.Data) != nil {
		return Event{}, fmt.Errorf("record: line %d: not an asciicast event", d.line)
	}
	if math.IsNaN(secs) || secs < 0 || secs > maxEventSeconds {
		return Event{}, fmt.Errorf("record: line %d: event time %v is out of range", d.line, secs)
	}
	ev.Time = time.Duration(secs * float64(time.Second))
	if ev.Time < d.last {
		ev.Time = d.last
	}
	d.last = ev.Time
	return ev, nil
}

// next returns the next non-blank line.
func (d *Decoder) next() ([]byte, error) {
	for {
		var line []byte
		for {
			chunk, err := d.r.ReadSlice('\n')
			if len(line)+len(chunk) > MaxLine {
				return nil, fmt.Errorf("record: line %d is longer than %d bytes", d.line+1, MaxLine)
			}
			line = append(line, chunk...)
			if err == nil {
				break
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if errors.Is(err, io.EOF) && len(line) > 0 {
				break
			}
			return nil, err
		}
		d.line++
		if line = bytes.TrimSpace(line); len(line) > 0 {
			return line, nil
		}
	}
}

// Clock is what [Play] waits with. Tests inject one.
type Clock interface {
	Now() time.Time
	// Sleep waits for d, or until ctx is done, and returns ctx's error then.
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// PlayOptions control [Play].
type PlayOptions struct {
	// Speed multiplies the playback rate: 2 is twice as fast. 0 means 1.
	Speed float64
	// IdleLimit caps any pause between events. 0 means the file's
	// idle_time_limit, or no cap when it has none; negative means no cap.
	IdleLimit time.Duration
	// Clock is nil for the real one.
	Clock Clock
}

// MaxSpeed bounds [PlayOptions.Speed].
const MaxSpeed = 1000

// Play writes a cast file's output events to w with their timing, and returns
// its header. Resize, marker and input events are not written: a player
// cannot resize the terminal it runs in, and input was never shown. It stops
// early, with ctx's error, when ctx is done.
func Play(ctx context.Context, r io.Reader, w io.Writer, o PlayOptions) (Header, error) {
	speed := o.Speed
	if speed == 0 {
		speed = 1
	}
	if !(speed > 0 && speed <= MaxSpeed) {
		return Header{}, fmt.Errorf("record: speed must be above 0 and at most %d", MaxSpeed)
	}
	clock := o.Clock
	if clock == nil {
		clock = realClock{}
	}
	d := NewDecoder(r)
	h, err := d.Header()
	if err != nil {
		return h, err
	}
	idle := o.IdleLimit
	if idle == 0 && h.IdleTimeLimit > 0 {
		idle = time.Duration(h.IdleTimeLimit * float64(time.Second))
	}
	var (
		start = clock.Now()
		prev  time.Duration // the previous event's time in the file
		at    time.Duration // the same, with idle pauses capped
	)
	for {
		ev, err := d.Next()
		if errors.Is(err, io.EOF) {
			return h, nil
		}
		if err != nil {
			return h, err
		}
		gap := ev.Time - prev
		prev = ev.Time
		if idle > 0 && gap > idle {
			gap = idle
		}
		at += gap
		if ev.Code != CodeOutput {
			continue
		}
		due := time.Duration(float64(at) / speed)
		if wait := due - clock.Now().Sub(start); wait > 0 {
			if err := clock.Sleep(ctx, wait); err != nil {
				return h, err
			}
		} else if err := ctx.Err(); err != nil {
			return h, err
		}
		if _, err := io.WriteString(w, ev.Data); err != nil {
			return h, err
		}
	}
}
