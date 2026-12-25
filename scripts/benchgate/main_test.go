package main

import (
	"regexp"
	"strings"
	"testing"
)

// sample is real `benchstat -format csv` output (golang.org/x/perf
// v0.0.0-20261209194708), trimmed: A is 30% slower and gained an allocation, B
// is 1.4% slower (significant but small), C and D are on one side only, E went
// from zero allocations to one, F is 40% slower but not significant.
const sample = `goos: linux
goarch: amd64
pkg: x/y
,base.txt,,head.txt,,,
,sec/op,CI,sec/op,CI,vs base,P
A-6,1.0035e-06,0%,1.3035e-06,0%,+29.90%,p=0.002 n=6
B/n=1-6,5.035e-07,0%,5.105e-07,1%,+1.39%,p=0.028 n=6
C-6,3.0350000000000004e-07,1%
D-6,,,3.0350000000000004e-07,1%
F-6,1e-06,30%,1.4e-06,40%,~,p=0.240 n=6
geomean,5.352522674103673e-07,,5.867077510783525e-07,,+14.76%,

,base.txt,,head.txt,,,
,allocs/op,CI,allocs/op,CI,vs base,P
A-6,2,0%,3,0%,+50.00%,p=0.002 n=6
B/n=1-6,0,0%,0,0%,~,p=1.000 n=6
E-6,0,0%,1,0%,?,p=0.002 n=6
FrameIdle/panes=10-6,40,0%,41,0%,+2.50%,p=0.002 n=6
geomean,,,,,+22.47%,

,base.txt,
,B/s,CI
C-6,3.49525e+09,0%
geomean,3.495250000000005e+09,
`

func TestCheckFindsOnlyClearRegressions(t *testing.T) {
	cfg := Config{Alpha: 0.05, Threshold: 0.20, Strict: regexp.MustCompile(`^FrameIdle(/|$)`)}
	regs, compared, err := Check(strings.NewReader(sample), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range regs {
		got = append(got, r.Name+" "+r.Unit)
	}
	want := []string{
		"A-6 sec/op",                     // +30%, p=0.002
		"A-6 allocs/op",                  // +50%
		"E-6 allocs/op",                  // 0 -> 1
		"FrameIdle/panes=10-6 allocs/op", // +2.5%, but strict
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("regressions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// A, B, F, E and FrameIdle had both sides; C and D did not.
	if compared != 5 {
		t.Fatalf("compared %d benchmarks, want 5", compared)
	}
}

func TestCheckIgnoresImprovements(t *testing.T) {
	in := `pkg: x
,a,,b,,,
,sec/op,CI,sec/op,CI,vs base,P
A-6,2e-06,0%,1e-06,0%,-50.00%,p=0.002 n=6
`
	regs, _, err := Check(strings.NewReader(in), Config{Alpha: 0.05, Threshold: 0.2})
	if err != nil || len(regs) != 0 {
		t.Fatalf("regs=%v err=%v; an improvement is not a regression", regs, err)
	}
}

func TestPatternSelectsTheNamedBenchmarks(t *testing.T) {
	p := Pattern([]string{"FrameIdle/panes=10-6", "VTWrite/stream=claude-6", "Inbox/agents=1000-6"})
	want := `(^BenchmarkFrameIdle$|^BenchmarkInbox$|^BenchmarkVTWrite$)/(^agents=1000$|^panes=10$|^stream=claude$)`
	if p != want {
		t.Fatalf("pattern\n%s\nwant\n%s", p, want)
	}
	if Pattern(nil) != "" {
		t.Fatalf("no names must give an empty pattern, got %q", Pattern(nil))
	}
}
