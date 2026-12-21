// Package awake keeps the machine from sleeping while agents are working, and —
// just as importantly — refuses to pretend it has when it cannot.
//
// Why this package exists at all. The Linux answer to "do not suspend while a
// long job runs" is systemd-inhibit. From inside WSL that reaches nothing:
// Windows Modern Standby is a Windows-kernel power state and a Linux-side
// inhibitor cannot touch it, so a WSL-hosted fleet of agents gets suspended
// mid-run and the operator finds out hours later. TUIOS has a keep-awake
// feature and this is exactly where it stops working. hv's answer is that the
// hold must be taken on the Windows side, and that when it cannot be, the
// degraded state is reported by name instead of being silently no-opped.
//
// Shape of the package:
//
//   - [Inhibitor] is the platform mechanism: one hold, acquire/release,
//     idempotent in both directions.
//   - [Manager] is the policy: the three [Mode] values, reference counting so
//     two callers cannot release each other's hold, the "agents" mode's linger
//     after the last agent stops, and a [Status] fit to print in `hv status`.
//   - [Fake] is a test double. No test in this repo may change the real power
//     state of the machine it runs on.
package awake

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// Mode is the keep-awake policy. Off is the default: hv never touches power
// state unless it was asked to.
type Mode string

const (
	// ModeOff never holds. The default, deliberately: a multiplexer that pins a
	// laptop awake the moment it starts is a worse neighbour than one that sleeps.
	ModeOff Mode = "off"
	// ModeOn holds for as long as the daemon runs, working or not.
	ModeOn Mode = "on"
	// ModeAgents holds only while an agent is actually working. This is the mode
	// that matters: an Inbox full of blocked agents is precisely when the machine
	// SHOULD be allowed to sleep, so a merely idle or needs_input fleet must not
	// pin it awake all night.
	ModeAgents Mode = "agents"
)

// Modes lists the valid modes in the order `hv keep-awake` prints them.
func Modes() []Mode { return []Mode{ModeOff, ModeOn, ModeAgents} }

// ParseMode parses a mode name, case- and space-insensitively. An empty string
// is NOT silently defaulted — callers that mean "off" must say "off", because a
// typo in a config file must be reported rather than quietly disabling the one
// feature the user turned on.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(strings.ToLower(strings.TrimSpace(s))); m {
	case ModeOff, ModeOn, ModeAgents:
		return m, nil
	default:
		return ModeOff, fmt.Errorf("awake: unknown mode %q (want off, on or agents)", s)
	}
}

// Inhibitor is one platform mechanism for keeping the system (not the display)
// awake. Implementations must satisfy three rules:
//
//  1. Acquire is idempotent: calling it while already held is a no-op success,
//     not a second hold. Reference counting is [Manager]'s job, not the
//     mechanism's.
//  2. Release is idempotent and safe to call twice, and safe to call when never
//     acquired. It returns nil in both cases.
//  3. Acquire never reports success it did not achieve. A mechanism that cannot
//     work here returns [ErrUnsupported] or a [*DegradedError]; it does not
//     return nil.
type Inhibitor interface {
	// Name identifies the mechanism for Status and logs, e.g.
	// "SetThreadExecutionState", "systemd-inhibit", "caffeinate", "wsl-bridge".
	Name() string
	// Acquire takes the hold, describing why for the OS's own request list
	// (powercfg /requests, systemd-inhibit --list).
	Acquire(reason string) error
	// Release drops the hold. Idempotent.
	Release() error
	// Held reports whether the hold is currently taken.
	Held() bool
}

// ErrUnsupported is returned by an [Inhibitor] on a platform where no mechanism
// is available. It is a plain "we cannot", not a degradation: nothing is
// pretending to hold.
var ErrUnsupported = errors.New("awake: no keep-awake mechanism on this platform")

// DegradedError says the hold was NOT taken, names the limitation, and names
// what would fix it. It exists for exactly one situation that this package was
// written for: hv running under WSL with no Windows-side helper to delegate to.
// A Linux hold there is near-useless, so we neither take it nor claim to.
type DegradedError struct {
	// Mechanism is the inhibitor that declined, e.g. "wsl-bridge".
	Mechanism string
	// Limitation is the honest one-line reason, in the operator's terms.
	Limitation string
	// Fix is what the operator (or a later hv version) would have to do.
	Fix string
}

func (e *DegradedError) Error() string {
	return fmt.Sprintf("awake: %s is degraded: %s (fix: %s)", e.Mechanism, e.Limitation, e.Fix)
}

// Degraded unwraps err to a *DegradedError, if it is one.
func Degraded(err error) (*DegradedError, bool) {
	var d *DegradedError
	if errors.As(err, &d) {
		return d, true
	}
	return nil, false
}

