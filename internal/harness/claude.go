package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/madamkiwi/daftpunk/internal/progress"
)

// Entrypoint is the CLAUDE_CODE_ENTRYPOINT value every harness run reports in its transcript.
const Entrypoint = "daftpunk"

// strippedEnv are removed from every harness process so runs use the operator's own Claude Code
// login and never bill an API key that happens to be in the server's environment.
var strippedEnv = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}

// Claude runs Claude Code headless: one process, one turn, stream-json output.
type Claude struct {
	Bin  string
	Gate *Gate // receives rate_limit_event updates; may be nil
}

// Args builds the command line for a request. Exposed for tests.
func (c *Claude) Args(req Request) []string {
	mode := "acceptEdits"
	if req.ReadOnly {
		mode = "plan"
	}
	if req.PermissionMode != "" {
		mode = req.PermissionMode
	}
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--permission-mode", mode}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.Effort != "" {
		args = append(args, "--effort", req.Effort)
	}
	if req.FallbackModel != "" {
		args = append(args, "--fallback-model", req.FallbackModel)
	}
	if req.MaxBudgetUSD != nil {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(*req.MaxBudgetUSD, 'f', 2, 64))
	}
	if req.Tools != nil {
		args = append(args, "--tools", strings.Join(req.Tools, ","))
	}
	if len(req.AllowedTools) > 0 {
		// One comma-separated value: the prompt goes in on standard input, so nothing after this
		// flag can be swallowed as another tool name.
		args = append(args, "--allowedTools", strings.Join(req.AllowedTools, ","))
	}
	if req.SystemPrompt != "" {
		args = append(args, "--system-prompt", req.SystemPrompt)
	}
	if req.AppendSystemPrompt != "" {
		args = append(args, "--append-system-prompt", req.AppendSystemPrompt)
	}
	if len(req.JSONSchema) > 0 {
		args = append(args, "--json-schema", string(req.JSONSchema))
	}
	if req.SettingSources != "" {
		args = append(args, "--setting-sources", req.SettingSources)
	}
	if req.StrictMCP {
		args = append(args, "--strict-mcp-config")
	}
	if req.MCPConfig != "" {
		args = append(args, "--mcp-config", req.MCPConfig)
	}
	// Only meaningful with the default system prompt; Claude Code ignores it with --system-prompt.
	if req.ExcludeDynamic && req.SystemPrompt == "" {
		args = append(args, "--exclude-dynamic-system-prompt-sections")
	}
	if req.Bare {
		args = append(args, "--bare")
	}
	for _, d := range req.AddDirs {
		args = append(args, "--add-dir", d)
	}
	return args
}

