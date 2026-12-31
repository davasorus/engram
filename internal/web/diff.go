package web

import "strings"

// diffLine is one row of a line-oriented text diff. OldNo/NewNo are 1-based
// and zero on the side where the line does not exist.
type diffLine struct {
	Kind  string
	Text  string
	OldNo int
	NewNo int
}

// maxDiffLines bounds the LCS matrix for the browser diff view. Larger
// revisions still render in full; only the inline diff is omitted.
const maxDiffLines = 1000

// lineDiff computes a unified diff using a longest-common-subsequence table.
// It returns false when either side is too large for a bounded-memory diff.
func lineDiff(oldText, newText string) ([]diffLine, bool) {
	oldLines := splitDiffLines(oldText)
	newLines := splitDiffLines(newText)
	if len(oldLines) > maxDiffLines || len(newLines) > maxDiffLines {
		return nil, false
	}
	n, m := len(oldLines), len(newLines)
	width := m + 1
	dp := make([]int, (n+1)*width)
	at := func(i, j int) int { return i*width + j }
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				dp[at(i, j)] = dp[at(i+1, j+1)] + 1
			} else if dp[at(i+1, j)] >= dp[at(i, j+1)] {
				dp[at(i, j)] = dp[at(i+1, j)]
			} else {
				dp[at(i, j)] = dp[at(i, j+1)]
			}
		}
	}

	out := make([]diffLine, 0, n+m)
	oldNo, newNo := 1, 1
	for i, j := 0, 0; i < n || j < m; {
		switch {
		case i < n && j < m && oldLines[i] == newLines[j]:
			out = append(out, diffLine{Kind: "context", Text: oldLines[i], OldNo: oldNo, NewNo: newNo})
			i++
			j++
			oldNo++
			newNo++
		case j < m && (i == n || dp[at(i, j+1)] > dp[at(i+1, j)]):
			out = append(out, diffLine{Kind: "add", Text: newLines[j], NewNo: newNo})
			j++
			newNo++
		default:
			out = append(out, diffLine{Kind: "del", Text: oldLines[i], OldNo: oldNo})
			i++
			oldNo++
		}
	}
	return out, true
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
}
