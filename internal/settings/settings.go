// Package settings holds the operator's settings (one JSON row in Postgres) and the worker library.
//
// Environment variables only provide defaults until the operator first saves settings; after
// that the stored row wins. Saves take effect immediately: subscribers such as the harness
// limiter are called with the new value, so nothing needs a restart.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Settings struct {
	Harness         HarnessSettings   `json:"harness"`
	Review          ReviewSettings    `json:"review"`
	Feedback        FeedbackSettings  `json:"feedback"`
	TaskAssignments map[string]string `json:"taskAssignments"`
	Delivery        DeliverySettings  `json:"delivery"`
	GitHub          GitHubSettings    `json:"github"`
	Dispatch        DispatchSettings  `json:"dispatch"`
	Reports         ReportSettings    `json:"reports"`
}

// ReportSettings controls the reports daftpunk posts to GitHub. Reports can always be previewed.
type ReportSettings struct {
	// PostStatusUpdates lets the operator post a project status update to the GitHub Project,
	// under their name. Off by default.
	PostStatusUpdates bool `json:"postStatusUpdates"`
}

// DispatchSettings controls the dispatcher, which runs Claude Code workers on ticket phases.
// Nothing is dispatched for a project until its own dispatch switch is on.
type DispatchSettings struct {
	// Paused stops new workers starting. Running workers finish.
	Paused bool `json:"paused"`
	// Concurrency is how many dispatched workers run at once, within the harness cap.
	Concurrency int `json:"concurrency"`
	// Publish lets daftpunk push a ticket branch and open its pull request, under the operator's
	// name, when an implementing worker submits. Workers themselves never push: their own
	// environment always blocks pushing and gh. Off by default.
	Publish bool `json:"publish"`
	// Merge lets the merge loop bring a validated ticket's pull request up to date with its base
	// and squash-merge it, pinned to the head commit that was checked. Off by default.
	Merge bool `json:"merge"`
	// LeaseSeconds is how long a ticket lease lasts between renewals.
	LeaseSeconds int `json:"leaseSeconds"`
	// MaxExits is how many times a worker may exit without submitting before the ticket waits
	// for the operator.
	MaxExits int `json:"maxExits"`
	// AddressReviewComments sends a ticket back to its implement phase, once per pull request head,
	// when the pull request has unresolved review threads from ReviewCommentAuthors. The worker
	// gets the comments as untrusted evidence. Daftpunk never replies to or resolves a thread.
	// Off by default.
	AddressReviewComments bool `json:"addressReviewComments"`
	// ReviewCommentAuthors are the GitHub logins whose threads are sent back, such as
	// "greptile-apps[bot]". Add a person's login to include that reviewer.
	ReviewCommentAuthors []string `json:"reviewCommentAuthors"`
	// ReviewBotChecks names the checks review bots report, such as "Greptile Review". When every
	// failing check is one of these and the worker has given a verdict on every open comment from
	// ReviewCommentAuthors, the checks gate passes instead of sending the ticket back again.
	ReviewBotChecks []string `json:"reviewBotChecks"`
	// RunMinutes caps one worker run. It stays under the worker credential's one-hour life.
	RunMinutes int `json:"runMinutes"`
	// SetupCommands maps "owner/repo" to a command and its arguments (for example
	// ["pnpm", "install", "--frozen-lockfile"]). The server runs it once in a ticket's new
	// worktree, in its own environment, so workers start with dependencies installed. A
	// repository with no entry, or an empty one, runs nothing, which is the default.
	SetupCommands map[string][]string `json:"setupCommands"`
	// SetupMinutes caps one setup command.
	SetupMinutes int `json:"setupMinutes"`
	// Commands are the only commands a workflow's run_command phase can run, by name. A workflow
	// says which one; what it runs is set here, by the operator. None by default.
	Commands map[string]Command `json:"commands"`
}

// DefaultCommandMinutes is a command's time limit when it sets none.
const DefaultCommandMinutes = 10

// Command is one command a workflow may run.
type Command struct {
	// Repo is the "owner/repo" whose tickets may run it.
	Repo string `json:"repo"`
	// Dir is the folder it runs in: the operator's own checkout, not a ticket's worktree, so a
	// worker's changes never decide what runs. DAFTPUNK_WORKTREE tells it where the worktree is.
	Dir string `json:"dir"`
	// Command is the program and its arguments. No shell is involved.
	Command []string `json:"command"`
	// Minutes caps one run. Zero means DefaultCommandMinutes.
	Minutes int `json:"minutes"`
	// SafeToRepeat is the operator's statement that running the command twice does no harm. Only
	// then may daftpunk run it again after a server stop, a lost lease, or a RetryExitCodes exit.
	SafeToRepeat bool `json:"safeToRepeat"`
	// RetryExitCodes are exit codes that mean "try again later". They need SafeToRepeat.
	RetryExitCodes []int `json:"retryExitCodes"`
}

