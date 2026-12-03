package ghcli

// Read-only calls used by the GitHub Projects sync: listing the projects the operator can follow,
// and reading one project's fields and items. Every call here is a GraphQL query; query() refuses
// anything that is not, so this file cannot write to GitHub by mistake.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// query runs a read-only GraphQL query with string and integer variables.
func (c *Client) query(ctx context.Context, q string, vars map[string]any, into any) error {
	if t := strings.TrimSpace(q); !strings.HasPrefix(t, "query") && !strings.HasPrefix(t, "{") {
		return fmt.Errorf("ghcli: refusing a GraphQL operation that is not a query")
	}
	args := []string{"api", "graphql", "-f", "query=" + q}
	for k, v := range vars {
		switch v := v.(type) {
		case int:
			args = append(args, "-F", k+"="+strconv.Itoa(v))
		case string:
			args = append(args, "-f", k+"="+v)
		default:
			return fmt.Errorf("ghcli: unsupported variable type for %s", k)
		}
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return err
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return fmt.Errorf("decode GraphQL answer: %w", err)
	}
	if len(env.Errors) > 0 && (len(env.Data) == 0 || string(env.Data) == "null") {
		return fmt.Errorf("GraphQL: %s", env.Errors[0].Message)
	}
	return json.Unmarshal(env.Data, into)
}

// ProjectSummary is one GitHub Project the operator can see.
type ProjectSummary struct {
	Owner  string `json:"owner"`
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	Closed bool   `json:"closed"`
}

const listProjectsQuery = `query {
  viewer {
    login
    projectsV2(first: 50) { nodes { number title url closed } }
    organizations(first: 50) { nodes { login projectsV2(first: 50) { nodes { number title url closed } } } }
  }
}`

// ListProjects returns the operator's own projects and those of their organisations.
func (c *Client) ListProjects(ctx context.Context) ([]ProjectSummary, error) {
	type nodes struct {
		Nodes []struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
			URL    string `json:"url"`
			Closed bool   `json:"closed"`
		} `json:"nodes"`
	}
	var d struct {
		Viewer struct {
			Login         string `json:"login"`
			ProjectsV2    nodes  `json:"projectsV2"`
			Organizations struct {
				Nodes []struct {
					Login      string `json:"login"`
					ProjectsV2 nodes  `json:"projectsV2"`
				} `json:"nodes"`
			} `json:"organizations"`
		} `json:"viewer"`
	}
	if err := c.query(ctx, listProjectsQuery, nil, &d); err != nil {
		return nil, err
	}
	out := []ProjectSummary{}
	add := func(owner string, n nodes) {
		for _, p := range n.Nodes {
			out = append(out, ProjectSummary{Owner: owner, Number: p.Number, Title: p.Title, URL: p.URL, Closed: p.Closed})
		}
	}
	add(d.Viewer.Login, d.Viewer.ProjectsV2)
	for _, o := range d.Viewer.Organizations.Nodes {
		add(o.Login, o.ProjectsV2)
	}
	return out, nil
}

// Project is a full read of one GitHub Project.
type Project struct {
	ID            string
	Owner         string
	OwnerType     string
	Number        int
	Title         string
	URL           string
	Closed        bool
	StatusFieldID string
	StatusOptions []Option
	Items         []ProjectItem
}

type Option struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ProjectItem is one item on a project: an issue or a draft item. Pull requests on a project are
// skipped by the caller; they are not tickets.
type ProjectItem struct {
	ID       string
	Type     string // ISSUE, DRAFT_ISSUE, PULL_REQUEST, or REDACTED
	Archived bool
	// Fields maps every set field value to text, by field name. Status and Priority are here too.
	Fields map[string]string

	// Issue content. Empty for a draft item, apart from Title and Body.
	IssueID     string
	Owner       string
	Repo        string
	Number      int
	URL         string
	Title       string
	Body        string
	State       string // OPEN or CLOSED
	StateReason string
	IssueType   string
	UpdatedAt   string
	Assignees   []string
	Labels      []string
	Parent      string // owner/repo#number
	BlockedBy   []Blocker
}

