package awake

import (
	"fmt"
	"sync"
)

// Fake is an in-memory [Inhibitor] for tests: it records calls and never goes
// near real power state. No test in this repo may change the power state of the
// machine it runs on, so every logic test in this package is written against
// Fake and the platform shims are exercised only for construction and for
// their declared-degraded paths.
type Fake struct {
	mu sync.Mutex

	// Mechanism is what Name returns.
	Mechanism string
	// AcquireErr, when set, is returned by Acquire and the hold is NOT taken.
	// Set it to a *DegradedError to exercise the WSL path.
	AcquireErr error
	// ReleaseErr, when set, is returned by Release (the hold is still dropped:
	// a mechanism that errors on release must not leave us believing we hold).
	ReleaseErr error

	held     bool
	acquires int
	releases int
	reasons  []string
}

// NewFake returns a Fake that behaves like a working mechanism.
func NewFake() *Fake { return &Fake{Mechanism: "fake"} }

// Name implements Inhibitor.
func (f *Fake) Name() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Mechanism == "" {
		return "fake"
	}
	return f.Mechanism
}

// Acquire implements Inhibitor. Idempotent: acquiring while held is a no-op.
func (f *Fake) Acquire(reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held {
		return nil
	}
	if f.AcquireErr != nil {
		return f.AcquireErr
	}
	f.held = true
	f.acquires++
	f.reasons = append(f.reasons, reason)
	return nil
}

// Release implements Inhibitor. Idempotent, and safe when never acquired.
func (f *Fake) Release() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.held {
		return nil
	}
	f.held = false
	f.releases++
	return f.ReleaseErr
}

// Held implements Inhibitor.
func (f *Fake) Held() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held
}

// Acquires, Releases and Reasons expose the recorded calls.
func (f *Fake) Acquires() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acquires
}

func (f *Fake) Releases() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.releases
}

func (f *Fake) Reasons() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reasons...)
}

// unsupportedInhibitor is the shim for platforms with no mechanism, and the
// stand-in for a nil Inhibitor. It never claims success.
type unsupportedInhibitor struct{ name string }

// Unsupported returns an Inhibitor that always fails with ErrUnsupported. It is
// the honest no-op: nothing is held and nothing pretends to be.
func Unsupported(name string) Inhibitor {
	if name == "" {
		name = "unsupported"
	}
	return unsupportedInhibitor{name: name}
}

func (u unsupportedInhibitor) Name() string { return u.name }
func (u unsupportedInhibitor) Acquire(string) error {
	return fmt.Errorf("%s: %w", u.name, ErrUnsupported)
}
func (u unsupportedInhibitor) Release() error { return nil }
func (u unsupportedInhibitor) Held() bool     { return false }
