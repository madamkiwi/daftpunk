package ghcli

// Pull request delivery: finding and opening a ticket's pull request, reading its checks, bringing
// it up to date with its base, and merging it pinned to the head commit that was checked. Writes
// report the same three outcomes as review submissions: success, Rejected (a 4xx, nothing was
// written), or anything else, whose outcome is unknown and must never be repeated automatically.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// send runs one gh api request with an optional JSON body and decodes the answer into into.
func (c *Client) send(ctx context.Context, method, path string, payload, into any) error {
	args := []string{"api", "-X", method, path}
	if payload != nil {
		f, err := os.CreateTemp("", "daftpunk-gh-*.json")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if err := json.NewEncoder(f).Encode(payload); err != nil {
			f.Close()
			return err
		}
		f.Close()
		args = append(args, "--input", f.Name())
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return err
	}
	if into == nil || len(strings.TrimSpace(string(out))) == 0 {
		return nil
	}
	return json.Unmarshal(out, into)
}

// PullRequest is the part of a pull request the merge loop reads.
type PullRequest struct {
	Number         int    `json:"number"`
	HTMLURL        string `json:"html_url"`
	State          string `json:"state"` // open or closed
	Merged         bool   `json:"merged"`
	Draft          bool   `json:"draft"`
	MergeableState string `json:"mergeable_state"` // clean, behind, dirty, blocked, unstable, unknown, ...
	Head           struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// FindOpenPR returns the open pull request whose head is branch in owner/repo, or nil.
func (c *Client) FindOpenPR(ctx context.Context, owner, repo, branch string) (*PullRequest, error) {
	var list []PullRequest
	path := fmt.Sprintf("repos/%s/%s/pulls?state=open&head=%s", owner, repo, url.QueryEscape(owner+":"+branch))
	if err := c.send(ctx, "GET", path, nil, &list); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return &list[0], nil
}

// CreatePR opens a pull request.
func (c *Client) CreatePR(ctx context.Context, owner, repo, head, base, title, body string) (*PullRequest, error) {
	var pr PullRequest
	err := c.send(ctx, "POST", fmt.Sprintf("repos/%s/%s/pulls", owner, repo),
		map[string]any{"head": head, "base": base, "title": title, "body": body}, &pr)
	return &pr, err
}

// GetPR reads one pull request.
func (c *Client) GetPR(ctx context.Context, owner, repo string, number int) (*PullRequest, error) {
	var pr PullRequest
	err := c.send(ctx, "GET", fmt.Sprintf("repos/%s/%s/pulls/%d", owner, repo, number), nil, &pr)
	return &pr, err
}

// Check is one check run or commit status on a commit.
type Check struct {
	Name  string `json:"name"`
	State string `json:"state"` // pending, success, failure
	// Cancelled marks a failure where the job did not finish (cancelled, or the runner never
	// started it) rather than one where the code failed. Running it again is the usual fix.
	Cancelled bool `json:"cancelled,omitempty"`
	// RunID is the GitHub Actions workflow run the check belongs to, or 0 for any other check.
	RunID int64 `json:"runId,omitempty"`
}

// actionsRunRe finds the workflow run in an Actions check run's details link,
// https://github.com/<owner>/<repo>/actions/runs/<run>/job/<job>.
var actionsRunRe = regexp.MustCompile(`/actions/runs/(\d+)/job/`)

// Checks returns every check run and commit status on a commit, newest per name.
// RequiredChecks names the status checks a branch's rules require before a pull request into it
// can merge. A branch with no rules requires none. Classic branch protection is not read.
func (c *Client) RequiredChecks(ctx context.Context, owner, repo, branch string) ([]string, error) {
	var rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			RequiredStatusChecks []struct {
				Context string `json:"context"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}
	if err := c.send(ctx, "GET", fmt.Sprintf("repos/%s/%s/rules/branches/%s", owner, repo, url.PathEscape(branch)), nil, &rules); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []string{}
	for _, r := range rules {
		if r.Type != "required_status_checks" {
			continue
		}
		for _, c := range r.Parameters.RequiredStatusChecks {
			if c.Context != "" && !seen[c.Context] {
				seen[c.Context] = true
				out = append(out, c.Context)
			}
		}
	}
	return out, nil
}

func (c *Client) Checks(ctx context.Context, owner, repo, sha string) ([]Check, error) {
	var runs struct {
		CheckRuns []struct {
			Name       string  `json:"name"`
			Status     string  `json:"status"`
			Conclusion *string `json:"conclusion"`
			DetailsURL string  `json:"details_url"`
		} `json:"check_runs"`
	}
	if err := c.send(ctx, "GET", fmt.Sprintf("repos/%s/%s/commits/%s/check-runs?per_page=100", owner, repo, sha), nil, &runs); err != nil {
		return nil, err
	}
	var combined struct {
		Statuses []struct {
			Context string `json:"context"`
			State   string `json:"state"`
		} `json:"statuses"`
	}
	if err := c.send(ctx, "GET", fmt.Sprintf("repos/%s/%s/commits/%s/status", owner, repo, sha), nil, &combined); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []Check{}
	for _, r := range runs.CheckRuns {
		if seen[r.Name] {
			continue
		}
		seen[r.Name] = true
		c := Check{Name: r.Name, State: "pending"}
		if m := actionsRunRe.FindStringSubmatch(r.DetailsURL); m != nil {
			c.RunID, _ = strconv.ParseInt(m[1], 10, 64)
		}
		if r.Status == "completed" && r.Conclusion != nil {
			switch *r.Conclusion {
			case "success", "neutral", "skipped":
				c.State = "success"
			case "cancelled", "startup_failure":
				c.State, c.Cancelled = "failure", true
			default:
				c.State = "failure"
			}
		}
		out = append(out, c)
	}
	for _, s := range combined.Statuses {
		if seen[s.Context] {
			continue
		}
		seen[s.Context] = true
		st := "pending"
		switch s.State {
		case "success":
			st = "success"
		case "failure", "error":
			st = "failure"
		}
		out = append(out, Check{Name: s.Context, State: st})
	}
	return out, nil
}

// RerunFailedJobs runs a workflow run's failed and cancelled jobs again, along with the jobs that
// depend on them, on the same commit.
func (c *Client) RerunFailedJobs(ctx context.Context, owner, repo string, runID int64) error {
	return c.send(ctx, "POST", fmt.Sprintf("repos/%s/%s/actions/runs/%d/rerun-failed-jobs", owner, repo, runID), nil, nil)
}

// UpdateBranch merges the base into a pull request branch that is behind, only while its head is
// still expectedHead.
func (c *Client) UpdateBranch(ctx context.Context, owner, repo string, number int, expectedHead string) error {
	return c.send(ctx, "PUT", fmt.Sprintf("repos/%s/%s/pulls/%d/update-branch", owner, repo, number),
		map[string]string{"expected_head_sha": expectedHead}, nil)
}

// MergePR squash-merges a pull request, only if its head is still sha.
func (c *Client) MergePR(ctx context.Context, owner, repo string, number int, sha, title string) error {
	return c.send(ctx, "PUT", fmt.Sprintf("repos/%s/%s/pulls/%d/merge", owner, repo, number),
		map[string]string{"merge_method": "squash", "sha": sha, "commit_title": title}, nil)
}

// ReviewThread is one review thread on a pull request, described by its first comment.
type ReviewThread struct {
	// ID is GitHub's node ID for the thread. It stays the same as commits are added.
	ID       string
	Resolved bool
	Outdated bool
	Author   string
	Path     string
	Line     int
	Body     string
}

const reviewThreadsQuery = `query($owner: String!, $name: String!, $number: Int!, $endCursor: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $endCursor) {
        pageInfo { hasNextPage endCursor }
        nodes { id isResolved isOutdated path line originalLine comments(first: 1) { nodes { body author { login } } } }
      }
    }
  }
}`

// ReviewThreads pages through every review thread on a pull request. Any failure returns an error,
// so a caller never acts on a partial list.
func (c *Client) ReviewThreads(ctx context.Context, owner, repo string, number int) ([]ReviewThread, error) {
	out, err := c.run(ctx, "api", "graphql", "--paginate", "-f", "query="+reviewThreadsQuery,
		"-F", "owner="+owner, "-F", "name="+repo, "-F", fmt.Sprintf("number=%d", number))
	if err != nil {
		return nil, fmt.Errorf("fetch review threads: %w", err)
	}
	type page struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						Nodes []struct {
							ID           string `json:"id"`
							IsResolved   bool   `json:"isResolved"`
							IsOutdated   bool   `json:"isOutdated"`
							Path         string `json:"path"`
							Line         *int   `json:"line"`
							OriginalLine *int   `json:"originalLine"`
							Comments     struct {
								Nodes []struct {
									Body   string `json:"body"`
									Author *struct {
										Login string `json:"login"`
									} `json:"author"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	threads := []ReviewThread{}
	if err := decodeStream(out, func(p page) {
		for _, n := range p.Data.Repository.PullRequest.ReviewThreads.Nodes {
			t := ReviewThread{ID: n.ID, Resolved: n.IsResolved, Outdated: n.IsOutdated, Path: n.Path}
			if n.Line != nil {
				t.Line = *n.Line
			} else if n.OriginalLine != nil {
				t.Line = *n.OriginalLine
			}
			if len(n.Comments.Nodes) > 0 {
				t.Body = n.Comments.Nodes[0].Body
				if a := n.Comments.Nodes[0].Author; a != nil {
					t.Author = a.Login
				}
			}
			threads = append(threads, t)
		}
	}); err != nil {
		return nil, fmt.Errorf("decode review threads: %w", err)
	}
	return threads, nil
}