// GitHubSettings controls the GitHub Issues and Projects sync. It only reads in this stage.
type GitHubSettings struct {
	// Projects lists the GitHub Projects to follow. Each becomes a daftpunk project with
	// dispatch off, and its items are copied onto tickets.
	Projects []ProjectRef `json:"projects"`
	// PollSeconds is how often followed projects are read.
	PollSeconds int `json:"pollSeconds"`
	// FileIssues files tickets created in daftpunk as issues in their repository and adds them
	// to the project, under the operator's name. Off by default.
	FileIssues bool `json:"fileIssues"`
	// CloseIssues comments on and closes a ticket's issue when its workflow finishes without a pull
	// request, under the operator's name. Off by default.
	CloseIssues bool `json:"closeIssues"`
	// CommentStatus comments on a ticket's issue when its workflow starts, waits for approval, asks
	// a question, or fails, under the operator's name. Off by default.
	CommentStatus bool `json:"commentStatus"`
	// StatusLabel keeps one daftpunk: label on a ticket's issue that shows its current step, under
	// the operator's name. Off by default.
	StatusLabel bool `json:"statusLabel"`
	// Mention is the GitHub login that comments needing the operator start with. Empty means none.
	Mention string `json:"mention"`
}

// ProjectRef names a GitHub Project by its owner (an organisation or user login) and number.
type ProjectRef struct {
	Owner  string `json:"owner"`
	Number int    `json:"number"`
}

type HarnessSettings struct {
	// MaxConcurrent caps how many harness processes run at once, across every service.
	MaxConcurrent int `json:"maxConcurrent"`
	// PlanLimitStopPercent holds new runs while any plan window is at or above this
	// utilization. Zero turns the check off.
	PlanLimitStopPercent int `json:"planLimitStopPercent"`
	// AllowOverage lets new runs start while the account is drawing on paid overage.
	AllowOverage bool `json:"allowOverage"`
	// SettingSources is passed to --setting-sources. "project" skips the operator's personal
	// skills, plugins, and user settings, which saves tokens on every run.
	SettingSources string `json:"settingSources"`
	// StrictMCP passes --strict-mcp-config so only Daftpunk's own MCP config is loaded.
	StrictMCP bool `json:"strictMcp"`
	// ExcludeDynamicSections keeps the system prompt identical across runs for cache reuse.
	ExcludeDynamicSections bool `json:"excludeDynamicSections"`
	// Bare passes --bare. Off by default because it skips keychain reads.
	Bare bool `json:"bare"`
}

type ReviewSettings struct {
	// WorkerID, when set, is the explicit worker for code reviews. It never falls back.
	WorkerID string `json:"workerId"`
	// Publish is the global switch; while false nothing is posted to GitHub.
	Publish bool `json:"publish"`
	// Concurrency is reviewer capacity, separate from dispatch and from the harness cap.
	// A prioritized review may run one above it.
	Concurrency int `json:"concurrency"`
	// Paused blocks every review launch. Queued reviews stay queued.
	Paused bool `json:"paused"`

	// Posting policies, all off by default.
	// PostOnlyBlocking posts only P0 and P1 findings and keeps the rest as withheld.
	PostOnlyBlocking bool `json:"postOnlyBlocking"`
	// SilentApprove posts an approval with no text.
	SilentApprove bool `json:"silentApprove"`
	// SkipApprovedOnNewCommits stops the re-review watcher from reviewing an approved pull
	// request again when new commits arrive.
	SkipApprovedOnNewCommits bool `json:"skipApprovedOnNewCommits"`
	// PinReviewedCommit finishes and posts against the reviewed commit when the head moves
	// during a review, instead of starting the review over.
	PinReviewedCommit bool `json:"pinReviewedCommit"`

	// Intake polls GitHub for pull requests that request the operator's review.
	Intake ReviewIntakeSettings `json:"intake"`
	// ReReview queues a reviewed pull request again after new commits or a dismissal.
	ReReview ReReviewSettings `json:"reReview"`
}

