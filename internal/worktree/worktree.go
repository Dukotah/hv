// Package worktree gives an agent a git worktree of its own, so several agents
// can work on one repository without editing each other's files.
//
// `hv new -worktree` makes one: a new branch (hv/<name>) checked out in a new
// directory, and the agent starts there. hv never deletes one behind the
// person's back. `hv kill` leaves it, because the work in it may not be
// committed; `hv worktree rm` removes it, and refuses while it holds
// uncommitted changes or commits that are on no other branch.
//
// # Where they go
//
// By default <repo>/.hv/worktrees/<name>, inside the repository. A sibling
// directory (../<repo>-hv-<name>) was the other choice, and it was turned
// down: it puts a new directory next to the user's projects, where hv's own
// project picker and every other tool that scans a projects folder would
// offer it as one more repository. Inside the repository the location is
// found from the repository alone, moves with it, and is dot-prefixed, so
// `go ./...` and most tools skip it. The main checkout must not show it as
// untracked, and hv must not edit the user's .gitignore to achieve that, so
// the directory goes in .git/info/exclude: git's own per-clone ignore file,
// which is never committed. "worktree_dir" in config.json moves it.
//
// # Which ones are hv's
//
// A marker file, hv-worktree.json, in the worktree's own administrative
// directory inside .git (.git/worktrees/<id>/). git deletes that directory
// when the worktree is removed, so the marker lives and dies with the
// worktree and hv keeps no state of its own for it, which is a design rule
// (docs/ROADMAP.md: no durable state beyond the roster). A worktree without
// the marker was not made by hv, and nothing here lists, uses or removes it.
package worktree

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultDir is where worktrees go when config.json does not say:
	// relative to the repository's main checkout.
	DefaultDir = ".hv/worktrees"
	// BranchPrefix starts the name of every branch hv makes.
	BranchPrefix = "hv/"
	// MarkerFile is the ownership marker, in the worktree's git directory.
	MarkerFile = "hv-worktree.json"
)

// Who made a worktree. The overseer may remove only its own.
const (
	ByUser     = "user"
	ByOverseer = "overseer"
)

var (
	// ErrNoGit: git is not installed or not on PATH.
	ErrNoGit = errors.New("git is not installed or not on your PATH")
	// ErrNotRepo: the directory is not in a git repository.
	ErrNotRepo = errors.New("not in a git repository")
	// ErrExists: the branch or the directory is already there.
	ErrExists = errors.New("already exists")
	// ErrNotFound: no worktree of that name that hv made.
	ErrNotFound = errors.New("no such worktree")
	// ErrUnsafe: removing it would lose work.
	ErrUnsafe = errors.New("would lose work")
	// ErrRefused: the caller may not act on this worktree.
	ErrRefused = errors.New("refused")
)

// Marker is the ownership file's contents.
type Marker struct {
	Name    string    `json:"name"`
	Branch  string    `json:"branch"`
	Path    string    `json:"path"`
	Base    string    `json:"base,omitempty"`
	By      string    `json:"by"`
	Created time.Time `json:"created"`
}

// Worktree is one worktree hv made.
type Worktree struct {
	Name string `json:"name"`
	// Branch is the branch checked out in it now, which is the one hv made
	// unless somebody switched; "" when HEAD is detached.
	Branch string `json:"branch"`
	Path   string `json:"path"`
	// Repo is the repository's main checkout, when known.
	Repo    string    `json:"repo,omitempty"`
	By      string    `json:"by,omitempty"`
	Created time.Time `json:"created,omitzero"`
	// marker is the branch hv made, which Remove deletes.
	madeBranch string
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidName reports whether name can be a worktree name: one path element and
// one branch-name component, so it can never climb out of the worktree
// directory or make a branch git would reject.
func ValidName(name string) error {
	if !nameRE.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".") {
		return fmt.Errorf("%q is not a usable worktree name: use letters, digits, '.', '_' and '-', starting with a letter or digit", name)
	}
	return nil
}

// Location is where the worktree called name of the repository whose main
// checkout is root goes. setting is config.json's "worktree_dir": empty means
// [DefaultDir]; a relative path is inside the repository; an absolute one
// holds a directory per repository.
func Location(root, setting, name string) string {
	setting = strings.TrimSpace(setting)
	if setting == "" {
		setting = DefaultDir
	}
	if setting == "~" || strings.HasPrefix(setting, "~/") || strings.HasPrefix(setting, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			setting = filepath.Join(home, setting[1:])
		}
	}
	if filepath.IsAbs(setting) {
		return filepath.Join(setting, filepath.Base(root), name)
	}
	return filepath.Join(root, setting, name)
}

