package dispatch_test

import (
	"errors"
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

// cancelledChecks is a workflow run where one job was cancelled before it finished and the summary
// job that waits for it failed as a result.
func cancelledChecks() []ghcli.Check {
	return []ghcli.Check{
		{Name: "build", State: "success", RunID: 7},
		{Name: "unit-tests (1)", State: "failure", Cancelled: true, RunID: 7},
		{Name: "readiness", State: "failure", RunID: 7},
	}
}

// A job cancelled before it finished is run again by the dispatcher instead of sending the ticket
// back to a worker that could not run it. A second cancellation on the same head is a real failure.
func TestGateRunsCancelledChecksAgainOncePerHead(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, false)
	id := en.started(1, "Fast Track")
	en.implement(id)

	gh.checks = cancelledChecks()
	en.dispatch()
	if n := gh.count("rerun:7"); n != 1 {
		t.Fatalf("the cancelled run is run again once: %v", gh.writes)
	}
	if s := en.ticket(id); s.Phase != "ci" || en.jumps(id) != 0 || !strings.Contains(s.Reason, "unit-tests (1)") {
		t.Fatalf("the gate waits for the rerun instead of sending the ticket back: %+v", s)
	}
	if ev := en.events(id, "checks_rerun"); len(ev) != 1 || !strings.Contains(ev[0], "unit-tests (1)") {
		t.Fatalf("the rerun is recorded: %v", ev)
	}

	gh.checks = []ghcli.Check{{Name: "unit-tests (1)", State: "pending", RunID: 7}, {Name: "readiness", State: "pending", RunID: 7}}
	en.dispatch() // the rerun is under way
	if s := en.ticket(id); gh.count("rerun:") != 1 || en.jumps(id) != 0 || !strings.Contains(s.Reason, "waiting for checks") {
		t.Fatalf("the gate waits for the rerun: %v %+v", gh.writes, s)
	}

	en.worker(nil, nil)
	gh.checks = cancelledChecks() // cancelled again on the same head
	en.dispatch()
	if gh.count("rerun:") != 1 || en.jumps(id) != 1 {
		t.Fatalf("a second cancellation sends the ticket back as a failure: %v %+v", gh.writes, en.ticket(id))
	}
}

// When GitHub refuses the rerun, the failure goes to the worker as before.
func TestRefusedRerunFailsTheGateAsBefore(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, false)
	gh.rerunErr = errors.New("HTTP 403: run is too old to re-run")
	id := en.started(1, "Fast Track")
	en.implement(id)

	gh.checks = cancelledChecks()
	en.worker(nil, nil)
	en.dispatch()
	if en.jumps(id) != 1 || len(en.events(id, "checks_rerun")) != 0 {
		t.Fatalf("a refused rerun leaves the usual failure: %+v", en.ticket(id))
	}
}

// A check cancelled after the gate passed is run again from the merge phase, without a trip back
// to the gate.
func TestMergePhaseRunsCancelledChecksAgain(t *testing.T) {
	en := setup(t)
	gh := withGitHub(en, true, false)
	id := en.started(1, "Fast Track")
	en.implement(id)
	en.dispatch()
	if s := en.ticket(id); s.Phase != "merge" {
		t.Fatalf("the gate passed: %+v", s)
	}

	gh.checks = cancelledChecks()
	en.dispatch()
	if s := en.ticket(id); s.Phase != "merge" || en.jumps(id) != 0 || gh.count("rerun:7") != 1 ||
		!strings.Contains(s.Reason, "running cancelled checks again") {
		t.Fatalf("the merge phase runs the cancelled check again and waits: %+v %v", s, gh.writes)
	}
}
