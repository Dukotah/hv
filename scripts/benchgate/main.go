// Command benchgate reads `benchstat -format csv base.txt head.txt` and fails
// when the head is clearly slower than the base. It is the decision half of
// scripts/bench-compare.sh and of the bench job in .github/workflows/bench.yml.
//
//	benchstat -format csv base.txt head.txt | go run ./scripts/benchgate
//
// A benchmark regresses when, for one of time (sec/op), memory (B/op) or
// allocations (allocs/op):
//
//   - benchstat's Mann-Whitney U test says the two sets of samples differ
//     (p < -alpha, default 0.05), AND
//   - the head's median is more than -threshold (default 20%) above the base's,
//     or the base was zero and the head is not.
//
// Benchmarks matching -strict (default: the idle pane-view frame) fail on ANY
// significant increase in allocs/op: an idle screen is paid for on every tick,
// and a new allocation there is a design change, not noise. Allocation counts
// are deterministic, so this cannot flake.
//
// Benchmarks present on only one side are shown by benchstat and never fail
// the gate. Exit status: 0 no regression, 1 regression, 2 bad input.
//
// A shared CI runner can still have a bad minute, so a caller confirms before
// failing: -names writes the regressed benchmarks one per line and -pattern
// writes a `go test -bench` pattern selecting them; the caller measures those
// again, and runs the gate on the new numbers with -only pointing at the names
// file, so only a regression seen twice fails.
package main

import (
	"bufio"
	"encoding/csv"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Finding is one benchmark and unit that moved past the threshold.
type Finding struct {
	Pkg, Name, Unit string
	Base, Head      float64
	P               float64
	Strict          bool
}

func (f Finding) String() string {
	delta := "new"
	if f.Base > 0 {
		delta = fmt.Sprintf("%+.1f%%", (f.Head/f.Base-1)*100)
	}
	why := ""
	if f.Strict {
		why = " (strict: no new allocations)"
	}
	return fmt.Sprintf("%s %s %s: %s -> %s (%s, p=%.3f)%s",
		f.Pkg, f.Name, f.Unit, num(f.Base), num(f.Head), delta, f.P, why)
}

func num(v float64) string { return strconv.FormatFloat(v, 'g', 4, 64) }

// Config is the gate's policy.
type Config struct {
	Alpha     float64
	Threshold float64 // fraction: 0.20 is 20%
	Strict    *regexp.Regexp
}

// gated is the units the gate judges. Throughput (B/s) is the inverse of
// sec/op and would double-count; custom metrics are informational.
var gated = map[string]bool{"sec/op": true, "B/op": true, "allocs/op": true}

// Check parses benchstat's CSV output and returns the regressions, plus the
// benchmarks it could compare (for the summary line).
func Check(r io.Reader, cfg Config) (regs []Finding, compared int, err error) {
	cr := csv.NewReader(bufio.NewReader(r))
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	pkg, unit := "", ""
	seen := map[string]bool{}
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 0, err
		}
		if len(rec) == 0 || (len(rec) == 1 && rec[0] == "") {
			continue
		}
		first := rec[0]
		switch {
		case strings.HasPrefix(first, "pkg: "):
			pkg = strings.TrimPrefix(first, "pkg: ")
			continue
		case strings.Contains(first, ": ") && len(rec) == 1:
			continue // goos:, goarch:, cpu: and the like
		case first == "":
			// A table's two header rows. The second names the unit:
			// ",sec/op,CI,sec/op,CI,vs base,P".
			if len(rec) > 2 && rec[2] == "CI" {
				unit = rec[1]
			}
			continue
		case first == "geomean":
			continue
		}
		if !gated[unit] || len(rec) < 7 {
			continue // a benchmark on one side only, or an ungated unit
		}
		base, err1 := strconv.ParseFloat(rec[1], 64)
		head, err2 := strconv.ParseFloat(rec[3], 64)
		if err1 != nil || err2 != nil {
			continue
		}
		p, ok := parseP(rec[6])
		if !ok {
			continue
		}
		if !seen[pkg+" "+first] {
			seen[pkg+" "+first] = true
			compared++
		}
		strict := unit == "allocs/op" && cfg.Strict != nil && cfg.Strict.MatchString(trimProcs(first))
		f := Finding{Pkg: pkg, Name: first, Unit: unit, Base: base, Head: head, P: p, Strict: strict}
		if p >= cfg.Alpha || head <= base {
			continue
		}
		switch {
		case strict:
			regs = append(regs, f)
		case base == 0:
			regs = append(regs, f)
		case head > base*(1+cfg.Threshold):
			regs = append(regs, f)
		}
	}
	return regs, compared, nil
}