// Of reports the hv worktree dir is in, if it is in one. It only reads files —
// no git — so the Console and `hv status` can ask it for every agent on every
// refresh.
func Of(dir string) (Worktree, bool) {
	if dir == "" {
		return Worktree{}, false
	}
	d := filepath.Clean(dir)
	for {
		st, err := os.Lstat(filepath.Join(d, ".git"))
		if err == nil {
			if st.IsDir() {
				return Worktree{}, false // a main checkout, not a worktree
			}
			return read(d)
		}
		parent := filepath.Dir(d)
		if parent == d {
			return Worktree{}, false
		}
		d = parent
	}
}

// read reads the worktree whose top directory is top.
func read(top string) (Worktree, bool) {
	gitdir, ok := gitDirOf(top)
	if !ok {
		return Worktree{}, false
	}
	raw, err := os.ReadFile(filepath.Join(gitdir, MarkerFile))
	if err != nil {
		return Worktree{}, false
	}
	var m Marker
	if json.Unmarshal(raw, &m) != nil || m.Name == "" {
		return Worktree{}, false
	}
	w := Worktree{Name: m.Name, Path: top, By: m.By, Created: m.Created, madeBranch: m.Branch}
	if head, err := os.ReadFile(filepath.Join(gitdir, "HEAD")); err == nil {
		if ref, ok := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: refs/heads/"); ok {
			w.Branch = ref
		}
	}
	if common, err := os.ReadFile(filepath.Join(gitdir, "commondir")); err == nil {
		c := strings.TrimSpace(string(common))
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitdir, c)
		}
		if c = filepath.Clean(c); filepath.Base(c) == ".git" {
			w.Repo = filepath.Dir(c)
		}
	}
	return w, true
}

// gitDirOf follows a linked worktree's .git file to its git directory.
func gitDirOf(top string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(top, ".git"))
	if err != nil {
		return "", false
	}
	g, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	if !ok {
		return "", false
	}
	g = strings.TrimSpace(g)
	if !filepath.IsAbs(g) {
		g = filepath.Join(top, g)
	}
	return filepath.Clean(g), true
}

// git runs git in dir and returns its trimmed stdout. stderr becomes the error.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", ErrNoGit
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	// Never wait on a credential prompt or an editor nobody can see.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true", "LC_ALL=C")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		// LC_ALL=C above keeps this text stable. Said plainly rather than as
		// git's "fatal: not a git repository (or any of the parent
		// directories): .git" (#109).
		if strings.Contains(msg, "not a git repository") {
			return "", fmt.Errorf("%w: %s", ErrNotRepo, dir)
		}
		return "", fmt.Errorf("git %s: %s", args[0], msg)
	}
	return strings.TrimRight(out.String(), "\r\n"), nil
}

type listed struct {
	path, branch string
	bare         bool
}

// porcelain lists every worktree of the repository dir is in, main first.
func porcelain(ctx context.Context, dir string) ([]listed, error) {
	out, err := git(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var (
		all []listed
		cur *listed
	)
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		switch {
		case strings.HasPrefix(line, "worktree "):
			all = append(all, listed{path: filepath.Clean(filepath.FromSlash(strings.TrimPrefix(line, "worktree ")))})
			cur = &all[len(all)-1]
		case cur == nil:
		case strings.HasPrefix(line, "branch refs/heads/"):
			cur.branch = strings.TrimPrefix(line, "branch refs/heads/")
		case line == "bare":
			cur.bare = true
		}
	}
	return all, nil
}

// Root is the main checkout of the repository dir is in — also when dir is
// inside one of its worktrees, so worktrees are never nested in worktrees.
func Root(ctx context.Context, dir string) (string, error) {
	all, err := porcelain(ctx, dir)
	if err != nil {
		return "", err
	}
	if len(all) == 0 {
		return "", fmt.Errorf("%s is not in a git repository", dir)
	}
	if all[0].bare {
		return "", fmt.Errorf("%s is a bare repository; start the agent from a checkout", all[0].path)
	}
	return all[0].path, nil
}

// CreateOptions shapes [Create].
type CreateOptions struct {
	// Name names the worktree; its branch is hv/<Name>. Required.
	Name string
	// Unique makes a taken Name into Name-2, Name-3, ... rather than an
	// error. For a name hv chose itself, never for one the person typed.
	Unique bool
	// Reuse starts in the hv worktree of that name if there is one, or checks
	// out an existing hv/<Name> branch, instead of refusing.
	Reuse bool
	// Dir is config.json's "worktree_dir" (see [Location]).
	Dir string
	// By is who asked: [ByUser] or [ByOverseer].
	By string
}