// ReviewIntakeSettings controls the review request poller. Off by default: every review it
// queues spends plan usage.
type ReviewIntakeSettings struct {
	Enabled bool `json:"enabled"`
	// IncludeTeams also picks up requests made to a team the operator belongs to.
	IncludeTeams bool `json:"includeTeams"`
	// Repos, when not empty, limits intake to these "owner/repo" repositories.
	Repos []string `json:"repos"`
	// DryRun marks every automatically queued review as a dry run. On by default, so turning
	// intake on never posts by itself; posting also needs review.publish.
	DryRun bool `json:"dryRun"`
	// PollSeconds is how often the poller, the re-review watcher, and the feedback watcher run.
	PollSeconds int `json:"pollSeconds"`
	// MaxRequestAgeDays skips review requests made longer ago than this, so turning intake on
	// does not queue every old request at once. Zero means no limit.
	MaxRequestAgeDays int `json:"maxRequestAgeDays"`
}

// ReReviewSettings controls the re-review watcher. Off by default.
type ReReviewSettings struct {
	Enabled bool `json:"enabled"`
	// QuietMinutes is how long a new head must stay unchanged before it is reviewed, so a burst
	// of pushes gets one review.
	QuietMinutes int `json:"quietMinutes"`
	// WatchDays is how long after its last review a pull request is still watched.
	WatchDays int `json:"watchDays"`
}

type FeedbackSettings struct {
	WorkerID string `json:"workerId"`
	// Watch lists new reviews on the operator's own open pull requests under "needs attention".
	// It only reads; addressing feedback comes with the dispatcher.
	Watch bool `json:"watch"`
}

type DeliverySettings struct {
	// Mode is "trunk" (short-lived ticket branches merged straight to the base branch) or
	// "stream_branch" (work streams own an integration branch).
	Mode              string `json:"mode"`
	BaseBranch        string `json:"baseBranch"`
	MaxBranchAgeHours int    `json:"maxBranchAgeHours"`
}

// Defaults are the fresh-install values, built from configuration and the seeded worker library.
type Defaults struct {
	MaxHarness        int
	ReviewConcurrency int
	TaskAssignments   map[string]string
}

func (d Defaults) settings() Settings {
	ta := map[string]string{}
	for k, v := range d.TaskAssignments {
		ta[k] = v
	}
	return Settings{
		Harness: HarnessSettings{
			MaxConcurrent:          d.MaxHarness,
			PlanLimitStopPercent:   80,
			SettingSources:         "project",
			StrictMCP:              true,
			ExcludeDynamicSections: true,
		},
		Review: ReviewSettings{
			Concurrency: d.ReviewConcurrency,
			Intake:      ReviewIntakeSettings{IncludeTeams: true, DryRun: true, PollSeconds: 120, MaxRequestAgeDays: 7},
			ReReview:    ReReviewSettings{QuietMinutes: 30, WatchDays: 14},
		},
		TaskAssignments: ta,
		Delivery:        DeliverySettings{Mode: "trunk", MaxBranchAgeHours: 48},
		GitHub:          GitHubSettings{Projects: []ProjectRef{}, PollSeconds: 60},
		Dispatch: DispatchSettings{Concurrency: 2, LeaseSeconds: 120, MaxExits: 3, RunMinutes: 50, SetupMinutes: 10,
			ReviewCommentAuthors: []string{"greptile-apps[bot]"}, ReviewBotChecks: []string{"Greptile Review"}},
	}
}

