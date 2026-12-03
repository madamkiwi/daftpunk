// Package config reads Daftpunk's configuration from the process environment.
//
// The environment is prepared by scripts/with-env.sh, which loads .env and applies the defaults
// in config/env.schema. This package never reads .env itself; it only checks that the values it
// needs are present and well formed. Values here are fresh-install defaults: once the operator
// saves settings, the row in Postgres wins (see internal/settings).
package config

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Addr               string
	DatabaseURL        string
	RedisURL           string
	MCPAPIKey          string
	DataDir            string
	CodeRoot           string
	ClaudeBin          string
	GhBin              string
	GitBin             string
	ClaudeProjectsDir  string
	WebDir             string
	DefaultMaxHarness  int
	DefaultReviewConc  int
	DefaultWorkerModel string
	SkipGhCheck        bool
}

// Load reads and validates the environment. It returns every problem at once so the operator
// can fix them in one pass.
func Load() (*Config, error) {
	var problems []string
	str := func(name string, required bool) string {
		v := strings.TrimSpace(os.Getenv(name))
		if required && v == "" {
			problems = append(problems, name+" is required")
		}
		return v
	}
	num := func(name string, def int) int {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			problems = append(problems, name+" must be a positive whole number")
			return def
		}
		return n
	}
	home, _ := os.UserHomeDir()
	orDefault := func(v, def string) string {
		if v == "" {
			return def
		}
		return v
	}

	c := &Config{
		Addr:               orDefault(str("DAFTPUNK_ADDR", false), "127.0.0.1:8090"),
		DatabaseURL:        str("DAFTPUNK_DATABASE_URL", true),
		RedisURL:           str("DAFTPUNK_REDIS_URL", true),
		MCPAPIKey:          str("DAFTPUNK_MCP_API_KEY", true),
		DataDir:            orDefault(str("DAFTPUNK_DATA_DIR", false), home+"/.daftpunk"),
		CodeRoot:           orDefault(str("DAFTPUNK_CODE_ROOT", false), home+"/workspace"),
		ClaudeBin:          orDefault(str("DAFTPUNK_CLAUDE_BIN", false), "claude"),
		GhBin:              orDefault(str("DAFTPUNK_GH_BIN", false), "gh"),
		GitBin:             orDefault(str("DAFTPUNK_GIT_BIN", false), "git"),
		ClaudeProjectsDir:  orDefault(str("DAFTPUNK_CLAUDE_PROJECTS_DIR", false), home+"/.claude/projects"),
		WebDir:             orDefault(str("DAFTPUNK_WEB_DIR", false), "web/dist"),
		DefaultMaxHarness:  num("DAFTPUNK_DEFAULT_MAX_HARNESS", 4),
		DefaultReviewConc:  num("DAFTPUNK_DEFAULT_REVIEW_CONCURRENCY", 2),
		DefaultWorkerModel: orDefault(str("DAFTPUNK_DEFAULT_WORKER_MODEL", false), "claude-opus-5-5"),
		SkipGhCheck:        os.Getenv("DAFTPUNK_SKIP_GH_CHECK") == "true",
	}

	if host, _, err := net.SplitHostPort(c.Addr); err != nil {
		problems = append(problems, "DAFTPUNK_ADDR must be host:port")
	} else if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		problems = append(problems, "DAFTPUNK_ADDR must bind to a loopback address, got "+host)
	}

	if len(problems) > 0 {
		return nil, fmt.Errorf("configuration: %s", strings.Join(problems, "; "))
	}
	return c, nil
}
