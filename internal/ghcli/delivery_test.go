package ghcli_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
)

// A cancelled job, or one the runner never started, is a failure marked as cancelled, and an
// Actions check carries its workflow run so it can be run again.
func TestChecksMarksCancelledJobs(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "gh")
	script := `#!/bin/sh
case "$4" in
  *check-runs*) cat <<'JSON'
{"check_runs":[
 {"name":"unit-tests (1)","status":"completed","conclusion":"cancelled","details_url":"https://github.com/o/r/actions/runs/123/job/456"},
 {"name":"boot","status":"completed","conclusion":"startup_failure","details_url":"https://github.com/o/r/actions/runs/123/job/457"},
 {"name":"readiness","status":"completed","conclusion":"failure","details_url":"https://github.com/o/r/actions/runs/123/job/458"},
 {"name":"Greptile Review","status":"completed","conclusion":"cancelled","details_url":"https://app.greptile.com/x"},
 {"name":"e2e","status":"in_progress","conclusion":null,"details_url":"https://github.com/o/r/actions/runs/124/job/1"}
]}
JSON
  ;;
  *) echo '{"statuses":[]}' ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	checks, err := (&ghcli.Client{Bin: bin}).Checks(context.Background(), "o", "r", "abc")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]ghcli.Check{
		"unit-tests (1)":  {Name: "unit-tests (1)", State: "failure", Cancelled: true, RunID: 123},
		"boot":            {Name: "boot", State: "failure", Cancelled: true, RunID: 123},
		"readiness":       {Name: "readiness", State: "failure", RunID: 123},
		"Greptile Review": {Name: "Greptile Review", State: "failure", Cancelled: true},
		"e2e":             {Name: "e2e", State: "pending", RunID: 124},
	}
	if len(checks) != len(want) {
		t.Fatalf("got %+v", checks)
	}
	for _, c := range checks {
		if c != want[c.Name] {
			t.Fatalf("%s: got %+v, want %+v", c.Name, c, want[c.Name])
		}
	}
}
