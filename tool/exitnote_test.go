package tool

import (
	"strings"
	"testing"
)

func TestExitStatusNote(t *testing.T) {
	note := exitStatusNote(153)
	if note == "" || !strings.Contains(note, "SIGXFSZ") {
		t.Fatalf("exitStatusNote(153) = %q, want a SIGXFSZ note", note)
	}
	if got := exitStatusNote(0); got != "" {
		t.Fatalf("exitStatusNote(0) = %q, want empty", got)
	}
	if got := exitStatusNote(2); got != "" {
		t.Fatalf("exitStatusNote(2) = %q, want empty", got)
	}
}

func TestBashExit153Note(t *testing.T) {
	dir := t.TempDir()
	res := run(t, NewBash(), dir, map[string]any{"command": "exit 153"})
	out := res.Flatten()
	if !res.IsError {
		t.Fatalf("exit 153 should be an error result: %q", out)
	}
	if !strings.Contains(out, "[exit code 153]") {
		t.Fatalf("missing exit code marker: %q", out)
	}
	if !strings.Contains(out, exitStatusNote(153)) {
		t.Fatalf("missing SIGXFSZ note: %q", out)
	}
}
