package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Dukotah/hv/internal/atomicio"
)

// MarkerPrefix identifies a hook entry hv wrote. Marker is the current
// version of it.
//
// Every entry hv writes carries the marker as one of its argv elements, which
// is what makes install idempotent and uninstall exact: hv removes entries
// whose argv contains MarkerPrefix and NOTHING else, so a third-party hook on
// the same event — even one that also runs an `hv` binary — survives untouched.
// The version in it is what lets a newer install recognise and replace an
// older hv's work instead of stacking a second entry beside it.
const (
	MarkerPrefix  = "hv-agent-hook/v"
	MarkerVersion = 1
	Marker        = MarkerPrefix + "1"

	// MarkerFlag is the flag the marker travels in. hv's own agent-hook
	// command must accept and ignore it.
	MarkerFlag = "--marker"
	// StateDirFlag pins the state directory into the installed entry, so the
	// hook writes where the hv that installed it reads, even if the user's
	// cache dir later resolves differently.
	StateDirFlag = "--state-dir"
	// HookSubcommand is the hv subcommand an installed entry invokes.
	HookSubcommand = "agent-hook"
)

var markerRe = regexp.MustCompile(`hv-agent-hook/v(\d+)`)

// BackupSuffix is appended to the settings path for the one backup hv keeps.
// "On the FIRST rewrite of a given file" is the rule (docs/ROADMAP.md): the
// backup is the user's file as hv first found it, and later installs never
// overwrite it, because the second rewrite's "before" state already contains
// hv's own entries and is worth nothing as a restore point.
const BackupSuffix = ".hv.bak"

// DefaultEvents are the hook events hv installs.
//
// The set is chosen to carry the three transitions the Inbox rests on with the
// fewest invocations: a prompt went in (UserPromptSubmit → working), the turn
// ended (Stop → idle), somebody is being asked (Notification /
// PermissionRequest / Elicitation → needs_input), plus the session's own
// lifecycle so state files can be pruned (SessionStart / SessionEnd).
//
// PreToolUse and PostToolUse are deliberately NOT installed. They fire on
// every tool call — hundreds per turn — and all they would say is "working",
// which the daemon listing already reports as busy. docs/ROADMAP.md calls hook
// storms out as a risk; the cheapest mitigation is not to subscribe to the
// storm. classify() still handles them, so a user who adds them by hand gets
// correct behaviour.
var DefaultEvents = []string{
	EventSessionStart,
	EventUserPromptSubmit,
	EventStop,
	EventNotification,
	EventPermissionRequest,
	EventElicitation,
	EventSessionEnd,
}

// Installer writes hv's hook entries into a harness's settings file.
//
// The zero value is usable: it installs DefaultEvents for Claude Code, calling
// the running hv binary. Everything is a field so the tests can drive it
// against a fixture without touching anything real — and they must, because
// the live file this manipulates is the one every Claude Code session on the
// machine reads.
type Installer struct {
	// Binary is the hv executable the entries invoke; "" resolves
	// os.Executable() at install time, falling back to "hv" on PATH.
	Binary string
	// Harness is the harness name passed to agent-hook; "" means claude-code.
	Harness string
	// Events are the hook events to install; nil means DefaultEvents.
	Events []string
	// Dir is the state dir pinned into the entries; "" leaves the hook to
	// resolve DefaultDir() itself at fire time.
	Dir string
	// TimeoutSec is the per-entry timeout; 0 means DefaultTimeoutSec.
	TimeoutSec int
}

// DefaultTimeoutSec bounds one hook invocation. hv's hook does one JSON parse
// and one file write, so a second is already ten times too long; the timeout
// exists so a wedged filesystem cannot stall the user's agent.
const DefaultTimeoutSec = 5

// Install writes hv's hook entries into the settings file at path, using the
// default Installer.
func Install(settingsPath string) error { return Installer{}.Install(settingsPath) }

// Uninstall removes exactly the entries hv wrote from the settings file at path.
func Uninstall(settingsPath string) error { return Installer{}.Uninstall(settingsPath) }

// Status reports whether hv's entries are present, and whether they are what
// the running hv would write now.
func Status(settingsPath string) (installed bool, current bool, err error) {
	return Installer{}.Status(settingsPath)
}

func (in Installer) events() []string {
	if len(in.Events) > 0 {
		return in.Events
	}
	return DefaultEvents
}

