package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/db"
	"github.com/madamkiwi/daftpunk/internal/roles"
	"github.com/madamkiwi/daftpunk/internal/server"
	"github.com/madamkiwi/daftpunk/internal/settings"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

func start(t *testing.T, dbURL string) *startup.App {
	t.Helper()
	app, err := startup.Start(context.Background(), testutil.Config(t, dbURL), nil)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return app
}

type client struct {
	t   *testing.T
	srv *httptest.Server
}

func (c client) do(method, path, body string, headers map[string]string) (int, string) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.srv.URL+path, strings.NewReader(body))
	for k, v := range headers {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.srv.Client().Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func newClient(t *testing.T, app *startup.App) client {
	srv := httptest.NewServer(server.New(app).Handler())
	t.Cleanup(srv.Close)
	return client{t: t, srv: srv}
}

// Stage 1 check: a second server against the same database refuses to start.
func TestSecondServerRefusesToStart(t *testing.T) {
	dbURL := testutil.NewDatabase(t)
	app := start(t, dbURL)
	defer app.Close()

	_, err := startup.Start(context.Background(), testutil.Config(t, dbURL), nil)
	if !errors.Is(err, db.ErrLocked) {
		t.Fatalf("second start: got %v, want %v", err, db.ErrLocked)
	}

	// Once the first server stops, the lock is free again.
	app.Close()
	again := start(t, dbURL)
	again.Close()
}

// Stage 1 check: requests with a foreign Host, a mismatched Origin, or a cross-site fetch are rejected.
func TestRequestChecks(t *testing.T) {
	app := start(t, testutil.NewDatabase(t))
	defer app.Close()
	c := newClient(t, app)

	cases := []struct {
		name    string
		path    string
		headers map[string]string
		want    int
	}{
		{"foreign host", "/healthz", map[string]string{"Host": "evil.example"}, 403},
		{"foreign host with port", "/api/v1/settings", map[string]string{"Host": "evil.example:8090"}, 403},
		{"rebinding name", "/api/v1/settings", map[string]string{"Host": "localhost.evil.example"}, 403},
		{"localhost", "/api/v1/settings", map[string]string{"Host": "localhost:8090"}, 200},
		{"ipv6 loopback", "/healthz", map[string]string{"Host": "[::1]:8090"}, 200},
		{"matching origin", "/api/v1/settings", map[string]string{"Host": "localhost:8090", "Origin": "http://localhost:8090"}, 200},
		{"foreign origin", "/api/v1/settings", map[string]string{"Host": "localhost:8090", "Origin": "http://evil.example"}, 403},
		{"other port origin", "/api/v1/settings", map[string]string{"Host": "localhost:8090", "Origin": "http://localhost:3000"}, 403},
		{"null origin", "/api/v1/settings", map[string]string{"Host": "localhost:8090", "Origin": "null"}, 403},
		{"cross-site fetch", "/api/v1/settings", map[string]string{"Host": "localhost:8090", "Sec-Fetch-Site": "cross-site"}, 403},
		{"mcp without key", "/mcp", map[string]string{"Host": "127.0.0.1:8090"}, 401},
		{"mcp wrong key", "/mcp", map[string]string{"Host": "127.0.0.1:8090", server.MCPKeyHeader: "nope"}, 401},
		{"mcp with key takes POST only", "/mcp", map[string]string{"Host": "127.0.0.1:8090", server.MCPKeyHeader: "test-mcp-key"}, 405},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, body := c.do("GET", tc.path, "", tc.headers); got != tc.want {
				t.Fatalf("status %d, want %d: %s", got, tc.want, body)
			}
		})
	}
}