type Blocker struct {
	Owner  string
	Repo   string
	Number int
	State  string
	Title  string
}

const projectQuery = `query($owner: String!, $number: Int!, $cursor: String) {
  repositoryOwner(login: $owner) {
    __typename
    ... on ProjectV2Owner {
      projectV2(number: $number) {
        id title url closed
        fields(first: 50) { nodes { __typename
          ... on ProjectV2FieldCommon { id name }
          ... on ProjectV2SingleSelectField { options { id name } } } }
        items(first: 50, after: $cursor) {
          pageInfo { hasNextPage endCursor }
          nodes { id type isArchived
            fieldValues(first: 30) { nodes { __typename
              ... on ProjectV2ItemFieldSingleSelectValue { name field { ... on ProjectV2FieldCommon { name } } }
              ... on ProjectV2ItemFieldTextValue { text field { ... on ProjectV2FieldCommon { name } } }
              ... on ProjectV2ItemFieldNumberValue { number field { ... on ProjectV2FieldCommon { name } } }
              ... on ProjectV2ItemFieldDateValue { date field { ... on ProjectV2FieldCommon { name } } }
              ... on ProjectV2ItemFieldIterationValue { title field { ... on ProjectV2FieldCommon { name } } } } }
            content { __typename
              ... on DraftIssue { title body }
              ... on Issue { id number title body url state stateReason updatedAt
                repository { owner { login } name }
                issueType { name }
                assignees(first: 20) { nodes { login } }
                labels(first: 50) { nodes { name } }
                parent { number repository { owner { login } name } }
                blockedBy(first: 50) { nodes { number title state repository { owner { login } name } } } } } } } } } } }`

