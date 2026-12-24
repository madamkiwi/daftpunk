package ghcli

// Outbound writes for tickets created in daftpunk: filing an issue and adding it to a project.
// Like every write, each reports success, Rejected (a 4xx; nothing was written), or an error
// whose outcome is unknown.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Issue is the part of a created or listed issue the outbound sync needs.
type Issue struct {
	Number  int    `json:"number"`
	NodeID  string `json:"node_id"`
	HTMLURL string `json:"html_url"`
	Body    string `json:"body"`
	State   string `json:"state"`
}

// CreateIssue files an issue.
func (c *Client) CreateIssue(ctx context.Context, owner, repo, title, body string) (*Issue, error) {
	var is Issue
	err := c.send(ctx, "POST", fmt.Sprintf("repos/%s/%s/issues", owner, repo), map[string]any{"title": title, "body": body}, &is)
	return &is, err
}

// FindIssueByMarker looks through the most recent issues the operator opened in owner/repo for one
// whose body contains marker. Filing checks it first, so a retry after an unknown outcome never
// opens a second issue. It lists issues directly rather than searching, because search lags.
func (c *Client) FindIssueByMarker(ctx context.Context, owner, repo, creator, marker string) (*Issue, error) {
	var list []Issue
	path := fmt.Sprintf("repos/%s/%s/issues?state=all&sort=created&direction=desc&per_page=100&creator=%s",
		owner, repo, url.QueryEscape(creator))
	if err := c.send(ctx, "GET", path, nil, &list); err != nil {
		return nil, err
	}
	for i := range list {
		if strings.Contains(list[i].Body, marker) {
			return &list[i], nil
		}
	}
	return nil, nil
}

// HasIssueComment reports whether a comment changed since the given time contains marker.
func (c *Client) HasIssueComment(ctx context.Context, owner, repo string, number int, marker string, since time.Time) (bool, error) {
	for page := 1; ; page++ {
		var list []struct {
			Body string `json:"body"`
		}
		path := fmt.Sprintf("repos/%s/%s/issues/%d/comments?per_page=100&page=%d&since=%s", owner, repo, number, page,
			url.QueryEscape(since.UTC().Format(time.RFC3339)))
		if err := c.send(ctx, "GET", path, nil, &list); err != nil {
			return false, err
		}
		for _, cm := range list {
			if strings.Contains(cm.Body, marker) {
				return true, nil
			}
		}
		if len(list) < 100 {
			return false, nil
		}
	}
}

// RepoPrivate reports whether a repository is private.
func (c *Client) RepoPrivate(ctx context.Context, owner, repo string) (bool, error) {
	var r struct {
		Private bool `json:"private"`
	}
	if err := c.send(ctx, "GET", fmt.Sprintf("repos/%s/%s", owner, repo), nil, &r); err != nil {
		return false, err
	}
	return r.Private, nil
}

// CommentOnIssue adds a comment to an issue.
func (c *Client) CommentOnIssue(ctx context.Context, owner, repo string, number int, body string) error {
	return c.send(ctx, "POST", fmt.Sprintf("repos/%s/%s/issues/%d/comments", owner, repo, number), map[string]any{"body": body}, nil)
}

// CloseIssue closes an issue as completed. Closing a closed issue changes nothing.
func (c *Client) CloseIssue(ctx context.Context, owner, repo string, number int) error {
	return c.send(ctx, "PATCH", fmt.Sprintf("repos/%s/%s/issues/%d", owner, repo, number),
		map[string]any{"state": "closed", "state_reason": "completed"}, nil)
}

// EnsureLabel creates a label in a repository. A label that already exists, which GitHub answers
// with a 422, counts as done.
func (c *Client) EnsureLabel(ctx context.Context, owner, repo, name, color, description string) error {
	err := c.send(ctx, "POST", fmt.Sprintf("repos/%s/%s/labels", owner, repo),
		map[string]any{"name": name, "color": color, "description": description}, nil)
	var ge *Error
	if errors.As(err, &ge) && ge.Status == 422 {
		return nil
	}
	return err
}

// AddIssueLabel adds a label to an issue. Adding a label the issue has changes nothing.
func (c *Client) AddIssueLabel(ctx context.Context, owner, repo string, number int, name string) error {
	return c.send(ctx, "POST", fmt.Sprintf("repos/%s/%s/issues/%d/labels", owner, repo, number),
		map[string]any{"labels": []string{name}}, nil)
}