func (s Settings) Validate() error {
	var problems []string
	if s.Harness.MaxConcurrent < 1 {
		problems = append(problems, "harness.maxConcurrent must be at least 1")
	}
	if s.Harness.PlanLimitStopPercent < 0 || s.Harness.PlanLimitStopPercent > 100 {
		problems = append(problems, "harness.planLimitStopPercent must be between 0 and 100")
	}
	if s.Review.Concurrency < 1 {
		problems = append(problems, "review.concurrency must be at least 1")
	}
	if s.Review.Intake.PollSeconds < 30 {
		problems = append(problems, "review.intake.pollSeconds must be at least 30")
	}
	if s.Review.Intake.MaxRequestAgeDays < 0 {
		problems = append(problems, "review.intake.maxRequestAgeDays must not be negative")
	}
	for _, r := range s.Review.Intake.Repos {
		if parts := strings.Split(r, "/"); len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			problems = append(problems, fmt.Sprintf("review.intake.repos: %q is not owner/repo", r))
		}
	}
	if s.Review.ReReview.QuietMinutes < 0 {
		problems = append(problems, "review.reReview.quietMinutes must not be negative")
	}
	if s.Review.ReReview.WatchDays < 1 {
		problems = append(problems, "review.reReview.watchDays must be at least 1")
	}
	if s.GitHub.PollSeconds < 30 {
		problems = append(problems, "github.pollSeconds must be at least 30")
	}
	if m := s.GitHub.Mention; m != "" && !ValidLogin(m) {
		problems = append(problems, "github.mention must be a GitHub login without an @, or empty")
	}
	seen := map[string]bool{}
	for _, p := range s.GitHub.Projects {
		key := strings.ToLower(p.Owner) + "/" + fmt.Sprint(p.Number)
		switch {
		case p.Owner == "" || strings.ContainsAny(p.Owner, "/ ") || p.Number < 1:
			problems = append(problems, fmt.Sprintf("github.projects: %q number %d is not a project", p.Owner, p.Number))
		case seen[key]:
			problems = append(problems, fmt.Sprintf("github.projects: %s is listed twice", key))
		}
		seen[key] = true
	}
	if s.Dispatch.Concurrency < 1 {
		problems = append(problems, "dispatch.concurrency must be at least 1")
	}
	if s.Dispatch.LeaseSeconds < 30 || s.Dispatch.LeaseSeconds > 600 {
		problems = append(problems, "dispatch.leaseSeconds must be between 30 and 600")
	}
	if s.Dispatch.MaxExits < 1 {
		problems = append(problems, "dispatch.maxExits must be at least 1")
	}
	if s.Dispatch.RunMinutes < 1 || s.Dispatch.RunMinutes > 55 {
		problems = append(problems, "dispatch.runMinutes must be between 1 and 55, under the one-hour worker credential")
	}
	if s.Dispatch.SetupMinutes < 1 || s.Dispatch.SetupMinutes > 60 {
		problems = append(problems, "dispatch.setupMinutes must be between 1 and 60")
	}
	for repo, cmd := range s.Dispatch.SetupCommands {
		if parts := strings.Split(repo, "/"); len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			problems = append(problems, fmt.Sprintf("dispatch.setupCommands: %q is not owner/repo", repo))
		} else if len(cmd) > 0 && strings.TrimSpace(cmd[0]) == "" {
			problems = append(problems, fmt.Sprintf("dispatch.setupCommands: the command for %s is empty", repo))
		}
	}
	for name, c := range s.Dispatch.Commands {
		where := fmt.Sprintf("dispatch.commands: %q", name)
		if !commandName.MatchString(name) {
			problems = append(problems, where+" must be lower case letters, digits, - or _")
		}
		if parts := strings.Split(c.Repo, "/"); len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			problems = append(problems, where+" needs a repo, as owner/repo")
		}
		if !filepath.IsAbs(c.Dir) {
			problems = append(problems, where+" needs dir, as an absolute path")
		}
		if len(c.Command) == 0 || strings.TrimSpace(c.Command[0]) == "" {
			problems = append(problems, where+" needs a command")
		}
		if c.Minutes < 0 || c.Minutes > 120 {
			problems = append(problems, where+" minutes must be between 1 and 120")
		}
		if len(c.RetryExitCodes) > 0 && !c.SafeToRepeat {
			problems = append(problems, where+" retryExitCodes needs safeToRepeat")
		}
		for _, code := range c.RetryExitCodes {
			if code < 1 || code > 255 {
				problems = append(problems, where+" retryExitCodes must be between 1 and 255")
				break
			}
		}
	}
	if s.Delivery.Mode != "trunk" && s.Delivery.Mode != "stream_branch" {
		problems = append(problems, `delivery.mode must be "trunk" or "stream_branch"`)
	}
	if len(problems) > 0 {
		return &ValidationError{Problems: problems}
	}
	return nil
}

var commandName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)

type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string { return fmt.Sprintf("invalid settings: %v", e.Problems) }

// Store caches the current settings and notifies subscribers on every save.
type Store struct {
	pool     *pgxpool.Pool
	defaults Defaults

	mu      sync.RWMutex
	current Settings
	raw     map[string]any // stored document, so keys unknown to this build survive a save
	stored  bool
	subs    []func(Settings)
}

func NewStore(pool *pgxpool.Pool, d Defaults) *Store {
	return &Store{pool: pool, defaults: d}
}

