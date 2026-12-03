package activity_test

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/activity"
	"github.com/madamkiwi/daftpunk/internal/server"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

func start(t *testing.T) (*startup.App, *activity.Hub) {
	t.Helper()
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	hub := &activity.Hub{Pool: app.Pool, Window: 100 * time.Millisecond}
	hub.Start(ctx, &wg)
	t.Cleanup(func() { cancel(); wg.Wait() })
	time.Sleep(200 * time.Millisecond) // let the listener connect
	return app, hub
}

func next(t *testing.T, ch <-chan []string, within time.Duration) []string {
	t.Helper()
	select {
	case topics := <-ch:
		return topics
	case <-time.After(within):
		return nil
	}
}

func exec(t *testing.T, app *startup.App, sql string, args ...any) {
	t.Helper()
	if _, err := app.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestTriggersSendTopicsAfterCommit(t *testing.T) {
	app, hub := start(t)
	events, cancel := hub.Subscribe()
	defer cancel()

	exec(t, app, `INSERT INTO reviews (repo_owner, repo_name, pr_number, pr_url, status) VALUES ('acme', 'widgets', 7, 'u', 'queued')`)
	if got := next(t, events, 2*time.Second); strings.Join(got, ",") != "reviews" {
		t.Fatalf("insert: %v", got)
	}

	// A change that touches only timestamps is ignored.
	exec(t, app, `UPDATE reviews SET updated_at = now() + interval '1 minute', next_attempt_at = now()`)
	if got := next(t, events, 500*time.Millisecond); got != nil {
		t.Fatalf("timestamp-only change sent %v", got)
	}

	// A rolled-back change sends nothing.
	tx, err := app.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE reviews SET status = 'running'`); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(context.Background())
	if got := next(t, events, 500*time.Millisecond); got != nil {
		t.Fatalf("rolled-back change sent %v", got)
	}

	// Several changes close together arrive as one merged event.
	exec(t, app, `UPDATE reviews SET status = 'running'`)
	exec(t, app, `INSERT INTO pr_feedback (repo_owner, repo_name, pr_number, pr_url, github_review_id, author, state)
		VALUES ('acme', 'widgets', 9, 'u', 1, 'bob', 'COMMENTED')`)
	if got := next(t, events, 2*time.Second); strings.Join(got, ",") != "feedback,reviews" {
		t.Fatalf("merged event: %v", got)
	}
	if got := next(t, events, 300*time.Millisecond); got != nil {
		t.Fatalf("a burst produced more than one event: %v", got)
	}
}

// The browser stream sends topic names only.
func TestEventStream(t *testing.T) {
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	app.StartBackground(ctx)
	t.Cleanup(func() { cancel(); app.Close() })

	ts := httptest.NewServer(server.New(app).Handler())
	defer ts.Close()
	req, _ := http.NewRequest("GET", ts.URL+"/api/v1/events", nil)
	req.Host = "localhost"
	reqCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	resp, err := http.DefaultClient.Do(req.WithContext(reqCtx))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type: %s", ct)
	}
	time.Sleep(300 * time.Millisecond)
	exec(t, app, `UPDATE operator_settings SET data = data || '{"x": 1}'::jsonb`)
	exec(t, app, `INSERT INTO operator_settings (id, data) VALUES (1, '{}') ON CONFLICT (id) DO UPDATE SET data = '{"y": 2}'`)

	sc := bufio.NewScanner(resp.Body)
	var lines []string
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if strings.HasPrefix(sc.Text(), "data: ") {
			break
		}
	}
	got := strings.Join(lines, "\n")
	if !strings.Contains(got, "event: topics\ndata: settings") {
		t.Fatalf("stream: %q", got)
	}
}