// Release drops one reference taken by [Manager.Hold]. It is safe to call more
// than once: the second and later calls are no-ops. This is the whole reason
// holds are tokens rather than a global on/off — two callers cannot release
// each other's hold, and a deferred release in a retry loop cannot drive the
// count negative.
type Release func()

// Status is the whole keep-awake story, fit to print in `hv status`.
type Status struct {
	Mode Mode `json:"mode"`
	// Held is the ground truth from the mechanism, not our intent. If Refs > 0
	// and Held is false, something is wrong and Degraded/Err say what.
	Held bool `json:"held"`
	// Refs is the number of outstanding holds (explicit tokens plus, in
	// ModeAgents, the single agent-driven hold).
	Refs int `json:"refs,omitempty"`
	// Wanted is whether policy says the machine SHOULD be awake right now.
	// Wanted && !Held is the dangerous state: hv believes agents are working
	// and the machine is nevertheless free to suspend. Line() says so out loud
	// rather than printing "idle", because an operator reading "idle" while
	// refs>0 would conclude keep-awake was simply unused.
	Wanted    bool   `json:"wanted"`
	Mechanism string `json:"mechanism,omitempty"`
	// Reason is why the hold was taken, as handed to the OS.
	Reason string `json:"reason,omitempty"`
	// Degraded means a hold was requested, the mechanism declined, and we are
	// NOT keeping the machine awake. Never true at the same time as Held.
	Degraded   bool   `json:"degraded"`
	Limitation string `json:"limitation,omitempty"`
	Fix        string `json:"fix,omitempty"`
	// Err is the last acquire/release error, if any.
	Err string `json:"err,omitempty"`
	// Working names the agent sessions that are keeping the hold alive in
	// ModeAgents, sorted, so `hv status` can say *why*.
	Working []string `json:"working,omitempty"`
	// LingerRemaining is how long the agents-mode hold survives the last agent
	// stopping. Zero when not lingering.
	LingerRemaining time.Duration `json:"lingerRemaining,omitempty"`
}

// Line renders Status as one line for `hv status`.
func (s Status) Line() string {
	switch {
	case s.Mode == ModeOff:
		return "keep-awake: off"
	case s.Degraded:
		return fmt.Sprintf("keep-awake: DEGRADED (%s) mode=%s — %s; fix: %s",
			s.Mechanism, s.Mode, s.Limitation, s.Fix)
	case s.Held && s.LingerRemaining > 0:
		return fmt.Sprintf("keep-awake: held via %s (mode=%s, lingering %s after last agent)",
			s.Mechanism, s.Mode, s.LingerRemaining.Round(time.Second))
	case s.Held && len(s.Working) > 0:
		return fmt.Sprintf("keep-awake: held via %s (mode=%s, working: %s)",
			s.Mechanism, s.Mode, strings.Join(s.Working, ", "))
	case s.Held:
		return fmt.Sprintf("keep-awake: held via %s (mode=%s, refs=%d)", s.Mechanism, s.Mode, s.Refs)
	case s.Err != "":
		return fmt.Sprintf("keep-awake: NOT held (mode=%s, %s): %s", s.Mode, s.Mechanism, s.Err)
	case s.Wanted:
		return fmt.Sprintf("keep-awake: NOT held (mode=%s, refs=%d, %s) — the mechanism is not holding",
			s.Mode, s.Refs, s.Mechanism)
	default:
		return fmt.Sprintf("keep-awake: idle (mode=%s, %s)", s.Mode, s.Mechanism)
	}
}

// DefaultLinger is how long the agents-mode hold outlives the last working
// agent, so a fleet that pauses for two seconds between tool calls does not
// thrash the power request.
const DefaultLinger = 60 * time.Second

// Manager is the policy layer over an [Inhibitor]: modes, reference counting,
// the agents-mode linger, and an honest [Status]. Safe for concurrent use.
//
// The invariant: the mechanism is held if and only if refs > 0 AND the mode
// allows it. Every transition goes through sync, which is the only code that
// calls Acquire or Release.
type Manager struct {
	mu        sync.Mutex
	inh       Inhibitor
	mode      Mode
	reason    string
	base      string // reason to fall back to when the last Hold token is released
	tokens    int    // explicit Hold() references
	modeHold  bool   // ModeOn's own standing reference
	agents    bool   // ModeAgents' single agent-driven reference
	working   []string
	linger    time.Duration
	lingerTo  time.Time
	now       func() time.Time
	after     func(time.Duration, func()) stopper
	timer     stopper
	closed    bool
	degraded  *DegradedError
	lastErr   error
	statePath string
	pid       int
	lastState []byte
}

