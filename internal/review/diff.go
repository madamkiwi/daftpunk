package review

import (
	"strconv"
	"strings"
)

// DiffIndex records, per file, the new-side line numbers that appear in a unified diff. GitHub
// accepts an inline review comment only on such a line (side RIGHT), so a finding on any other
// line goes in the review body instead.
type DiffIndex struct {
	lines map[string]map[int]bool
	files []string
}

func ParseDiff(diff string) *DiffIndex {
	idx := &DiffIndex{lines: map[string]map[int]bool{}}
	var cur string
	newLine := 0
	inHunk := false
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			cur, inHunk = "", false
		case strings.HasPrefix(l, "+++ ") && !inHunk: // inside a hunk this is an added line
			p := strings.TrimPrefix(l, "+++ ")
			if p == "/dev/null" {
				cur = "" // deleted file: nothing on the new side
			} else {
				cur = strings.TrimPrefix(p, "b/")
				if _, ok := idx.lines[cur]; !ok {
					idx.lines[cur] = map[int]bool{}
					idx.files = append(idx.files, cur)
				}
			}
			inHunk = false
		case strings.HasPrefix(l, "--- ") && !inHunk:
			// old-side header; the file name comes from the +++ line
		case strings.HasPrefix(l, "@@ "):
			// @@ -a,b +c,d @@
			inHunk = true
			newLine = 0
			if i := strings.Index(l, "+"); i >= 0 {
				rest := l[i+1:]
				if j := strings.IndexAny(rest, ", "); j >= 0 {
					rest = rest[:j]
				}
				newLine, _ = strconv.Atoi(rest)
			}
		case inHunk && cur != "":
			if l == "" || strings.HasPrefix(l, "\\") {
				continue
			}
			switch l[0] {
			case '+', ' ':
				idx.lines[cur][newLine] = true
				newLine++
			case '-':
			}
		}
	}
	return idx
}

// Commentable reports whether path:line can take an inline comment.
func (d *DiffIndex) Commentable(path string, line int) bool {
	return line > 0 && d.lines[path][line]
}

// Files lists changed files that still exist on the new side, in diff order.
func (d *DiffIndex) Files() []string { return append([]string{}, d.files...) }
