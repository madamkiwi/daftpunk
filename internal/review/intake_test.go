package review_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/review"
)

func searchJSON(updated string, items ...[3]string) string { // each item: url, author, title
	var list []map[string]any
	for _, it := range items {
		list = append(list, map[string]any{"html_url": it[0], "user": map[string]string{"login": it[1]},
			"title": it[2], "draft": false, "updated_at": updated})
	}
	b, _ := json.Marshal(map[string]any{"total_count": len(list), "items": list})
	return string(b)
}

// requestEvents builds review-request timeline events made in the last hour; each entry is
// "id|user:login" or "id|team:org/slug".
func requestEvents(entries ...string) string {
	return requestEventsAt(time.Now().Add(-time.Hour), entries...)
}

func requestEventsAt(start time.Time, entries ...string) string {
	var nodes []map[string]any
	for i, e := range entries {
		id, who, _ := strings.Cut(e, "|")
		kind, name, _ := strings.Cut(who, ":")
		rev := map[string]any{"__typename": "User", "login": name}
		if kind == "team" {
			org, slug, _ := strings.Cut(name, "/")
			rev = map[string]any{"__typename": "Team", "slug": slug, "organization": map[string]string{"login": org}}
		}
		nodes = append(nodes, map[string]any{"id": id, "createdAt": start.Add(time.Duration(i) * time.Minute).UTC(),
			"requestedReviewer": rev})
	}
	b, _ := json.Marshal(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
		"timelineItems": map[string]any{"nodes": nodes}}}}})
	return string(b)
}

func watchJSON(head, decision string, dismissedReviewIDs ...int64) string {
	var nodes []map[string]any
	for i, id := range dismissedReviewIDs {
		nodes = append(nodes, map[string]any{"id": fmt.Sprintf("dismiss-%d", i+1), "createdAt": "2026-12-02T00:00:00Z",
			"review": map[string]any{"databaseId": id}})
	}
	b, _ := json.Marshal(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
		"state": "OPEN", "isDraft": false, "headRefOid": head, "reviewDecision": decision,
		"timelineItems": map[string]any{"nodes": nodes}}}}})
	return string(b)
}

func (e *env) runIntake() review.IntakeResult {
	e.t.Helper()
	return e.app.Reviews.RunIntake(context.Background())
}

func (e *env) liveReviews() []review.Review {
	e.t.Helper()
	all, err := e.app.Reviews.List(context.Background(), "", 100)
	if err != nil {
		e.t.Fatal(err)
	}
	var live []review.Review
	for _, r := range all {
		if r.Status == "queued" || r.Status == "waiting_draft" || r.Status == "running" {
			live = append(live, r)
		}
	}
	return live
}

func TestIntakeDoesNothingWhileSwitchedOff(t *testing.T) {
	e := newEnv(t)
	res := e.runIntake()
	if res.Requests != nil || res.ReReviews != nil || res.Feedback != nil {
		t.Fatalf("watchers ran while switched off: %+v", res)
	}
	if strings.Contains(e.calls(), "search/issues") {
		t.Fatal("GitHub was searched while intake was off")
	}
}

