// Package sessions indexes Claude Code transcripts. A read-only collector walks the Claude
// projects folder every ten seconds, reads only the lines added since its last pass, and keeps
// per-session metadata, counters, the operator's own prompts, and links to pull requests and
// issues. Assistant text, reasoning, tool arguments, and tool results are never copied: the
// transcript path is kept instead.
package sessions

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Usage is token usage, summed over assistant messages.
type Usage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
}

func (u Usage) minus(o Usage) Usage {
	pos := func(a, b int64) int64 {
		if a > b {
			return a - b
		}
		return 0
	}
	return Usage{pos(u.Input, o.Input), pos(u.Output, o.Output), pos(u.CacheRead, o.CacheRead), pos(u.CacheWrite, o.CacheWrite)}
}

func (u Usage) plus(o Usage) Usage {
	return Usage{u.Input + o.Input, u.Output + o.Output, u.CacheRead + o.CacheRead, u.CacheWrite + o.CacheWrite}
}

func (u Usage) max(o Usage) Usage {
	m := func(a, b int64) int64 {
		if a > b {
			return a
		}
		return b
	}
	return Usage{m(u.Input, o.Input), m(u.Output, o.Output), m(u.CacheRead, o.CacheRead), m(u.CacheWrite, o.CacheWrite)}
}

// cursor carries what a pass must remember about the assistant message it stopped in. Claude
// Code writes one assistant message as several lines that share a message ID and repeat its
// usage, so a message is counted once and only usage growth is added.
type cursor struct {
	MessageID string
	Usage     Usage
}

// Prompt is one prompt the operator sent.
type Prompt struct {
	Text string
	At   time.Time
}

// Ref names a pull request or issue.
type Ref struct {
	Owner, Repo string
	Number      int
	Kind        string // pull_request, issue, or reference
}

// chunk is what one pass learned from the new lines of one transcript file.
type chunk struct {
	Cwd, Branch, Model, Entrypoint, Version string
	CustomTitle, AITitle                    string
	First, Last                             time.Time
	Prompts                                 []Prompt
	Messages, ToolCalls                     int
	Usage                                   Usage
	PRLinks                                 []Ref
	PromptRefs                              []Ref
}

type line struct {
	Type        string                 `json:"type"`
	Timestamp   string                 `json:"timestamp"`
	Cwd         string                 `json:"cwd"`
	GitBranch   string                 `json:"gitBranch"`
	Entrypoint  string                 `json:"entrypoint"`
	Version     string                 `json:"version"`
	IsMeta      bool                   `json:"isMeta"`
	IsCompact   bool                   `json:"isCompactSummary"`
	Origin      *struct{ Kind string } `json:"origin"`
	Message     json.RawMessage        `json:"message"`
	CustomTitle string                 `json:"customTitle"`
	AITitle     string                 `json:"aiTitle"`
	PRNumber    int                    `json:"prNumber"`
	PRURL       string                 `json:"prUrl"`
	PRRepo      string                 `json:"prRepository"`
}

type message struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   *struct {
		Input      int64 `json:"input_tokens"`
		Output     int64 `json:"output_tokens"`
		CacheRead  int64 `json:"cache_read_input_tokens"`
		CacheWrite int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

type block struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

const maxPromptRunes = 4000

// parse reads complete transcript lines. Lines that are not valid JSON are skipped: a transcript
// is evidence, and one bad line must not stop the rest from being read. Subagent transcripts
// contribute no prompts, because their prompts come from the parent agent, not the operator.
func parse(data []byte, cur *cursor, subagent bool) chunk {
	var c chunk
	for _, raw := range bytes.Split(data, []byte("\n")) {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			continue
		}
		var l line
		if json.Unmarshal(raw, &l) != nil {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, l.Timestamp); err == nil {
			if c.First.IsZero() || t.Before(c.First) {
				c.First = t
			}
			if t.After(c.Last) {
				c.Last = t
			}
		}
		setIf(&c.Cwd, l.Cwd)
		setIf(&c.Branch, l.GitBranch)
		setIf(&c.Entrypoint, l.Entrypoint)
		setIf(&c.Version, l.Version)

		switch l.Type {
		case "custom-title":
			setIf(&c.CustomTitle, strings.TrimSpace(l.CustomTitle))
		case "ai-title":
			setIf(&c.AITitle, strings.TrimSpace(l.AITitle))
		case "pr-link":
			if owner, repo, ok := strings.Cut(l.PRRepo, "/"); ok && l.PRNumber > 0 {
				c.PRLinks = append(c.PRLinks, Ref{Owner: owner, Repo: repo, Number: l.PRNumber, Kind: "pull_request"})
			}
		case "assistant":
			var m message
			if json.Unmarshal(l.Message, &m) != nil {
				continue
			}
			if m.Model != "" && !strings.HasPrefix(m.Model, "<") {
				c.Model = m.Model
			}
			var u Usage
			if m.Usage != nil {
				u = Usage{m.Usage.Input, m.Usage.Output, m.Usage.CacheRead, m.Usage.CacheWrite}
			}
			if m.ID == "" || m.ID != cur.MessageID {
				c.Messages++
				c.Usage = c.Usage.plus(u)
				cur.MessageID, cur.Usage = m.ID, u
			} else {
				c.Usage = c.Usage.plus(u.minus(cur.Usage))
				cur.Usage = cur.Usage.max(u)
			}
			var blocks []block
			if json.Unmarshal(m.Content, &blocks) == nil {
				for _, b := range blocks {
					if b.Type == "tool_use" {
						c.ToolCalls++
					}
				}
			}
		case "user":
			if subagent || l.IsMeta || l.IsCompact || (l.Origin != nil && l.Origin.Kind != "" && l.Origin.Kind != "human") {
				continue
			}
			var m message
			if json.Unmarshal(l.Message, &m) != nil {
				continue
			}
			text, ok := promptText(m.Content)
			if !ok {
				continue
			}
			at, _ := time.Parse(time.RFC3339Nano, l.Timestamp)
			c.Prompts = append(c.Prompts, Prompt{Text: text, At: at})
			c.PromptRefs = append(c.PromptRefs, FindRefs(text)...)
		}
	}
	return c
}

