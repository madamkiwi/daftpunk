package ghsync

import (
	"regexp"
	"strings"
)

// States are the ticket states in workflow order. The order matters to later stages, which only
// move a ticket forward from a GitHub value it has not seen before.
var States = []string{"draft", "planning", "awaiting_input", "executing", "awaiting_validation", "validated", "closed"}

// ValidState reports whether s is a ticket state.
func ValidState(s string) bool {
	for _, v := range States {
		if v == s {
			return true
		}
	}
	return false
}

// MapStatus turns a Status field option into a ticket state. The operator's correction for the
// option wins; otherwise the option's name decides:
//   - names meaning done map to closed;
//   - names containing review, qa, or verify map to awaiting validation;
//   - names meaning in progress map to executing;
//   - names meaning to-do or backlog, an unset Status, and anything unrecognised map to draft.
//
// matched is false for an unrecognised name, so the settings page can point it out.
func MapStatus(option string, overrides map[string]string) (state string, matched bool) {
	if s, ok := overrides[option]; ok && ValidState(s) {
		return s, true
	}
	n := strings.ToLower(strings.TrimSpace(option))
	if n == "" {
		return "draft", true
	}
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(n, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("done", "complete", "closed", "shipped", "released", "merged"):
		return "closed", true
	case has("review", "qa", "verify", "verif", "testing"):
		return "awaiting_validation", true
	case has("not started", "todo", "to do", "to-do", "backlog", "new", "triage", "ready", "icebox", "next", "planned", "inbox"):
		return "draft", true
	case has("progress", "doing", "started", "active", "wip", "working", "building"):
		return "executing", true
	}
	return "draft", false
}

// TicketState applies the one rule above all: a closed issue is closed, whatever its Status.
func TicketState(issueState, option string, overrides map[string]string) string {
	if strings.EqualFold(issueState, "closed") {
		return "closed"
	}
	s, _ := MapStatus(option, overrides)
	return s
}

var (
	priorityLabelRe = regexp.MustCompile(`(?i)^(?:priority[:/ -]*)?p([0-3])\b`)
	digitRe         = regexp.MustCompile(`^\D*([0-3])\b`)
)

// Priority reads the Priority project field when it is set, otherwise a label such as P1 or
// "priority: P1", and defaults to P2. A field option may be a bare digit ("0"), a P-number
// ("P0 - urgent"), or a word.
func Priority(field string, labels []string) string {
	if p := parsePriority(field); p != "" {
		return p
	}
	for _, l := range labels {
		if m := priorityLabelRe.FindStringSubmatch(strings.TrimSpace(l)); m != nil {
			return "P" + m[1]
		}
	}
	return "P2"
}

func parsePriority(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if m := priorityLabelRe.FindStringSubmatch(v); m != nil {
		return "P" + m[1]
	}
	if m := digitRe.FindStringSubmatch(v); m != nil {
		return "P" + m[1]
	}
	n := strings.ToLower(v)
	switch {
	case strings.Contains(n, "urgent"), strings.Contains(n, "critical"), strings.Contains(n, "blocker"):
		return "P0"
	case strings.Contains(n, "high"):
		return "P1"
	case strings.Contains(n, "medium"), strings.Contains(n, "normal"):
		return "P2"
	case strings.Contains(n, "low"):
		return "P3"
	}
	return ""
}

// typeLabels are labels that name a ticket type, checked in this order.
var typeLabels = []string{"bug", "spike", "feature", "chore", "docs", "refactor", "task"}

// Type reads the issue type when the repository uses issue types, otherwise a label such as bug
// or spike, and defaults to task.
func Type(issueType string, labels []string) string {
	if t := strings.ToLower(strings.TrimSpace(issueType)); t != "" {
		return t
	}
	for _, want := range typeLabels {
		for _, l := range labels {
			n := strings.ToLower(strings.TrimSpace(l))
			if n == want || strings.TrimPrefix(strings.TrimPrefix(n, "type:"), " ") == want ||
				strings.TrimPrefix(strings.TrimPrefix(n, "kind/"), " ") == want {
				return want
			}
		}
	}
	return "task"
}
