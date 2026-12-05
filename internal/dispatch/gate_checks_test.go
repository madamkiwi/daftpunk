package dispatch_test

import (
	"strings"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
)

// A required check that has not reported yet holds the gate, so a push whose fast checks all
// finished first does not pass before the slow ones exist.
func TestGateWaitsForRequiredChecksNotYetReported(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, false)
	gh.required = []string{"readiness"}
	id := en.started(1, "Fast Track")
	en.implement(id)

	gh.checks = []ghcli.Check{{Name: "Proof", State: "success"}}
	en.dispatch()
	if s := en.ticket(id); s.Phase != "ci" || !strings.Contains(s.Reason, "readiness") {
		t.Fatalf("a required check that has not reported holds the gate: %+v", s)
	}

	gh.checks = []ghcli.Check{{Name: "Proof", State: "success"}, {Name: "readiness", State: "success"}}
	en.dispatch()
	if s := en.ticket(id); s.Phase != "merge" {
		t.Fatalf("the gate passes once the required check reports success: %+v", s)
	}
}

// A check that fails after the gate passed sends the ticket back through the gate to the worker,
// with the review comments, even while merging is off.
func TestCheckFailingAfterTheGateSendsTheTicketBack(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, false)
	en.addressComments(true)
	id := en.started(1, "Fast Track")
	en.implement(id)
	en.dispatch() // the gate passes on the one check that has reported
	if s := en.ticket(id); s.Phase != "merge" {
		t.Fatalf("the gate passed: %+v", s)
	}

	gh.checks = []ghcli.Check{{Name: "build", State: "success"}, {Name: "Greptile Review", State: "failure"}}
	gh.threads = []ghcli.ReviewThread{greptileThread()}
	args, _, _ := en.worker([]string{"claim\t{}", "submit\t{\"summary\":\"Fixed\"}"}, nil)
	en.dispatch() // the merge phase sees the failure and rewinds to the gate
	en.dispatch() // the gate fails and loops back to implement

	rewound := false
	for _, d := range en.events(id, "phase_jump") {
		if strings.Contains(d, `"rewound": true`) && strings.Contains(d, `"to": "ci"`) {
			rewound = true
		}
	}
	if !rewound || en.jumps(id) != 2 {
		t.Fatalf("merge rewinds to the gate, which loops back to implement: %v", en.events(id, "phase_jump"))
	}
	if brief := read(t, args); !strings.Contains(brief, "Greptile Review") || !strings.Contains(brief, "Possible nil dereference") {
		t.Fatalf("the worker hears about the failing check and the comment:\n%s", brief)
	}
}

// A pull request a person merged finishes the merge phase while merging is off.
func TestPersonMergeFinishesTheMergePhase(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, false)
	id := en.started(1, "Fast Track")
	en.implement(id)
	en.dispatch()
	if s := en.ticket(id); s.Phase != "merge" || !strings.Contains(s.Reason, "merging is off") {
		en.dispatch()
	}

	gh.mu.Lock()
	for _, pr := range gh.prs {
		pr.Merged, pr.State = true, "closed"
	}
	gh.mu.Unlock()
	en.dispatch()
	if s := en.ticket(id); s.State != "closed" {
		t.Fatalf("a merge made by a person finishes the workflow: %+v", s)
	}
}