// Env builds the child environment: the server's environment without API key variables,
// plus the request's extra variables.
func Env(base []string, extra []string) []string {
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range append(append([]string{}, base...), extra...) {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		drop := false
		for _, s := range strippedEnv {
			if name == s {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

type streamLine struct {
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	SessionID string          `json:"session_id"`
	Message   json.RawMessage `json:"message"`
	// rate_limit_event
	RateLimitInfo json.RawMessage `json:"rate_limit_info"`
	// result
	IsError    bool                       `json:"is_error"`
	NumTurns   int                        `json:"num_turns"`
	Result     string                     `json:"result"`
	Structured json.RawMessage            `json:"structured_output"`
	Usage      *apiUsage                  `json:"usage"`
	TotalCost  float64                    `json:"total_cost_usd"`
	ModelUsage map[string]json.RawMessage `json:"modelUsage"`
}

type apiUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

type assistantMessage struct {
	ID      string    `json:"id"`
	Model   string    `json:"model"`
	Usage   *apiUsage `json:"usage"`
	Content []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	} `json:"content"`
}

type userMessage struct {
	Content json.RawMessage `json:"content"`
}

func (c *Claude) Run(ctx context.Context, req Request, sink Sink) (*Result, error) {
	if sink == nil {
		sink = NopSink{}
	}
	bin := c.Bin
	if bin == "" {
		bin = "claude"
	}
	cmd := exec.CommandContext(ctx, bin, c.Args(req)...)
	cmd.Dir = req.Cwd
	// The entrypoint marks daftpunk's own transcripts, so the session collector labels them as
	// dispatched. The request's own variables come after it and can override it.
	cmd.Env = Env(os.Environ(), append([]string{"CLAUDE_CODE_ENTRYPOINT=" + Entrypoint}, req.Env...))
	cmd.Stdin = strings.NewReader(req.Prompt)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pgid := cmd.Process.Pid
		// A child that ignores SIGTERM would outlive the leader, which is the only process Go kills
		// after WaitDelay, so the whole group is killed just before that.
		time.AfterFunc(9*time.Second, func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
		return syscall.Kill(-pgid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 10 * time.Second
	stderr := &tailBuffer{max: 4096}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}
	sink.Attached()

	res, parseErr := c.consume(stdout, sink)
	waitErr := cmd.Wait()
	sink.Detached()

	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if parseErr != nil {
		return res, parseErr
	}
	if res == nil || (res.Subtype == "" && res.Text == "" && res.Structured == nil) {
		msg := strings.TrimSpace(stderr.String())
		if waitErr != nil {
			return res, fmt.Errorf("claude exited without a result (%v): %s", waitErr, msg)
		}
		return res, fmt.Errorf("claude produced no result: %s", msg)
	}
	if res.IsError {
		return res, fmt.Errorf("claude reported an error (%s): %s", res.Subtype, truncate(res.Text, 500))
	}
	return res, nil
}

func (c *Claude) consume(r io.Reader, sink Sink) (*Result, error) {
	res := &Result{}
	perMessage := map[string]apiUsage{} // assistant lines repeat a message's usage; count each id once
	seenMessage := map[string]bool{}
	sum := func() progress.Usage {
		var u progress.Usage
		for _, m := range perMessage {
			u.InputTokens += m.InputTokens
			u.OutputTokens += m.OutputTokens
			u.CacheReadTokens += m.CacheReadInputTokens
			u.CacheWriteTokens += m.CacheCreationInputTokens
		}
		return u
	}

	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			sink.Output()
			var ev streamLine
			if jerr := json.Unmarshal(line, &ev); jerr == nil {
				c.handle(ev, res, sink, perMessage, seenMessage, sum)
			}
		}
		if errors.Is(err, io.EOF) {
			return res, nil
		}
		if err != nil {
			return res, fmt.Errorf("read claude output: %w", err)
		}
	}
}

func (c *Claude) handle(ev streamLine, res *Result, sink Sink, perMessage map[string]apiUsage,
	seen map[string]bool, sum func() progress.Usage) {
	if ev.SessionID != "" && res.SessionID == "" {
		res.SessionID = ev.SessionID
		sink.Session(ev.SessionID)
	}
	switch ev.Type {
	case "assistant":
		var m assistantMessage
		if json.Unmarshal(ev.Message, &m) != nil {
			return
		}
		if m.Model != "" {
			res.Model = m.Model
		}
		if m.ID == "" || !seen[m.ID] {
			seen[m.ID] = true
			sink.Message()
		}
		for _, b := range m.Content {
			if b.Type == "tool_use" {
				sink.ToolCall(b.Name)
			}
		}
		if m.Usage != nil {
			perMessage[m.ID] = *m.Usage
			u := sum()
			u.CostUSD = res.Usage.CostUSD
			sink.Usage(u)
		}
	case "user":
		var m userMessage
		if json.Unmarshal(ev.Message, &m) == nil && bytes.Contains(m.Content, []byte(`"tool_result"`)) {
			sink.Turn()
		}
	case "rate_limit_event":
		if c.Gate != nil && len(ev.RateLimitInfo) > 0 {
			_ = c.Gate.ObserveJSON(ev.RateLimitInfo)
		}
	case "result":
		res.Subtype = ev.Subtype
		res.IsError = ev.IsError
		res.Text = ev.Result
		res.Turns = ev.NumTurns
		if len(ev.Structured) > 0 && string(ev.Structured) != "null" {
			res.Structured = ev.Structured
		}
		if ev.Usage != nil {
			res.Usage = progress.Usage{
				InputTokens: ev.Usage.InputTokens, OutputTokens: ev.Usage.OutputTokens,
				CacheReadTokens: ev.Usage.CacheReadInputTokens, CacheWriteTokens: ev.Usage.CacheCreationInputTokens,
			}
		} else {
			res.Usage = sum()
		}
		res.Usage.CostUSD = ev.TotalCost
		sink.Usage(res.Usage)
		sink.SetTurns(ev.NumTurns)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// tailBuffer keeps only the last max bytes written, for error messages.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
