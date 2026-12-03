// Package ghcli is Daftpunk's only way to reach GitHub. Every call runs the operator's
// authenticated gh command-line tool, so everything Daftpunk writes appears under the operator's
// own name.
//
// Submissions report one of three outcomes: success, Rejected (GitHub answered with a 4xx, so
// nothing was written and a retry is safe), or Unknown (anything else, such as a dropped
// connection or a 5xx). An Unknown submission must never be repeated automatically.
package ghcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Client struct {
	Bin string
}

// Error is a failed gh call. Status is the HTTP status gh reported, or zero when it gave none.
type Error struct {
	Args   []string
	Status int
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if len(msg) > 400 {
		msg = msg[:400] + "…"
	}
	if e.Status != 0 {
		return fmt.Sprintf("gh %s: HTTP %d: %s", strings.Join(e.Args[:min(2, len(e.Args))], " "), e.Status, msg)
	}
	return fmt.Sprintf("gh %s: %v: %s", strings.Join(e.Args[:min(2, len(e.Args))], " "), e.Err, msg)
}

func (e *Error) Unwrap() error { return e.Err }

// Rejected reports that GitHub refused the request, so it had no effect.
func Rejected(err error) bool {
	var ge *Error
	return errors.As(err, &ge) && ge.Status >= 400 && ge.Status < 500
}

var statusRe = regexp.MustCompile(`\(HTTP (\d{3})\)`)

func (c *Client) run(ctx context.Context, args ...string) ([]byte, error) {
	bin := c.Bin
	if bin == "" {
		bin = "gh"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	// Keep output machine-readable and never prompt.
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "NO_COLOR=1", "GH_NO_UPDATE_NOTIFIER=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		ge := &Error{Args: args, Stderr: stderr.String(), Err: err}
		if m := statusRe.FindStringSubmatch(stderr.String()); m != nil {
			ge.Status, _ = strconv.Atoi(m[1])
		}
		return nil, ge
	}
	return stdout.Bytes(), nil
}

