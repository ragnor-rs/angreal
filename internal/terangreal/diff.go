package terangreal

import (
	"fmt"
	"slices"
	"strings"
)

// diffContext is how many unchanged lines a hunk shows around a change.
const diffContext = 3

// maxDiffCells bounds the table the line matcher builds. Past it, a search for
// at most maxDiffEdits changed lines is tried, and where that finds nothing the
// changed middle of the two texts is shown as wholly removed and wholly added:
// still a true account of the change, only not the shortest one.
const maxDiffCells = 1 << 22

const (
	maxDiffEdits = 4000
	maxDiffSteps = 1 << 27
)

type diffOp struct {
	kind byte // ' ', '-' or '+'
	line string
}

// unifiedDiff renders the change from oldText to newText as a unified diff with the
// given header names. Each line keeps its own ending, so a last line with no
// newline is marked as such rather than shown as if it had one.
func unifiedDiff(oldName, newName, oldText, newText string) string {
	return renderDiff(oldName, newName, diffLines(splitLines(oldText), splitLines(newText)))
}

func renderDiff(oldName, newName string, ops []diffOp) string {
	var b strings.Builder
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", oldName, newName)
	oldLine, newLine := 1, 1
	for start := 0; start < len(ops); {
		// Find the next change; a hunk runs until two changes are separated by
		// more unchanged lines than the context on both sides would show.
		first := start
		for first < len(ops) && ops[first].kind == ' ' {
			first++
		}
		if first == len(ops) {
			break
		}
		end := first
		for i := first; i < len(ops); i++ {
			if ops[i].kind != ' ' {
				end = i + 1
			} else if i-end >= 2*diffContext {
				break
			}
		}
		from := max(first-diffContext, start)
		to := min(end+diffContext, len(ops))
		skippedOld, skippedNew := countSides(ops[start:from])
		oldLine, newLine = oldLine+skippedOld, newLine+skippedNew
		shownOld, shownNew := writeHunk(&b, ops[from:to], oldLine, newLine)
		oldLine, newLine = oldLine+shownOld, newLine+shownNew
		start = to
	}
	return b.String()
}

func countSides(ops []diffOp) (oldLen, newLen int) {
	for _, op := range ops {
		if op.kind != '+' {
			oldLen++
		}
		if op.kind != '-' {
			newLen++
		}
	}
	return oldLen, newLen
}

func writeHunk(b *strings.Builder, ops []diffOp, oldLine, newLine int) (oldLen, newLen int) {
	oldLen, newLen = countSides(ops)
	// An empty side is numbered by the line before it, as diff -u does.
	if oldLen == 0 {
		oldLine--
	}
	if newLen == 0 {
		newLine--
	}
	fmt.Fprintf(b, "@@ -%d,%d +%d,%d @@\n", oldLine, oldLen, newLine, newLen)
	for _, op := range ops {
		b.WriteByte(op.kind)
		b.WriteString(op.line)
		if !strings.HasSuffix(op.line, "\n") {
			b.WriteString("\n\\ No newline at end of file\n")
		}
	}
	return oldLen, newLen
}

// splitLines splits s into lines, each keeping its newline; a last line with
// none is kept without one.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// diffLines matches a against b: lines common to both ends are kept, and the
// middle is matched by longest common subsequence.
func diffLines(a, b []string) []diffOp {
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	ops := make([]diffOp, 0, len(a)+len(b))
	for _, l := range a[:prefix] {
		ops = append(ops, diffOp{' ', l})
	}
	ops = append(ops, matchMiddle(a[prefix:len(a)-suffix], b[prefix:len(b)-suffix])...)
	for _, l := range a[len(a)-suffix:] {
		ops = append(ops, diffOp{' ', l})
	}
	return ops
}

func matchMiddle(a, b []string) []diffOp {
	tooManyCells := len(a)*len(b) > maxDiffCells
	if tooManyCells {
		if ops, ok := shortestEdit(a, b); ok {
			return ops
		}
	}
	ops := make([]diffOp, 0, len(a)+len(b))
	if len(a) == 0 || len(b) == 0 || tooManyCells {
		for _, l := range a {
			ops = append(ops, diffOp{'-', l})
		}
		for _, l := range b {
			ops = append(ops, diffOp{'+', l})
		}
		return ops
	}
	// lcs[i*w+j] is the length of the longest common subsequence of a[i:] and b[j:].
	w := len(b) + 1
	lcs := make([]int32, (len(a)+1)*w)
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i*w+j] = lcs[(i+1)*w+j+1] + 1
			} else {
				lcs[i*w+j] = max(lcs[(i+1)*w+j], lcs[i*w+j+1])
			}
		}
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{' ', a[i]})
			i++
			j++
		case lcs[(i+1)*w+j] >= lcs[i*w+j+1]:
			ops = append(ops, diffOp{'-', a[i]})
			i++
		default:
			ops = append(ops, diffOp{'+', b[j]})
			j++
		}
	}
	for ; i < len(a); i++ {
		ops = append(ops, diffOp{'-', a[i]})
	}
	for ; j < len(b); j++ {
		ops = append(ops, diffOp{'+', b[j]})
	}
	return ops
}

func shortestEdit(a, b []string) ([]diffOp, bool) {
	limit := min(maxDiffEdits, len(a)+len(b))
	furthest := make([]int, 2*limit+3)
	centre := limit + 1
	var trace [][]int
	steps := 0
	for d := 0; d <= limit && steps <= maxDiffSteps; d++ {
		row := make([]int, d+1)
		for k := -d; k <= d; k += 2 {
			x := furthest[centre+k-1] + 1
			if k == -d || (k != d && furthest[centre+k-1] < furthest[centre+k+1]) {
				x = furthest[centre+k+1]
			}
			for x < len(a) && x-k < len(b) && a[x] == b[x-k] {
				x++
				steps++
			}
			steps++
			furthest[centre+k] = x
			row[(k+d)/2] = x
			if x >= len(a) && x-k >= len(b) {
				return walkBack(a, b, append(trace, row)), true
			}
		}
		trace = append(trace, row)
	}
	return nil, false
}

func walkBack(a, b []string, trace [][]int) []diffOp {
	ops := make([]diffOp, 0, len(a)+len(trace))
	x, y := len(a), len(b)
	for d := len(trace) - 1; d > 0; d-- {
		reached := func(k int) int { return trace[d-1][(k+d-1)/2] }
		k := x - y
		added := k == -d || (k != d && reached(k-1) < reached(k+1))
		prevK := k - 1
		if added {
			prevK = k + 1
		}
		prevX := reached(prevK)
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x, y = x-1, y-1
			ops = append(ops, diffOp{' ', a[x]})
		}
		if added {
			ops = append(ops, diffOp{'+', b[prevY]})
		} else {
			ops = append(ops, diffOp{'-', a[prevX]})
		}
		x, y = prevX, prevY
	}
	for x > 0 {
		x--
		ops = append(ops, diffOp{' ', a[x]})
	}
	slices.Reverse(ops)
	return ops
}
