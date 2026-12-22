// Package usage reads what an agent chat has spent from the agent's own record
// of it: the transcript Claude Code writes for every conversation, whether or
// not hv started it.
//
// It is the one source that is both exact and universal. A screen shows no
// token counts, hooks carry none, and hv owns no pane for a chat in somebody
// else's window; the transcript has the API's own usage block for every reply.
//
// It is read-only and carries numbers and tool NAMES only. A prompt, a reply
// or a tool's arguments never leave this package: arguments are compared by
// hash, to notice an agent making the same call over and over.
package usage

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tokens are token counts as the API reports them. New work is Input,
// CacheWrite and Output; CacheRead is the conversation being read again on
// each reply, which is usually far larger and far cheaper, so it is never
// added to the others.
type Tokens struct {
	Input      int64 `json:"input"`
	CacheWrite int64 `json:"cacheWrite"`
	CacheRead  int64 `json:"cacheRead"`
	Output     int64 `json:"output"`
}

// New is everything but the cache reads.
func (t Tokens) New() int64 { return t.Input + t.CacheWrite + t.Output }

func (t *Tokens) add(o Tokens) {
	t.Input += o.Input
	t.CacheWrite += o.CacheWrite
	t.CacheRead += o.CacheRead
	t.Output += o.Output
}

// Window is how far back Report.Recent looks.
const Window = 5 * time.Minute

// RepeatWarn is how many identical tool calls in a row are worth a warning.
// Measured over 243 real transcripts (15,961 calls): 236 never made more than
// three in a row, and four made six or more.
const RepeatWarn = 6

// Report is what one chat has used, its subagents included.
type Report struct {
	Tokens  Tokens    `json:"tokens"`
	Replies int       `json:"replies"`
	Recent  int64     `json:"recentTokens"` // new tokens in the last Window
	Model   string    `json:"model,omitempty"`
	LastAt  time.Time `json:"lastReplyAt,omitzero"`
	// Subagents is how many subagent transcripts are counted in.
	Subagents int `json:"subagents,omitempty"`
	// RepeatTool and Repeats describe the run of identical calls (same tool,
	// same arguments) the chat's most recent calls end in. Repeats is set only
	// from RepeatWarn up.
	RepeatTool string `json:"repeatTool,omitempty"`
	Repeats    int    `json:"repeats,omitempty"`
}

// Reader reads transcripts and remembers how far it got, so following a chat
// costs only what was appended. Safe for concurrent use; the zero value works.
type Reader struct {
	mu    sync.Mutex
	files map[string]*file
}

type reply struct {
	tokens Tokens
	at     time.Time
}

type file struct {
	offset int64
	// One reply is written as several lines, one per content block, each with
	// the usage so far: keyed by message id, the last one wins.
	replies map[string]reply
	model   string
	calls   map[string]bool // tool call ids already counted
	lastSig [sha256.Size]byte
	tool    string
	run     int
}

// Read reports on the chat at path. A chat nobody has typed into has no
// transcript, which is an fs.ErrNotExist.
func (r *Reader) Read(path string, now time.Time) (Report, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.files == nil {
		r.files = map[string]*file{}
	}
	main, err := r.follow(path)
	if err != nil {
		return Report{}, err
	}
	var rep Report
	rep.Model = main.model
	if main.run >= RepeatWarn {
		rep.RepeatTool, rep.Repeats = main.tool, main.run
	}
	rep.count(main, now)

	// <id>.jsonl keeps its subagents under <id>/subagents.
	dir := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil // one unreadable subagent does not cost the chat its count
		}
		if f, err := r.follow(p); err == nil {
			rep.Subagents++
			rep.count(f, now)
		}
		return nil
	})
	return rep, nil
}

func (rep *Report) count(f *file, now time.Time) {
	for _, x := range f.replies {
		rep.Replies++
		rep.Tokens.add(x.tokens)
		if x.at.After(rep.LastAt) {
			rep.LastAt = x.at
		}
		if now.Sub(x.at) <= Window {
			rep.Recent += x.tokens.New()
		}
	}
}

// follow reads what was appended to path since the last time.
func (r *Reader) follow(path string) (*file, error) {
	h, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			delete(r.files, path)
		}
		return nil, err
	}
	defer func() { _ = h.Close() }()
	st, err := h.Stat()
	if err != nil {
		return nil, err
	}
	f := r.files[path]
	if f == nil || st.Size() < f.offset {
		// New, or rewritten shorter: what was counted is no longer there.
		f = &file{replies: map[string]reply{}, calls: map[string]bool{}}
		r.files[path] = f
	}
	if st.Size() == f.offset {
		return f, nil
	}
	if _, err := h.Seek(f.offset, io.SeekStart); err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(h, 1<<16)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			// A last line with no newline is still being written: leave it.
			if errors.Is(err, io.EOF) {
				return f, nil
			}
			return nil, err
		}
		f.offset += int64(len(line))
		f.line(line)
	}
}

type record struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Message   struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *struct {
			Input      int64 `json:"input_tokens"`
			CacheWrite int64 `json:"cache_creation_input_tokens"`
			CacheRead  int64 `json:"cache_read_input_tokens"`
			Output     int64 `json:"output_tokens"`
		} `json:"usage"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

func (f *file) line(line []byte) {
	// Most lines are not replies, and some are megabytes: do not parse those.
	if !bytes.Contains(line, []byte(`"assistant"`)) {
		return
	}
	var rec record
	if json.Unmarshal(line, &rec) != nil || rec.Type != "assistant" || rec.Message.ID == "" {
		return
	}
	m := rec.Message
	if m.Model != "" && !strings.HasPrefix(m.Model, "<") { // "<synthetic>" is Claude Code itself
		f.model = m.Model
	}
	if u := m.Usage; u != nil {
		f.replies[m.ID] = reply{Tokens{u.Input, u.CacheWrite, u.CacheRead, u.Output}, rec.Timestamp}
	}
	var blocks []struct {
		Type  string          `json:"type"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(m.Content, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		if b.Type != "tool_use" || f.calls[b.ID] {
			continue
		}
		f.calls[b.ID] = true
		sig := sha256.Sum256(append([]byte(b.Name+"\x00"), b.Input...))
		if f.run > 0 && sig == f.lastSig {
			f.run++
		} else {
			f.lastSig, f.tool, f.run = sig, b.Name, 1
		}
	}
}

// Short renders a token count for a person: 950, 12.3k, 4.1M.
func Short(n int64) string {
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 999_950:
		return strconv.FormatFloat(float64(n)/1e3, 'f', 1, 64) + "k"
	default:
		return strconv.FormatFloat(float64(n)/1e6, 'f', 1, 64) + "M"
	}
}