func setIf(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}

var (
	commandName = regexp.MustCompile(`<command-name>\s*([^<]*?)\s*</command-name>`)
	commandArgs = regexp.MustCompile(`(?s)<command-args>\s*(.*?)\s*</command-args>`)
)

// promptText returns what the operator typed, or false for tool results, command output, and
// other lines that are not a prompt. A slash command is kept as "/name args".
func promptText(content json.RawMessage) (string, bool) {
	var text string
	var s string
	if json.Unmarshal(content, &s) == nil {
		text = s
	} else {
		var blocks []block
		if json.Unmarshal(content, &blocks) != nil {
			return "", false
		}
		var parts []string
		for _, b := range blocks {
			switch b.Type {
			case "tool_result":
				return "", false
			case "text":
				parts = append(parts, b.Text)
			}
		}
		text = strings.Join(parts, "\n")
	}
	text = strings.TrimSpace(text)
	if m := commandName.FindStringSubmatch(text); m != nil {
		cmd := m[1]
		if a := commandArgs.FindStringSubmatch(text); a != nil && a[1] != "" {
			cmd += " " + a[1]
		}
		text = strings.TrimSpace(cmd)
	} else if strings.HasPrefix(text, "<local-command") || strings.HasPrefix(text, "<system-reminder>") ||
		strings.HasPrefix(text, "<task-notification>") || strings.HasPrefix(text, "[Request interrupted") {
		return "", false
	}
	if text == "" {
		return "", false
	}
	if r := []rune(text); len(r) > maxPromptRunes {
		text = string(r[:maxPromptRunes]) + "…"
	}
	return text, true
}

var (
	urlRef   = regexp.MustCompile(`https?://github\.com/([A-Za-z0-9-]+)/([A-Za-z0-9._-]+)/(pull|issues)/(\d+)`)
	shortRef = regexp.MustCompile(`(?:^|[\s(\[,;:'"])([A-Za-z0-9-]+)/([A-Za-z0-9._-]+)#(\d+)\b`)
	// An issue number at the start of a branch name, optionally after one prefix segment:
	// "123-fix-login", "lily/123-fix-login", "123".
	branchRef = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+/)?(\d{1,6})(?:[-_]|$)`)
	datePref  = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+/)?\d{4}-\d{2}-\d{2}`)
)

// FindRefs returns the pull requests and issues a text names, by address or as owner/repo#number.
func FindRefs(text string) []Ref {
	var out []Ref
	seen := map[string]bool{}
	add := func(r Ref) {
		k := strings.ToLower(r.Owner+"/"+r.Repo) + "#" + strconv.Itoa(r.Number)
		if r.Number > 0 && !seen[k] && !placeholder(r) {
			seen[k] = true
			out = append(out, r)
		}
	}
	for _, m := range urlRef.FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(m[4])
		kind := "pull_request"
		if m[3] == "issues" {
			kind = "issue"
		}
		add(Ref{Owner: m[1], Repo: strings.TrimSuffix(m[2], ".git"), Number: n, Kind: kind})
	}
	for _, m := range shortRef.FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(m[3])
		add(Ref{Owner: m[1], Repo: m[2], Number: n, Kind: "reference"})
	}
	return out
}

// placeholderOwners and placeholderRepos are names used in examples and templates, such as
// "owner/repo#123" in a pasted document. A reference to one of them is not a real link.
var (
	placeholderOwners = map[string]bool{"owner": true, "org": true, "user": true, "username": true, "you": true,
		"your-org": true, "your-name": true, "example": true, "acme-corp": true, "someone": true}
	placeholderRepos = map[string]bool{"repo": true, "repository": true, "name": true, "your-repo": true, "project": true}
)

func placeholder(r Ref) bool {
	return placeholderOwners[strings.ToLower(r.Owner)] || placeholderRepos[strings.ToLower(r.Repo)]
}

// BranchIssue returns the issue number at the start of a branch name, if there is one. A branch
// that starts with a date is not read as an issue number.
func BranchIssue(branch string) (int, bool) {
	if datePref.MatchString(branch) {
		return 0, false
	}
	m := branchRef.FindStringSubmatch(branch)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil && n > 0
}
