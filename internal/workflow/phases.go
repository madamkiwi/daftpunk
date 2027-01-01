// Package workflow defines workflows (ordered lists of phases), ships the built-in templates, and
// runs the engine that moves a ticket through its pinned workflow.
//
// Phase types:
//   - agent: a worker runs a task type (planner, executor, validator, and so on). The dispatcher
//     (next stage) claims ready agent phases; a validator's approval advances and its rejection
//     fails the phase.
//   - gate: every condition must pass. Human approval is decided here; GitHub checks, inbound
//     webhooks, and outbound HTTP checks are evaluated by the dispatcher's reconcile loop. An unmet
//     gate is blocked.
//   - external: calls another system, waits for a signed callback, or polls.
//   - action: a named handler: merging the pull request, or running a command the operator set.
//
// A phase may name a phase to jump to when it fails, up to a maximum number of iterations; past
// that it is failed and waits for the operator. A run_command phase may limit the jump to the exit
// codes it names; every other failure waits for the operator, and only jumps count toward the limit.
// A run_command phase may also name exit codes (skipTo) that mean "done, and nothing needs a
// decision": the phase succeeds and the workflow goes on at a later phase, the ones in between
// recorded as skipped. Only an operator's command may do this, never an agent phase.
package workflow

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/madamkiwi/daftpunk/internal/tickets"
)

type Phase struct {
	// Key identifies the phase within its workflow, for jumps and for outputs.
	Key  string `json:"key"`
	Name string `json:"name"`
	Type string `json:"type"` // agent, gate, external, action

	// Agent phases.
	TaskType string `json:"taskType,omitempty"`
	Goal     string `json:"goal,omitempty"`
	// WorkerID selects a worker explicitly. It never falls back to another worker.
	WorkerID string `json:"workerId,omitempty"`

	// Gate phases.
	Conditions []Condition `json:"conditions,omitempty"`

	// External phases.
	External *External `json:"external,omitempty"`

	// Action phases.
	Action string `json:"action,omitempty"`
	// Command names one of the operator's commands (settings dispatch.commands), for run_command.
	Command string `json:"command,omitempty"`

	OnFailure *OnFailure `json:"onFailure,omitempty"`
	// SkipTo, for run_command, names exit codes that succeed and skip the phases up to Phase.
	SkipTo *SkipTo `json:"skipTo,omitempty"`
	// TicketState overrides the state the ticket enters when this phase starts.
	TicketState string `json:"ticketState,omitempty"`
}

type Condition struct {
	Type string `json:"type"` // github_checks, human_approval, webhook, http_check
	// Prompt is what the operator is asked to approve, for human_approval.
	Prompt string `json:"prompt,omitempty"`
	// Checks names the required GitHub checks; empty means every required check.
	Checks []string `json:"checks,omitempty"`
	// URL is checked by http_check (a 2xx answer passes).
	URL string `json:"url,omitempty"`
}

type External struct {
	Mode           string `json:"mode"` // call, callback, poll
	URL            string `json:"url,omitempty"`
	PollSeconds    int    `json:"pollSeconds,omitempty"`
	TimeoutMinutes int    `json:"timeoutMinutes,omitempty"`
}

type OnFailure struct {
	JumpTo        string `json:"jumpTo"`
	MaxIterations int    `json:"maxIterations"`
	// ExitCodes, when set, limits the jump to a command that exited with one of these codes. Any
	// other failure (a timeout, a lost lease, a server stop) waits for the operator, because a
	// command that writes has an unknown outcome then. Only run_command phases may set it.
	ExitCodes []int `json:"exitCodes,omitempty"`
}

// SkipTo names the exit codes of a command that skip ahead, and the later phase to go on at.
type SkipTo struct {
	ExitCodes []int  `json:"exitCodes"`
	Phase     string `json:"phase"`
}

// Skips reports whether a failure is really a skip: the command exited with one of the codes.
func (s *SkipTo) Skips(fk Failure) bool {
	if s == nil || fk.Kind != "exit" {
		return false
	}
	for _, c := range s.ExitCodes {
		if c == fk.Code {
			return true
		}
	}
	return false
}

