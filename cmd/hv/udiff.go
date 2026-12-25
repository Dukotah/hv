package main

import (
	"fmt"
	"strings"
)

// unifiedDiff is a line diff of a and b in unified format, with ctx lines of
// context, for `hv hooks diff` (#109: it printed the headers and then the
// whole proposed file). It is a plain LCS diff: settings files are small, and
// a stdlib-only diff is worth more here than a fast one. Lines keep their
// "\r" if they have one; a last line with no newline is marked the way diff(1)
// marks it.
func unifiedDiff(aName, bName string, a, b []byte, ctx int) string {
	al, bl := splitLines(a), splitLines(b)
	ops := diffLines(al, bl)
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", aName, bName)
	for k := 0; k < len(ops); {
		if ops[k].kind == ' ' {
			k++
			continue
		}
		start := max(k-ctx, 0)
		end := k
		for {
			for end < len(ops) && ops[end].kind != ' ' {
				end++
			}
			next := end
			for next < len(ops) && ops[next].kind == ' ' {
				next++
			}
			if next < len(ops) && next-end <= 2*ctx {
				end = next
				continue
			}
			break
		}
		stop := min(end+ctx, len(ops))
		ac, bc := 0, 0
		for _, o := range ops[start:stop] {
			if o.kind != '+' {
				ac++
			}
			if o.kind != '-' {
				bc++
			}
		}
		fmt.Fprintf(&sb, "@@ -%s +%s @@\n", hunkRange(ops[start].a, ac), hunkRange(ops[start].b, bc))
		for _, o := range ops[start:stop] {
			line := ""
			if o.kind == '+' {
				line = bl[o.b]
			} else {
				line = al[o.a]
			}
			sb.WriteByte(o.kind)
			sb.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				sb.WriteString("\n\\ No newline at end of file\n")
			}
		}
		k = stop
	}
	return sb.String()
}

// hunkRange is one side of a hunk header: 1-based first line and count, or
// the line before an empty range.
func hunkRange(start, count int) string {
	if count == 0 {
		return fmt.Sprintf("%d,0", start)
	}
	if count == 1 {
		return fmt.Sprintf("%d", start+1)
	}
	return fmt.Sprintf("%d,%d", start+1, count)
}

// splitLines splits b into lines, each keeping its "\n".
func splitLines(b []byte) []string {
	var out []string
	s := string(b)
	for s != "" {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
	}
	return out
}

// diffOp is one line of the edit script: ' ' kept, '-' only in a, '+' only in
// b. a and b are the line's index in each side (for '+', a is where in a it
// goes; for '-', b likewise).
type diffOp struct {
	kind byte
	a, b int
}

// lcsMaxCells bounds the LCS table diffLines builds after trimming the common
// prefix and suffix: (n+1)*(m+1) ints, so about 32 MB at this cap. A settings
// diff is small and local; anything bigger is shown as one block.
const lcsMaxCells = 4_000_000

// lcsFits reports whether an (n+1) x (m+1) table stays within lcsMaxCells,
// without overflowing on the way.
func lcsFits(n, m int) bool {
	if n < 0 || m < 0 || n >= lcsMaxCells || m >= lcsMaxCells {
		return false
	}
	return n+1 <= lcsMaxCells/(m+1)
}

func diffLines(a, b []string) []diffOp {
	n, m := len(a), len(b)
	pre := 0
	for pre < n && pre < m && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < n-pre && suf < m-pre && a[n-1-suf] == b[m-1-suf] {
		suf++
	}
	var ops []diffOp
	for i := 0; i < pre; i++ {
		ops = append(ops, diffOp{' ', i, i})
	}
	A, B := a[pre:n-suf], b[pre:m-suf]
	// The bounds are checked here, beside the allocation, as well as in
	// lcsFits, so a static checker sees them.
	if len(A) >= lcsMaxCells || len(B) >= lcsMaxCells || !lcsFits(len(A), len(B)) {
		// Too big for the table: the changed middle as one block, every old
		// line removed and every new one added. Still a correct diff.
		for i := range A {
			ops = append(ops, diffOp{'-', pre + i, pre})
		}
		for j := range B {
			ops = append(ops, diffOp{'+', pre + len(A), pre + j})
		}
		for k := 0; k < suf; k++ {
			ops = append(ops, diffOp{' ', n - suf + k, m - suf + k})
		}
		return ops
	}
	rows, cols := len(A)+1, len(B)+1
	dp := make([][]int, rows)
	for i := range dp {
		dp[i] = make([]int, cols)
	}
	for i := len(A) - 1; i >= 0; i-- {
		for j := len(B) - 1; j >= 0; j-- {
			switch {
			case A[i] == B[j]:
				dp[i][j] = dp[i+1][j+1] + 1
			case dp[i+1][j] >= dp[i][j+1]:
				dp[i][j] = dp[i+1][j]
			default:
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	i, j := 0, 0
	for i < len(A) || j < len(B) {
		switch {
		case i < len(A) && j < len(B) && A[i] == B[j]:
			ops = append(ops, diffOp{' ', pre + i, pre + j})
			i++
			j++
		case i < len(A) && (j == len(B) || dp[i+1][j] >= dp[i][j+1]):
			ops = append(ops, diffOp{'-', pre + i, pre + j})
			i++
		default:
			ops = append(ops, diffOp{'+', pre + i, pre + j})
			j++
		}
	}
	for k := 0; k < suf; k++ {
		ops = append(ops, diffOp{' ', n - suf + k, m - suf + k})
	}
	return ops
}
