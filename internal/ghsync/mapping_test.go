package ghsync

import "testing"

func TestMapStatusByName(t *testing.T) {
	cases := map[string]string{
		"":                 "draft",
		"Todo":             "draft",
		"Backlog":          "draft",
		"Not started":      "draft",
		"Ready":            "draft",
		"In Progress":      "executing",
		"Doing":            "executing",
		"In review":        "awaiting_validation",
		"Ready for review": "awaiting_validation",
		"QA":               "awaiting_validation",
		"Verify":           "awaiting_validation",
		"Done":             "closed",
		"Completed":        "closed",
	}
	for option, want := range cases {
		if got, _ := MapStatus(option, nil); got != want {
			t.Errorf("%q: got %s, want %s", option, got, want)
		}
	}
	if state, recognised := MapStatus("Parked", nil); state != "draft" || recognised {
		t.Errorf("an unknown option falls back to draft and is flagged: %s %v", state, recognised)
	}
	if got, _ := MapStatus("Parked", map[string]string{"Parked": "awaiting_input"}); got != "awaiting_input" {
		t.Errorf("the operator's correction wins: %s", got)
	}
	if got, _ := MapStatus("Todo", map[string]string{"Todo": "nonsense"}); got != "draft" {
		t.Errorf("an invalid correction is ignored: %s", got)
	}
}

func TestClosedIssueIsClosedWhateverTheStatus(t *testing.T) {
	if got := TicketState("closed", "In Progress", nil); got != "closed" {
		t.Fatalf("got %s", got)
	}
	if got := TicketState("closed", "Todo", map[string]string{"Todo": "executing"}); got != "closed" {
		t.Fatalf("a correction does not reopen a closed issue: %s", got)
	}
	if got := TicketState("open", "In Progress", nil); got != "executing" {
		t.Fatalf("got %s", got)
	}
}

func TestPriority(t *testing.T) {
	cases := []struct {
		field  string
		labels []string
		want   string
	}{
		{"0", nil, "P0"},
		{"3", nil, "P3"},
		{"P1 - high", nil, "P1"},
		{"Urgent", nil, "P0"},
		{"Low", nil, "P3"},
		{"", []string{"bug", "P1"}, "P1"},
		{"", []string{"priority: p3"}, "P3"},
		{"", []string{"bug"}, "P2"},
		{"0", []string{"P3"}, "P0"}, // the field wins over a label
	}
	for _, c := range cases {
		if got := Priority(c.field, c.labels); got != c.want {
			t.Errorf("Priority(%q, %v) = %s, want %s", c.field, c.labels, got, c.want)
		}
	}
}

func TestType(t *testing.T) {
	if got := Type("Bug", nil); got != "bug" {
		t.Errorf("issue type: %s", got)
	}
	if got := Type("", []string{"good first issue", "spike"}); got != "spike" {
		t.Errorf("label: %s", got)
	}
	if got := Type("", []string{"type: bug"}); got != "bug" {
		t.Errorf("prefixed label: %s", got)
	}
	if got := Type("", []string{"enhancement"}); got != "task" {
		t.Errorf("default: %s", got)
	}
}
