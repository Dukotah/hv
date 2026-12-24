package respond

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
	"tuios.dev/harness"
)

// Fuzz targets for reading a prompt off an agent's screen (issue #73). The
// screen is whatever the agent, or a program it ran, printed: untrusted text
// that decides which keys hv offers to type into the agent.
//
// Run one locally with, for example:
//
//	go test -run='^$' -fuzz='^FuzzParseOptions$' -fuzztime=60s ./internal/respond

// fixtureScreens is every screen under testdata/screens, header dropped, as
// one newline-joined string each.
func fixtureScreens(t testing.TB) []string {
	files, err := filepath.Glob(filepath.Join("testdata", "screens", "*.txt"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no screen fixtures: %v", err)
	}
	var out []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, body, ok := strings.Cut(string(data), "\n---\n"); ok {
			out = append(out, strings.TrimRight(body, "\n"))
		}
	}
	return out
}

var extraMenus = []string{
	"Do you want to proceed?\n❯ 1. Yes\n  2. Yes, and don't ask again for: go test:*\n  3. No, and tell Claude what to do differently (esc)",
	"Here is the plan:\n1. read\n2. write\n\nProceed?\n› 1) Yes\n  2) No",
	"10. ten\n11. eleven\n12. twelve\n13. thirteen\n1. one\n2. two\n3. three\n4. four\n5. five\n6. six\n7. seven\n8. eight\n9. nine",
	"❯ 1. a label so long that it wraps\n      onto the next line\n  2. b\n\u00a0\u00a03.\u00a0nbsp",
	"> 0. zero\n> 00. zeros\n> 99. last\n  1.\n  2. ❯",
}

// numbered is a line that could have produced option n: the number, then "."
// or ")". It is the soundness half of the property: an option hv reports must
// be on the screen.
func numbered(lines []string, n int) bool {
	re := regexp.MustCompile(`(^|[^0-9])0*` + strconv.Itoa(n) + `[.)]`)
	for _, l := range lines {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

// checkOptions is what every ParseOptions result must satisfy: at most
// maxOptions entries, numbered 1..99 (one or two digits, as matched), strictly
// ascending and so unique, each with a non-empty label, and each actually
// numbered on some input line.
func checkOptions(t *testing.T, lines []string, opts []Option) {
	t.Helper()
	if len(opts) > maxOptions {
		t.Fatalf("%d options, cap is %d", len(opts), maxOptions)
	}
	for i, o := range opts {
		if o.Number < 1 || o.Number > 99 {
			t.Fatalf("option number %d out of range", o.Number)
		}
		if i > 0 && o.Number <= opts[i-1].Number {
			t.Fatalf("options not strictly ascending: %+v", opts)
		}
		if strings.TrimSpace(o.Label) == "" {
			t.Fatalf("option %d has an empty label", o.Number)
		}
		if !numbered(lines, o.Number) {
			t.Fatalf("option %d is on no input line: %q", o.Number, lines)
		}
	}
}

// FuzzParseOptions feeds arbitrary screen text to ParseOptions.
func FuzzParseOptions(f *testing.F) {
	for _, s := range fixtureScreens(f) {
		f.Add(s)
	}
	for _, s := range extraMenus {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, screen string) {
		lines := strings.Split(screen, "\n")
		opts := ParseOptions(lines)
		checkOptions(t, lines, opts)
	})
}

// FuzzPeek reads an arbitrary screen as each bundled harness would, end to
// end: rule match, prompt, options and the answers hv would offer to type.
// Properties:
//   - Peek never fails on a screen it was given;
//   - every answer bound to an option types exactly that option's single digit,
//     and the option is one of the ones reported (no answer types a two-digit
//     number, or a number that is not on the screen);
//   - nothing is offered unless the session reads as blocked;
//   - the same screen gives the same token (the stale-prompt check depends on
//     it).
func FuzzPeek(f *testing.F) {
	reg, errs := harness.Load()
	if reg == nil {
		f.Fatalf("no harness registry: %v", errs)
	}
	ids := reg.IDs()
	if len(ids) == 0 {
		f.Fatal("the registry has no harnesses")
	}
	claude := 0
	for i, id := range ids {
		if id == "claude-code" {
			claude = i
		}
	}
	for _, s := range fixtureScreens(f) {
		f.Add(uint8(claude), s)
	}
	for _, s := range extraMenus {
		f.Add(uint8(claude), s)
	}
	f.Fuzz(func(t *testing.T, which uint8, screen string) {
		id := ids[int(which)%len(ids)]
		lines := strings.Split(screen, "\n")
		p := &Peeker{
			Registry: reg,
			Screen:   func(context.Context, fleet.Session) ([]string, bool) { return lines, true },
		}
		sess := fleet.Session{ID: "pid:1", Harness: id, State: fleet.StateNeedsInput}
		got, err := p.Peek(context.Background(), sess)
		if err != nil {
			t.Fatalf("Peek: %v", err)
		}
		checkOptions(t, got.Lines, got.Options)
		if len(got.Answers) > 0 && !got.Blocked {
			t.Fatalf("answers offered on a screen that is not blocked: %+v", got)
		}
		for _, a := range got.Answers {
			if a.Option == 0 {
				continue
			}
			if a.Option < 1 || a.Option > maxDigitOption {
				t.Fatalf("answer %s types option %d", a.Action, a.Option)
			}
			want := strconv.Itoa(a.Option)
			if len(a.Keys) != 1 || a.Keys[0] != want || string(a.Bytes) != want {
				t.Fatalf("answer %s for option %d sends keys %q bytes %q", a.Action, a.Option, a.Keys, a.Bytes)
			}
			found := false
			for _, o := range got.Options {
				if o.Number == a.Option {
					found = true
				}
			}
			if !found {
				t.Fatalf("answer %s types option %d, which is not among %+v", a.Action, a.Option, got.Options)
			}
		}
		again, err := p.Peek(context.Background(), sess)
		if err != nil || again.Token != got.Token {
			t.Fatalf("the same screen peeked twice gave tokens %q and %q (err %v)", got.Token, again.Token, err)
		}
	})
}