// Create makes a worktree of the repository dir is in, on a new branch from
// dir's HEAD, and returns it. created is false when Reuse found one.
func Create(ctx context.Context, dir string, o CreateOptions) (w Worktree, created bool, err error) {
	if err := ValidName(o.Name); err != nil {
		return w, false, err
	}
	if o.By == "" {
		o.By = ByUser
	}
	root, err := Root(ctx, dir)
	if err != nil {
		return w, false, err
	}
	name := o.Name
	for n := 2; ; n++ {
		path := Location(root, o.Dir, name)
		branch := BranchPrefix + name
		_, statErr := os.Lstat(path)
		pathTaken := statErr == nil
		_, refErr := git(ctx, root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
		branchTaken := refErr == nil
		if errors.Is(refErr, ErrNoGit) {
			return w, false, refErr
		}
		switch {
		case !pathTaken && !branchTaken:
			w, err := add(ctx, dir, root, path, name, branch, true, o.By)
			return w, err == nil, err
		case o.Unique && n <= 100:
			name = fmt.Sprintf("%s-%d", o.Name, n)
			continue
		case !o.Reuse && pathTaken:
			return w, false, fmt.Errorf("%w: %s (give another name, or -reuse to start in it if hv made it)", ErrExists, path)
		case !o.Reuse:
			return w, false, fmt.Errorf("%w: branch %s (give another name, or -reuse to check it out)", ErrExists, branch)
		case pathTaken:
			got, ok := Of(path)
			if !ok || !sameDir(got.Path, path) {
				return w, false, fmt.Errorf("%w: %s exists and is not a worktree hv made, so hv will not use it", ErrRefused, path)
			}
			return got, false, nil
		default:
			w, err := add(ctx, dir, root, path, name, branch, false, o.By)
			return w, err == nil, err
		}
	}
}

// add runs `git worktree add` and marks the result as hv's. A worktree that
// cannot be marked is removed again: one hv made but cannot recognise is one
// it could never clean up.
func add(ctx context.Context, dir, root, path, name, branch string, newBranch bool, by string) (Worktree, error) {
	base, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		return Worktree{}, fmt.Errorf("the repository at %s has no commit to branch from yet", root)
	}
	if inside(root, path) {
		if err := exclude(ctx, root, path); err != nil {
			return Worktree{}, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return Worktree{}, err
	}
	args := []string{"worktree", "add", path, branch}
	if newBranch {
		args = []string{"worktree", "add", "-b", branch, path, base}
	}
	if _, err := git(ctx, dir, args...); err != nil {
		return Worktree{}, err
	}
	m := Marker{Name: name, Branch: branch, Path: path, Base: base, By: by, Created: time.Now().UTC()}
	if err := mark(path, m); err != nil {
		_, _ = git(ctx, root, "worktree", "remove", "--force", path)
		if newBranch {
			_, _ = git(ctx, root, "branch", "-D", branch)
		}
		return Worktree{}, fmt.Errorf("could not mark %s as hv's, so it was removed again: %w", path, err)
	}
	w, ok := read(path)
	if !ok {
		return Worktree{}, fmt.Errorf("made %s but cannot read it back", path)
	}
	return w, nil
}

func mark(path string, m Marker) error {
	gitdir, ok := gitDirOf(path)
	if !ok {
		return fmt.Errorf("%s has no .git file", path)
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(gitdir, MarkerFile), append(raw, '\n'), 0o644)
}

// exclude adds the worktree directory to .git/info/exclude, once. It never
// touches .gitignore, which is the user's and is committed.
func exclude(ctx context.Context, root, path string) error {
	rel, err := filepath.Rel(root, filepath.Dir(path))
	if err != nil {
		return err
	}
	line := "/" + filepath.ToSlash(rel) + "/"
	common, err := git(ctx, root, "rev-parse", "--git-common-dir")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(root, common)
	}
	file := filepath.Join(common, "info", "exclude")
	old, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, l := range strings.Split(string(old), "\n") {
		if strings.TrimSpace(l) == line {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	add := ""
	if len(old) > 0 && !bytes.HasSuffix(old, []byte("\n")) {
		add = "\n"
	}
	add += "# hv: agent worktrees (hv new -worktree)\n" + line + "\n"
	if _, err := f.WriteString(add); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// List is every worktree hv made in the repository dir is in.
func List(ctx context.Context, dir string) ([]Worktree, error) {
	all, err := porcelain(ctx, dir)
	if err != nil {
		return nil, err
	}
	var out []Worktree
	for i, l := range all {
		if i == 0 {
			continue // the main checkout
		}
		if w, ok := read(l.path); ok {
			out = append(out, w)
		}
	}
	return out, nil
}

// Find is the worktree hv made called name in the repository dir is in.
func Find(ctx context.Context, dir, name string) (Worktree, error) {
	list, err := List(ctx, dir)
	if err != nil {
		return Worktree{}, err
	}
	for _, w := range list {
		if w.Name == name {
			return w, nil
		}
	}
	return Worktree{}, fmt.Errorf("%w: hv made no worktree called %q in this repository (`hv worktree ls` lists them)", ErrNotFound, name)
}

// Changes is what removing a worktree would lose.
type Changes struct {
	// Dirty is the count of changed and untracked files (`git status`).
	Dirty int `json:"dirty"`
	// Unmerged is the count of commits on the worktree's branch, or its
	// detached HEAD, that no other branch or remote branch has.
	Unmerged int `json:"unmerged"`
}

// Safe reports whether removing loses nothing.
func (c Changes) Safe() bool { return c.Dirty == 0 && c.Unmerged == 0 }

func (c Changes) String() string {
	var parts []string
	if c.Dirty > 0 {
		parts = append(parts, fmt.Sprintf("%d uncommitted change(s)", c.Dirty))
	}
	if c.Unmerged > 0 {
		parts = append(parts, fmt.Sprintf("%d commit(s) on no other branch", c.Unmerged))
	}
	if len(parts) == 0 {
		return "clean"
	}
	return strings.Join(parts, ", ")
}

// Check reads what removing w would lose.
func Check(ctx context.Context, w Worktree) (Changes, error) {
	var c Changes
	st, err := git(ctx, w.Path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return c, err
	}
	for _, l := range strings.Split(st, "\n") {
		if strings.TrimSpace(l) != "" {
			c.Dirty++
		}
	}
	args := []string{"rev-list", "--count", "HEAD"}
	if w.madeBranch != "" {
		if _, err := git(ctx, w.Path, "rev-parse", "--verify", "--quiet", "refs/heads/"+w.madeBranch); err == nil {
			args = append(args, "refs/heads/"+w.madeBranch)
		}
	}
	// Only hv's branch is excluded: it is the one Remove deletes. Any other
	// branch survives the removal, so what it holds is not lost.
	args = append(args, "--not")
	if w.madeBranch != "" {
		args = append(args, "--exclude="+w.madeBranch)
	}
	args = append(args, "--branches", "--remotes")
	n, err := git(ctx, w.Path, args...)
	if err != nil {
		return c, err
	}
	if c.Unmerged, err = strconv.Atoi(strings.TrimSpace(n)); err != nil {
		return c, fmt.Errorf("git rev-list: unexpected output %q", n)
	}
	return c, nil
}

// RemoveOptions shapes [Remove].
type RemoveOptions struct {
	// Force removes even with uncommitted changes (they are lost) or commits
	// on no other branch (the branch is then kept, so they are not).
	Force bool
	// OnlyBy, when set, refuses a worktree somebody else made.
	OnlyBy string
}

// Removed is what [Remove] did.
type Removed struct {
	Worktree      Worktree `json:"worktree"`
	Changes       Changes  `json:"changes"`
	BranchDeleted bool     `json:"branchDeleted"`
	// BranchKept says why the branch was not deleted, when it was not.
	BranchKept string `json:"branchKept,omitempty"`
}

// Remove removes the worktree hv made called name in the repository dir is
// in, and its branch when that holds nothing no other branch has.
func Remove(ctx context.Context, dir, name string, o RemoveOptions) (Removed, error) {
	var r Removed
	w, err := Find(ctx, dir, name)
	if err != nil {
		return r, err
	}
	r.Worktree = w
	if o.OnlyBy != "" && w.By != o.OnlyBy {
		return r, fmt.Errorf("%w: %s was not made by the %s, so it is the person's", ErrRefused, w.Path, o.OnlyBy)
	}
	if r.Changes, err = Check(ctx, w); err != nil {
		return r, err
	}
	if !r.Changes.Safe() && !o.Force {
		return r, fmt.Errorf("%w: %s has %s; commit or merge it, or remove with -force", ErrUnsafe, w.Path, r.Changes)
	}
	root := w.Repo
	if root == "" {
		if root, err = Root(ctx, dir); err != nil {
			return r, err
		}
	}
	args := []string{"worktree", "remove", w.Path}
	if o.Force || r.Changes.Dirty > 0 {
		args = []string{"worktree", "remove", "--force", w.Path}
	}
	if _, err := git(ctx, root, args...); err != nil {
		return r, err
	}
	switch {
	case w.madeBranch == "":
	case r.Changes.Unmerged > 0:
		r.BranchKept = fmt.Sprintf("it has %d commit(s) no other branch has; `git branch -D %s` deletes it", r.Changes.Unmerged, w.madeBranch)
	default:
		if _, err := git(ctx, root, "branch", "-D", w.madeBranch); err != nil {
			r.BranchKept = err.Error()
		} else {
			r.BranchDeleted = true
		}
	}
	return r, nil
}

func inside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func sameDir(a, b string) bool {
	sa, err1 := os.Stat(a)
	sb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(sa, sb)
}