func (in Installer) harness() string {
	if in.Harness != "" {
		return in.Harness
	}
	return HarnessClaudeCode
}

func (in Installer) timeout() int {
	if in.TimeoutSec > 0 {
		return in.TimeoutSec
	}
	return DefaultTimeoutSec
}

func (in Installer) binary() string {
	if in.Binary != "" {
		return in.Binary
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return "hv"
}

// entryJSON is one command hook entry, in the exec form.
//
// args, not a shell string, is a deliberate choice. Claude Code's schema says
// of args: "When present, `command` is resolved as an executable and spawned
// directly with these arguments — no shell." That removes the entire class of
// bug hv would otherwise own: a Windows path with spaces, a quote in a cache
// dir, bash on POSIX versus PowerShell on Windows. The marker rides in argv
// for the same reason — a shell comment would need a shell.
//
// async: true is the other load-bearing field. An async hook "runs in
// background without blocking", which is the only honest way to satisfy "a
// hook that hangs hangs the user's agent". Combined with the timeout, hv's
// hook cannot cost the user a turn.
type entryJSON struct {
	Type    string   `json:"type"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Timeout int      `json:"timeout"`
	Async   bool     `json:"async"`
}

func (in Installer) entry(event string) entryJSON {
	args := []string{HookSubcommand, MarkerFlag + "=" + Marker}
	if in.Dir != "" {
		args = append(args, StateDirFlag+"="+in.Dir)
	}
	args = append(args, in.harness(), event)
	return entryJSON{
		Type:    "command",
		Command: in.binary(),
		Args:    args,
		Timeout: in.timeout(),
		Async:   true,
	}
}

// group is the {matcher, hooks:[...]} wrapper Claude Code's settings schema
// requires around hook entries.
//
// hv writes an EMPTY matcher rather than omitting the key, and that choice is
// load-bearing. Claude Code 2.1.325's own validator describes the shape as
// "a matcher + hooks array. The matcher is a string: a tool name (\"Bash\"),
// pipe-separated list (\"Edit|Write\"), or empty to match all", its documented
// structure always carries the key, and PermissionRequest — which hv installs
// — is one of the TOOL events the binary calls out as taking a matcher
// ("holds PreToolUse/PermissionRequest hooks where a matcher was expected").
// The cost of being wrong is not hv's: the same binary says "a PreToolUse/
// PermissionRequest hook that cannot be loaded does not run, nor does any
// other hook of the document", so an entry hv got wrong would silently
// disable the user's OWN hooks, permission guards included. An empty matcher
// is explicitly "match all", so writing it can only ever be the safe side.
func (in Installer) group(event string) (json.RawMessage, error) {
	e := in.entry(event)
	body, err := json.Marshal(groupJSON{Matcher: "", Hooks: []entryJSON{e}})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(body), nil
}

// groupJSON is the group wrapper, as a struct so the key order hv emits is
// fixed (matcher, then hooks) rather than whatever a map marshals to.
type groupJSON struct {
	Matcher string      `json:"matcher"`
	Hooks   []entryJSON `json:"hooks"`
}

// Install adds hv's hook entries to settingsPath, replacing any it wrote
// before, and leaving everything else exactly as it was.
//
// The discipline, all of it acceptance-gated by install_test.go:
//   - a missing file is created (hv authors it); a missing parent dir too
//   - an unparseable file is REFUSED, never rewritten
//   - a .hv.bak of the original is kept on the first rewrite only
//   - the replacement is atomic (atomicio: temp file, fsync, rename)
//   - a symlink is followed and its TARGET rewritten, so hv never replaces a
//     link with a regular file
//   - a no-op install writes nothing at all, so it cannot churn the backup
func (in Installer) Install(settingsPath string) error {
	path, err := resolveTarget(settingsPath)
	if err != nil {
		return err
	}
	orig, existed, perm, err := readSettings(path)
	if err != nil {
		return err
	}

	next, err := in.render(path, orig, existed)
	if err != nil {
		return err
	}
	if existed && bytes.Equal(next, orig) {
		return nil // already current: touch nothing
	}
	if existed {
		if err := keepBackup(path, orig, perm); err != nil {
			return err
		}
	}
	if err := atomicio.WriteFile(path, next, perm); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// Uninstall removes every entry hv wrote and nothing else.
//
// When the result is byte-for-byte the same document as the .hv.bak hv kept —
// which is the normal case, since all hv did was add its own entries — the
// backup's ORIGINAL BYTES are restored instead of hv's re-rendering, so an
// install→uninstall round trip leaves the user's file exactly as it was,
// whatever its indentation and key order. That is the acceptance test in
// docs/ROADMAP.md ("survives install→uninstall byte-identical"), and the
// comparison is what makes restoring the backup safe: hv only ever writes
// those bytes back when the document it computed is equivalent to them.
func (in Installer) Uninstall(settingsPath string) error {
	path, err := resolveTarget(settingsPath)
	if err != nil {
		return err
	}
	orig, existed, perm, err := readSettings(path)
	if err != nil {
		return err
	}
	if !existed {
		return nil // nothing hv wrote can be in a file that is not there
	}
	root, trailingNL, err := parseSettings(path, orig, existed)
	if err != nil {
		return err
	}
	hooks, err := hooksObject(root)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	removed, err := stripOurs(hooks, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if removed == 0 {
		return nil
	}
	if hooks.len() == 0 {
		root.del("hooks")
	} else {
		root.set("hooks", mustMarshalObject(hooks))
	}
	next, err := encodeDocument(root, trailingNL)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	next = withBOM(orig, next)

	bakPath := path + BackupSuffix
	usedBackup := false
	if bak, err := os.ReadFile(bakPath); err == nil {
		if same, err := sameDocument(bak, next); err == nil && same {
			next, usedBackup = bak, true
		}
	}
	if bytes.Equal(next, orig) {
		return nil
	}
	if err := atomicio.WriteFile(path, next, perm); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if usedBackup {
		// The backup has served its purpose and holds nothing the live file
		// does not; leaving it behind would be hv litter in the user's config
		// directory, and uninstall's job is to remove what hv wrote.
		_ = os.Remove(bakPath)
	}
	return nil
}

// Status reports whether hv's entries are in settingsPath, and whether they
// match what this hv would write now.
//
// current is defined as "Install would change nothing", which folds every way
// an entry can drift — an older marker version, a stale binary path, a changed
// state dir, a duplicate, a missing event — into one honest answer.
func (in Installer) Status(settingsPath string) (installed bool, current bool, err error) {
	path, err := resolveTarget(settingsPath)
	if err != nil {
		return false, false, err
	}
	orig, existed, _, err := readSettings(path)
	if err != nil {
		return false, false, err
	}
	if !existed {
		return false, false, nil
	}
	root, _, err := parseSettings(path, orig, existed)
	if err != nil {
		return false, false, err
	}
	hooks, err := hooksObject(root)
	if err != nil {
		return false, false, fmt.Errorf("%s: %w", path, err)
	}

	count, _, err := countOurs(hooks)
	if err != nil {
		return false, false, fmt.Errorf("%s: %w", path, err)
	}
	installed = count > 0

	// "current" is "Install would change nothing", computed by running the
	// very same transform Install runs — not a second copy of it, because two
	// copies of this rule would drift and Status's whole value is that it
	// answers for Install.
	want, err := in.render(path, orig, existed)
	if err != nil {
		return installed, false, err
	}
	return installed, bytes.Equal(want, orig), nil
}

// Preview is `hooks install --dry-run`: it returns the file as it is now and
// as Install would leave it, without writing anything. Equal slices mean
// Install is a no-op. docs/ROADMAP.md asks for a diff printer; the diff itself
// belongs to the command, which owns the terminal, so this hands over the two
// documents and nothing else.
func (in Installer) Preview(settingsPath string) (current, next []byte, err error) {
	path, err := resolveTarget(settingsPath)
	if err != nil {
		return nil, nil, err
	}
	orig, existed, _, err := readSettings(path)
	if err != nil {
		return nil, nil, err
	}
	next, err = in.render(path, orig, existed)
	if err != nil {
		return nil, nil, err
	}
	return orig, next, nil
}

// render is the one place the install transform lives: strip every entry hv
// wrote, append the current entry for each installed event, and re-encode.
// Install, Status and Preview all go through it, so they cannot disagree.
func (in Installer) render(path string, orig []byte, existed bool) ([]byte, error) {
	root, trailingNL, err := parseSettings(path, orig, existed)
	if err != nil {
		return nil, err
	}
	hooks, err := hooksObject(root)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	order := append([]string(nil), hooks.keys...)
	if _, err := stripOurs(hooks, nil); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, ev := range in.events() {
		grp, err := in.group(ev)
		if err != nil {
			return nil, err
		}
		arr, err := eventArray(hooks, ev)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		hooks.set(ev, mustMarshalArray(append(arr, grp)))
	}
	keepOrder(hooks, order)
	if hooks.len() == 0 {
		root.del("hooks")
	} else {
		root.set("hooks", mustMarshalObject(hooks))
	}
	next, err := encodeDocument(root, trailingNL)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return withBOM(orig, next), nil
}

// keepOrder puts the keys that were in order back where they were, and the
// new ones after them. Stripping hv's entries deletes an event whose array
// held nothing else, and re-adding it then appended it at the end: on a file
// whose "Stop" array was empty to begin with, every install moved "Stop" to
// the end, so install was never a no-op and Status never said current (found
// by FuzzInstallUninstall).
func keepOrder(o *jsonObject, order []string) {
	seen := make(map[string]bool, len(o.keys))
	keys := make([]string, 0, len(o.keys))
	for _, k := range order {
		if _, ok := o.vals[k]; ok && !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	for _, k := range o.keys {
		if !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	o.keys = keys
}

// utf8BOM is the UTF-8 byte-order mark. Windows tools write it often
// (Windows PowerShell 5's Set-Content -Encoding UTF8, Out-File, some editors),
// and encoding/json rejects it as "invalid character 'ï'" (#108). hv reads past
// it and writes it back, so a file that had one keeps it and install→uninstall
// stays byte-identical.
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// withBOM puts orig's byte-order mark, if it had one, in front of next.
func withBOM(orig, next []byte) []byte {
	if !bytes.HasPrefix(orig, utf8BOM) || bytes.HasPrefix(next, utf8BOM) {
		return next
	}
	return append(append([]byte(nil), utf8BOM...), next...)
}

// resolveTarget follows a symlink to the file hv should rewrite. Replacing a
// symlink with a regular file would quietly detach a user who keeps their
// dotfiles in a repo and links them into place.
func resolveTarget(settingsPath string) (string, error) {
	p := strings.TrimSpace(settingsPath)
	if p == "" {
		return "", errors.New("hook: no settings path given")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("hook: %s: %w", p, err)
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return abs, nil
		}
		return "", fmt.Errorf("hook: %s: %w", abs, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return abs, nil
	}
	target, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("hook: %s: resolve symlink: %w", abs, err)
	}
	return target, nil
}

func readSettings(path string) (data []byte, existed bool, perm os.FileMode, err error) {
	// A settings file can hold credentials-adjacent configuration, so a file
	// hv creates is owner-only; a file that exists keeps its own mode.
	perm = os.FileMode(0o600)
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, perm, nil
		}
		return nil, false, perm, fmt.Errorf("hook: read %s: %w", path, err)
	}
	if fi, statErr := os.Stat(path); statErr == nil {
		perm = fi.Mode().Perm()
	}
	return b, true, perm, nil
}

// parseSettings parses the document, REFUSING anything it cannot read. An
// unparseable settings.json is the one case where doing nothing is clearly
// right: hv cannot tell a corrupt file from a format it does not know, and
// rewriting either one destroys the user's configuration.
func parseSettings(path string, data []byte, existed bool) (*jsonObject, bool, error) {
	data = bytes.TrimPrefix(data, utf8BOM)
	if !existed || len(bytes.TrimSpace(data)) == 0 {
		return newObject(), true, nil
	}
	root, err := parseObject(data)
	if err != nil {
		return nil, false, fmt.Errorf("hook: refusing to rewrite %s: it is not readable JSON (%w)", path, err)
	}
	return root, bytes.HasSuffix(data, []byte("\n")), nil
}

func hooksObject(root *jsonObject) (*jsonObject, error) {
	raw, ok := root.get("hooks")
	if !ok || len(bytes.TrimSpace(raw)) == 0 {
		return newObject(), nil
	}
	o, err := parseObject(raw)
	if err != nil {
		return nil, fmt.Errorf(`refusing to rewrite: "hooks" is not an object (%w)`, err)
	}
	return o, nil
}

func eventArray(hooks *jsonObject, event string) ([]json.RawMessage, error) {
	raw, ok := hooks.get(event)
	if !ok || len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	arr, err := parseArray(raw)
	if err != nil {
		return nil, fmt.Errorf(`refusing to rewrite: "hooks".%s is not an array (%w)`, event, err)
	}
	return arr, nil
}

// stripOurs removes every hv-authored entry. events limits it to those event
// names; nil means every event present in the file, which is what uninstall
// needs so an entry hv wrote for an event it no longer installs still goes.
func stripOurs(hooks *jsonObject, events []string) (int, error) {
	names := events
	if names == nil {
		names = append([]string(nil), hooks.keys...)
	}
	removed := 0
	for _, ev := range names {
		arr, err := eventArray(hooks, ev)
		if err != nil {
			return removed, err
		}
		if arr == nil {
			continue
		}
		kept := make([]json.RawMessage, 0, len(arr))
		evRemoved := 0
		for _, grp := range arr {
			next, n, keep, err := filterGroup(grp)
			if err != nil {
				return removed, err
			}
			evRemoved += n
			if keep {
				kept = append(kept, next)
			}
		}
		removed += evRemoved
		if evRemoved == 0 {
			// Untouched: leave the user's own bytes in place rather than
			// re-serialising them.
			continue
		}
		if len(kept) == 0 {
			hooks.del(ev)
			continue
		}
		hooks.set(ev, mustMarshalArray(kept))
	}
	return removed, nil
}

// filterGroup drops hv's entries from one {matcher?, hooks:[...]} group.
// A group left with no entries is dropped whole, because the schema requires a
// non-empty hooks list — leaving {"matcher":"x","hooks":[]} behind would make
// the user's settings file fail to load, which is a worse outcome than any
// amount of leftover.
func filterGroup(raw json.RawMessage) (json.RawMessage, int, bool, error) {
	grp, err := parseObject(raw)
	if err != nil {
		// Not a group object: not ours, so it is preserved untouched.
		return raw, 0, true, nil
	}
	entries, err := eventArray(grp, "hooks")
	if err != nil {
		return raw, 0, true, nil
	}
	if entries == nil {
		return raw, 0, true, nil
	}
	kept := make([]json.RawMessage, 0, len(entries))
	removed := 0
	for _, e := range entries {
		if isOurs(e) {
			removed++
			continue
		}
		kept = append(kept, e)
	}
	if removed == 0 {
		return raw, 0, true, nil
	}
	if len(kept) == 0 {
		return nil, removed, false, nil
	}
	grp.set("hooks", mustMarshalArray(kept))
	return mustMarshalObject(grp), removed, true, nil
}

func countOurs(hooks *jsonObject) (count int, maxVersion int, err error) {
	for _, ev := range hooks.keys {
		arr, err := eventArray(hooks, ev)
		if err != nil {
			return count, maxVersion, err
		}
		for _, grp := range arr {
			g, err := parseObject(grp)
			if err != nil {
				continue
			}
			entries, err := eventArray(g, "hooks")
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !isOurs(e) {
					continue
				}
				count++
				if v := entryVersion(e); v > maxVersion {
					maxVersion = v
				}
			}
		}
	}
	return count, maxVersion, nil
}

// isOurs reports whether one hook entry was written by hv, at any version.
// The test is the marker and only the marker: hv must not claim an entry
// merely because it invokes a binary called hv, since a user is entitled to
// wire up their own.
func isOurs(entry json.RawMessage) bool {
	var compact bytes.Buffer
	if err := json.Compact(&compact, entry); err != nil {
		return false
	}
	return bytes.Contains(compact.Bytes(), []byte(MarkerPrefix))
}

func entryVersion(entry json.RawMessage) int {
	m := markerRe.FindSubmatch(entry)
	if m == nil {
		return 0
	}
	v, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return 0
	}
	return v
}

// keepBackup writes path+BackupSuffix once, and only once, ever.
func keepBackup(path string, orig []byte, perm os.FileMode) error {
	bak := path + BackupSuffix
	if _, err := os.Lstat(bak); err == nil {
		return nil // first rewrite already happened
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("hook: %s: %w", bak, err)
	}
	if err := atomicio.WriteFile(bak, orig, perm); err != nil {
		return fmt.Errorf("hook: write backup %s: %w", bak, err)
	}
	return nil
}

// sameDocument reports whether two documents are the same JSON with the same
// key order, ignoring whitespace.
//
// Two more differences are ignored, because they are the two ways an
// install→uninstall round trip changes a document without changing what it
// says, and Uninstall uses this to decide that the backup's original bytes
// may be put back. An empty or whitespace-only file reads as an empty object,
// as parseSettings reads it. An empty "hooks" object, or an empty array for
// one event, is the same as none: install fills it, and uninstall, finding it
// empty again, drops the key.
// Without these a file that was "  \n", or that had `"hooks": {}`, came back
// re-indented after an install and an uninstall (found by
// FuzzInstallUninstall).
func sameDocument(a, b []byte) (bool, error) {
	ca, err := canonical(a)
	if err != nil {
		return false, err
	}
	cb, err := canonical(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(ca, cb), nil
}

func canonical(b []byte) ([]byte, error) {
	b = bytes.TrimPrefix(b, utf8BOM)
	if len(bytes.TrimSpace(b)) == 0 {
		return encodeDocument(newObject(), false)
	}
	o, err := parseObject(b)
	if err != nil {
		return nil, err
	}
	if raw, ok := o.get("hooks"); ok {
		if h, err := parseObject(raw); err == nil {
			// An event with an empty array is the same as no event: uninstall
			// drops an event whose array it emptied, even if it was empty
			// before install.
			for _, ev := range append([]string(nil), h.keys...) {
				if arr, err := parseArray(h.vals[ev]); err == nil && len(arr) == 0 {
					h.del(ev)
				}
			}
			if h.len() == 0 {
				o.del("hooks")
			} else {
				o.set("hooks", mustMarshalObject(h))
			}
		}
	}
	var buf bytes.Buffer
	if err := canonicalObject(&buf, o); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// canonicalObject and canonicalValue write a value with every string, key
// and nesting level spelled one way. The comparison has to reach inside: hv
// re-marshals the parts it edits, and encoding/json spells "&" as "\u0026"
// there while the backup keeps the user's "&", so a shallow comparison called
// two equal documents different and uninstall re-indented the file instead of
// restoring it (found by FuzzInstallUninstall in CI). Key order is kept,
// because a reordered document is not the same document to the person who
// wrote it.
func canonicalObject(buf *bytes.Buffer, o *jsonObject) error {
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := canonicalString(buf, k); err != nil {
			return err
		}
		buf.WriteByte(':')
		if err := canonicalValue(buf, o.vals[k]); err != nil {
			return err
		}
	}
	buf.WriteByte('}')
	return nil
}

func canonicalValue(buf *bytes.Buffer, raw json.RawMessage) error {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return errors.New("empty JSON value")
	}
	switch t[0] {
	case '{':
		o, err := parseObject(t)
		if err != nil {
			return err
		}
		return canonicalObject(buf, o)
	case '[':
		items, err := parseArray(t)
		if err != nil {
			return err
		}
		buf.WriteByte('[')
		for i, it := range items {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := canonicalValue(buf, it); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case '"':
		var str string
		if err := json.Unmarshal(t, &str); err != nil {
			return err
		}
		return canonicalString(buf, str)
	default:
		return json.Compact(buf, t)
	}
}

func canonicalString(buf *bytes.Buffer, str string) error {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(str); err != nil {
		return err
	}
	buf.Truncate(buf.Len() - 1) // Encode's newline
	return nil
}

// mustMarshalArray / mustMarshalObject re-serialise structures hv just took
// apart. The inputs are json.RawMessage values that already parsed, so a
// failure here is not a data problem but a bug in this file; panicking would
// still be wrong in a hook, so these return the compact form and swallow an
// impossible error into valid-but-empty JSON that the caller's own parse would
// then reject.
//
// Neither goes through json.Marshal. encoding/json HTML-escapes as it writes,
// RawMessage values included, so a user's `cd web && npm test` hook in an event
// hv appended to came back as `cd web \u0026\u0026 npm test`: the same JSON to a
// parser, but not the user's bytes, and not what "preserved byte-for-byte"
// promises (found by FuzzInstallUninstall in CI, on a key spelled "&000").
func mustMarshalArray(items []json.RawMessage) json.RawMessage {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, it := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := json.Compact(&buf, it); err != nil {
			return json.RawMessage("[]")
		}
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

func mustMarshalObject(o *jsonObject) json.RawMessage {
	var buf bytes.Buffer
	if err := o.encode(&buf, ""); err != nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(buf.Bytes())
}
