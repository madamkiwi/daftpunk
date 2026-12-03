// Package harness runs one headless agent turn and returns structured output.
//
// All model work in Daftpunk goes through a Harness. Only Claude Code is built (see claude.go),
// but callers depend on the interface so another harness could be added later. Callers never
// start a harness directly: they go through the Limiter, which enforces the process-wide
// concurrency cap and the plan limit and overage guard (gate.go).
package harness

import (
	"context"
	"encoding/json"

	"github.com/madamkiwi/daftpunk/internal/progress"
)

type Harness interface {
	Run(ctx context.Context, req Request, sink Sink) (*Result, error)
}

// Sink receives live progress. progress.Record implements it.
type Sink interface {
	Attached()
	Detached()
	Output()
	Session(id string)
	Message()
	ToolCall(name string)
	Turn()
	SetTurns(n int)
	Usage(u progress.Usage)
}

type Request struct {
	Cwd    string
	Prompt string // sent on standard input; keep per-run detail here, not in the system prompt
	// AppendSystemPrompt is added to Claude Code's own system prompt. Prefer it over
	// SystemPrompt: it keeps the cacheable default prompt and works with ExcludeDynamicSections.
	AppendSystemPrompt string
	SystemPrompt       string
	ReadOnly           bool // plan permission mode when true, acceptEdits otherwise
	// PermissionMode overrides the mode ReadOnly picks. Read-only workers that use daftpunk's
	// tools run in "default", because plan mode refuses MCP tools (design rule R4).
	PermissionMode string
	// AllowedTools are pre-approved, since a non-interactive run cannot answer a prompt.
	AllowedTools   []string
	Model          string
	Effort         string
	FallbackModel  string
	MaxBudgetUSD   *float64
	Tools          []string // nil keeps the default set; an empty non-nil slice means no tools
	JSONSchema     json.RawMessage
	AddDirs        []string
	MCPConfig      string // path or JSON for --mcp-config; empty loads none under StrictMCP
	SettingSources string
	StrictMCP      bool
	ExcludeDynamic bool
	Bare           bool
	Env            []string // extra KEY=value pairs for the child process
}

type Result struct {
	SessionID  string          `json:"sessionId"`
	Structured json.RawMessage `json:"structured,omitempty"`
	Text       string          `json:"text"`
	IsError    bool            `json:"isError"`
	Subtype    string          `json:"subtype"`
	Turns      int             `json:"turns"`
	Usage      progress.Usage  `json:"usage"`
	Model      string          `json:"model"`
}

// NopSink discards progress.
type NopSink struct{}

func (NopSink) Attached()            {}
func (NopSink) Detached()            {}
func (NopSink) Output()              {}
func (NopSink) Session(string)       {}
func (NopSink) Message()             {}
func (NopSink) ToolCall(string)      {}
func (NopSink) Turn()                {}
func (NopSink) SetTurns(int)         {}
func (NopSink) Usage(progress.Usage) {}
