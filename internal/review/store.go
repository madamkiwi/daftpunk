package review

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
)

type Review struct {
	ID                 string     `json:"id"`
	RepoOwner          string     `json:"repoOwner"`
	RepoName           string     `json:"repoName"`
	PRNumber           int        `json:"prNumber"`
	PRURL              string     `json:"prUrl"`
	Source             string     `json:"source"`
	Status             string     `json:"status"`
	DryRun             bool       `json:"dryRun"`
	Priority           bool       `json:"priority"`
	Attempts           int        `json:"attempts"`
	NextAttemptAt      *time.Time `json:"nextAttemptAt"`
	PRTitle            string     `json:"prTitle"`
	PRAuthor           string     `json:"prAuthor"`
	HeadSHA            string     `json:"headSha"`
	Summary            string     `json:"summary"`
	RecommendedVerdict string     `json:"recommendedVerdict"`
	PublishState       string     `json:"publishState"`
	Published          Published  `json:"published"`
	WorkerID           *string    `json:"workerId"`
	RunID              *string    `json:"runId"`
	Error              string     `json:"error"`
	Blocked            bool       `json:"blocked"`
	CreatedAt          time.Time  `json:"createdAt"`
	StartedAt          *time.Time `json:"startedAt"`
	FinishedAt         *time.Time `json:"finishedAt"`
	Findings           []Finding  `json:"findings"`
}

// Published is what GitHub confirmed, kept apart from the agent's recommendation.
type Published struct {
	Kind   string `json:"kind"`
	ID     *int64 `json:"id"`
	State  string `json:"state"`
	URL    string `json:"url"`
	Commit string `json:"commit"`
}

type Finding struct {
	ID          string `json:"id"`
	Severity    string `json:"severity"`
	Title       string `json:"title"`
	Path        string `json:"path"`
	Line        int    `json:"line"`
	Body        string `json:"body"`
	Disposition string `json:"disposition"`
	Posted      bool   `json:"posted"`
	fingerprint string
}

func (r Review) Ref() ghcli.PRRef {
	return ghcli.PRRef{Owner: r.RepoOwner, Repo: r.RepoName, Number: r.PRNumber}
}

func fingerprint(path, title string) string {
	norm := strings.Join(strings.Fields(strings.ToLower(title)), " ")
	sum := sha1.Sum([]byte(strings.ToLower(path) + "\x00" + norm))
	return hex.EncodeToString(sum[:])
}

var ErrNotFound = errors.New("review not found")

type store struct{ pool *pgxpool.Pool }

const reviewCols = `r.id::text, r.repo_owner, r.repo_name, r.pr_number, r.pr_url, r.source, r.status, r.dry_run,
	r.priority, r.attempts, r.next_attempt_at, r.pr_title, r.pr_author, r.head_sha, r.summary, r.recommended_verdict,
	r.publish_state, r.published_kind, r.published_id, r.published_state, r.published_url, r.published_commit,
	r.worker_id::text, r.run_id::text, r.error, r.created_at, r.started_at, r.finished_at,
	EXISTS (SELECT 1 FROM pr_review_blocks b WHERE b.repo_owner = r.repo_owner AND b.repo_name = r.repo_name
	        AND b.pr_number = r.pr_number)`

func scanReview(row pgx.Row) (Review, error) {
	var r Review
	err := row.Scan(&r.ID, &r.RepoOwner, &r.RepoName, &r.PRNumber, &r.PRURL, &r.Source, &r.Status, &r.DryRun,
		&r.Priority, &r.Attempts, &r.NextAttemptAt, &r.PRTitle, &r.PRAuthor, &r.HeadSHA, &r.Summary,
		&r.RecommendedVerdict, &r.PublishState, &r.Published.Kind, &r.Published.ID, &r.Published.State,
		&r.Published.URL, &r.Published.Commit, &r.WorkerID, &r.RunID, &r.Error, &r.CreatedAt, &r.StartedAt,
		&r.FinishedAt, &r.Blocked)
	r.Findings = []Finding{}
	return r, err
}