// Stage 2 check: a saved setting survives a restart and applies without one.
func TestSettingsSurviveRestartAndApplyLive(t *testing.T) {
	dbURL := testutil.NewDatabase(t)
	app := start(t, dbURL)
	c := newClient(t, app)
	h := map[string]string{"Host": "localhost:8090"}

	_, body := c.do("GET", "/api/v1/settings", "", h)
	var env struct {
		Stored   bool              `json:"stored"`
		Settings settings.Settings `json:"settings"`
	}
	_ = json.Unmarshal([]byte(body), &env)
	if env.Stored || env.Settings.Harness.MaxConcurrent != 2 || env.Settings.Harness.PlanLimitStopPercent != 80 {
		t.Fatalf("fresh install defaults wrong: %s", body)
	}
	if env.Settings.TaskAssignments[roles.CodeReviewer] == "" {
		t.Fatalf("seeded task assignments missing: %s", body)
	}

	if _, max := app.Limiter.Stats(); max != 2 {
		t.Fatalf("limiter starts at %d", max)
	}
	code, body := c.do("PATCH", "/api/v1/settings", `{"harness":{"maxConcurrent":5},"futureKey":{"kept":true}}`, h)
	if code != 200 {
		t.Fatalf("patch: %d %s", code, body)
	}
	// Applied without a restart: the limiter picked up the new cap.
	if _, max := app.Limiter.Stats(); max != 5 {
		t.Fatalf("limiter not resized live, max=%d", max)
	}
	if code, body := c.do("PATCH", "/api/v1/settings", `{"harness":{"maxConcurrent":0}}`, h); code != 400 {
		t.Fatalf("invalid patch accepted: %d %s", code, body)
	}
	app.Close()

	// Survives a restart, and keys this build does not know are kept.
	app2 := start(t, dbURL)
	defer app2.Close()
	if s := app2.Settings.Get(); s.Harness.MaxConcurrent != 5 || s.Harness.PlanLimitStopPercent != 80 {
		t.Fatalf("after restart: %+v", s.Harness)
	}
	if _, max := app2.Limiter.Stats(); max != 5 {
		t.Fatalf("limiter after restart: %d", max)
	}
	var raw []byte
	_ = app2.Pool.QueryRow(context.Background(), "SELECT data FROM operator_settings").Scan(&raw)
	if !strings.Contains(string(raw), `"futureKey"`) {
		t.Fatalf("unknown key dropped: %s", raw)
	}
}

// An explicitly selected worker that is missing or disabled fails; it never falls back.
func TestWorkerSelectionNeverFallsBack(t *testing.T) {
	app := start(t, testutil.NewDatabase(t))
	defer app.Close()
	ctx := context.Background()
	cur := app.Settings.Get()

	if _, err := app.Workers.Resolve(ctx, cur, roles.CodeReviewer, ""); err != nil {
		t.Fatalf("assigned worker should resolve: %v", err)
	}
	if _, err := app.Workers.Resolve(ctx, cur, roles.CodeReviewer, "00000000-0000-0000-0000-000000000099"); !errors.Is(err, settings.ErrWorkerMissing) {
		t.Fatalf("missing explicit worker: %v", err)
	}
	light, _ := app.Workers.GetByName(ctx, "light")
	light.Enabled = false
	if _, err := app.Workers.Update(ctx, light.ID, light); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Workers.Resolve(ctx, cur, roles.CodeReviewer, light.ID); !errors.Is(err, settings.ErrWorkerDisabled) {
		t.Fatalf("disabled explicit worker: %v", err)
	}
	// The role assigned to the disabled worker fails too instead of borrowing another worker.
	if _, err := app.Workers.Resolve(ctx, cur, roles.TaskValidator, ""); !errors.Is(err, settings.ErrWorkerDisabled) {
		t.Fatalf("disabled assigned worker: %v", err)
	}
	// A selected worker cannot be deleted out from under the settings.
	if err := app.Workers.Delete(ctx, light.ID, cur); !errors.Is(err, settings.ErrWorkerInUse) {
		t.Fatalf("delete in-use worker: %v", err)
	}
}

func TestPromptOverrideAndReset(t *testing.T) {
	app := start(t, testutil.NewDatabase(t))
	defer app.Close()
	c := newClient(t, app)
	h := map[string]string{"Host": "localhost:8090"}

	code, body := c.do("PUT", "/api/v1/prompts/"+roles.CodeReviewer, `{"body":"Be terse."}`, h)
	if code != 200 || !strings.Contains(body, `"overridden":true`) {
		t.Fatalf("override: %d %s", code, body)
	}
	composed, _ := app.Prompts.Compose(context.Background(), roles.CodeReviewer, "Prefer Go idioms.")
	if !strings.HasPrefix(composed, "## Fixed rules") || !strings.Contains(composed, "Be terse.") ||
		!strings.HasSuffix(composed, "Prefer Go idioms.") {
		t.Fatalf("compose order wrong:\n%s", composed)
	}
	code, body = c.do("DELETE", "/api/v1/prompts/"+roles.CodeReviewer, "", h)
	if code != 200 || !strings.Contains(body, `"overridden":false`) {
		t.Fatalf("reset: %d %s", code, body)
	}
	if code, _ := c.do("PUT", "/api/v1/prompts/no.such.prompt", `{"body":"x"}`, h); code != 404 {
		t.Fatalf("unknown prompt: %d", code)
	}
}