// PRRef identifies a pull request.
type PRRef struct {
	Owner  string `json:"owner"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

func (r PRRef) URL() string {
	return fmt.Sprintf("https://github.com/%s/%s/pull/%d", r.Owner, r.Repo, r.Number)
}

func (r PRRef) String() string { return fmt.Sprintf("%s/%s#%d", r.Owner, r.Repo, r.Number) }

var shortRefRe = regexp.MustCompile(`^([\w.-]+)/([\w.-]+)#(\d+)$`)

// ParsePRRef accepts a pull request address (https://github.com/o/r/pull/N, with or without
// trailing path) or the short form o/r#N.
func ParsePRRef(s string) (PRRef, error) {
	s = strings.TrimSpace(s)
	if m := shortRefRe.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[3])
		return PRRef{Owner: m[1], Repo: m[2], Number: n}, nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Host != "github.com" && u.Host != "www.github.com") {
		return PRRef{}, fmt.Errorf("not a GitHub pull request address: %q", s)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 || parts[2] != "pull" {
		return PRRef{}, fmt.Errorf("not a GitHub pull request address: %q", s)
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil || n <= 0 {
		return PRRef{}, fmt.Errorf("not a GitHub pull request address: %q", s)
	}
	return PRRef{Owner: parts[0], Repo: parts[1], Number: n}, nil
}

type PR struct {
	Number      int    `json:"number"`
	Title       string `json:"title"`
	State       string `json:"state"` // OPEN, CLOSED, MERGED
	IsDraft     bool   `json:"isDraft"`
	HeadRefOid  string `json:"headRefOid"`
	HeadRefName string `json:"headRefName"`
	BaseRefName string `json:"baseRefName"`
	URL         string `json:"url"`
	Author      struct {
		Login string `json:"login"`
	} `json:"author"`
}

const prViewJQ = `{number, title, state: (if .merged then "MERGED" elif .state == "open" then "OPEN" else "CLOSED" end), ` +
	`isDraft: .draft, headRefOid: .head.sha, headRefName: .head.ref, baseRefName: .base.ref, url: .html_url, ` +
	`author: {login: .user.login}}`

func (c *Client) PRView(ctx context.Context, ref PRRef) (PR, error) {
	// The REST endpoint is used instead of `gh pr view --json`, because older gh releases (2.16, for
	// example) do not offer the headRefOid field there. The jq filter reshapes the answer into the
	// field names gh pr view uses, so the PR type stays the same.
	out, err := c.run(ctx, "api", fmt.Sprintf("repos/%s/%s/pulls/%d", ref.Owner, ref.Repo, ref.Number), "--jq", prViewJQ)
	if err != nil {
		return PR{}, err
	}
	var pr PR
	if err := json.Unmarshal(out, &pr); err != nil {
		return PR{}, fmt.Errorf("decode pull request: %w", err)
	}
	return pr, nil
}

func (c *Client) PRDiff(ctx context.Context, ref PRRef) (string, error) {
	out, err := c.run(ctx, "pr", "diff", ref.URL())
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// Login returns the login of the account gh is signed in as.
func (c *Client) Login(ctx context.Context) (string, error) {
	out, err := c.run(ctx, "api", "user", "--jq", ".login")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Discussion is a complete snapshot of a pull request's conversation.
type Discussion struct {
	FetchedAt      time.Time       `json:"fetchedAt"`
	Reviews        []ReviewBody    `json:"reviews"`
	Conversation   []Comment       `json:"conversation"`
	InlineComments []InlineComment `json:"inlineComments"`
}

type ReviewBody struct {
	ID          int64  `json:"id"`
	Author      string `json:"author"`
	State       string `json:"state"`
	Body        string `json:"body"`
	CommitID    string `json:"commitId"`
	SubmittedAt string `json:"submittedAt"`
}

type Comment struct {
	ID        int64  `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"createdAt"`
}

type InlineComment struct {
	ID        int64  `json:"id"`
	InReplyTo int64  `json:"inReplyTo,omitempty"`
	Author    string `json:"author"`
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Body      string `json:"body"`
	CreatedAt string `json:"createdAt"`
	Resolved  bool   `json:"resolved"`
	Outdated  bool   `json:"outdated"`
}

// decodeStream reads gh --paginate output, which concatenates one JSON value per page.
func decodeStream[T any](out []byte, each func(T)) error {
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var v T
		if err := dec.Decode(&v); err != nil {
			return err
		}
		each(v)
	}
	return nil
}

const threadsQuery = `query($owner: String!, $name: String!, $number: Int!, $endCursor: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $endCursor) {
        pageInfo { hasNextPage endCursor }
        nodes { isResolved isOutdated comments(first: 100) { nodes { databaseId } } }
      }
    }
  }
}`

// FetchDiscussion pages through every review body, conversation comment, and inline comment,
// and marks each inline comment with whether its thread is resolved or outdated. Any failure
// returns an error: a review must never run on a partial discussion.
func (c *Client) FetchDiscussion(ctx context.Context, ref PRRef) (*Discussion, error) {
	base := fmt.Sprintf("repos/%s/%s", ref.Owner, ref.Repo)
	d := &Discussion{FetchedAt: time.Now().UTC(), Reviews: []ReviewBody{}, Conversation: []Comment{}, InlineComments: []InlineComment{}}

	type user struct {
		Login string `json:"login"`
	}
	out, err := c.run(ctx, "api", "--paginate", fmt.Sprintf("%s/pulls/%d/reviews?per_page=100", base, ref.Number))
	if err != nil {
		return nil, fmt.Errorf("fetch review bodies: %w", err)
	}
	if err := decodeStream(out, func(page []struct {
		ID          int64  `json:"id"`
		User        user   `json:"user"`
		State       string `json:"state"`
		Body        string `json:"body"`
		CommitID    string `json:"commit_id"`
		SubmittedAt string `json:"submitted_at"`
	}) {
		for _, r := range page {
			d.Reviews = append(d.Reviews, ReviewBody{r.ID, r.User.Login, r.State, r.Body, r.CommitID, r.SubmittedAt})
		}
	}); err != nil {
		return nil, fmt.Errorf("decode review bodies: %w", err)
	}

	out, err = c.run(ctx, "api", "--paginate", fmt.Sprintf("%s/issues/%d/comments?per_page=100", base, ref.Number))
	if err != nil {
		return nil, fmt.Errorf("fetch conversation comments: %w", err)
	}
	if err := decodeStream(out, func(page []struct {
		ID        int64  `json:"id"`
		User      user   `json:"user"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
	}) {
		for _, c := range page {
			d.Conversation = append(d.Conversation, Comment{c.ID, c.User.Login, c.Body, c.CreatedAt})
		}
	}); err != nil {
		return nil, fmt.Errorf("decode conversation comments: %w", err)
	}

	out, err = c.run(ctx, "api", "--paginate", fmt.Sprintf("%s/pulls/%d/comments?per_page=100", base, ref.Number))
	if err != nil {
		return nil, fmt.Errorf("fetch inline comments: %w", err)
	}
	if err := decodeStream(out, func(page []struct {
		ID           int64  `json:"id"`
		InReplyToID  int64  `json:"in_reply_to_id"`
		User         user   `json:"user"`
		Path         string `json:"path"`
		Line         *int   `json:"line"`
		OriginalLine *int   `json:"original_line"`
		Body         string `json:"body"`
		CreatedAt    string `json:"created_at"`
	}) {
		for _, c := range page {
			line := 0
			if c.Line != nil {
				line = *c.Line
			} else if c.OriginalLine != nil {
				line = *c.OriginalLine
			}
			d.InlineComments = append(d.InlineComments, InlineComment{ID: c.ID, InReplyTo: c.InReplyToID,
				Author: c.User.Login, Path: c.Path, Line: line, Body: c.Body, CreatedAt: c.CreatedAt})
		}
	}); err != nil {
		return nil, fmt.Errorf("decode inline comments: %w", err)
	}

	out, err = c.run(ctx, "api", "graphql", "--paginate", "-f", "query="+threadsQuery,
		"-F", "owner="+ref.Owner, "-F", "name="+ref.Repo, "-F", fmt.Sprintf("number=%d", ref.Number))
	if err != nil {
		return nil, fmt.Errorf("fetch thread state: %w", err)
	}
	type threadPage struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						Nodes []struct {
							IsResolved bool `json:"isResolved"`
							IsOutdated bool `json:"isOutdated"`
							Comments   struct {
								Nodes []struct {
									DatabaseID int64 `json:"databaseId"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	resolved, outdated := map[int64]bool{}, map[int64]bool{}
	if err := decodeStream(out, func(p threadPage) {
		for _, t := range p.Data.Repository.PullRequest.ReviewThreads.Nodes {
			for _, c := range t.Comments.Nodes {
				resolved[c.DatabaseID] = t.IsResolved
				outdated[c.DatabaseID] = t.IsOutdated
			}
		}
	}); err != nil {
		return nil, fmt.Errorf("decode thread state: %w", err)
	}
	for i := range d.InlineComments {
		d.InlineComments[i].Resolved = resolved[d.InlineComments[i].ID]
		d.InlineComments[i].Outdated = outdated[d.InlineComments[i].ID]
	}
	return d, nil
}

// ReviewComment is one inline comment in a submitted review.
type ReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

type ReviewSubmission struct {
	CommitID string          `json:"commit_id"`
	Event    string          `json:"event"` // APPROVE, REQUEST_CHANGES, COMMENT
	Body     string          `json:"body"`
	Comments []ReviewComment `json:"comments,omitempty"`
}

type Published struct {
	ID       int64  `json:"id"`
	State    string `json:"state"`
	HTMLURL  string `json:"html_url"`
	CommitID string `json:"commit_id"`
}

func (c *Client) postJSON(ctx context.Context, path string, payload any) (Published, error) {
	f, err := os.CreateTemp("", "daftpunk-gh-*.json")
	if err != nil {
		return Published{}, err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(payload); err != nil {
		f.Close()
		return Published{}, err
	}
	f.Close()
	out, err := c.run(ctx, "api", "-X", "POST", path, "--input", f.Name())
	if err != nil {
		return Published{}, err
	}
	var p Published
	if err := json.Unmarshal(out, &p); err != nil {
		// GitHub accepted the request but the answer is unreadable: the write happened.
		return Published{}, fmt.Errorf("decode gh response: %w", err)
	}
	return p, nil
}

// SubmitReview posts one pull request review.
func (c *Client) SubmitReview(ctx context.Context, ref PRRef, s ReviewSubmission) (Published, error) {
	return c.postJSON(ctx, fmt.Sprintf("repos/%s/%s/pulls/%d/reviews", ref.Owner, ref.Repo, ref.Number), s)
}

// PostComment posts one conversation comment on a pull request or issue.
func (c *Client) PostComment(ctx context.Context, ref PRRef, body string) (Published, error) {
	return c.postJSON(ctx, fmt.Sprintf("repos/%s/%s/issues/%d/comments", ref.Owner, ref.Repo, ref.Number),
		map[string]string{"body": body})
}
