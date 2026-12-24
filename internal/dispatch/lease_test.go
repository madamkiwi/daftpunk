package dispatch_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/dispatch"
)

func (en *env) waitIdle(limit time.Duration) {
	en.t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if _, running := en.app.Dispatcher.Status(); len(running) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	en.t.Fatal("the run did not end")
}

func (en *env) shortLease() {
	en.t.Helper()
	if _, err := en.app.Settings.Patch(context.Background(), []byte(`{"dispatch": {"leaseSeconds": 30}}`)); err != nil {
		en.t.Fatal(err)
	}
}

// A lease that is gone is taken back; one that another attempt holds is not.
func TestRenewTakesBackOnlyAFreeLease(t *testing.T) {
	en := setup(t)
	ctx, l := context.Background(), en.app.Leases
	if ok, err := l.Acquire(ctx, "t", "a", time.Minute); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if retaken, err := l.Renew(ctx, "t", "a", time.Minute); err != nil || retaken {
		t.Fatal(retaken, err)
	}
	if _, err := l.Renew(ctx, "t", "b", time.Minute); !errors.Is(err, dispatch.ErrLeaseLost) {
		t.Fatal(err)
	}
	if err := l.Redis.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	if retaken, err := l.Renew(ctx, "t", "a", time.Minute); err != nil || !retaken {
		t.Fatal(retaken, err)
	}
	if ok, err := l.Acquire(ctx, "t", "b", time.Minute); err != nil || ok {
		t.Fatal("the lease that was taken back does not hold", ok, err)
	}
}

// A command outlives a lease that disappeared, as after the computer slept or Redis restarted.
func TestCommandSurvivesALeaseThatIsGone(t *testing.T) {
	en := setup(t)
	en.commandFlow()
	en.shortLease()
	en.setReport("acme/widgets", "sleep 12; echo finished")
	id := en.started(1, "Run and ask")
	en.app.Dispatcher.Reconcile(context.Background())
	time.Sleep(2 * time.Second)
	if err := en.app.Leases.Redis.FlushDB(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	en.waitIdle(20 * time.Second)
	if status, output, problem, n := en.lastAttempt(id, "report"); status != "succeeded" || !strings.Contains(output, "finished") || n != 1 {
		t.Fatalf("%q %q %q %d", status, output, problem, n)
	}
	if n, err := en.app.Leases.Redis.Exists(context.Background(), "daftpunk:lease:ticket:"+id).Result(); err != nil || n != 0 {
		t.Fatal("the lease outlived the run", n, err)
	}
}

// A lease that another attempt holds still stops the command.
func TestCommandStopsWhenAnotherAttemptHoldsTheLease(t *testing.T) {
	en := setup(t)
	en.commandFlow()
	en.shortLease()
	en.setReport("acme/widgets", "sleep 25; echo finished")
	id := en.started(1, "Run and ask")
	en.app.Dispatcher.Reconcile(context.Background())
	time.Sleep(2 * time.Second)
	if err := en.app.Leases.Redis.Set(context.Background(), "daftpunk:lease:ticket:"+id, "other", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	en.waitIdle(20 * time.Second)
	if status, _, problem, _ := en.lastAttempt(id, "report"); status != "failed" || !strings.Contains(problem, "lease was lost") {
		t.Fatalf("%q %q", status, problem)
	}
}
