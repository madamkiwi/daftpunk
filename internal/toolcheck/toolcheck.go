// Package toolcheck inspects the command-line tools Daftpunk depends on: gh (version, login, and
// token scopes, including the project scope that GitHub Projects needs) and Claude Code (version
// and signed-in status). Startup runs it once; the result is shown by /readyz and GET /system.
// A problem is reported plainly but never stops the server.
package toolcheck

import (
	"bufio"
	"context"
	"encoding/json"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

var RequiredScopes = []string{"repo", "read:org", "project"}

// MinGhVersion is the oldest gh this build has been checked against for its gh api calls.
const MinGhVersion = "2.16.0"

type GhStatus struct {
	CheckedAt     time.Time `json:"checkedAt"`
	Version       string    `json:"version"`
	Login         string    `json:"login"`
	Scopes        []string  `json:"scopes"`
	MissingScopes []string  `json:"missingScopes"`
	OK            bool      `json:"ok"`
	Problems      []string  `json:"problems"`
}

type ClaudeStatus struct {
	CheckedAt      time.Time `json:"checkedAt"`
	Version        string    `json:"version"`
	LoggedIn       bool      `json:"loggedIn"`
	AuthMethod     string    `json:"authMethod"`
	LoginExpiresAt string    `json:"loginExpiresAt"`
	OK             bool      `json:"ok"`
	Problems       []string  `json:"problems"`
}

var versionRe = regexp.MustCompile(`(\d+\.\d+\.\d+)`)

func run(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	return string(out), err
}

func CheckGh(ctx context.Context, bin string) GhStatus {
	st := GhStatus{CheckedAt: time.Now()}
	out, err := run(ctx, bin, "--version")
	if err != nil {
		st.Problems = append(st.Problems, "gh is not installed or not on the path: "+strings.TrimSpace(out))
		return st
	}
	st.Version = versionRe.FindString(out)
	if st.Version != "" && versionLess(st.Version, MinGhVersion) {
		st.Problems = append(st.Problems, "gh "+st.Version+" is older than "+MinGhVersion+"; upgrade gh")
	}

	// The scopes header is the reliable way to see what the token may do, across gh versions.
	out, err = run(ctx, bin, "api", "-i", "user")
	if err != nil {
		st.Problems = append(st.Problems, "gh is not logged in, or GitHub is unreachable; run gh auth login")
		return st
	}
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var body strings.Builder
	inBody := false
	for sc.Scan() {
		line := sc.Text()
		if inBody {
			body.WriteString(line)
			continue
		}
		if strings.TrimSpace(line) == "" {
			inBody = true
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "x-oauth-scopes") {
			for _, s := range strings.Split(v, ",") {
				if s = strings.TrimSpace(s); s != "" {
					st.Scopes = append(st.Scopes, s)
				}
			}
		}
	}
	var user struct {
		Login string `json:"login"`
	}
	_ = json.Unmarshal([]byte(body.String()), &user)
	st.Login = user.Login

	have := map[string]bool{}
	for _, s := range st.Scopes {
		have[s] = true
	}
	// repo implies nothing about read:org, but admin:org and write:org imply read:org.
	if have["admin:org"] || have["write:org"] {
		have["read:org"] = true
	}
	for _, s := range RequiredScopes {
		if !have[s] {
			st.MissingScopes = append(st.MissingScopes, s)
		}
	}
	if len(st.MissingScopes) > 0 {
		st.Problems = append(st.Problems, "gh token is missing scopes "+strings.Join(st.MissingScopes, ", ")+
			"; run gh auth refresh -s "+strings.Join(st.MissingScopes, ","))
	}
	st.OK = len(st.Problems) == 0
	return st
}

func CheckClaude(ctx context.Context, bin string) ClaudeStatus {
	st := ClaudeStatus{CheckedAt: time.Now()}
	out, err := run(ctx, bin, "--version")
	if err != nil {
		st.Problems = append(st.Problems, "Claude Code is not installed or not on the path")
		return st
	}
	st.Version = versionRe.FindString(out)
	out, err = run(ctx, bin, "auth", "status")
	var auth struct {
		LoggedIn       bool   `json:"loggedIn"`
		AuthMethod     string `json:"authMethod"`
		LoginExpiresAt string `json:"loginExpiresAt"`
	}
	if jerr := json.Unmarshal([]byte(out), &auth); jerr != nil || err != nil {
		st.Problems = append(st.Problems, "could not read Claude Code sign-in status; run claude auth status")
		return st
	}
	st.LoggedIn, st.AuthMethod, st.LoginExpiresAt = auth.LoggedIn, auth.AuthMethod, auth.LoginExpiresAt
	if !auth.LoggedIn {
		st.Problems = append(st.Problems, "Claude Code is not signed in; run claude auth login")
	}
	st.OK = len(st.Problems) == 0
	return st
}

func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		var x, y int
		if i < len(pa) {
			x = atoi(pa[i])
		}
		if i < len(pb) {
			y = atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}
