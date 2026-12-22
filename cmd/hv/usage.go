package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/ui"
	tokens "github.com/Dukotah/hv/internal/usage"
)

// chat is one agent chat anywhere on this machine, as `hv usage -json` and the
// list_chats tool give it.
type chat struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	CWD   string `json:"cwd"`
	State string `json:"state"`
	Why   string `json:"why"`
	// InHV reports whether the chat runs in an hv pane, which is what decides
	// whether hv can read its screen, type into it or stop it.
	InHV  bool           `json:"inHv"`
	Usage *tokens.Report `json:"usage,omitempty"` // absent when there is no transcript to read
}

type chatsDoc struct {
	Schema int    `json:"schema"`
	Chats  []chat `json:"chats"`
}

// usageReader is kept for the life of the process, so a long-lived one
// (`hv mcp`) reads each transcript once and then only what is appended.
var usageReader = &tokens.Reader{}

// readUsage is a session's usage, or nil when its transcript cannot be found.
func readUsage(s fleet.Session, now time.Time) *tokens.Report {
	path, ok := agents.ClaudeTranscript(s.CWD, s.SessionID)
	if !ok {
		return nil
	}
	rep, err := usageReader.Read(path, now)
	if err != nil {
		return nil
	}
	return &rep
}

// listChats scans the machine as `hv -json` does and adds what each chat used,
// heaviest first.
func listChats(ctx context.Context) ([]chat, error) {
	screens, release := daemonScreens()
	defer release()
	srcs, _ := sources(screens)
	items, err := scan(ctx, srcs)
	nameOwned(ctx, items, screens)
	return chatsFrom(items, ownedPIDs(ctx, screens), time.Now()), err
}

func ownedPIDs(ctx context.Context, mgr session.Manager) map[int]bool {
	out := map[int]bool{}
	if mgr == nil {
		return out
	}
	list, err := mgr.List(ctx)
	if err != nil {
		return out
	}
	for _, in := range list {
		for _, p := range in.Panes {
			if p.Pid > 0 && !p.Exited {
				out[p.Pid] = true
			}
		}
	}
	return out
}

func chatsFrom(items []rank.Item, owned map[int]bool, now time.Time) []chat {
	out := make([]chat, 0, len(items))
	for _, it := range items {
		s := it.Session
		out = append(out, chat{
			ID: s.ID, Name: s.Name, CWD: s.CWD, State: string(s.State), Why: it.Why,
			InHV: owned[s.PID], Usage: readUsage(s, now),
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return newTokens(out[i]) > newTokens(out[j]) })
	return out
}

func newTokens(c chat) int64 {
	if c.Usage == nil {
		return -1
	}
	return c.Usage.Tokens.New()
}

// runUsage implements `hv usage [-json]`.
func runUsage(args []string) int {
	fs := newFlagSet("usage")
	asJSON := fs.Bool("json", false, "print JSON (schema in docs/AGENT-API.md)")
	pos, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintln(os.Stderr, "hv: usage takes no arguments")
		return exitUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	chats, err := listChats(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: scan incomplete: %v\n", err)
	}
	if *asJSON {
		if err := writeJSON(os.Stdout, chatsDoc{agentapi.Schema, chats}); err != nil {
			return exitFor(err)
		}
		return exitOK
	}
	printUsage(os.Stdout, chats)
	return exitOK
}

func printUsage(w io.Writer, chats []chat) {
	if len(chats) == 0 {
		fmt.Fprintln(w, "no agent sessions found")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tNEW TOKENS\tOUTPUT\tCACHE READ\tLAST 5 MIN\tNOTE")
	for _, c := range chats {
		name := c.Name
		if name == "" {
			name = c.ID
		}
		name = ui.Truncate(name, nameBudget)
		u := c.Usage
		if u == nil {
			fmt.Fprintf(tw, "%s\t%s\t-\t-\t-\t-\tno transcript hv can read\n", name, c.State)
			continue
		}
		note := ""
		if u.Repeats > 0 {
			note = fmt.Sprintf("same %s call %d times in a row", u.RepeatTool, u.Repeats)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, c.State, tokens.Short(u.Tokens.New()),
			tokens.Short(u.Tokens.Output), tokens.Short(u.Tokens.CacheRead), tokens.Short(u.Recent), note)
	}
	_ = tw.Flush()
}

// mcpChats is listChats for `hv mcp`.
func mcpChats(ctx context.Context) (json.RawMessage, int, error) {
	chats, err := listChats(ctx)
	if err != nil && len(chats) == 0 {
		return nil, 0, err
	}
	b, err := json.Marshal(chatsDoc{agentapi.Schema, chats})
	return b, len(chats), err
}