// ProjectSnapshot reads a project's Status field and every item, following pages.
func (c *Client) ProjectSnapshot(ctx context.Context, owner string, number int) (*Project, error) {
	type repo struct {
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
		Name string `json:"name"`
	}
	type page struct {
		RepositoryOwner *struct {
			Typename  string `json:"__typename"`
			ProjectV2 *struct {
				ID     string `json:"id"`
				Title  string `json:"title"`
				URL    string `json:"url"`
				Closed bool   `json:"closed"`
				Fields struct {
					Nodes []struct {
						Typename string   `json:"__typename"`
						ID       string   `json:"id"`
						Name     string   `json:"name"`
						Options  []Option `json:"options"`
					} `json:"nodes"`
				} `json:"fields"`
				Items struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []struct {
						ID          string `json:"id"`
						Type        string `json:"type"`
						IsArchived  bool   `json:"isArchived"`
						FieldValues struct {
							Nodes []struct {
								Name   *string  `json:"name"`
								Text   *string  `json:"text"`
								Number *float64 `json:"number"`
								Date   *string  `json:"date"`
								Title  *string  `json:"title"`
								Field  struct {
									Name string `json:"name"`
								} `json:"field"`
							} `json:"nodes"`
						} `json:"fieldValues"`
						Content *struct {
							Typename    string  `json:"__typename"`
							ID          string  `json:"id"`
							Number      int     `json:"number"`
							Title       string  `json:"title"`
							Body        string  `json:"body"`
							URL         string  `json:"url"`
							State       string  `json:"state"`
							StateReason *string `json:"stateReason"`
							UpdatedAt   string  `json:"updatedAt"`
							Repository  repo    `json:"repository"`
							IssueType   *struct {
								Name string `json:"name"`
							} `json:"issueType"`
							Assignees struct {
								Nodes []struct {
									Login string `json:"login"`
								} `json:"nodes"`
							} `json:"assignees"`
							Labels struct {
								Nodes []struct {
									Name string `json:"name"`
								} `json:"nodes"`
							} `json:"labels"`
							Parent *struct {
								Number     int  `json:"number"`
								Repository repo `json:"repository"`
							} `json:"parent"`
							BlockedBy struct {
								Nodes []struct {
									Number     int    `json:"number"`
									Title      string `json:"title"`
									State      string `json:"state"`
									Repository repo   `json:"repository"`
								} `json:"nodes"`
							} `json:"blockedBy"`
						} `json:"content"`
					} `json:"nodes"`
				} `json:"items"`
			} `json:"projectV2"`
		} `json:"repositoryOwner"`
	}

	p := &Project{Owner: owner, Number: number}
	cursor := ""
	for pages := 0; ; pages++ {
		if pages >= 200 {
			return nil, fmt.Errorf("project %s/%d has more than 10,000 items; stopping", owner, number)
		}
		vars := map[string]any{"owner": owner, "number": number}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		var d page
		if err := c.query(ctx, projectQuery, vars, &d); err != nil {
			return nil, err
		}
		if d.RepositoryOwner == nil || d.RepositoryOwner.ProjectV2 == nil {
			return nil, fmt.Errorf("project %s/%d was not found, or gh cannot read it (it needs the read:project scope)", owner, number)
		}
		pv := d.RepositoryOwner.ProjectV2
		if pages == 0 {
			p.ID, p.Title, p.URL, p.Closed, p.OwnerType = pv.ID, pv.Title, pv.URL, pv.Closed, d.RepositoryOwner.Typename
			for _, f := range pv.Fields.Nodes {
				if strings.EqualFold(f.Name, "Status") && f.Typename == "ProjectV2SingleSelectField" {
					p.StatusFieldID, p.StatusOptions = f.ID, f.Options
				}
			}
		}
		for _, n := range pv.Items.Nodes {
			it := ProjectItem{ID: n.ID, Type: n.Type, Archived: n.IsArchived, Fields: map[string]string{}}
			for _, v := range n.FieldValues.Nodes {
				if v.Field.Name == "" {
					continue
				}
				switch {
				case v.Name != nil:
					it.Fields[v.Field.Name] = *v.Name
				case v.Text != nil:
					// The Title field repeats the item's title; it is kept on the ticket itself.
					if v.Field.Name != "Title" {
						it.Fields[v.Field.Name] = *v.Text
					}
				case v.Number != nil:
					it.Fields[v.Field.Name] = strconv.FormatFloat(*v.Number, 'f', -1, 64)
				case v.Date != nil:
					it.Fields[v.Field.Name] = *v.Date
				case v.Title != nil:
					it.Fields[v.Field.Name] = *v.Title
				}
			}
			if ct := n.Content; ct != nil {
				it.Title, it.Body = ct.Title, ct.Body
				if ct.Typename == "Issue" {
					it.IssueID, it.Number, it.URL, it.State, it.UpdatedAt = ct.ID, ct.Number, ct.URL, ct.State, ct.UpdatedAt
					it.Owner, it.Repo = ct.Repository.Owner.Login, ct.Repository.Name
					if ct.StateReason != nil {
						it.StateReason = *ct.StateReason
					}
					if ct.IssueType != nil {
						it.IssueType = ct.IssueType.Name
					}
					for _, a := range ct.Assignees.Nodes {
						it.Assignees = append(it.Assignees, a.Login)
					}
					for _, l := range ct.Labels.Nodes {
						it.Labels = append(it.Labels, l.Name)
					}
					if ct.Parent != nil {
						it.Parent = fmt.Sprintf("%s/%s#%d", ct.Parent.Repository.Owner.Login, ct.Parent.Repository.Name, ct.Parent.Number)
					}
					for _, b := range ct.BlockedBy.Nodes {
						it.BlockedBy = append(it.BlockedBy, Blocker{Owner: b.Repository.Owner.Login, Repo: b.Repository.Name,
							Number: b.Number, State: b.State, Title: b.Title})
					}
				}
			}
			p.Items = append(p.Items, it)
		}
		if !pv.Items.PageInfo.HasNextPage {
			return p, nil
		}
		cursor = pv.Items.PageInfo.EndCursor
	}
}
