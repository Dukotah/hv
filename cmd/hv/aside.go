package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Dukotah/hv/internal/aside"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/ui"
)

// `hv ack`, `hv snooze` and `hv unsnooze`: the Console's m, z and Z from a
// shell (internal/ui/aside.go). The marks are shared through the cache file
// (internal/aside), so one set here shows in an open Console within a poll,
// and the daemon's notifier honours it with no Console open.
//
// An agent is named the way `hv -json` names it (its id, or a unique start
// of one, so "pid:1234" finds "pid:1234@lq2x9k0"), or by its name, or by the
// hv session it runs in. Setting a mark reads the fleet once, as `hv -once`
// does, and never starts a daemon.

// defaultSnooze is `hv snooze <agent>` with no duration.
const defaultSnooze = time.Hour

func runAck(args []string) int {
	fs := newFlagSet("ack")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "hv: ack needs one agent: hv ack <agent>")
		return 2
	}
	return setAside(fs.Arg(0), rank.AsideAck, 0)
}

func runSnooze(args []string) int {
	fs := newFlagSet("snooze")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	switch fs.NArg() {
	case 0:
		return listAside()
	case 1, 2:
	default:
		fmt.Fprintln(os.Stderr, "hv: usage: hv snooze <agent> [duration]")
		return 2
	}
	d := defaultSnooze
	if fs.NArg() == 2 {
		v, err := time.ParseDuration(fs.Arg(1))
		if err != nil || v <= 0 {
			fmt.Fprintf(os.Stderr, "hv: snooze: %q is not a duration like 15m or 2h\n", fs.Arg(1))
			return 2
		}
		d = v
	}
	return setAside(fs.Arg(0), rank.AsideSnooze, d)
}

func runUnsnooze(args []string) int {
	fs := newFlagSet("unsnooze")
	all := fs.Bool("all", false, "put back every agent that is set aside")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	path, now := aside.Path(), time.Now()
	if *all {
		if fs.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "hv: unsnooze -all takes no agent")
			return 2
		}
		n := 0
		err := aside.Update(path, now, func(m aside.Marks) bool {
			n = len(m)
			for id := range m {
				delete(m, id)
			}
			return n > 0
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "hv: unsnooze: %v\n", err)
			return 1
		}
		fmt.Printf("put back %d agent(s)\n", n)
		return 0
	}
	if fs.NArg() != 1 {
		if fs.NArg() == 0 {
			return listAside()
		}
		fmt.Fprintln(os.Stderr, "hv: usage: hv unsnooze <agent> | -all")
		return 2
	}
	ref := fs.Arg(0)
	marks, err := aside.Load(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: unsnooze: %v\n", err)
		return 1
	}
	id, err := markFor(marks, ref)
	if err != nil {
		// Not a mark's own id: resolve the name through the fleet.
		items, sids, release := asideScan()
		release()
		it, rerr := resolveAgent(items, sids, ref)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "hv: unsnooze: %v\n", rerr)
			return 1
		}
		if _, ok := marks[it.Session.ID]; !ok {
			fmt.Fprintf(os.Stderr, "hv: unsnooze: %s is not set aside\n", it.Session.ID)
			return 1
		}
		id = it.Session.ID
	}
	if err := aside.Update(path, now, func(m aside.Marks) bool { return m.Forget(id) }); err != nil {
		fmt.Fprintf(os.Stderr, "hv: unsnooze: %v\n", err)
		return 1
	}
	fmt.Printf("put back %s\n", id)
	return 0
}

// setAside marks the agent ref names.
func setAside(ref string, kind rank.AsideKind, d time.Duration) int {
	items, sids, release := asideScan()
	release()
	it, err := resolveAgent(items, sids, ref)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %s: %v\n", kind, err)
		return 1
	}
	now := time.Now()
	a, err := rank.NewAside(it.Session, kind, d, now)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %s: cannot set %s aside: %v\n", kind, it.Session.ID, err)
		return 1
	}
	a.Session = sids[it.Session.ID]
	if err := aside.Update(aside.Path(), now, func(m aside.Marks) bool { m[a.ID] = a; return true }); err != nil {
		fmt.Fprintf(os.Stderr, "hv: %s: %v\n", kind, err)
		return 1
	}
	name := it.Session.ID
	if it.Session.Name != "" {
		name = it.Session.Name + " (" + it.Session.ID + ")"
	}
	if kind == rank.AsideSnooze {
		fmt.Printf("snoozed %s until %s, or until it stops being %s\n", name, a.Until.Format("15:04"), a.State)
	} else {
		fmt.Printf("set %s aside until it stops being %s\n", name, a.State)
	}
	return 0
}