// One review per review-request event: polling again queues nothing, and an explicit
// re-request on GitHub (a new event) queues a new review.
func TestRequestPollerQueuesOncePerRequestEvent(t *testing.T) {
	e := newEnv(t)
	e.patch(`{"review": {"intake": {"enabled": true}}}`)
	write(t, filepath.Join(e.ghDir, "search-requested.json"), searchJSON("t1", [3]string{prURL, "someone", "Add the thing"}))
	write(t, filepath.Join(e.ghDir, "requests.7.json"), requestEvents("ev1|user:someone-else", "ev2|user:operator"))

	res := e.runIntake()
	if len(res.Requests.Queued) != 1 || len(res.Requests.Errors) != 0 {
		t.Fatalf("first poll: %+v", res.Requests)
	}
	r := e.get(res.Requests.Queued[0])
	if r.Source != review.SourceReviewRequested || !r.DryRun {
		t.Fatalf("queued review: source=%s dryRun=%v (intake reviews are dry runs by default)", r.Source, r.DryRun)
	}

	// Same search result: nothing is read again or queued.
	if res := e.runIntake(); len(res.Requests.Queued) != 0 || res.Requests.Found != 0 {
		t.Fatalf("unchanged pull request queued again: %+v", res.Requests)
	}
	if n := strings.Count(e.calls(), "ReviewRequestedEvent"); n != 1 {
		t.Fatalf("timeline read %d times for an unchanged pull request", n)
	}

	// The pull request changed but the request is the same event: still nothing.
	e.processOne()
	write(t, filepath.Join(e.ghDir, "search-requested.json"), searchJSON("t2", [3]string{prURL, "someone", "Add the thing"}))
	if res := e.runIntake(); len(res.Requests.Queued) != 0 {
		t.Fatalf("the same request event queued twice: %+v", res.Requests)
	}

	// An explicit re-request is a new event: a new review.
	write(t, filepath.Join(e.ghDir, "search-requested.json"), searchJSON("t3", [3]string{prURL, "someone", "Add the thing"}))
	write(t, filepath.Join(e.ghDir, "requests.7.json"), requestEvents("ev2|user:operator", "ev3|user:operator"))
	if res := e.runIntake(); len(res.Requests.Queued) != 1 {
		t.Fatalf("re-request did not queue a review: %+v", res.Requests)
	}
}

func TestRequestPollerTeamsAndRepositoryList(t *testing.T) {
	e := newEnv(t)
	write(t, filepath.Join(e.ghDir, "search-requested.json"), searchJSON("t1", [3]string{prURL, "someone", "Add the thing"}))
	write(t, filepath.Join(e.ghDir, "requests.7.json"), requestEvents("ev1|team:acme/core"))
	write(t, filepath.Join(e.ghDir, "teams.json"), `[{"slug":"core","organization":{"login":"acme"}}]`)

	// Team requests switched off: a team request is not the operator's.
	e.patch(`{"review": {"intake": {"enabled": true, "includeTeams": false}}}`)
	if res := e.runIntake(); len(res.Requests.Queued) != 0 {
		t.Fatalf("team request picked up with includeTeams off: %+v", res.Requests)
	}
	if !strings.Contains(e.calls(), "user-review-requested%3Aoperator") {
		t.Fatal("search did not limit itself to direct requests")
	}

	// A repository list that leaves this repository out.
	e.patch(`{"review": {"intake": {"includeTeams": true, "repos": ["other/repo"]}}}`)
	write(t, filepath.Join(e.ghDir, "search-requested.json"), searchJSON("t2", [3]string{prURL, "someone", "Add the thing"}))
	if res := e.runIntake(); res.Requests.Checked != 0 || len(res.Requests.Queued) != 0 {
		t.Fatalf("repository outside the list was checked: %+v", res.Requests)
	}

	// Allowed repository, team requests on: queued.
	e.patch(`{"review": {"intake": {"repos": ["ACME/widgets"]}}}`)
	if res := e.runIntake(); len(res.Requests.Queued) != 1 {
		t.Fatalf("team request in an allowed repository not queued: %+v", res.Requests)
	}
}

// Old requests are skipped, so turning intake on does not queue every stale request at once.
func TestRequestPollerSkipsOldRequests(t *testing.T) {
	e := newEnv(t)
	e.patch(`{"review": {"intake": {"enabled": true}}}`)
	write(t, filepath.Join(e.ghDir, "search-requested.json"), searchJSON("t1", [3]string{prURL, "someone", "Add the thing"}))
	write(t, filepath.Join(e.ghDir, "requests.7.json"), requestEventsAt(time.Now().Add(-30*24*time.Hour), "ev1|user:operator"))
	if res := e.runIntake(); len(res.Requests.Queued) != 0 {
		t.Fatalf("a 30-day-old request was queued with the 7-day default: %+v", res.Requests)
	}
	e.patch(`{"review": {"intake": {"maxRequestAgeDays": 0}}}`)
	write(t, filepath.Join(e.ghDir, "search-requested.json"), searchJSON("t2", [3]string{prURL, "someone", "Add the thing"}))
	if res := e.runIntake(); len(res.Requests.Queued) != 1 {
		t.Fatalf("with no age limit the request should be queued: %+v", res.Requests)
	}
}

