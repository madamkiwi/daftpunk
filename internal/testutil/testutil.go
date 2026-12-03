// Package testutil creates disposable databases and configuration for integration tests.
// Tests that need Postgres skip unless DAFTPUNK_TEST_DATABASE_URL points at a disposable server
// (scripts/test.sh starts one on port 5449).
package testutil

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/madamkiwi/daftpunk/internal/config"
)

// NewDatabase creates an empty database and returns its URL. It is dropped when the test ends.
func NewDatabase(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("DAFTPUNK_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("DAFTPUNK_TEST_DATABASE_URL is not set; run scripts/test.sh")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("connect to test postgres: %v", err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "bb_test_" + hex.EncodeToString(b)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	conn.Close(ctx)
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), admin)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})

	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// RepoRoot returns the repository root, found from this source file's location.
func RepoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// FakeBin is the directory holding the fake claude, gh, and git programs.
func FakeBin() string { return filepath.Join(RepoRoot(), "testdata", "fakebin") }

// Config returns a configuration for a test server against dbURL, using the fake claude.
func Config(t *testing.T, dbURL string) *config.Config {
	t.Helper()
	redisURL := os.Getenv("DAFTPUNK_TEST_REDIS_URL")
	if redisURL == "" {
		redisURL = "redis://127.0.0.1:6399/0"
	}
	dir := t.TempDir()
	return &config.Config{
		Addr:               "127.0.0.1:0",
		DatabaseURL:        dbURL,
		RedisURL:           redisURL,
		MCPAPIKey:          "test-mcp-key",
		DataDir:            filepath.Join(dir, "data"),
		CodeRoot:           filepath.Join(dir, "code"),
		ClaudeBin:          filepath.Join(FakeBin(), "claude"),
		GhBin:              filepath.Join(FakeBin(), "gh"),
		GitBin:             filepath.Join(FakeBin(), "git"),
		ClaudeProjectsDir:  filepath.Join(dir, "claude-projects"),
		WebDir:             filepath.Join(dir, "web"),
		DefaultMaxHarness:  2,
		DefaultReviewConc:  1,
		DefaultWorkerModel: "claude-opus-5-5",
		SkipGhCheck:        true,
	}
}

// RealGit returns the real git on PATH, skipping the fake one tests put first.
func RealGit(t *testing.T) string {
	t.Helper()
	fake := FakeBin()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.Clean(dir) == fake {
			continue
		}
		p := filepath.Join(dir, "git")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	t.Skip("git is not installed")
	return ""
}
