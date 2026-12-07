package pane

import (
	"fmt"
	"sync"
	"testing"
)

// TestVTUnderConcurrentLoadIsRaceFree is the adversarial test for the one place
// this backend reaches past x/vt's public API.
//
// [VT.Damage] drains damage by writing nil into the slice x/vt's Touched()
// returns, because the Emulator exposes no ClearTouched. SafeEmulator hands that
// slice out under a read lock and then releases it, so the mutation happens
// outside the emulator's own lock and VT.mu is the only thing serialising it.
// That claim is cheap to assert wrongly and expensive to be wrong about: a torn
// damage slice shows up as a pane that stops repainting rows, days later, on
// someone else's machine.
//
// So this runs every method that mutates the grid against every method that
// reads it, concurrently, with -race watching: writes, resizes, restores and
// damage drains against Cell, Cursor, Size, AltScreen, Render and Snapshot.
func TestVTUnderConcurrentLoadIsRaceFree(t *testing.T) {
	t.Parallel()
	v := NewVT(80, 24, 200)
	defer v.Close()

	const rounds = 300
	var wg sync.WaitGroup
	start := make(chan struct{})

	run := func(f func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < rounds; i++ {
				f(i)
			}
		}()
	}

	// Writers.
	run(func(i int) {
		_, _ = v.Write([]byte(fmt.Sprintf("\x1b[%d;1Hrow %d of output\r\n", i%24+1, i)))
	})
	run(func(i int) {
		_, _ = v.Write([]byte("\x1b[38;5;208mstyled\x1b[m\r\n"))
	})
	// Resizers, which blank x/vt's Touched slice underneath the drain.
	run(func(i int) {
		_ = v.Resize(40+i%60, 10+i%20)
	})
	// Damage drains.
	run(func(int) { v.Damage() })
	run(func(int) { v.Damage() })
	// Readers that do not take VT.mu: these are the renderer's hot path.
	run(func(i int) {
		cols, rows := v.Size()
		if cols > 0 && rows > 0 {
			_, _ = v.Cell(i%cols, i%rows)
		}
		_ = v.Cursor()
		_ = v.AltScreen()
	})
	run(func(int) { _ = v.Render() })
	// Snapshot and Restore, which both mutate under mu.
	run(func(int) {
		s, err := v.Snapshot()
		if err != nil || s == nil {
			return
		}
		enc, err := EncodeSnapshot(s)
		if err != nil {
			return
		}
		if dec, err := DecodeSnapshot(enc); err == nil {
			_ = v.Restore(dec)
		}
	})
	// Input-side traffic, which must never touch the grid.
	run(func(i int) {
		_ = v.SendKey(KeyEvent{Code: "enter", Press: true})
		_ = v.SendMouse(MouseEvent{X: i % 80, Y: i % 24, Button: MouseLeft, Action: MousePress})
	})
	// The pane's drain, without which the input pipe wedges and this test hangs
	// instead of failing — exactly the deadlock [VT.Input]'s comment warns about.
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := v.Input().Read(buf)
			if n == 0 || err != nil {
				return
			}
		}
	}()

	close(start)
	wg.Wait()

	// Still coherent afterwards: the grid is one size, and Damage still answers.
	cols, rows := v.Size()
	if cols < 1 || rows < 1 {
		t.Fatalf("the pane is %dx%d after the load", cols, rows)
	}
	if _, err := v.Snapshot(); err != nil {
		t.Fatalf("Snapshot after the load: %v", err)
	}
	for _, r := range v.Damage() {
		if r.X < 0 || r.Y < 0 || r.X+r.Width > cols || r.Height < 1 {
			t.Fatalf("Damage returned a region outside the %dx%d grid: %+v", cols, rows, r)
		}
	}
	_ = v.Close()
	<-done
}

// TestVTDamageNeverLeavesTheGrid is the bounds half of the damage contract: a
// renderer indexes straight into its own buffer with these numbers, so a region
// past the edge is a panic in the renderer, not a cosmetic bug. The resize is
// the interesting case, because x/vt's Touched slice can still be the old,
// taller shape when the drain runs.
func TestVTDamageNeverLeavesTheGrid(t *testing.T) {
	t.Parallel()
	v := NewVT(80, 40, 0)
	defer v.Close()
	mustWrite(t, v, "\x1b[40;1Hbottom row\x1b[1;70Htop right")
	if err := v.Resize(20, 5); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, v, "\x1b[3;1Hmid")
	cols, rows := v.Size()
	for _, r := range v.Damage() {
		if r.X < 0 || r.Y < 0 || r.Width < 1 || r.Height < 1 || r.X+r.Width > cols || r.Y+r.Height > rows {
			t.Fatalf("damage region %+v is outside the %dx%d grid after a shrink", r, cols, rows)
		}
	}
}