func TestRequestPollerRespectsManualStop(t *testing.T) {
	e := newEnv(t)
	r := e.enqueue(true)
	if _, err := e.app.Reviews.StopReview(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	e.patch(`{"review": {"intake": {"enabled": true}}}`)
	write(t, filepath.Join(e.ghDir, "search-requested.json"), searchJSON("t1", [3]string{prURL, "someone", "Add the thing"}))
	write(t, filepath.Join(e.ghDir, "requests.7.json"), requestEvents("ev1|user:operator"))
	res := e.runIntake()
	if len(res.Requests.Queued) != 0 || len(e.liveReviews()) != 0 {
		t.Fatalf("a stopped pull request was reviewed automatically: %+v", res.Requests)
	}
}

// New commits are reviewed once the head has stayed unchanged for the quiet period.
func TestReReviewAfterQuietPeriod(t *testing.T) {
	e := newEnv(t)
	first := e.enqueue(true)
	e.processOne()
	e.patch(`{"review": {"reReview": {"enabled": true, "quietMinutes": 30}}}`)

	// Head unchanged: nothing to do.
	write(t, filepath.Join(e.ghDir, "watch.7.json"), watchJSON("aaaa111", ""))
	if res := e.runIntake(); res.ReReviews.Checked != 1 || len(res.ReReviews.Queued) != 0 {
		t.Fatalf("unchanged head: %+v", res.ReReviews)
	}

	// New head: first sighting starts the quiet period.
	write(t, filepath.Join(e.ghDir, "watch.7.json"), watchJSON("bbbb222", ""))
	if res := e.runIntake(); len(res.ReReviews.Queued) != 0 {
		t.Fatalf("reviewed before the quiet period: %+v", res.ReReviews)
	}
	// Another push restarts it.
	write(t, filepath.Join(e.ghDir, "watch.7.json"), watchJSON("cccc333", ""))
	e.runIntake()
	if _, err := e.app.Pool.Exec(context.Background(), "UPDATE review_watch SET head_seen_at = now() - interval '31 minutes'"); err != nil {
		t.Fatal(err)
	}
	res := e.runIntake()
	if len(res.ReReviews.Queued) != 1 {
		t.Fatalf("not reviewed after the quiet period: %+v", res.ReReviews)
	}
	r := e.get(res.ReReviews.Queued[0])
	if r.Source != review.SourceNewCommits || r.DryRun != first.DryRun {
		t.Fatalf("re-review: source=%s dryRun=%v", r.Source, r.DryRun)
	}
	if res := e.runIntake(); len(res.ReReviews.Queued) != 0 {
		t.Fatalf("queued twice while the first re-review is live: %+v", res.ReReviews)
	}
}

func TestReReviewSkipsApprovedWhenAsked(t *testing.T) {
	e := newEnv(t)
	e.enqueue(true)
	e.processOne()
	e.patch(`{"review": {"skipApprovedOnNewCommits": true, "reReview": {"enabled": true, "quietMinutes": 0}}}`)
	write(t, filepath.Join(e.ghDir, "watch.7.json"), watchJSON("bbbb222", "APPROVED"))
	if res := e.runIntake(); len(res.ReReviews.Queued) != 0 {
		t.Fatalf("approved pull request reviewed again: %+v", res.ReReviews)
	}
	e.patch(`{"review": {"skipApprovedOnNewCommits": false}}`)
	if res := e.runIntake(); len(res.ReReviews.Queued) != 1 {
		t.Fatalf("new commits not reviewed with the policy off: %+v", res.ReReviews)
	}
}

// Dismissing the review daftpunk posted queues one new review.
func TestReReviewAfterDismissal(t *testing.T) {
	e := newEnv(t)
	e.setPublish(true)
	posted := e.enqueue(false)
	e.processOne()
	if got := e.get(posted.ID); got.Published.ID == nil || *got.Published.ID != 1001 {
		t.Fatalf("review not published: %+v", got.Published)
	}
	e.setPublish(false)
	e.patch(`{"review": {"reReview": {"enabled": true}}}`)
	write(t, filepath.Join(e.ghDir, "watch.7.json"), watchJSON("aaaa111", "", 999, 1001))
	res := e.runIntake()
	if len(res.ReReviews.Queued) != 1 {
		t.Fatalf("dismissal did not queue a review: %+v", res.ReReviews)
	}
	if r := e.get(res.ReReviews.Queued[0]); r.Source != review.SourceDismissed || r.DryRun {
		t.Fatalf("dismissal review: source=%s dryRun=%v (keeps the earlier review's dry-run mark)", r.Source, r.DryRun)
	}
	e.processOne()
	if res := e.runIntake(); len(res.ReReviews.Queued) != 0 {
		t.Fatalf("the same dismissal queued twice: %+v", res.ReReviews)
	}
}

func TestFeedbackWatcher(t *testing.T) {
	e := newEnv(t)
	e.patch(`{"feedback": {"watch": true}}`)
	own := "https://github.com/acme/widgets/pull/9"
	write(t, filepath.Join(e.ghDir, "search-authored.json"), searchJSON("t1", [3]string{own, "operator", "My change"}))
	recent := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	old := time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	reviews, _ := json.Marshal([]map[string]any{
		{"id": 1, "user": map[string]string{"login": "bob"}, "state": "CHANGES_REQUESTED", "body": "Please split this.", "html_url": own + "#r1", "submitted_at": recent},
		{"id": 2, "user": map[string]string{"login": "carol"}, "state": "COMMENTED", "body": "Old note.", "html_url": own + "#r2", "submitted_at": old},
		{"id": 3, "user": map[string]string{"login": "operator"}, "state": "COMMENTED", "body": "My own reply.", "submitted_at": recent},
		{"id": 4, "user": map[string]string{"login": "dave"}, "state": "APPROVED", "body": "", "submitted_at": recent},
	})
	write(t, filepath.Join(e.ghDir, "reviews.9.json"), string(reviews))

	res := e.runIntake()
	if res.Feedback == nil || res.Feedback.Found != 1 || len(res.Feedback.Errors) != 0 {
		t.Fatalf("feedback run: %+v", res.Feedback)
	}
	ctx := context.Background()
	fresh, _ := e.app.Reviews.ListFeedback(ctx, "new", 0)
	if len(fresh) != 1 || fresh[0].Author != "bob" || fresh[0].PRTitle != "My change" {
		t.Fatalf("new feedback: %+v", fresh)
	}
	all, _ := e.app.Reviews.ListFeedback(ctx, "", 0)
	if len(all) != 2 {
		t.Fatalf("recorded feedback (old comment kept as acknowledged, own and approvals left out): %+v", all)
	}
	before := strings.Count(e.calls(), "pulls/9/reviews")
	if res := e.runIntake(); res.Feedback.Found != 0 {
		t.Fatalf("same feedback found twice: %+v", res.Feedback)
	}
	if strings.Count(e.calls(), "pulls/9/reviews") != before {
		t.Fatal("reviews read again for an unchanged pull request")
	}
	write(t, filepath.Join(e.ghDir, "search-authored.json"), searchJSON("t2", [3]string{own, "operator", "My change"}))
	if res := e.runIntake(); res.Feedback.Found != 0 || strings.Count(e.calls(), "pulls/9/reviews") != before+1 {
		t.Fatalf("changed pull request: found=%d", res.Feedback.Found)
	}
	if _, err := e.app.Reviews.AcknowledgeFeedback(ctx, fresh[0].ID); err != nil {
		t.Fatal(err)
	}
	if left, _ := e.app.Reviews.ListFeedback(ctx, "new", 0); len(left) != 0 {
		t.Fatalf("acknowledged feedback still new: %+v", left)
	}
	if e.posts() != 0 {
		t.Fatal("the feedback watcher wrote to GitHub")
	}
}
