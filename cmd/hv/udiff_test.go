package main

import (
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