// parseP reads benchstat's "p=0.002 n=6" column.
func parseP(s string) (float64, bool) {
	for _, f := range strings.Fields(s) {
		if v, ok := strings.CutPrefix(f, "p="); ok {
			p, err := strconv.ParseFloat(v, 64)
			return p, err == nil
		}
	}
	return 0, false
}

var procs = regexp.MustCompile(`-\d+$`)

// trimProcs drops the -GOMAXPROCS suffix benchstat keeps on a name.
func trimProcs(name string) string { return procs.ReplaceAllString(name, "") }

// Pattern turns benchmark names into one `go test -bench` pattern that selects
// them. go test splits a pattern on slashes and matches level by level, so the
// alternatives are grouped per level, each anchored. That can select a few
// more sub-benchmarks than were named (the cross product of the levels), which
// costs time and nothing else: a confirmation pass only counts names that
// regressed in the first pass too (-only).
func Pattern(names []string) string {
	levels := [][]string{}
	for _, n := range names {
		for i, part := range strings.Split(trimProcs(n), "/") {
			if i == 0 {
				part = "Benchmark" + part
			}
			for len(levels) <= i {
				levels = append(levels, nil)
			}
			q := "^" + regexp.QuoteMeta(part) + "$"
			if !contains(levels[i], q) {
				levels[i] = append(levels[i], q)
			}
		}
	}
	out := make([]string, len(levels))
	for i, alts := range levels {
		sort.Strings(alts)
		out[i] = "(" + strings.Join(alts, "|") + ")"
	}
	return strings.Join(out, "/")
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func main() {
	alpha := flag.Float64("alpha", 0.05, "significance level for benchstat's U test")
	threshold := flag.Float64("threshold", 20, "percent increase in a median that counts as a regression")
	strict := flag.String("strict", `^FrameIdle(/|$)`, "benchmarks (without the Benchmark prefix) where any new allocation fails")
	namesOut := flag.String("names", "", "write the regressed benchmarks' names to this file, one per line")
	patternOut := flag.String("pattern", "", "write a go test -bench pattern selecting the regressed benchmarks to this file")
	only := flag.String("only", "", "count only regressions in benchmarks named in this file (from an earlier -names)")
	flag.Parse()

	cfg := Config{Alpha: *alpha, Threshold: *threshold / 100}
	if *strict != "" {
		re, err := regexp.Compile(*strict)
		if err != nil {
			fmt.Fprintln(os.Stderr, "benchgate: -strict:", err)
			os.Exit(2)
		}
		cfg.Strict = re
	}
	regs, compared, err := Check(os.Stdin, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "benchgate:", err)
		os.Exit(2)
	}
	if *only != "" {
		b, err := os.ReadFile(*only)
		if err != nil {
			fmt.Fprintln(os.Stderr, "benchgate:", err)
			os.Exit(2)
		}
		keep := map[string]bool{}
		for _, n := range strings.Fields(string(b)) {
			keep[n] = true
		}
		kept := regs[:0]
		for _, r := range regs {
			if keep[r.Name] {
				kept = append(kept, r)
			}
		}
		regs = kept
	}
	var names []string
	for _, r := range regs {
		if !contains(names, r.Name) {
			names = append(names, r.Name)
		}
	}
	for path, body := range map[string]string{*namesOut: strings.Join(names, "\n"), *patternOut: Pattern(names)} {
		if path == "" {
			continue
		}
		if err := os.WriteFile(path, []byte(body+"\n"), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "benchgate:", err)
			os.Exit(2)
		}
	}
	if len(regs) == 0 {
		fmt.Printf("benchgate: no regression in %d compared benchmarks (threshold %+.0f%%, p < %.2f, strict allocs: %s)\n",
			compared, *threshold, *alpha, *strict)
		return
	}
	fmt.Printf("benchgate: %d regression(s) in %d compared benchmarks:\n", len(regs), compared)
	for _, r := range regs {
		fmt.Println("  " + r.String())
	}
	os.Exit(1)
}