// enqueue creates a queued review, or returns the live one for the same pull request.
func (s *store) enqueue(ctx context.Context, ref ghcli.PRRef, dryRun bool, source string) (Review, bool, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO reviews (repo_owner, repo_name, pr_number, pr_url, source, status, dry_run)
		VALUES ($1, $2, $3, $4, $5, 'queued', $6)
		ON CONFLICT (repo_owner, repo_name, pr_number) WHERE status IN ('queued', 'waiting_draft', 'running') DO NOTHING
		RETURNING id::text`, ref.Owner, ref.Repo, ref.Number, ref.URL(), source, dryRun).Scan(&id)
	created := true
	if errors.Is(err, pgx.ErrNoRows) {
		created = false
		err = s.pool.QueryRow(ctx, `SELECT id::text FROM reviews WHERE repo_owner = $1 AND repo_name = $2 AND pr_number = $3
			AND status IN ('queued', 'waiting_draft', 'running')`, ref.Owner, ref.Repo, ref.Number).Scan(&id)
	}
	if err != nil {
		return Review{}, false, err
	}
	r, err := s.get(ctx, id)
	return r, created, err
}

// claim takes the oldest due review (prioritized first) and marks it running. With
// priorityOnly, only a prioritized review may be taken; that is the one extra reviewer allowed
// above normal capacity.
func (s *store) claim(ctx context.Context, priorityOnly bool) (*Review, error) {
	var id string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT id::text FROM reviews
			WHERE status IN ('queued', 'waiting_draft') AND next_attempt_at <= now() AND (priority OR NOT $1)
			ORDER BY priority DESC, created_at ASC LIMIT 1 FOR UPDATE SKIP LOCKED`, priorityOnly).Scan(&id)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE reviews SET status = 'running', started_at = now(), finished_at = NULL,
			updated_at = now() WHERE id = $1`, id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := s.get(ctx, id)
	return &r, err
}

func (s *store) get(ctx context.Context, id string) (Review, error) {
	r, err := scanReview(s.pool.QueryRow(ctx, "SELECT "+reviewCols+" FROM reviews r WHERE r.id::text = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Review{}, ErrNotFound
	}
	if err != nil {
		return Review{}, err
	}
	r.Findings, err = s.findings(ctx, id)
	return r, err
}

func (s *store) list(ctx context.Context, status string, limit int) ([]Review, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, "SELECT "+reviewCols+` FROM reviews r WHERE ($1 = '' OR r.status = $1)
		ORDER BY r.created_at DESC LIMIT $2`, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Review{}
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *store) findings(ctx context.Context, reviewID string) ([]Finding, error) {
	rows, err := s.pool.Query(ctx, `SELECT id::text, severity, title, path, line, body, disposition, posted, fingerprint
		FROM review_findings WHERE review_id::text = $1 ORDER BY position`, reviewID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Finding{}
	for rows.Next() {
		var f Finding
		if err := rows.Scan(&f.ID, &f.Severity, &f.Title, &f.Path, &f.Line, &f.Body, &f.Disposition, &f.Posted, &f.fingerprint); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// replaceFindings stores this attempt's findings, replacing any from an earlier attempt.
func (s *store) replaceFindings(ctx context.Context, reviewID string, fs []Finding) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM review_findings WHERE review_id = $1", reviewID); err != nil {
			return err
		}
		for i, f := range fs {
			if _, err := tx.Exec(ctx, `INSERT INTO review_findings
				(review_id, position, severity, title, path, line, body, fingerprint, disposition, posted)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				reviewID, i, f.Severity, f.Title, f.Path, f.Line, f.Body, fingerprint(f.Path, f.Title),
				f.Disposition, f.Posted); err != nil {
				return err
			}
		}
		return nil
	})
}

// postedFingerprints returns findings already posted on this pull request by earlier reviews.
func (s *store) postedFingerprints(ctx context.Context, ref ghcli.PRRef, exclude string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT f.fingerprint FROM review_findings f JOIN reviews r ON r.id = f.review_id
		WHERE r.repo_owner = $1 AND r.repo_name = $2 AND r.pr_number = $3 AND f.posted AND r.id::text <> $4`,
		ref.Owner, ref.Repo, ref.Number, exclude)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, err
		}
		out[fp] = true
	}
	return out, rows.Err()
}

// previousFindings returns the findings of the latest earlier finished review of this pull request.
func (s *store) previousFindings(ctx context.Context, ref ghcli.PRRef, exclude string) ([]Finding, error) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT id::text FROM reviews WHERE repo_owner = $1 AND repo_name = $2 AND pr_number = $3
		AND id::text <> $4 AND status = 'succeeded' ORDER BY created_at DESC LIMIT 1`,
		ref.Owner, ref.Repo, ref.Number, exclude).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.findings(ctx, id)
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
