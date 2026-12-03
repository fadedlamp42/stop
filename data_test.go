package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// born 2026-12-03: when spotify hangs, `playing meta` timed out after 2s, the
// shell was killed, and the osascript it had started lived on for its own two
// minute applescript timeout. polling every 2s, about 60 piled up (~1 GB).
// the script here stands in for `playing`: a shell that starts a long-running
// child and waits for it.
func TestTimedOutScriptLeavesNoChildBehind(t *testing.T) {
	directory := t.TempDir()
	marker := "stop-test-orphan-" + strings.ReplaceAll(t.Name(), "/", "-")
	script := filepath.Join(directory, "hangs")
	// the child is a second shell whose argv carries the marker, so pgrep can
	// find it and nothing else on the machine
	body := "#!/bin/sh\nsh -c 'sleep 30; true' " + marker + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	_, ok := runWithTimeout(200*time.Millisecond, script)
	if ok {
		t.Fatal("a script that outlives its timeout reported success")
	}
	if waited := time.Since(started); waited > 3*time.Second {
		t.Fatalf("waited %s for a script with a 200ms timeout", waited)
	}

	time.Sleep(200 * time.Millisecond)
	survivors, _ := exec.Command("pgrep", "-f", marker).Output()
	if len(strings.TrimSpace(string(survivors))) > 0 {
		exec.Command("pkill", "-f", marker).Run()
		t.Fatalf("the script's child outlived the timeout: pids %s", strings.TrimSpace(string(survivors)))
	}
}

func TestScriptWithinTimeoutReturnsItsOutput(t *testing.T) {
	script := filepath.Join(t.TempDir(), "quick")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, ok := runWithTimeout(2*time.Second, script, "meta")
	if !ok || strings.TrimSpace(string(out)) != "meta" {
		t.Fatalf("got %q, ok=%v", out, ok)
	}
}