func TestWorkerCRUD(t *testing.T) {
	app := start(t, testutil.NewDatabase(t))
	defer app.Close()
	c := newClient(t, app)
	h := map[string]string{"Host": "localhost:8090"}

	code, body := c.do("POST", "/api/v1/workers", `{"name":"cheap","model":"claude-haiku-5-5","effort":"low","maxBudgetUsd":0.5,"tools":["Read","Grep"]}`, h)
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	var w settings.Worker
	_ = json.Unmarshal([]byte(body), &w)
	if !w.Enabled || w.MaxBudgetUSD == nil || *w.MaxBudgetUSD != 0.5 || len(w.Tools) != 2 {
		t.Fatalf("created worker: %+v", w)
	}
	if code, _ := c.do("POST", "/api/v1/workers", `{"name":"cheap","model":"x"}`, h); code != 409 {
		t.Fatalf("duplicate name: %d", code)
	}
	if code, _ := c.do("POST", "/api/v1/workers", `{"name":"bad","model":"x","effort":"turbo"}`, h); code != 400 {
		t.Fatalf("bad effort: %d", code)
	}
	if code, _ := c.do("DELETE", "/api/v1/workers/"+w.ID, "", h); code != 204 {
		t.Fatalf("delete: %d", code)
	}
}

func TestReviewEndpoints(t *testing.T) {
	app := start(t, testutil.NewDatabase(t))
	defer app.Close()
	c := newClient(t, app)
	h := map[string]string{"Host": "localhost:8090"}

	if code, body := c.do("POST", "/api/v1/reviews", `{"links":["not a link"]}`, h); code != 400 {
		t.Fatalf("bad link: %d %s", code, body)
	}
	if code, _ := c.do("POST", "/api/v1/reviews", `{"links":[]}`, h); code != 400 {
		t.Fatalf("empty links: %d", code)
	}
	code, body := c.do("POST", "/api/v1/reviews", `{"links":["https://github.com/acme/widgets/pull/7"]}`, h)
	if code != 201 || !strings.Contains(body, `"dryRun":true`) || !strings.Contains(body, `"status":"queued"`) {
		t.Fatalf("create defaults to dry run: %d %s", code, body)
	}
	var rs []struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &rs)
	if code, body := c.do("POST", "/api/v1/reviews/"+rs[0].ID+"/prioritize", "", h); code != 200 || !strings.Contains(body, `"priority":true`) {
		t.Fatalf("prioritize: %d %s", code, body)
	}
	if code, body := c.do("POST", "/api/v1/reviews/"+rs[0].ID+"/stop", "", h); code != 200 || !strings.Contains(body, `"blocked":true`) {
		t.Fatalf("stop: %d %s", code, body)
	}
	if code, _ := c.do("POST", "/api/v1/reviews/"+rs[0].ID+"/prioritize", "", h); code != 409 {
		t.Fatalf("prioritize a stopped review: %d", code)
	}
	if code, body := c.do("GET", "/api/v1/reviews?status=stopped", "", h); code != 200 || !strings.Contains(body, rs[0].ID) {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, _ := c.do("GET", "/api/v1/reviews/00000000-0000-0000-0000-000000000000", "", h); code != 404 {
		t.Fatalf("missing review: %d", code)
	}
}