type stopper interface{ Stop() bool }

// Option configures a Manager.
type Option func(*Manager)

// WithLinger sets how long the agents-mode hold outlives the last working
// agent. Zero releases immediately, which is what the tests want.
func WithLinger(d time.Duration) Option {
	return func(m *Manager) { m.linger = d }
}

// WithClock injects time, so the linger can be tested without sleeping. now
// must not be nil. The manager also re-checks the linger on every Observe and
// Status call, so a test can advance the clock and poke it rather than waiting
// for a timer.
func WithClock(now func() time.Time) Option {
	return func(m *Manager) { m.now = now }
}

// WithAfterFunc replaces time.AfterFunc, for tests that want no live timers.
func WithAfterFunc(f func(time.Duration, func()) stopper) Option {
	return func(m *Manager) { m.after = f }
}

// WithReason sets the text handed to the OS request list.
func WithReason(s string) Option {
	return func(m *Manager) {
		if s != "" {
			m.reason = s
		}
	}
}

// NewManager builds a Manager in ModeOff over inh. A nil inh is replaced with
// an unsupported stub, so callers never have to nil-check.
func NewManager(inh Inhibitor, opts ...Option) *Manager {
	if inh == nil {
		inh = Unsupported("none")
	}
	m := &Manager{
		inh:    inh,
		mode:   ModeOff,
		reason: "hv: agents are working",
		linger: DefaultLinger,
		now:    time.Now,
		after:  func(d time.Duration, f func()) stopper { return time.AfterFunc(d, f) },
		pid:    os.Getpid(),
	}
	for _, o := range opts {
		o(m)
	}
	if m.now == nil {
		m.now = time.Now
	}
	m.base = m.reason
	m.publishStateLocked()
	return m
}

// Mode reports the current mode.
func (m *Manager) Mode() Mode {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mode
}

// SetMode switches policy and applies it immediately. Switching to ModeOff
// releases everything, including outstanding Hold tokens' effect on the
// machine — the tokens stay counted, so switching back to on/agents re-takes
// the hold without the callers having to know.
//
// The returned error is the mechanism's: the mode change itself always sticks,
// so a degraded platform does not leave hv in a mode the user did not pick.
func (m *Manager) SetMode(mode Mode) error {
	switch mode {
	case ModeOff, ModeOn, ModeAgents:
	default:
		return fmt.Errorf("awake: unknown mode %q", mode)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("awake: manager is closed")
	}
	m.mode = mode
	switch mode {
	case ModeOn:
		m.modeHold = true
	default:
		m.modeHold = false
	}
	if mode != ModeAgents {
		m.agents = false
		m.working = nil
		m.clearLingerLocked()
	}
	if mode == ModeOff {
		m.degraded = nil
		m.lastErr = nil
	}
	err := m.syncLocked()
	m.publishStateLocked()
	return err
}

// Hold takes an explicit reference: "keep the machine awake until I say
// otherwise", independent of mode bookkeeping. The returned Release is
// idempotent. In ModeOff the reference is still counted but nothing is held,
// so turning the feature on later honours holds already outstanding.
//
// The error is the mechanism's; the reference is taken either way, so a
// degraded platform does not silently lose the caller's intent.
func (m *Manager) Hold(reason string) (Release, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return func() {}, errors.New("awake: manager is closed")
	}
	m.tokens++
	if reason != "" {
		m.reason = reason
	}
	err := m.syncLocked()
	m.publishStateLocked()
	m.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.tokens > 0 {
				m.tokens--
			}
			if m.tokens == 0 {
				// Restore the daemon-wide reason: a pane-scoped "pane 7 running
				// tests" must not become what the OS request list says forever.
				m.reason = m.base
			}
			_ = m.syncLocked()
			m.publishStateLocked()
		})
	}, err
}

