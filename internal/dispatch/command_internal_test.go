package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Stopping a command stops the programs it started too.
func TestExecCommandStopsTheWholeGroup(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "late")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	out, killed, err := execCommand(ctx, t.TempDir(), []string{"/bin/sh", "-c", "echo begun; (sleep 1; touch '" + mark + "') & wait"}, os.Environ())
	if err == nil || !killed || !strings.Contains(out, "begun") {
		t.Fatalf("%q %v", out, err)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("a child outlived the command")
	}
}

func TestLastText(t *testing.T) {
	if got := lastText("one\ntwo\n", 100); got != "one\ntwo" {
		t.Fatal(got)
	}
	if got := lastText("first line\nsecond\nthird", 14); got != "…\nsecond\nthird" && got != "…\nthird" {
		t.Fatal(got)
	}
}

// A command that ended by itself is not reported as stopped.
func TestExecCommandFinishedIsNotKilled(t *testing.T) {
	out, killed, err := execCommand(context.Background(), t.TempDir(), []string{"/bin/sh", "-c", "echo done"}, os.Environ())
	if err != nil || killed || !strings.Contains(out, "done") {
		t.Fatalf("%q %v %v", out, killed, err)
	}
}
