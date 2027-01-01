// Package startup assembles a Daftpunk server in the order the design requires:
//
//  1. take the Postgres advisory lock (a second server exits with a clear error), then migrate;
//  2. recover interrupted runs and workflows;
//  3. create the fixed local operator and the default organisation if missing;
//  4. load operator settings;
//  5. create the dispatcher's worker credential once.
//
// Tool checks (gh, Claude Code) run last and never stop the server.
package startup

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/madamkiwi/daftpunk/internal/activity"
	"github.com/madamkiwi/daftpunk/internal/config"
	"github.com/madamkiwi/daftpunk/internal/db"
	"github.com/madamkiwi/daftpunk/internal/dispatch"
	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/ghsync"
	"github.com/madamkiwi/daftpunk/internal/gitx"
	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/planner"
	"github.com/madamkiwi/daftpunk/internal/progress"
	"github.com/madamkiwi/daftpunk/internal/prompts"
	"github.com/madamkiwi/daftpunk/internal/reports"
	"github.com/madamkiwi/daftpunk/internal/review"
	"github.com/madamkiwi/daftpunk/internal/runs"
	"github.com/madamkiwi/daftpunk/internal/sessions"
	"github.com/madamkiwi/daftpunk/internal/settings"
	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/toolcheck"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

// Fixed identities. There is one operator and one organisation and no login.
const (
	OrganisationID = "00000000-0000-0000-0000-00000000b001"
	OperatorID     = "00000000-0000-0000-0000-00000000b002"
)

// DispatcherCredential names the secret that signs dispatched workers' credentials.
const DispatcherCredential = "dispatcher_worker_signing_key"

type App struct {
	Cfg        *config.Config
	Pool       *pgxpool.Pool
	Lock       *db.ServerLock
	Redis      *redis.Client
	Settings   *settings.Store
	Workers    *settings.Workers
	Prompts    *prompts.Registry
	Gate       *harness.Gate
	Limiter    *harness.Limiter
	Tracker    *progress.Tracker
	Runs       *runs.Service
	Harness    harness.Harness
	GhCli      *ghcli.Client
	Reviews    *review.Service
	Sessions   *sessions.Service
	Activity   *activity.Hub
	Sync       *ghsync.Service
	Workflows  *workflow.Store
	Git        *gitx.Manager
	Leases     *dispatch.Leases
	Dispatcher *dispatch.Dispatcher
	Tools      *dispatch.Tools
	Hooks      *dispatch.Hooks
	Planner    *planner.Service
	Reports    *reports.Service
	// DispatcherKey signs dispatched workers' credentials.
	DispatcherKey []byte
	TicketStore   *tickets.Store
	Engine        *workflow.Engine
	Gh            toolcheck.GhStatus
	Claude        toolcheck.ClaudeStatus
	Log           *slog.Logger

	stopBackground context.CancelFunc
	background     sync.WaitGroup
}

// Recoverer is a startup recovery step. Later stages add workflow and review recovery here.
type Recoverer struct {
	Name string
	Fn   func(ctx context.Context, a *App) error
}

func (a *App) recoverers() []Recoverer {
	return []Recoverer{
		{"runs", func(ctx context.Context, a *App) error {
			n, err := a.Runs.Recover(ctx)
			if n > 0 {
				a.Log.Warn("marked interrupted runs", "count", n)
			}
			return err
		}},
		{"reviews", func(ctx context.Context, a *App) error {
			unknown, requeued, err := review.Recover(ctx, a.Pool)
			if unknown > 0 {
				a.Log.Warn("reviews with an unknown submission outcome need attention", "count", unknown)
			}
			if requeued > 0 {
				a.Log.Info("interrupted reviews queued again", "count", requeued)
			}
			return err
		}},
		{"planner", func(ctx context.Context, a *App) error {
			_, err := planner.Recover(ctx, a.Pool)
			return err
		}},
		// Phases whose worker died with the server go back in the queue. Settings are not loaded
		// yet, so the default limit on exits applies.
		{"workflows", func(ctx context.Context, a *App) error {
			n, err := dispatch.Recover(ctx, a.Pool, a.Engine, 3)
			if n > 0 {
				a.Log.Warn("phases whose worker died with the server were queued again", "count", n)
			}
			return err
		}},
	}
}