func TestProjectAndTicketEndpoints(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FAKE_GH_DIR", dir)
	project := `{"data":{"repositoryOwner":{"__typename":"User","projectV2":{"id":"PVT_5","title":"Board","url":"u","closed":false,
		"fields":{"nodes":[{"__typename":"ProjectV2SingleSelectField","id":"F","name":"Status","options":[{"id":"1","name":"Parked"}]}]},
		"items":{"pageInfo":{"hasNextPage":false,"endCursor":null},"nodes":[
			{"id":"PVTI_1","type":"ISSUE","isArchived":false,"fieldValues":{"nodes":[{"name":"Parked","field":{"name":"Status"}}]},
			 "content":{"__typename":"Issue","id":"I_1","number":3,"title":"Fix the thing","body":"Body text","url":"https://github.com/acme/widgets/issues/3",
				"state":"OPEN","stateReason":null,"updatedAt":"2026-12-01T00:00:00Z","repository":{"owner":{"login":"acme"},"name":"widgets"},
				"issueType":null,"assignees":{"nodes":[]},"labels":{"nodes":[{"name":"bug"}]},"parent":null,"blockedBy":{"nodes":[]}}}]}}}}}`
	if err := os.WriteFile(filepath.Join(dir, "project.json"), []byte(project), 0o644); err != nil {
		t.Fatal(err)
	}
	app := start(t, testutil.NewDatabase(t))
	defer app.Close()
	c := newClient(t, app)
	h := map[string]string{"Host": "localhost:8090"}

	if code, body := c.do("PATCH", "/api/v1/settings", `{"github":{"projects":[{"owner":"acme","number":0}]}}`, h); code != 400 {
		t.Fatalf("a bad project reference is refused: %d %s", code, body)
	}
	if code, body := c.do("PATCH", "/api/v1/settings", `{"github":{"projects":[{"owner":"acme","number":5}]}}`, h); code != 200 {
		t.Fatalf("follow: %d %s", code, body)
	}
	if code, body := c.do("POST", "/api/v1/github/sync", "", h); code != 200 || !strings.Contains(body, `"failed":0`) {
		t.Fatalf("sync: %d %s", code, body)
	}
	code, body := c.do("GET", "/api/v1/projects", "", h)
	var ps []struct {
		ID              string `json:"id"`
		DispatchEnabled bool   `json:"dispatchEnabled"`
	}
	_ = json.Unmarshal([]byte(body), &ps)
	if code != 200 || len(ps) != 1 || ps[0].DispatchEnabled {
		t.Fatalf("projects: %d %s", code, body)
	}
	code, body = c.do("GET", "/api/v1/tickets?state=draft", "", h)
	var ts []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(body), &ts)
	if code != 200 || len(ts) != 1 || ts[0].Type != "bug" {
		t.Fatalf("tickets: %d %s", code, body)
	}
	if code, body := c.do("GET", "/api/v1/tickets/"+ts[0].ID, "", h); code != 200 || !strings.Contains(body, `"body":"Body text"`) {
		t.Fatalf("ticket: %d %s", code, body)
	}
	if code, _ := c.do("GET", "/api/v1/tickets?state=finished", "", h); code != 400 {
		t.Fatalf("an unknown state filter is refused: %d", code)
	}
	if code, _ := c.do("PATCH", "/api/v1/projects/"+ps[0].ID, `{"stateMap":{"Parked":"finished"}}`, h); code != 400 {
		t.Fatalf("an unknown state in the mapping is refused: %d", code)
	}
	if code, body := c.do("PATCH", "/api/v1/projects/"+ps[0].ID, `{"stateMap":{"Parked":"awaiting_input"}}`, h); code != 200 ||
		!strings.Contains(body, `"state":"awaiting_input","corrected":true`) {
		t.Fatalf("correct the mapping: %d %s", code, body)
	}
	if code, body := c.do("GET", "/api/v1/tickets/"+ts[0].ID, "", h); !strings.Contains(body, `"state":"awaiting_input"`) {
		t.Fatalf("the correction re-maps the ticket: %d %s", code, body)
	}
	if code, _ := c.do("GET", "/api/v1/tickets/00000000-0000-0000-0000-000000000000", "", h); code != 404 {
		t.Fatalf("missing ticket: %d", code)
	}
}