// Unskippable reports whether a phase can never be skipped: a merge, or a gate on GitHub checks.
func (p Phase) Unskippable() bool {
	if p.Type == "action" && p.Action == "merge_pr" {
		return true
	}
	for _, c := range p.Conditions {
		if p.Type == "gate" && c.Type == "github_checks" {
			return true
		}
	}
	return false
}

// Jumps reports whether a failure makes the phase jump back.
func (f *OnFailure) Jumps(fk Failure) bool {
	if f.ExitCodes == nil {
		return true
	}
	if fk.Kind != "exit" {
		return false
	}
	for _, c := range f.ExitCodes {
		if c == fk.Code {
			return true
		}
	}
	return false
}

// TaskTypes are the agent task types; each has a prompt in the registry.
var TaskTypes = []string{"planner", "decomposer", "executor", "validator", "deployer", "investigator", "operator", "generic"}

var (
	phaseTypes     = []string{"agent", "gate", "external", "action"}
	conditionTypes = []string{"github_checks", "human_approval", "webhook", "http_check"}
	externalModes  = []string{"call", "callback", "poll"}
	actions        = []string{"merge_pr", "run_command"}
	keyRe          = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
)

func in(v string, list []string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Validate checks a phase list and reports every problem at once.
func Validate(phases []Phase) []string {
	var problems []string
	if len(phases) == 0 {
		return []string{"a workflow needs at least one phase"}
	}
	keys := map[string]bool{}
	for _, p := range phases {
		if !keyRe.MatchString(p.Key) {
			problems = append(problems, fmt.Sprintf("phase key %q must be lower case letters, digits, - or _", p.Key))
		}
		if keys[p.Key] {
			problems = append(problems, fmt.Sprintf("phase key %q is used twice", p.Key))
		}
		keys[p.Key] = true
	}
	for _, p := range phases {
		where := fmt.Sprintf("phase %q", p.Key)
		if strings.TrimSpace(p.Name) == "" {
			problems = append(problems, where+": needs a name")
		}
		switch p.Type {
		case "agent":
			if !in(p.TaskType, TaskTypes) {
				problems = append(problems, fmt.Sprintf("%s: task type must be one of %s", where, strings.Join(TaskTypes, ", ")))
			}
		case "gate":
			if len(p.Conditions) == 0 {
				problems = append(problems, where+": a gate needs at least one condition")
			}
			for _, c := range p.Conditions {
				if !in(c.Type, conditionTypes) {
					problems = append(problems, fmt.Sprintf("%s: condition type must be one of %s", where, strings.Join(conditionTypes, ", ")))
				}
				if c.Type == "http_check" && !strings.HasPrefix(c.URL, "http") {
					problems = append(problems, where+": an http_check needs a URL")
				}
			}
		case "external":
			switch {
			case p.External == nil || !in(p.External.Mode, externalModes):
				problems = append(problems, fmt.Sprintf("%s: external mode must be one of %s", where, strings.Join(externalModes, ", ")))
			case p.External.Mode != "callback" && !strings.HasPrefix(p.External.URL, "http"):
				problems = append(problems, where+": a call or poll needs a URL")
			}
		case "action":
			if !in(p.Action, actions) {
				problems = append(problems, fmt.Sprintf("%s: action must be one of %s", where, strings.Join(actions, ", ")))
			}
			if p.Action == "run_command" && !keyRe.MatchString(p.Command) {
				problems = append(problems, where+": run_command needs the name of a command in dispatch.commands")
			}
		default:
			problems = append(problems, fmt.Sprintf("%s: type must be one of %s", where, strings.Join(phaseTypes, ", ")))
		}
		if f := p.OnFailure; f != nil {
			if !keys[f.JumpTo] {
				problems = append(problems, fmt.Sprintf("%s: onFailure jumps to %q, which is not a phase", where, f.JumpTo))
			}
			if f.MaxIterations < 1 || f.MaxIterations > 20 {
				problems = append(problems, where+": onFailure.maxIterations must be between 1 and 20")
			}
			if f.ExitCodes != nil {
				if p.Type != "action" || p.Action != "run_command" {
					problems = append(problems, where+": onFailure.exitCodes is only for a run_command action")
				}
				if len(f.ExitCodes) == 0 {
					problems = append(problems, where+": onFailure.exitCodes must not be empty; leave it out to jump for any failure")
				}
				seen := map[int]bool{}
				for _, c := range f.ExitCodes {
					if c < 1 || c > 255 {
						problems = append(problems, fmt.Sprintf("%s: onFailure.exitCodes has %d; codes are 1 to 255", where, c))
					} else if seen[c] {
						problems = append(problems, fmt.Sprintf("%s: onFailure.exitCodes lists %d twice", where, c))
					}
					seen[c] = true
				}
			}
		}
		if sk := p.SkipTo; sk != nil {
			problems = append(problems, validateSkip(phases, p, sk, where)...)
		}
		if p.TicketState != "" && (!tickets.ValidState(p.TicketState) || p.TicketState == "closed") {
			problems = append(problems, where+": ticketState must be an open ticket state")
		}
	}
	return problems
}

// StateFor is the ticket state a phase puts the ticket in when it starts.
func StateFor(p Phase) string {
	if p.TicketState != "" {
		return p.TicketState
	}
	switch p.Type {
	case "agent":
		switch p.TaskType {
		case "planner", "decomposer", "investigator":
			return "planning"
		case "validator":
			return "awaiting_validation"
		}
		return "executing"
	case "gate":
		for _, c := range p.Conditions {
			if c.Type == "human_approval" {
				return "awaiting_input"
			}
		}
		return "awaiting_validation"
	case "action":
		if p.Action == "merge_pr" {
			// The merge loop runs only for validated tickets.
			return "validated"
		}
	}
	return "executing"
}

// HumanApproval reports whether the phase is a gate that asks the operator.
func (p Phase) HumanApproval() bool {
	if p.Type != "gate" {
		return false
	}
	for _, c := range p.Conditions {
		if c.Type == "human_approval" {
			return true
		}
	}
	return false
}

// OnlyHumanApproval reports whether the operator's approval alone decides the gate.
func (p Phase) OnlyHumanApproval() bool {
	if !p.HumanApproval() {
		return false
	}
	for _, c := range p.Conditions {
		if c.Type != "human_approval" {
			return false
		}
	}
	return true
}

func validateSkip(phases []Phase, p Phase, sk *SkipTo, where string) []string {
	var problems []string
	if p.Type != "action" || p.Action != "run_command" {
		problems = append(problems, where+": skipTo is only for a run_command action")
	}
	from, to := indexOf(phases, p.Key), indexOf(phases, sk.Phase)
	switch {
	case to < 0:
		problems = append(problems, fmt.Sprintf("%s: skipTo goes to %q, which is not a phase", where, sk.Phase))
	case to <= from:
		problems = append(problems, fmt.Sprintf("%s: skipTo must go to a later phase, and %q is not after this one", where, sk.Phase))
	default:
		for _, q := range phases[from+1 : to] {
			if q.Unskippable() {
				problems = append(problems, fmt.Sprintf("%s: skipTo would skip %q, which is a merge or a GitHub checks gate and can never be skipped", where, q.Key))
			}
		}
	}
	if len(sk.ExitCodes) == 0 {
		problems = append(problems, where+": skipTo.exitCodes must not be empty")
	}
	seen := map[int]bool{}
	for _, c := range sk.ExitCodes {
		switch {
		case c < 1 || c > 255:
			problems = append(problems, fmt.Sprintf("%s: skipTo.exitCodes has %d; codes are 1 to 255", where, c))
		case seen[c]:
			problems = append(problems, fmt.Sprintf("%s: skipTo.exitCodes lists %d twice", where, c))
		}
		seen[c] = true
		if p.OnFailure != nil {
			for _, o := range p.OnFailure.ExitCodes {
				if o == c {
					problems = append(problems, fmt.Sprintf("%s: exit code %d is in both skipTo and onFailure.exitCodes", where, c))
				}
			}
		}
	}
	return problems
}
