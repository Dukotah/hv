package record

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fakeClock moves only when Play sleeps, by exactly what it asked for.
type fakeClock struct {
	now    time.Time
	sleeps []time.Duration
	cancel func() // when set, called on the first sleep
}

func (c *fakeClock) Now() time.Time { return c.now }
func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.sleeps = append(c.sleeps, d)
	if c.cancel != nil {
		c.cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.now = c.now.Add(d)
	return nil
}

const sample = `{"version": 2, "width": 80, "height": 24, "timestamp": 1766588645}
[0.500000, "o", "a"]
[1.000000, "o", "b"]
[1.000000, "r", "100x30"]
[6.000000, "m", "a marker"]
[11.000000, "o", "c"]
[11.250000, "i", "typed"]
[11.500000, "o", "d"]
`

func TestPlayTiming(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opt   PlayOptions
		input string
		want  []time.Duration
	}{
		{"real time", PlayOptions{}, sample,
			[]time.Duration{500 * time.Millisecond, 500 * time.Millisecond, 10 * time.Second, 500 * time.Millisecond}},
		// Every pause, between any two events, is capped: 1→6 and 6→11 are
		// two of them, each cut to 2s.
		{"double speed, 2s idle cap", PlayOptions{Speed: 2, IdleLimit: 2 * time.Second}, sample,
			[]time.Duration{250 * time.Millisecond, 250 * time.Millisecond, 2 * time.Second, 250 * time.Millisecond}},
		{"idle cap from the header", PlayOptions{},
			strings.Replace(sample, `"timestamp"`, `"idle_time_limit": 1, "timestamp"`, 1),
			[]time.Duration{500 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second, 500 * time.Millisecond}},
		{"negative cap overrides the header", PlayOptions{IdleLimit: -1},
			strings.Replace(sample, `"timestamp"`, `"idle_time_limit": 1, "timestamp"`, 1),
			[]time.Duration{500 * time.Millisecond, 500 * time.Millisecond, 10 * time.Second, 500 * time.Millisecond}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &fakeClock{now: time.Unix(1000, 0)}
			tc.opt.Clock = c
			var out bytes.Buffer
			h, err := Play(context.Background(), strings.NewReader(tc.input), &out, tc.opt)
			if err != nil {
				t.Fatal(err)
			}
			if h.Width != 80 || h.Height != 24 {
				t.Fatalf("header = %+v", h)
			}
			if out.String() != "abcd" {
				t.Fatalf("played %q, want only the output events, %q", out.String(), "abcd")
			}
			if len(c.sleeps) != len(tc.want) {
				t.Fatalf("slept %v, want %v", c.sleeps, tc.want)
			}
			for i := range tc.want {
				if d := c.sleeps[i] - tc.want[i]; d > time.Microsecond || d < -time.Microsecond {
					t.Fatalf("slept %v, want %v", c.sleeps, tc.want)
				}
			}
		})
	}
}

func TestPlayStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &fakeClock{now: time.Unix(1000, 0), cancel: cancel}
	var out bytes.Buffer
	_, err := Play(ctx, strings.NewReader(sample), &out, PlayOptions{Clock: c})
	if !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Fatalf("err = %v, played %q; want canceled before anything", err, out.String())
	}
}

func TestPlayRejects(t *testing.T) {
	for name, in := range map[string]string{
		"empty":         "",
		"v1":            `{"version": 1, "width": 80, "height": 24}` + "\n",
		"no size":       `{"version": 2}` + "\n",
		"huge size":     `{"version": 2, "width": 100000, "height": 24}` + "\n",
		"not json":      "hello\n",
		"bad event":     `{"version": 2, "width": 80, "height": 24}` + "\n[1, \"o\"]\n",
		"bad time":      `{"version": 2, "width": 80, "height": 24}` + "\n[-1, \"o\", \"x\"]\n",
		"time too big":  `{"version": 2, "width": 80, "height": 24}` + "\n[1e300, \"o\", \"x\"]\n",
		"data not text": `{"version": 2, "width": 80, "height": 24}` + "\n[1, \"o\", 5]\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Play(context.Background(), strings.NewReader(in), &bytes.Buffer{}, PlayOptions{Clock: &fakeClock{}}); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := Play(context.Background(), strings.NewReader(sample), &bytes.Buffer{}, PlayOptions{Speed: -1}); err == nil {
		t.Fatal("a negative speed was accepted")
	}
}

func TestDecoderLineLimit(t *testing.T) {
	in := `{"version": 2, "width": 80, "height": 24}` + "\n[0, \"o\", \"" + strings.Repeat("x", MaxLine) + "\"]\n"
	d := NewDecoder(strings.NewReader(in))
	if _, err := d.Header(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Next(); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("an over-long line returned %v", err)
	}
}

// TestWriterPlaysBack: what the writer writes, the player plays, byte for byte.
func TestWriterPlaysBack(t *testing.T) {
	var file bytes.Buffer
	w, _ := NewWriter(&file, Header{Width: 80, Height: 24}, 0)
	parts := []string{"plain ", "\x1b[38;2;255;0;0mred\x1b[0m", "\r\n", "\u2500\u2500 box \u2502", "\t\x00\x07tab nul bel"}
	for i, p := range parts {
		_ = w.Output(time.Duration(i)*time.Second, []byte(p))
	}
	_ = w.Resize(9*time.Second, 90, 20)
	_ = w.Close(10 * time.Second)
	var out bytes.Buffer
	if _, err := Play(context.Background(), &file, &out, PlayOptions{Clock: &fakeClock{}}); err != nil {
		t.Fatal(err)
	}
	if out.String() != strings.Join(parts, "") {
		t.Fatalf("played %q, want %q", out.String(), strings.Join(parts, ""))
	}
}