func TestTicketWorkflowEndpoints(t *testing.T) {
	app := start(t, testutil.NewDatabase(t))
	defer app.Close()
	c := newClient(t, app)
	h := map[string]string{"Host": "localhost:8090"}
	ctx := context.Background()
	var project, ticket string
	if err := app.Pool.QueryRow(ctx, `INSERT INTO projects (github_id, owner, number) VALUES ('P', 'acme', 1) RETURNING id::text`).Scan(&project); err != nil {
		t.Fatal(err)
	}
	if err := app.Pool.QueryRow(ctx, `INSERT INTO tickets (project_id, item_id, kind, repo_owner, repo_name, issue_number, title)
		VALUES ($1::uuid, 'i1', 'issue', 'acme', 'widgets', 1, 'T') RETURNING id::text`, project).Scan(&ticket); err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/tickets/" + ticket

	// Design rule R2: each field update changes only what it sends.
	if code, body := c.do("PATCH", base+"/fields", `{"objective":"Make it fast"}`, h); code != 200 {
		t.Fatalf("objective: %d %s", code, body)
	}
	code, body := c.do("PATCH", base+"/fields", `{"context":"Only the API layer"}`, h)
	if code != 200 || !strings.Contains(body, `"objective":"Make it fast"`) || !strings.Contains(body, `"context":"Only the API layer"`) {
		t.Fatalf("an unrelated update cleared the objective: %d %s", code, body)
	}

	code, body = c.do("GET", "/api/v1/workflows", "", h)
	var wfs []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal([]byte(body), &wfs)
	triage := ""
	for _, w := range wfs {
		if w.Name == "Triage" {
			triage = w.ID
		}
	}
	if code != 200 || triage == "" {
		t.Fatalf("workflows: %d %s", code, body)
	}
	if code, body := c.do("PATCH", "/api/v1/workflows/"+triage, `{"description":"x"}`, h); code != 409 {
		t.Fatalf("a template cannot be edited: %d %s", code, body)
	}
	if code, body := c.do("POST", "/api/v1/workflows", `{"name":"Bad","phases":[{"key":"Bad Key","name":"","type":"agent"}]}`, h); code != 400 ||
		!strings.Contains(body, "problems") {
		t.Fatalf("an invalid workflow lists its problems: %d %s", code, body)
	}

	if code, body := c.do("POST", base+"/start", "", h); code != 409 || !strings.Contains(body, "attach a workflow") {
		t.Fatalf("start without a workflow: %d %s", code, body)
	}
	if code, body := c.do("POST", base+"/workflow", `{"workflowId":"`+triage+`"}`, h); code != 200 || !strings.Contains(body, `"workflowStatus":"attached"`) {
		t.Fatalf("attach: %d %s", code, body)
	}
	if code, body := c.do("POST", base+"/start", "", h); code != 200 || !strings.Contains(body, `"currentPhase":"investigate"`) {
		t.Fatalf("start: %d %s", code, body)
	}
	code, body = c.do("GET", base+"/workflow", "", h)
	if code != 200 || !strings.Contains(body, `"status":"ready"`) || !strings.Contains(body, `"approvalAsked":true`) {
		t.Fatalf("ticket workflow: %d %s", code, body)
	}
	if code, body := c.do("POST", base+"/attempts/00000000-0000-0000-0000-000000000000/approve", "", h); code != 409 {
		t.Fatalf("approving a made-up attempt: %d %s", code, body)
	}
	if code, body := c.do("POST", base+"/close", `{"reason":"not_planned"}`, h); code != 200 || !strings.Contains(body, `"workflowStatus":"cancelled"`) {
		t.Fatalf("close: %d %s", code, body)
	}
	code, body = c.do("GET", base+"/events", "", h)
	if code != 200 || !strings.Contains(body, `"kind":"closed"`) || !strings.Contains(body, `"reason":"not_planned"`) {
		t.Fatalf("events: %d %s", code, body)
	}
	if code, body := c.do("POST", base+"/reopen", "", h); code != 200 || !strings.Contains(body, `"state":"draft"`) {
		t.Fatalf("reopen: %d %s", code, body)
	}

	code, body = c.do("POST", "/api/v1/work-streams", `{"projectId":"`+project+`","title":"Speed"}`, h)
	var ws struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &ws)
	if code != 201 {
		t.Fatalf("work stream: %d %s", code, body)
	}
	if code, body := c.do("PATCH", base+"/fields", `{"workStreamId":"`+ws.ID+`"}`, h); code != 200 || !strings.Contains(body, ws.ID) {
		t.Fatalf("join work stream: %d %s", code, body)
	}
	if code, body := c.do("PATCH", "/api/v1/work-streams/"+ws.ID, `{"plan":"# Plan"}`, h); code != 200 || !strings.Contains(body, `"title":"Speed"`) {
		t.Fatalf("a plan update keeps the title: %d %s", code, body)
	}
}