// RemoveIssueLabel removes a label from an issue. A label the issue does not have counts as done.
func (c *Client) RemoveIssueLabel(ctx context.Context, owner, repo string, number int, name string) error {
	err := c.send(ctx, "DELETE", fmt.Sprintf("repos/%s/%s/issues/%d/labels/%s", owner, repo, number, url.PathEscape(name)), nil, nil)
	var ge *Error
	if errors.As(err, &ge) && ge.Status == 404 {
		return nil
	}
	return err
}

// mutate runs one GraphQL mutation. Writes go through here so the read-only query helper never
// sends one.
func (c *Client) mutate(ctx context.Context, m string, vars map[string]string, into any) error {
	args := []string{"api", "graphql", "-f", "query=" + m}
	for k, v := range vars {
		args = append(args, "-f", k+"="+v)
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return err
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return fmt.Errorf("decode GraphQL answer: %w", err)
	}
	if len(env.Errors) > 0 {
		// GraphQL answers 200 even when it refuses; a refusal changed nothing.
		return &Error{Args: []string{"api", "graphql"}, Status: 422, Stderr: env.Errors[0].Message, Err: fmt.Errorf("GraphQL refused")}
	}
	return json.Unmarshal(env.Data, into)
}

// AddToProject adds an issue to a project and returns the project item's ID. GitHub returns the
// existing item when the issue is already on the project, so repeating it is safe. GitHub
// sometimes answers a fresh issue with a "temporary conflict, please try again"; that answer is
// retried a few times with short pauses, and every other failure is returned as it is.
func (c *Client) AddToProject(ctx context.Context, projectID, contentID string) (string, error) {
	var err error
	for attempt, wait := 0, time.Second; attempt < 4; attempt, wait = attempt+1, wait*2 {
		var d struct {
			Add struct {
				Item struct {
					ID string `json:"id"`
				} `json:"item"`
			} `json:"addProjectV2ItemById"`
		}
		err = c.mutate(ctx, `mutation($project: ID!, $content: ID!) {
  addProjectV2ItemById(input: {projectId: $project, contentId: $content}) { item { id } } }`,
			map[string]string{"project": projectID, "content": contentID}, &d)
		if err == nil || !temporary(err) {
			return d.Add.Item.ID, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
	return "", err
}

// temporary reports GitHub's explicit "try again" answers.
func temporary(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "temporary conflict") || strings.Contains(m, "please try again")
}

// StatusUpdate is one status update on a project.
type StatusUpdate struct {
	ID   string `json:"id"`
	Body string `json:"body"`
}

// RecentStatusUpdates returns a project's most recent status updates, newest first.
func (c *Client) RecentStatusUpdates(ctx context.Context, projectID string) ([]StatusUpdate, error) {
	var d struct {
		Node struct {
			StatusUpdates struct {
				Nodes []StatusUpdate `json:"nodes"`
			} `json:"statusUpdates"`
		} `json:"node"`
	}
	err := c.query(ctx, `query($id: ID!) { node(id: $id) { ... on ProjectV2 {
  statusUpdates(first: 20, orderBy: {field: CREATED_AT, direction: DESC}) { nodes { id body } } } } }`,
		map[string]any{"id": projectID}, &d)
	return d.Node.StatusUpdates.Nodes, err
}

// CreateStatusUpdate posts a status update on a project.
func (c *Client) CreateStatusUpdate(ctx context.Context, projectID, body, status, startDate string) (string, error) {
	var d struct {
		Create struct {
			StatusUpdate struct {
				ID string `json:"id"`
			} `json:"statusUpdate"`
		} `json:"createProjectV2StatusUpdate"`
	}
	err := c.mutate(ctx, `mutation($project: ID!, $body: String!, $status: ProjectV2StatusUpdateStatus!, $start: Date!) {
  createProjectV2StatusUpdate(input: {projectId: $project, body: $body, status: $status, startDate: $start}) { statusUpdate { id } } }`,
		map[string]string{"project": projectID, "body": body, "status": status, "start": startDate}, &d)
	return d.Create.StatusUpdate.ID, err
}