// Load reads the stored row. With no row, the defaults apply and nothing is written.
func (s *Store) Load(ctx context.Context) error {
	var data []byte
	err := s.pool.QueryRow(ctx, "SELECT data FROM operator_settings WHERE id = 1").Scan(&data)
	cur := s.defaults.settings()
	raw := map[string]any{}
	stored := false
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fmt.Errorf("load settings: %w", err)
	default:
		stored = true
		if err := json.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("decode stored settings: %w", err)
		}
		// Decode over the defaults so keys added in later builds still get a value.
		if err := json.Unmarshal(data, &cur); err != nil {
			return fmt.Errorf("decode stored settings: %w", err)
		}
	}
	s.mu.Lock()
	s.current, s.raw, s.stored = cur, raw, stored
	subs := append([]func(Settings){}, s.subs...)
	s.mu.Unlock()
	for _, fn := range subs {
		fn(cur)
	}
	return nil
}

func (s *Store) Get() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clone(s.current)
}

// Stored reports whether the operator has saved settings yet.
func (s *Store) Stored() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stored
}

// Subscribe registers fn to run after every load or save. It is called once immediately.
func (s *Store) Subscribe(fn func(Settings)) {
	s.mu.Lock()
	s.subs = append(s.subs, fn)
	cur := clone(s.current)
	s.mu.Unlock()
	fn(cur)
}

// Patch merges a partial JSON document onto the current settings, validates, stores, and
// notifies. Nested objects merge key by key; keys this build does not know are kept.
func (s *Store) Patch(ctx context.Context, patch []byte) (Settings, error) {
	var p map[string]any
	if err := json.Unmarshal(patch, &p); err != nil {
		return Settings{}, &ValidationError{Problems: []string{"body must be a JSON object"}}
	}

	next, err := s.patchLocked(ctx, p)
	if err != nil {
		return Settings{}, err
	}
	s.mu.RLock()
	subs := append([]func(Settings){}, s.subs...)
	s.mu.RUnlock()
	for _, fn := range subs {
		fn(clone(next))
	}
	return clone(next), nil
}

func (s *Store) patchLocked(ctx context.Context, p map[string]any) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Start from the effective settings (defaults plus stored), then the stored extras.
	base := map[string]any{}
	effective, _ := json.Marshal(s.current)
	_ = json.Unmarshal(effective, &base)
	merged := deepMerge(deepMerge(base, s.raw), p)

	doc, err := json.Marshal(merged)
	if err != nil {
		return Settings{}, err
	}
	next := s.defaults.settings()
	if err := json.Unmarshal(doc, &next); err != nil {
		return Settings{}, &ValidationError{Problems: []string{err.Error()}}
	}
	if err := next.Validate(); err != nil {
		return Settings{}, err
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO operator_settings (id, data, updated_at) VALUES (1, $1, now())
		ON CONFLICT (id) DO UPDATE SET data = EXCLUDED.data, updated_at = now()`, doc); err != nil {
		return Settings{}, fmt.Errorf("save settings: %w", err)
	}
	s.current, s.raw, s.stored = next, merged, true
	return next, nil
}

func clone(s Settings) Settings {
	ta := make(map[string]string, len(s.TaskAssignments))
	for k, v := range s.TaskAssignments {
		ta[k] = v
	}
	s.TaskAssignments = ta
	s.GitHub.Projects = append([]ProjectRef{}, s.GitHub.Projects...)
	s.Review.Intake.Repos = append([]string(nil), s.Review.Intake.Repos...)
	s.Dispatch.ReviewCommentAuthors = append([]string(nil), s.Dispatch.ReviewCommentAuthors...)
	s.Dispatch.ReviewBotChecks = append([]string(nil), s.Dispatch.ReviewBotChecks...)
	sc := make(map[string][]string, len(s.Dispatch.SetupCommands))
	for k, v := range s.Dispatch.SetupCommands {
		sc[k] = append([]string(nil), v...)
	}
	s.Dispatch.SetupCommands = sc
	cmds := make(map[string]Command, len(s.Dispatch.Commands))
	for k, v := range s.Dispatch.Commands {
		v.Command = append([]string(nil), v.Command...)
		v.RetryExitCodes = append([]int(nil), v.RetryExitCodes...)
		cmds[k] = v
	}
	s.Dispatch.Commands = cmds
	return s
}

func deepMerge(dst, src map[string]any) map[string]any {
	out := make(map[string]any, len(dst)+len(src))
	for k, v := range dst {
		out[k] = v
	}
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := out[k].(map[string]any); ok {
				out[k] = deepMerge(dm, sm)
				continue
			}
		}
		out[k] = v
	}
	return out
}

var loginRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)

// ValidLogin reports whether s is a GitHub login: up to 39 letters, digits and single hyphens,
// not starting or ending with a hyphen.
func ValidLogin(s string) bool {
	return loginRe.MatchString(s) && !strings.Contains(s, "--")
}
