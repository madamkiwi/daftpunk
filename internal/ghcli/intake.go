package ghcli

// Read-only calls used by review intake: finding pull requests that request the operator's
// review, reading review-request and dismissal events, and reading reviews on the operator's own
// pull requests. Everything goes through `gh api`, which works on old and new gh releases alike.

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// SearchItem is one pull request from a search.
type SearchItem struct {
	Ref       PRRef
	URL       string
	Title     string
	Author    string
	Draft     bool
	UpdatedAt string
}

// SearchOpenPRs returns every open pull request matching query (GitHub search syntax, without
// the "is:pr is:open" part, which is added here).
func (c *Client) SearchOpenPRs(ctx context.Context, query string) ([]SearchItem, error) {
	q := url.QueryEscape("is:pr is:open archived:false " + query)
	out, err := c.run(ctx, "api", "--paginate", "search/issues?per_page=100&q="+q)
	if err != nil {
		return nil, err
	}
	var items []SearchItem
	err = decodeStream(out, func(page struct {
		Items []struct {
			HTMLURL   string `json:"html_url"`
			Title     string `json:"title"`
			Draft     bool   `json:"draft"`
			UpdatedAt string `json:"updated_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		} `json:"items"`
	}) {
		for _, it := range page.Items {
			ref, perr := ParsePRRef(it.HTMLURL)
			if perr != nil {
				continue
			}
			items = append(items, SearchItem{Ref: ref, URL: it.HTMLURL, Title: it.Title, Author: it.User.Login,
				Draft: it.Draft, UpdatedAt: it.UpdatedAt})
		}
	})
	if err != nil {
		return nil, fmt.Errorf("decode search results: %w", err)
	}
	return items, nil
}

// MyTeams returns the operator's teams as "org/slug", lower case.
func (c *Client) MyTeams(ctx context.Context) (map[string]bool, error) {
	out, err := c.run(ctx, "api", "--paginate", "user/teams?per_page=100")
	if err != nil {
		return nil, err
	}
	teams := map[string]bool{}
	err = decodeStream(out, func(page []struct {
		Slug         string `json:"slug"`
		Organization struct {
			Login string `json:"login"`
		} `json:"organization"`
	}) {
		for _, t := range page {
			teams[strings.ToLower(t.Organization.Login+"/"+t.Slug)] = true
		}
	})
	if err != nil {
		return nil, fmt.Errorf("decode teams: %w", err)
	}
	return teams, nil
}

// RequestEvent is one "review requested" timeline event. Exactly one of User or Team is set;
// Team is "org/slug", lower case.
type RequestEvent struct {
	ID        string
	CreatedAt time.Time
	User      string
	Team      string
}

const requestEventsQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      timelineItems(last: 50, itemTypes: [REVIEW_REQUESTED_EVENT]) {
        nodes {
          ... on ReviewRequestedEvent {
            id
            createdAt
            requestedReviewer {
              __typename
              ... on User { login }
              ... on Team { slug organization { login } }
            }
          }
        }
      }
    }
  }
}`

// ReviewRequestEvents returns the latest review-request events on a pull request, oldest first.
// Each explicit request or re-request on GitHub is its own event with its own ID.
func (c *Client) ReviewRequestEvents(ctx context.Context, ref PRRef) ([]RequestEvent, error) {
	out, err := c.run(ctx, "api", "graphql", "-f", "query="+requestEventsQuery,
		"-F", "owner="+ref.Owner, "-F", "name="+ref.Repo, "-F", fmt.Sprintf("number=%d", ref.Number))
	if err != nil {
		return nil, err
	}
	var events []RequestEvent
	err = decodeStream(out, func(p struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					TimelineItems struct {
						Nodes []struct {
							ID                string    `json:"id"`
							CreatedAt         time.Time `json:"createdAt"`
							RequestedReviewer *struct {
								Typename     string `json:"__typename"`
								Login        string `json:"login"`
								Slug         string `json:"slug"`
								Organization struct {
									Login string `json:"login"`
								} `json:"organization"`
							} `json:"requestedReviewer"`
						} `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}) {
		for _, n := range p.Data.Repository.PullRequest.TimelineItems.Nodes {
			if n.ID == "" || n.RequestedReviewer == nil {
				continue // a reviewer that no longer exists or is hidden from this account
			}
			ev := RequestEvent{ID: n.ID, CreatedAt: n.CreatedAt}
			switch n.RequestedReviewer.Typename {
			case "User":
				ev.User = n.RequestedReviewer.Login
			case "Team":
				ev.Team = strings.ToLower(n.RequestedReviewer.Organization.Login + "/" + n.RequestedReviewer.Slug)
			default:
				continue
			}
			events = append(events, ev)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("decode review request events: %w", err)
	}
	return events, nil
}

// WatchState is what the re-review watcher needs to know about a pull request.
type WatchState struct {
	State          string // OPEN, CLOSED, MERGED
	IsDraft        bool
	HeadRefOid     string
	ReviewDecision string // APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED, or empty
	Dismissals     []Dismissal
}

// Dismissal is one "review dismissed" timeline event; ReviewID is the dismissed review's
// database ID, the same ID a review submission returns.
type Dismissal struct {
	ID        string
	CreatedAt time.Time
	ReviewID  int64
}

const watchQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      state
      isDraft
      headRefOid
      reviewDecision
      timelineItems(last: 50, itemTypes: [REVIEW_DISMISSED_EVENT]) {
        nodes { ... on ReviewDismissedEvent { id createdAt review { databaseId } } }
      }
    }
  }
}`

func (c *Client) WatchState(ctx context.Context, ref PRRef) (WatchState, error) {
	out, err := c.run(ctx, "api", "graphql", "-f", "query="+watchQuery,
		"-F", "owner="+ref.Owner, "-F", "name="+ref.Repo, "-F", fmt.Sprintf("number=%d", ref.Number))
	if err != nil {
		return WatchState{}, err
	}
	var ws WatchState
	err = decodeStream(out, func(p struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					State          string `json:"state"`
					IsDraft        bool   `json:"isDraft"`
					HeadRefOid     string `json:"headRefOid"`
					ReviewDecision string `json:"reviewDecision"`
					TimelineItems  struct {
						Nodes []struct {
							ID        string    `json:"id"`
							CreatedAt time.Time `json:"createdAt"`
							Review    *struct {
								DatabaseID int64 `json:"databaseId"`
							} `json:"review"`
						} `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}) {
		pr := p.Data.Repository.PullRequest
		if pr == nil {
			return
		}
		ws = WatchState{State: pr.State, IsDraft: pr.IsDraft, HeadRefOid: pr.HeadRefOid, ReviewDecision: pr.ReviewDecision}
		for _, n := range pr.TimelineItems.Nodes {
			if n.ID != "" && n.Review != nil {
				ws.Dismissals = append(ws.Dismissals, Dismissal{ID: n.ID, CreatedAt: n.CreatedAt, ReviewID: n.Review.DatabaseID})
			}
		}
	})
	if err != nil {
		return WatchState{}, fmt.Errorf("decode pull request state: %w", err)
	}
	if ws.State == "" {
		return WatchState{}, fmt.Errorf("pull request %s not found", ref)
	}
	return ws, nil
}

// PRReview is one submitted review on a pull request.
type PRReview struct {
	ID          int64
	Author      string
	State       string // APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED, PENDING
	Body        string
	URL         string
	SubmittedAt time.Time
}

// PRReviews returns every review submitted on a pull request.
func (c *Client) PRReviews(ctx context.Context, ref PRRef) ([]PRReview, error) {
	out, err := c.run(ctx, "api", "--paginate",
		fmt.Sprintf("repos/%s/%s/pulls/%d/reviews?per_page=100", ref.Owner, ref.Repo, ref.Number))
	if err != nil {
		return nil, err
	}
	var reviews []PRReview
	err = decodeStream(out, func(page []struct {
		ID          int64  `json:"id"`
		State       string `json:"state"`
		Body        string `json:"body"`
		HTMLURL     string `json:"html_url"`
		SubmittedAt string `json:"submitted_at"`
		User        struct {
			Login string `json:"login"`
		} `json:"user"`
	}) {
		for _, r := range page {
			at, _ := time.Parse(time.RFC3339, r.SubmittedAt)
			reviews = append(reviews, PRReview{ID: r.ID, Author: r.User.Login, State: r.State, Body: r.Body,
				URL: r.HTMLURL, SubmittedAt: at})
		}
	})
	if err != nil {
		return nil, fmt.Errorf("decode reviews: %w", err)
	}
	return reviews, nil
}