func Start(ctx context.Context, cfg *config.Config, log *slog.Logger) (*App, error) {
	if log == nil {
		log = slog.Default()
	}
	a := &App{Cfg: cfg, Log: log}

	// 1. Single-server lock, then schema.
	lock, err := db.AcquireServerLock(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	a.Lock = lock
	ok := false
	defer func() {
		if !ok {
			a.Close()
		}
	}()
	if a.Pool, err = db.Open(ctx, cfg.DatabaseURL); err != nil {
		return nil, err
	}
	ran, err := db.Migrate(ctx, a.Pool)
	if err != nil {
		return nil, err
	}
	for _, m := range ran {
		log.Info("applied migration", "name", m)
	}

	// Services that recovery and later steps need. Nothing runs yet.
	a.Gate = harness.NewGate()
	a.Limiter = harness.NewLimiter(cfg.DefaultMaxHarness, a.Gate)
	a.Tracker = progress.NewTracker()
	a.Harness = &harness.Claude{Bin: cfg.ClaudeBin, Gate: a.Gate}
	a.Runs = runs.NewService(a.Pool, a.Harness, a.Limiter, a.Tracker)
	a.Workers = settings.NewWorkers(a.Pool)
	a.Prompts = prompts.NewRegistry(a.Pool)
	prompts.RegisterDefaults(a.Prompts)
	a.Workflows = &workflow.Store{Pool: a.Pool, RetryCodes: func(command string) []int {
		if a.Settings == nil {
			return nil
		}
		return a.Settings.Get().Dispatch.Commands[command].RetryExitCodes
	}}
	if err := a.Workflows.Seed(ctx); err != nil {
		return nil, fmt.Errorf("seed workflow templates: %w", err)
	}
	// The switch is read when an event happens, so settings need not be loaded yet.
	a.Engine = &workflow.Engine{Pool: a.Pool, CommentStatus: func() bool {
		return a.Settings != nil && a.Settings.Get().GitHub.CommentStatus
	}}
	a.TicketStore = &tickets.Store{Pool: a.Pool}

	// 2. Recover anything that was live when the last server stopped.
	for _, r := range a.recoverers() {
		if err := r.Fn(ctx, a); err != nil {
			return nil, fmt.Errorf("recover %s: %w", r.Name, err)
		}
	}

	// 3. Fixed operator and organisation.
	if _, err := a.Pool.Exec(ctx, `INSERT INTO organisations (id, name) VALUES ($1, 'Default') ON CONFLICT DO NOTHING`,
		OrganisationID); err != nil {
		return nil, fmt.Errorf("create organisation: %w", err)
	}
	if _, err := a.Pool.Exec(ctx, `INSERT INTO operators (id, organisation_id, display_name) VALUES ($1, $2, 'Operator')
		ON CONFLICT DO NOTHING`, OperatorID, OrganisationID); err != nil {
		return nil, fmt.Errorf("create operator: %w", err)
	}

	// 4. Operator settings. The seeded worker library supplies the default task assignments.
	assignments, err := a.Workers.SeedLibrary(ctx, cfg.DefaultWorkerModel)
	if err != nil {
		return nil, err
	}
	a.Settings = settings.NewStore(a.Pool, settings.Defaults{
		MaxHarness: cfg.DefaultMaxHarness, ReviewConcurrency: cfg.DefaultReviewConc, TaskAssignments: assignments,
	})
	if err := a.Settings.Load(ctx); err != nil {
		return nil, err
	}
	a.Settings.Subscribe(func(s settings.Settings) {
		a.Limiter.Resize(s.Harness.MaxConcurrent)
		a.Gate.SetPolicy(s.Harness.PlanLimitStopPercent, s.Harness.AllowOverage)
	})

	// 5. Dispatcher worker credential, created once and never rotated by a restart.
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	if _, err := a.Pool.Exec(ctx, `INSERT INTO server_credentials (name, secret) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		DispatcherCredential, secret); err != nil {
		return nil, fmt.Errorf("create dispatcher credential: %w", err)
	}

	// Redis holds ticket leases from stage 8. Connect now so /readyz can report it.
	ropts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("DAFTPUNK_REDIS_URL: %w", err)
	}
	a.Redis = redis.NewClient(ropts)
	if err := a.Redis.Ping(ctx).Err(); err != nil {
		log.Warn("redis is not reachable yet", "error", err)
	}

	if !cfg.SkipGhCheck {
		a.Gh = toolcheck.CheckGh(ctx, cfg.GhBin)
		for _, p := range a.Gh.Problems {
			log.Warn("gh check", "problem", p)
		}
		a.Claude = toolcheck.CheckClaude(ctx, cfg.ClaudeBin)
		for _, p := range a.Claude.Problems {
			log.Warn("claude check", "problem", p)
		}
		if a.Gh.Login != "" {
			_, _ = a.Pool.Exec(ctx, "UPDATE operators SET github_login = $2 WHERE id = $1", OperatorID, a.Gh.Login)
		}
	}

	// Code review. Its launch loop starts only when the caller calls a.Reviews.Start.
	serverDir, _ := os.Getwd()
	a.GhCli = &ghcli.Client{Bin: cfg.GhBin}
	a.Git = &gitx.Manager{GitBin: cfg.GitBin, GhBin: cfg.GhBin, CodeRoot: cfg.CodeRoot, DataDir: cfg.DataDir, ServerDir: serverDir}
	a.Reviews = review.New(review.Deps{
		Pool: a.Pool, Gh: a.GhCli, Runs: a.Runs, Workers: a.Workers, Settings: a.Settings,
		Prompts: a.Prompts, Gate: a.Gate, DataDir: cfg.DataDir, Log: log, Git: a.Git,
	})

	// Live update stream. It starts with the other background work in StartBackground.
	a.Activity = &activity.Hub{Pool: a.Pool, Log: log}

	// Session collector. It starts only when the caller calls a.Sessions.Start.
	a.Sessions = &sessions.Service{Pool: a.Pool, Collector: &sessions.Collector{
		Pool: a.Pool, Dir: cfg.ClaudeProjectsDir, GitBin: cfg.GitBin, Log: log}}

	// The dispatcher and the tool endpoint its workers report through.
	if err := a.Pool.QueryRow(ctx, `SELECT secret FROM server_credentials WHERE name = $1`, DispatcherCredential).
		Scan(&a.DispatcherKey); err != nil {
		return nil, fmt.Errorf("load dispatcher credential: %w", err)
	}
	key := func() []byte { return a.DispatcherKey }
	a.Leases = &dispatch.Leases{Redis: a.Redis}
	publisher := &dispatch.Publisher{Pool: a.Pool, Git: a.Git, GitHub: a.GhCli}
	a.Tools = &dispatch.Tools{Pool: a.Pool, Engine: a.Engine, Leases: a.Leases, Settings: a.Settings, Git: a.Git, Key: key,
		Publisher: publisher}
	a.Dispatcher = &dispatch.Dispatcher{Pool: a.Pool, Engine: a.Engine, Runs: a.Runs, Workers: a.Workers, Settings: a.Settings,
		Prompts: a.Prompts, Git: a.Git, Leases: a.Leases, Hub: a.Activity, Key: key, MCPURL: "http://" + cfg.Addr + "/mcp",
		MCPKey: cfg.MCPAPIKey, DataDir: cfg.DataDir, Log: log, GitHub: a.GhCli, HookBase: "http://" + cfg.Addr}
	a.Hooks = &dispatch.Hooks{Pool: a.Pool, Engine: a.Engine, Key: key, Kick: a.Dispatcher.Kick}

	// GitHub Projects sync, read-only. It starts with the other background work.
	a.Sync = &ghsync.Service{Pool: a.Pool, Gh: a.GhCli, Out: a.GhCli, Settings: a.Settings, Log: log}

	// The command center. Planner turns report through the same tool endpoint as workers.
	a.Planner = &planner.Service{Pool: a.Pool, Runs: a.Runs, Workers: a.Workers, Settings: a.Settings, Prompts: a.Prompts,
		Git: a.Git, Tickets: a.Sync, TicketStore: a.TicketStore, Key: key, MCPURL: "http://" + cfg.Addr + "/mcp",
		MCPKey: cfg.MCPAPIKey, DataDir: cfg.DataDir, Log: log}
	a.Tools.Planner = a.Planner

	// Project status updates: previewed any time, posted only when switched on and asked.
	a.Reports = &reports.Service{Pool: a.Pool, Settings: a.Settings, GitHub: a.GhCli}

	ok = true
	return a, nil
}

// StartBackground starts everything that runs on its own: the review queue and intake, the
// session collector, the GitHub Projects sync, the activity stream, and a progress pulse that tells browsers to refresh
// live runs every two seconds while any run is attached.
func (a *App) StartBackground(ctx context.Context) {
	bctx, cancel := context.WithCancel(ctx)
	a.stopBackground = cancel
	a.Reviews.Start(bctx)
	a.Sessions.Start(bctx)
	a.Sync.Start(bctx)
	a.Dispatcher.Start(bctx)
	a.Planner.Start(bctx)
	a.Activity.Start(bctx, &a.background)
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-bctx.Done():
				return
			case <-t.C:
				if len(a.Tracker.List()) > 0 {
					a.Activity.Publish("runs")
				}
			}
		}
	}()
}

func (a *App) Close() {
	if a.stopBackground != nil {
		a.stopBackground()
	}
	a.background.Wait()
	if a.Planner != nil {
		a.Planner.Stop()
	}
	if a.Dispatcher != nil {
		a.Dispatcher.Stop()
	}
	if a.Sync != nil {
		a.Sync.Stop()
	}
	if a.Sessions != nil {
		a.Sessions.Stop()
	}
	if a.Reviews != nil {
		a.Reviews.Stop()
	}
	if a.Redis != nil {
		_ = a.Redis.Close()
	}
	if a.Pool != nil {
		a.Pool.Close()
	}
	a.Lock.Release(context.Background())
}