// listAside prints every mark, with the agent's name where the fleet still
// has it.
func listAside() int {
	marks, err := aside.Load(aside.Path())
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return 1
	}
	now := time.Now()
	marks.DropExpired(now) // shown as gone; the file is left to a writer
	if len(marks) == 0 {
		fmt.Println("nothing is set aside")
		return 0
	}
	items, _, release := asideScan()
	release()
	names := map[string]string{}
	for _, it := range items {
		names[it.Session.ID] = it.Session.Name
	}
	ids := make([]string, 0, len(marks))
	for id := range marks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tMARK\tUNTIL")
	for _, id := range ids {
		a := marks[id]
		until := "it stops being " + string(a.State)
		if a.Kind == rank.AsideSnooze {
			until = a.Until.Local().Format("15:04") + ", or " + until
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", id, ui.Truncate(names[id], nameBudget), a.Label(now), until)
	}
	_ = w.Flush()
	return 0
}

// asideScan reads the fleet once, as `hv -once` does, without starting a
// daemon, and maps each agent hv runs to its hv session id.
func asideScan() ([]rank.Item, map[string]string, func()) {
	screens, release := daemonScreens()
	srcs, _ := sources(screens)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	items, _ := scan(ctx, srcs)
	nameOwned(ctx, items, screens)
	return items, ownedSessions(ctx, items, screens), release
}

// ownedSessions maps each fleet id that runs in an hv pane to its session id,
// matched by the pane's process id as nameOwned matches.
func ownedSessions(ctx context.Context, items []rank.Item, mgr session.Manager) map[string]string {
	out := map[string]string{}
	if mgr == nil {
		return out
	}
	list, err := mgr.List(ctx)
	if err != nil {
		return out
	}
	byPID := map[int]string{}
	for _, in := range list {
		for _, p := range in.Panes {
			if p.Pid > 0 && !p.Exited {
				byPID[p.Pid] = string(in.ID)
			}
		}
	}
	for _, it := range items {
		if sid, ok := byPID[it.Session.PID]; ok && it.Session.PID > 0 {
			out[it.Session.ID] = sid
		}
	}
	return out
}

// resolveAgent finds the one agent ref names: its exact id, the hv session it
// runs in, its exact name, or a unique start of its id, in that order.
func resolveAgent(items []rank.Item, sids map[string]string, ref string) (rank.Item, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return rank.Item{}, fmt.Errorf("no agent named")
	}
	match := func(f func(rank.Item) bool) []rank.Item {
		var out []rank.Item
		for _, it := range items {
			if f(it) {
				out = append(out, it)
			}
		}
		return out
	}
	for _, f := range []func(rank.Item) bool{
		func(it rank.Item) bool { return it.Session.ID == ref },
		func(it rank.Item) bool { return sids[it.Session.ID] == ref },
		func(it rank.Item) bool { return it.Session.Name == ref },
		func(it rank.Item) bool { return strings.HasPrefix(it.Session.ID, ref) },
	} {
		switch got := match(f); len(got) {
		case 0:
			continue
		case 1:
			return got[0], nil
		default:
			ids := make([]string, 0, len(got))
			for _, it := range got {
				ids = append(ids, it.Session.ID)
			}
			return rank.Item{}, fmt.Errorf("%q matches %d agents: %s", ref, len(got), strings.Join(ids, ", "))
		}
	}
	return rank.Item{}, fmt.Errorf("no agent %q (hv -once lists them)", ref)
}

// markFor finds the mark ref names by its own id or a unique start of it.
func markFor(marks aside.Marks, ref string) (string, error) {
	if _, ok := marks[ref]; ok {
		return ref, nil
	}
	var got []string
	for id := range marks {
		if ref != "" && strings.HasPrefix(id, ref) {
			got = append(got, id)
		}
	}
	if len(got) == 1 {
		return got[0], nil
	}
	return "", fmt.Errorf("no mark %q", ref)
}

// applyAsideReadOnly applies the marks to a one-shot listing (`hv -once`,
// `hv -json`) and never writes the file: asking changes nothing.
func applyAsideReadOnly(items []rank.Item, now time.Time) []rank.Item {
	marks, err := aside.Load(aside.Path())
	if err != nil {
		return items
	}
	out, _ := rank.SetAside(items, marks, now)
	return out
}

// asideSession is what the daemon's notifier knows of a marked agent, in the
// form rank.Aside.Holds reads: the mark's own id, with the agent API's
// reading of the state and, when a hook decided it, when it began.
func asideSession(id, state string, lastChange time.Time) fleet.Session {
	return fleet.Session{ID: id, State: fleet.State(state), LastChange: lastChange}
}
