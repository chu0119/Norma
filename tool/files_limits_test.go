package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadOffsetLimitWindow(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&b, "line-%d\n", i)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewRead(), dir, map[string]any{"file_path": "big.txt", "offset": 100, "limit": 5})
	out := res.Flatten()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d lines, want 5: %q", len(lines), out)
	}
	for i := 0; i < 5; i++ {
		want := fmt.Sprintf("%6d\tline-%d", 100+i, 100+i)
		if lines[i] != want {
			t.Errorf("line %d = %q, want %q", i, lines[i], want)
		}
	}
	if strings.Contains(out, "line-99\n") || strings.Contains(out, "line-105\n") {
		t.Fatalf("window leaked adjacent lines: %q", out)
	}

	// Default limit is 2000 lines starting from the top. Raise the output budget
	// so readCapture does not truncate the 2000-line page.
	raw, _ := json.Marshal(map[string]any{"file_path": "big.txt"})
	defRes, err := NewRead().Call(context.Background(), raw, &ToolContext{WorkingDir: dir, MaxOutputChars: 1 << 20})
	if err != nil {
		t.Fatalf("read default: %v", err)
	}
	all := defRes.Flatten()
	allLines := strings.Split(strings.TrimSuffix(all, "\n"), "\n")
	if len(allLines) != 2000 {
		t.Fatalf("default limit: got %d lines, want 2000", len(allLines))
	}
	if allLines[0] != "     1\tline-1" || allLines[1999] != "  2000\tline-2000" {
		t.Fatalf("default window mismatch: first=%q last=%q", allLines[0], allLines[1999])
	}
}

func TestReadLongSingleLineBounded(t *testing.T) {
	dir := t.TempDir()
	content := "needle " + strings.Repeat("a", 1<<20) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "long.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, NewRead(), dir, map[string]any{"file_path": "long.txt"}).Flatten()
	if !strings.Contains(out, "… [line truncated]") {
		t.Fatalf("missing truncation marker: len=%d", len(out))
	}
	if !strings.Contains(out, "     1\tneedle ") {
		t.Fatalf("expected line 1 prefix, got: %q", out[:min(len(out), 80)])
	}
	if len(out) > maxGrepLineBytes+200 {
		t.Fatalf("output not bounded: len=%d", len(out))
	}
	if strings.Contains(out, strings.Repeat("a", maxGrepLineBytes+10)) {
		t.Fatalf("line content was not cut at %d bytes", maxGrepLineBytes)
	}
}

func TestReadBinaryAndEmptyAndOutOfRange(t *testing.T) {
	dir := t.TempDir()
	bin := []byte{0x00, 0x01, 0x02, 'h', 'i'}
	if err := os.WriteFile(filepath.Join(dir, "bin"), bin, 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, NewRead(), dir, map[string]any{"file_path": "bin"}).Flatten()
	want := fmt.Sprintf("[binary file %s not shown — %d bytes]", "bin", len(bin))
	if out != want {
		t.Fatalf("binary notice = %q, want %q", out, want)
	}

	if err := os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if out := run(t, NewRead(), dir, map[string]any{"file_path": "empty.txt"}).Flatten(); out != "(file is empty)" {
		t.Fatalf("empty file = %q", out)
	}

	if err := os.WriteFile(filepath.Join(dir, "two.txt"), []byte("a\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := run(t, NewRead(), dir, map[string]any{"file_path": "two.txt", "offset": 10}).Flatten(); out != "(no lines in the requested range)" {
		t.Fatalf("out-of-range = %q", out)
	}
}

func TestFileToolsCanceledContext(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	call := func(tl CoreTool, in any) error {
		raw, _ := json.Marshal(in)
		_, err := tl.Call(ctx, raw, &ToolContext{WorkingDir: dir})
		return err
	}
	if err := call(NewRead(), map[string]any{"file_path": "f.txt"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Read err = %v, want context.Canceled", err)
	}
	if err := call(NewWrite(), map[string]any{"file_path": "new.txt", "content": "x"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Write err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("Write should not touch the file with a canceled context")
	}
	if err := call(NewEdit(), map[string]any{"file_path": "f.txt", "old_string": "a", "new_string": "b"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Edit err = %v, want context.Canceled", err)
	}
	if err := call(NewMultiEdit(), map[string]any{
		"file_path": "f.txt",
		"edits":     []any{map[string]any{"old_string": "a", "new_string": "b"}},
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("MultiEdit err = %v, want context.Canceled", err)
	}
}

func TestEditRejectsOversizeFile(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.txt")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(int64(maxEditFileBytes) + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewEdit(), dir, map[string]any{"file_path": "big.txt", "old_string": "a", "new_string": "b"})
	if !res.IsError || !strings.Contains(res.Flatten(), "too large") {
		t.Fatalf("Edit oversize: IsError=%v out=%q", res.IsError, res.Flatten())
	}
}

func TestMultiEditRejectsOversizeFile(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.txt")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(int64(maxEditFileBytes) + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewMultiEdit(), dir, map[string]any{
		"file_path": "big.txt",
		"edits":     []any{map[string]any{"old_string": "a", "new_string": "b"}},
	})
	if !res.IsError || !strings.Contains(res.Flatten(), "too large") {
		t.Fatalf("MultiEdit oversize: IsError=%v out=%q", res.IsError, res.Flatten())
	}
}

func TestEditMissingFileKeepsReadFileErrorFormat(t *testing.T) {
	dir := t.TempDir()
	_, readErr := os.ReadFile(filepath.Join(dir, "missing.txt"))
	if readErr == nil {
		t.Fatal("expected os.ReadFile error for missing file")
	}
	want := fmt.Sprintf("Error reading missing.txt: %v", readErr)

	res := run(t, NewEdit(), dir, map[string]any{"file_path": "missing.txt", "old_string": "a", "new_string": "b"})
	if !res.IsError || res.Flatten() != want {
		t.Fatalf("Edit missing file = (IsError=%v, %q), want error %q", res.IsError, res.Flatten(), want)
	}
	res = run(t, NewMultiEdit(), dir, map[string]any{
		"file_path": "missing.txt",
		"edits":     []any{map[string]any{"old_string": "a", "new_string": "b"}},
	})
	if !res.IsError || res.Flatten() != want {
		t.Fatalf("MultiEdit missing file = (IsError=%v, %q), want error %q", res.IsError, res.Flatten(), want)
	}
}
