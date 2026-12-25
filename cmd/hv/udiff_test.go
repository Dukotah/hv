package main

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// TestUnifiedDiff pins `hv hooks diff`'s output (#109): a real unified diff,
// with -/+ lines and context, not the whole proposed file.
func TestUnifiedDiff(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want string
	}{
		{
			name: "one changed line in the middle",
			a:    "1\n2\n3\n4\n5\n6\n7\n8\n9\n",
			b:    "1\n2\n3\n4\nfive\n6\n7\n8\n9\n",
			want: "--- a\n+++ b\n@@ -2,7 +2,7 @@\n 2\n 3\n 4\n-5\n+five\n 6\n 7\n 8\n",
		},
		{
			name: "from nothing",
			a:    "",
			b:    "{}\n",
			want: "--- a\n+++ b\n@@ -0,0 +1 @@\n+{}\n",
		},
		{
			name: "no newline at the end",
			a:    "{\"model\":\"opus\"}",
			b:    "{\n  \"model\": \"opus\"\n}\n",
			want: "--- a\n+++ b\n@@ -1 +1,3 @@\n-{\"model\":\"opus\"}\n\\ No newline at end of file\n+{\n+  \"model\": \"opus\"\n+}\n",
		},
		{
			name: "two hunks far apart",
			a:    "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\n",
			b:    "A\nb\nc\nd\ne\nf\ng\nh\ni\nj\nK\n",
			want: "--- a\n+++ b\n@@ -1,4 +1,4 @@\n-a\n+A\n b\n c\n d\n@@ -8,4 +8,4 @@\n h\n i\n j\n-k\n+K\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := unifiedDiff("a", "b", []byte(c.a), []byte(c.b), 3)
			if got != c.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, c.want)
			}
		})
	}
}

// An insertion into a settings file shows only the new lines as +, the
// user's own lines as context, never the whole file again.
func TestUnifiedDiffShowsOnlyTheChange(t *testing.T) {
	a := "{\n  \"model\": \"opus\",\n  \"theme\": \"auto\"\n}\n"
	b := "{\n  \"model\": \"opus\",\n  \"theme\": \"auto\",\n  \"hooks\": {}\n}\n"
	got := unifiedDiff("a", "b", []byte(a), []byte(b), 3)
	if !strings.Contains(got, "-  \"theme\": \"auto\"\n+  \"theme\": \"auto\",\n+  \"hooks\": {}\n") || !strings.Contains(got, "   \"model\": \"opus\",\n") {
		t.Fatalf("diff:\n%s", got)
	}
}

// Two large inputs that differ everywhere must not build the full LCS table
// (CodeQL go/allocation-size-overflow on #113): 20,000 x 20,000 lines would
// be 400M cells. They fall back to one block, which is still a valid diff.
func TestUnifiedDiffLargeInputsAreBounded(t *testing.T) {
	if lcsFits(20000, 20000) {
		t.Fatal("a 20000x20000 table is within the cap")
	}
	if !lcsFits(100, 100) || lcsFits(-1, 3) || lcsFits(1<<62, 1<<62) {
		t.Fatal("lcsFits is wrong at the edges")
	}
	var a, b strings.Builder
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&a, "old %d\n", i)
		fmt.Fprintf(&b, "new %d\n", i)
	}
	a.WriteString("same\n")
	b.WriteString("same\n")
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got := unifiedDiff("a", "b", []byte(a.String()), []byte(b.String()), 3)
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 256<<20 {
		t.Fatalf("diffing allocated %d MB; the table was built", grew>>20)
	}
	if !strings.HasPrefix(got, "--- a\n+++ b\n@@ -1,20001 +1,20001 @@\n-old 0\n") || !strings.HasSuffix(got, "+new 19999\n same\n") {
		t.Fatalf("fallback diff is not one block: %.200q ... %q", got, got[len(got)-40:])
	}
}