// Observe feeds the current fleet in. In ModeAgents it is what decides whether
// the machine stays awake: a hold is taken while at least one session is
// working, and dropped once the last one stops (after the linger). Idle,
// needs_input, limit_reached and done sessions never hold — a blocked agent is
// exactly when the laptop should be allowed to sleep.
//
// In other modes Observe only records who is working, for Status.
func (m *Manager) Observe(sessions []fleet.Session) error {
	working := make([]string, 0, len(sessions))
	for _, s := range sessions {
		if s.State == fleet.StateWorking {
			name := s.Name
			if name == "" {
				name = s.ID
			}
			working = append(working, name)
		}
	}
	sort.Strings(working)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("awake: manager is closed")
	}
	defer m.publishStateLocked()
	m.working = working
	if m.mode != ModeAgents {
		// Not an agents-mode decision, but still a heartbeat: syncLocked is a
		// no-op unless the mechanism's own Held() has drifted from what policy
		// wants, which is exactly what happens when a child-process holder
		// (systemd-inhibit, caffeinate, the WSL helper) dies under us. Without
		// this, ModeOn loses the hold permanently and silently, because nothing
		// else ever re-syncs.
		return m.syncLocked()
	}
	if len(working) > 0 {
		m.agents = true
		m.clearLingerLocked()
		return m.syncLocked()
	}
	// Nothing is working. Drop the hold, after the linger if one is configured.
	if m.agents {
		if m.linger <= 0 {
			m.agents = false
			return m.syncLocked()
		}
		if m.lingerTo.IsZero() {
			m.lingerTo = m.now().Add(m.linger)
			m.timer = m.after(m.linger, m.sweep)
		}
	}
	return m.expireLingerLocked()
}

// sweep is the linger timer's callback.
func (m *Manager) sweep() {
	m.mu.Lock()
	defer m.mu.Unlock()
	_ = m.expireLingerLocked()
	m.publishStateLocked()
}

// expireLingerLocked drops the agents hold if the linger has elapsed. Checking
// it here as well as in the timer is what lets a test advance an injected clock
// and call Observe or Status instead of sleeping.
func (m *Manager) expireLingerLocked() error {
	if m.lingerTo.IsZero() || m.now().Before(m.lingerTo) {
		return nil
	}
	m.clearLingerLocked()
	m.agents = false
	return m.syncLocked()
}

func (m *Manager) clearLingerLocked() {
	m.lingerTo = time.Time{}
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
}

// wantHeldLocked is the invariant: do we want the machine awake right now?
func (m *Manager) wantHeldLocked() bool {
	if m.mode == ModeOff {
		return false
	}
	return m.tokens > 0 || m.modeHold || m.agents
}

// refsLocked counts outstanding references for Status.
func (m *Manager) refsLocked() int {
	n := m.tokens
	if m.modeHold {
		n++
	}
	if m.agents {
		n++
	}
	return n
}

// syncLocked is the ONLY place Acquire and Release are called. It drives the
// mechanism towards wantHeldLocked and records, rather than swallows, whatever
// the mechanism says about it.
func (m *Manager) syncLocked() error {
	want := m.wantHeldLocked()
	if want == m.inh.Held() {
		if !want {
			m.degraded = nil
		}
		return nil
	}
	if want {
		if err := m.inh.Acquire(m.reason); err != nil {
			m.lastErr = err
			if d, ok := Degraded(err); ok {
				m.degraded = d
			}
			return err
		}
		m.degraded, m.lastErr = nil, nil
		return nil
	}
	if err := m.inh.Release(); err != nil {
		m.lastErr = err
		return err
	}
	m.degraded, m.lastErr = nil, nil
	return nil
}

// Status reports the current state, including the mechanism's own view of
// whether the hold is really taken.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	_ = m.expireLingerLocked()
	st := m.statusLocked()
	m.publishStateLocked()
	return st
}

func (m *Manager) statusLocked() Status {
	st := Status{
		Mode:      m.mode,
		Held:      m.inh.Held(),
		Refs:      m.refsLocked(),
		Wanted:    m.wantHeldLocked(),
		Mechanism: m.inh.Name(),
		Reason:    m.reason,
		Working:   append([]string(nil), m.working...),
	}
	if !st.Held && m.degraded != nil && m.wantHeldLocked() {
		st.Degraded = true
		st.Limitation = m.degraded.Limitation
		st.Fix = m.degraded.Fix
		st.Mechanism = m.degraded.Mechanism
	}
	if m.lastErr != nil && !st.Held {
		st.Err = m.lastErr.Error()
	}
	if st.Held && !m.lingerTo.IsZero() {
		if d := m.lingerTo.Sub(m.now()); d > 0 {
			st.LingerRemaining = d
		}
	}
	return st
}

// Close releases the hold unconditionally and refuses further use. This is the
// safety property: whatever the mode, whatever the refcount, hv exiting must
// not leave the machine pinned awake.
//
// Close is idempotent, and it releases even if the refcount is still positive —
// a leaked Hold token must not outlive the process.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	m.clearLingerLocked()
	m.tokens, m.modeHold, m.agents = 0, false, false
	m.working = nil
	err := m.inh.Release()
	if err != nil {
		m.lastErr = err
	}
	if m.statePath != "" {
		_ = RemoveState(m.statePath, m.pid)
		m.lastState = nil
	}
	return err
}
