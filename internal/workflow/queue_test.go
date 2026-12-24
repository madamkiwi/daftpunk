package workflow_test

import (
	"context"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

func TestQueueRunsTicketsOneAtATime(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	q := "Database"
	_, err := en.app.Workflows.Update(ctx, en.workflowID("Fast Track"), workflow.Input{Queue: &q})
	if err == nil {
		t.Fatal("a built-in workflow must refuse a queue")
	}
	wf := func(name, queue string) string {
		phases := []workflow.Phase{}
		for _, tpl := range workflow.Templates {
			if tpl.Name == "Fast Track" {
				phases = tpl.Phases
			}
		}
		w, err := en.app.Workflows.Create(ctx, workflow.Input{Name: &name, Phases: &phases, Queue: &queue})
		must(t, err)
		return w.ID
	}
	a, b := wf("A", " database "), wf("B", "DATABASE")
	plain := wf("C", "")
	one, two, three, four := en.ticket(1, "issue"), en.ticket(2, "issue"), en.ticket(3, "issue"), en.ticket(4, "issue")
	must(t, en.e.Attach(ctx, one, a, tickets.SourceOperator))
	must(t, en.e.Attach(ctx, two, b, tickets.SourceOperator))
	must(t, en.e.Attach(ctx, three, plain, tickets.SourceOperator))
	must(t, en.e.Attach(ctx, four, plain, tickets.SourceOperator))

	must(t, en.e.Start(ctx, one, tickets.SourceDispatcher))
	refused(t, en.e.Start(ctx, two, tickets.SourceOperator), "acme/widgets#1")
	must(t, en.e.Start(ctx, three, tickets.SourceOperator)) // no queue: unaffected
	must(t, en.e.Start(ctx, four, tickets.SourceOperator))
	if ref, err := tickets.QueueWaitingFor(ctx, en.app.Pool, two); err != nil || ref != "acme/widgets#1" {
		t.Fatalf("waiting for %q, %v", ref, err)
	}

	// A running ticket keeps the queue, and so does one that was started and has not closed.
	refused(t, en.e.Start(ctx, two, tickets.SourceOperator), "held")

	// An archived ticket does not hold the queue.
	en.exec(`UPDATE tickets SET archived = true WHERE id::text = $1`, one)
	must(t, en.e.Start(ctx, two, tickets.SourceOperator))
	en.exec(`UPDATE tickets SET archived = false WHERE id::text = $1`, one)

	// The first ticket started earlier, so a later one cannot take its turn back.
	en.exec(`UPDATE tickets SET started_at = now() - interval '1 hour' WHERE id::text = $1`, one)
	must(t, en.e.Close(ctx, two, "not_planned"))
	must(t, en.e.Close(ctx, one, "completed"))
	five := en.ticket(5, "issue")
	must(t, en.e.Attach(ctx, five, b, tickets.SourceOperator))
	must(t, en.e.Start(ctx, five, tickets.SourceOperator))
}
