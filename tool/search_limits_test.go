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
	"time"
)

// writeSparseTextFile writes prefix at the start of path and extends the file to
// size with os.Truncate. The first 8000 bytes stay non-NUL, so the binary
// heuristic passes and only the size gate can skip the file.
func writeSparseTextFile(t *testing.T, path string, prefix string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(prefix + strings.Repeat("x", 8000)); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestGrepSkipsOversizeFile(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	writeSparseTextFile(t, filepath.Join(dir, "big.txt"), "needle at start\n", int64(maxGrepFileBytes)+(1<<20))
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), []byte("needle here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "needle", "output_mode": "files_with_matches"}).Flatten()
	if strings.Contains(out, "big.txt") {
		t.Fatalf("oversize file must be skipped: %q", out)
	}
	if !strings.Contains(out, "small.txt") {
		t.Fatalf("small file should match: %q", out)
	}
	if !strings.Contains(out, "1 file(s) skipped") || !strings.Contains(out, "16 MiB") {
		t.Fatalf("missing skip note: %q", out)
	}
}

func TestGrepMultilineSkipsOversizeFile(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	writeSparseTextFile(t, filepath.Join(dir, "big.txt"), "alpha\n", int64(maxGrepMultilineFileBytes)+(1<<20))
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "alpha.*beta", "multiline": true, "output_mode": "files_with_matches"}).Flatten()
	if strings.Contains(out, "big.txt") {
		t.Fatalf("oversize multiline file must be skipped: %q", out)
	}
	if !strings.Contains(out, "small.txt") {
		t.Fatalf("small multiline file should match: %q", out)
	}
	if !strings.Contains(out, "1 file(s) skipped") || !strings.Contains(out, "4 MiB") {
		t.Fatalf("missing multiline skip note: %q", out)
	}
}

func TestGrepHeadLimitEarlyStop(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		if err := os.WriteFile(filepath.Join(dir, n+".txt"), []byte("hit\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "hit", "head_limit": 2}).Flatten()
	if strings.Count(out, ".txt") != 2 || !strings.Contains(out, "more result") {
		t.Fatalf("head_limit=2 should keep 2 and note the rest: %q", out)
	}
}

func TestGrepContextClampedToMax(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	var b strings.Builder
	for i := 1; i <= 50; i++ {
		if i == 25 {
			b.WriteString("MATCH\n")
		} else {
			fmt.Fprintf(&b, "L%03d\n", i)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "MATCH", "output_mode": "content", "-C": 100}).Flatten()
	lines := resultLines(out)
	if len(lines) != 2*maxGrepContextLines+1 {
		t.Fatalf("expected %d lines, got %d:\n%s", 2*maxGrepContextLines+1, len(lines), out)
	}
	if !strings.Contains(out, "context lines clamped to 10") {
		t.Fatalf("missing clamp notice: %q", out)
	}
	if !strings.HasPrefix(lines[0], "f.txt-15-L015") {
		t.Fatalf("first context line = %q, want line 15", lines[0])
	}
	if !strings.HasPrefix(lines[maxGrepContextLines], "f.txt:25:MATCH") {
		t.Fatalf("match line = %q, want line 25", lines[maxGrepContextLines])
	}
	if !strings.HasPrefix(lines[len(lines)-1], "f.txt-35-L035") {
		t.Fatalf("last context line = %q, want line 35", lines[len(lines)-1])
	}
	if strings.Contains(out, "L014") || strings.Contains(out, "L036") {
		t.Fatalf("-C 100 should clamp to %d context lines:\n%s", maxGrepContextLines, out)
	}
}

func TestGrepLongLineTruncated(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	line := "needle " + strings.Repeat("a", 5000)
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "needle", "output_mode": "content"}).Flatten()
	if !strings.Contains(out, "… [line truncated]") {
		t.Fatalf("missing truncation marker: %q", out)
	}
	if !strings.Contains(out, "f.txt:1:needle ") {
		t.Fatalf("missing match prefix: %q", out)
	}
	if len(out) > maxGrepLineBytes+200 {
		t.Fatalf("output not bounded: len=%d", len(out))
	}
	if strings.Contains(out, strings.Repeat("a", maxGrepLineBytes+10)) {
		t.Fatalf("line content was not cut at %d bytes", maxGrepLineBytes)
	}
}

func TestGrepCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw, _ := json.Marshal(map[string]any{"pattern": "x"})
	if _, err := NewGrep().Call(ctx, raw, &ToolContext{WorkingDir: t.TempDir()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestGlobCapsResults(t *testing.T) {
	dir := t.TempDir()
	const n = maxGlobResults + 1
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%04d.txt", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(map[string]any{"pattern": "*.txt"})
	res, err := NewGlob().Call(context.Background(), raw, &ToolContext{WorkingDir: dir, MaxOutputChars: 1 << 20})
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	out := res.Flatten()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != maxGlobResults+1 {
		t.Fatalf("expected %d paths + 1 note line, got %d", maxGlobResults, len(lines))
	}
	if !strings.Contains(lines[len(lines)-1], "truncated") || !strings.Contains(lines[len(lines)-1], fmt.Sprintf("%d", maxGlobResults)) {
		t.Fatalf("missing truncation note: %q", lines[len(lines)-1])
	}
}

func TestLSCapsResults(t *testing.T) {
	dir := t.TempDir()
	const n = maxGlobResults + 1
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%04d.txt", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(map[string]any{})
	res, err := NewLS().Call(context.Background(), raw, &ToolContext{WorkingDir: dir, MaxOutputChars: 1 << 20})
	if err != nil {
		t.Fatalf("ls: %v", err)
	}
	out := res.Flatten()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != maxGlobResults+1 {
		t.Fatalf("expected %d entries + 1 note line, got %d", maxGlobResults, len(lines))
	}
	if !strings.HasPrefix(lines[0], "f0000.txt\t") || !strings.HasPrefix(lines[maxGlobResults-1], "f1999.txt\t") {
		t.Fatalf("unexpected retained window: first=%q last=%q", lines[0], lines[maxGlobResults-1])
	}
	if lines[len(lines)-1] != "... [1 more entries omitted] ..." {
		t.Fatalf("missing omission note: %q", lines[len(lines)-1])
	}
}

func TestGlobAndLSCanceledContext(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw, _ := json.Marshal(map[string]any{"pattern": "*"})
	if _, err := NewGlob().Call(ctx, raw, &ToolContext{WorkingDir: dir}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Glob err = %v, want context.Canceled", err)
	}
	rawLS, _ := json.Marshal(map[string]any{})
	if _, err := NewLS().Call(ctx, rawLS, &ToolContext{WorkingDir: dir}); !errors.Is(err, context.Canceled) {
		t.Fatalf("LS err = %v, want context.Canceled", err)
	}
}

// resultLines splits grep output into its data lines, dropping trailing note
// lines, and normalises path separators to slashes.
func resultLines(out string) []string {
	var lines []string
	for _, ln := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if ln == "" || strings.HasPrefix(ln, "... [") {
			continue
		}
		lines = append(lines, filepath.ToSlash(ln))
	}
	return lines
}

func TestGrepOrderedTraversalMatchesSortedPaths(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	for _, f := range []string{"a.txt", filepath.Join("a", "x"), "server.go", filepath.Join("server", "x")} {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("hit\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"a.txt", "a/x", "server.go", "server/x"}

	full := resultLines(run(t, NewGrep(), dir, map[string]any{"pattern": "hit", "head_limit": 0}).Flatten())
	if strings.Join(full, "|") != strings.Join(want, "|") {
		t.Fatalf("full listing = %q, want sorted %q", full, want)
	}

	counts := resultLines(run(t, NewGrep(), dir, map[string]any{"pattern": "hit", "output_mode": "count", "head_limit": 0}).Flatten())
	wantCounts := []string{"a.txt: 1", "a/x: 1", "server.go: 1", "server/x: 1"}
	if strings.Join(counts, "|") != strings.Join(wantCounts, "|") {
		t.Fatalf("count listing = %q, want %q", counts, wantCounts)
	}

	var paged []string
	for offset := 0; offset < len(want); offset++ {
		out := run(t, NewGrep(), dir, map[string]any{"pattern": "hit", "head_limit": 1, "offset": offset}).Flatten()
		got := resultLines(out)
		if len(got) != 1 {
			t.Fatalf("offset=%d returned %q, want one page line", offset, got)
		}
		paged = append(paged, got...)
		hasMore := strings.Contains(out, "more result")
		if offset < len(want)-1 && !hasMore {
			t.Fatalf("offset=%d missing paging hint: %q", offset, out)
		}
		if offset == len(want)-1 && hasMore {
			t.Fatalf("last page should not claim more results: %q", out)
		}
	}
	if strings.Join(paged, "|") != strings.Join(want, "|") {
		t.Fatalf("paged concatenation = %q, want full listing %q", paged, want)
	}
}

func TestGrepOrderedEarlyStopSkipsRemainingFiles(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	for _, n := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("hit\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeSparseTextFile(t, filepath.Join(dir, "z_big.txt"), "hit at start\n", int64(maxGrepFileBytes)+(1<<20))

	page := run(t, NewGrep(), dir, map[string]any{"pattern": "hit", "head_limit": 1}).Flatten()
	if got := resultLines(page); len(got) != 1 || got[0] != "a.txt" {
		t.Fatalf("head_limit=1 page = %q, want [a.txt]", got)
	}
	if strings.Contains(page, "skipped") {
		t.Fatalf("early stop should not visit the later oversize file: %q", page)
	}

	full := run(t, NewGrep(), dir, map[string]any{"pattern": "hit", "head_limit": 0}).Flatten()
	if got := resultLines(full); strings.Join(got, "|") != "a.txt|b.txt|c.txt" {
		t.Fatalf("full listing = %q", got)
	}
	if !strings.Contains(full, "1 file(s) skipped") {
		t.Fatalf("full listing missing skip note: %q", full)
	}
}

func TestGrepDefaultHeadLimitEarlyStop(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	for i := 0; i < 300; i++ {
		name := fmt.Sprintf("f%03d.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("hit\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "hit"}).Flatten()
	if got := resultLines(out); len(got) != 250 {
		t.Fatalf("default head_limit kept %d lines, want 250", len(got))
	}
	if !strings.Contains(out, "results truncated: more result(s) exist") {
		t.Fatalf("missing paging hint: tail=%q", out[max(0, len(out)-160):])
	}
}

func TestGrepContentContextPagingHint(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("a\nMATCH\nb\nc\nMATCH\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, NewGrep(), dir, map[string]any{
		"pattern": "MATCH", "output_mode": "content", "-B": 1, "head_limit": 2,
	}).Flatten()
	lines := resultLines(out)
	if len(lines) != 2 || lines[0] != "f.txt-1-a" || lines[1] != "f.txt:2:MATCH" {
		t.Fatalf("first page = %q, want f.txt-1-a and f.txt:2:MATCH", lines)
	}
	if !strings.Contains(out, "more result(s)") {
		t.Fatalf("missing paging hint: %q", out)
	}
	if strings.Contains(out, "f.txt:5:MATCH") {
		t.Fatalf("second match must be beyond head_limit: %q", out)
	}

	rest := run(t, NewGrep(), dir, map[string]any{
		"pattern": "MATCH", "output_mode": "content", "-B": 1, "head_limit": 0, "offset": 2,
	}).Flatten()
	if !strings.Contains(rest, "f.txt:5:MATCH") {
		t.Fatalf("offset=2 page missing second match: %q", rest)
	}
}

func TestGrepMultilineContentContextPagingHint(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("a\nMATCH\nb\nc\nMATCH\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, NewGrep(), dir, map[string]any{
		"pattern": "MATCH", "multiline": true, "output_mode": "content", "-B": 1, "head_limit": 2,
	}).Flatten()
	lines := resultLines(out)
	if len(lines) != 2 || lines[0] != "f.txt-1-a" || lines[1] != "f.txt:2:MATCH" {
		t.Fatalf("first page = %q, want f.txt-1-a and f.txt:2:MATCH", lines)
	}
	if !strings.Contains(out, "more result(s)") {
		t.Fatalf("missing paging hint: %q", out)
	}
	if strings.Contains(out, "f.txt:5:MATCH") {
		t.Fatalf("second match must be beyond head_limit: %q", out)
	}

	rest := run(t, NewGrep(), dir, map[string]any{
		"pattern": "MATCH", "multiline": true, "output_mode": "content", "-B": 1, "head_limit": 0, "offset": 2,
	}).Flatten()
	if !strings.Contains(rest, "f.txt:5:MATCH") {
		t.Fatalf("offset=2 page missing second match: %q", rest)
	}
}

func TestGrepLongLineMatchesBeyondTruncatedPrefix(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	line := strings.Repeat("a", 2500) + "needle" + strings.Repeat("b", 100)
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	content := run(t, NewGrep(), dir, map[string]any{"pattern": "needle", "output_mode": "content"}).Flatten()
	if !strings.Contains(content, "f.txt:1:"+strings.Repeat("a", 100)) {
		t.Fatalf("missing displayed prefix: %q", content[:min(len(content), 80)])
	}
	if !strings.Contains(content, "… [line truncated]") {
		t.Fatalf("missing truncation marker: len=%d", len(content))
	}
	if strings.Contains(content, "needle") {
		t.Fatalf("displayed line should be cut before the match: len=%d", len(content))
	}
	if len(content) > maxGrepLineBytes+200 {
		t.Fatalf("output not bounded: len=%d", len(content))
	}

	countOut := strings.TrimSpace(run(t, NewGrep(), dir, map[string]any{"pattern": "needle", "output_mode": "count"}).Flatten())
	if countOut != "f.txt: 1" {
		t.Fatalf("count mode = %q, want %q", countOut, "f.txt: 1")
	}
	filesOut := strings.TrimSpace(run(t, NewGrep(), dir, map[string]any{"pattern": "needle"}).Flatten())
	if filesOut != "f.txt" {
		t.Fatalf("files_with_matches = %q, want f.txt", filesOut)
	}
}

func TestGrepLongLineAnchorsAndBoundarySpan(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	a := strings.Repeat("a", maxGrepLineBytes)
	line := strings.Repeat("a", maxGrepLineBytes) + "tailXYZ"
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := func(pat string) string {
		return strings.TrimSpace(run(t, NewGrep(), dir, map[string]any{"pattern": pat}).Flatten())
	}
	if got := files(a + "tail"); got != "f.txt" {
		t.Fatalf("pattern spanning truncation boundary %q = %q, want f.txt", a+"tail", got)
	}
	if got := files("^" + a + "tailXYZ$"); got != "f.txt" {
		t.Fatalf("anchored full-line pattern = %q, want f.txt", got)
	}
	if got := files("^" + a + "$"); got != "No matches found" {
		t.Fatalf("prefix-only end anchor must not match full line: %q", got)
	}
	if got := files(a + "WO"); got != "No matches found" {
		t.Fatalf("non-matching boundary-spanning pattern = %q, want no matches", got)
	}
}

func runGrepWithLargeOutput(t *testing.T, dir string, in map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(in)
	res, err := NewGrep().Call(context.Background(), raw, &ToolContext{WorkingDir: dir, MaxOutputChars: 1 << 30})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	return res.Flatten()
}

func TestGrepHeadLimitZeroSingleFileBudget(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	const lineCount = 6000
	line := "needle " + strings.Repeat("a", 1493) + "\n"
	var b strings.Builder
	b.Grow(len(line)*lineCount + 64)
	for i := 0; i < lineCount; i++ {
		b.WriteString(line)
	}
	b.WriteString("needle TAIL_SENTINEL\n")
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runGrepWithLargeOutput(t, dir, map[string]any{
		"pattern": "needle", "output_mode": "content", "head_limit": 0,
	})
	if !strings.Contains(out, "... [output truncated: exceeded 8 MiB] ...") {
		t.Fatalf("missing output budget note: tail=%q", out[max(0, len(out)-200):])
	}
	if strings.Contains(out, "TAIL_SENTINEL") {
		t.Fatal("matches after the output budget must be omitted")
	}
	if len(out) > maxGrepOutputBytes+(1<<10) {
		t.Fatalf("output exceeded budget: %d bytes", len(out))
	}
	if len(out) < maxGrepOutputBytes/2 {
		t.Fatalf("output stopped at %d bytes, far below the budget", len(out))
	}
}

func TestGrepHeadLimitZeroFilesBudget(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	line := "needle " + strings.Repeat("b", 893) + "\n"
	content := strings.Repeat(line, 1000)
	for i := 0; i < 10; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d.txt", i)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "z_sentinel.txt"), []byte("needle TAIL_SENTINEL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runGrepWithLargeOutput(t, dir, map[string]any{
		"pattern": "needle", "output_mode": "content", "head_limit": 0,
	})
	if !strings.Contains(out, "... [output truncated: exceeded 8 MiB] ...") {
		t.Fatalf("missing output budget note: tail=%q", out[max(0, len(out)-200):])
	}
	if strings.Contains(out, "z_sentinel.txt") || strings.Contains(out, "TAIL_SENTINEL") {
		t.Fatal("files after the output budget must be omitted")
	}
	if !strings.Contains(out, "f00.txt:1:needle") {
		t.Fatalf("missing initial match: %q", out[:min(len(out), 120)])
	}
	if len(out) > maxGrepOutputBytes+(1<<10) {
		t.Fatalf("output exceeded budget: %d bytes", len(out))
	}
	if len(out) < maxGrepOutputBytes/2 {
		t.Fatalf("output stopped at %d bytes, far below the budget", len(out))
	}
}

func TestGrepHeadLimitZeroSmallOutput(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("needle one\nneedle two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("needle three\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "needle", "output_mode": "content", "head_limit": 0}).Flatten()
	want := "a.txt:1:needle one\na.txt:2:needle two\nb.txt:1:needle three\n"
	if out != want {
		t.Fatalf("head_limit=0 small output = %q, want %q", out, want)
	}
	if strings.Contains(out, "truncated") || strings.Contains(out, "more result") {
		t.Fatalf("small output should not carry truncation notes: %q", out)
	}
}

func TestGlobTruncationKeepsNewest(t *testing.T) {
	dir := t.TempDir()
	base := time.Unix(1700000000, 0).UTC()
	newest := make([]string, 0, maxGlobResults)
	newest = append(newest, "a0000.txt")
	for i := 1; i < maxGlobResults-1; i++ {
		newest = append(newest, fmt.Sprintf("a%04d.txt", i))
	}
	// This newest match sorts lexically after the oldest z0000..z0004 files, so
	// stopping the walk at maxGlobResults would drop it and keep an older one.
	newest = append(newest, "z_newest.txt")
	for i, name := range newest {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		mod := base.Add(time.Duration(len(newest)-i+10) * time.Second)
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	const oldestCount = 5
	oldest := make([]string, oldestCount)
	for i := 0; i < oldestCount; i++ {
		name := fmt.Sprintf("z%04d.txt", i)
		oldest[i] = name
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		mod := base.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(map[string]any{"pattern": "*.txt"})
	res, err := NewGlob().Call(context.Background(), raw, &ToolContext{WorkingDir: dir, MaxOutputChars: 1 << 20})
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	out := res.Flatten()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != maxGlobResults+1 {
		t.Fatalf("expected %d paths + 1 note line, got %d", maxGlobResults, len(lines))
	}
	for i, name := range newest {
		if got := filepath.Base(lines[i]); got != name {
			t.Fatalf("result %d = %q, want %q", i, lines[i], name)
		}
	}
	note := lines[len(lines)-1]
	if !strings.Contains(note, "truncated") || !strings.Contains(note, fmt.Sprintf("showing first %d", maxGlobResults)) {
		t.Fatalf("missing truncation note: %q", note)
	}
	for _, name := range oldest {
		if strings.Contains(out, name) {
			t.Fatalf("oldest file %q must be excluded", name)
		}
	}
}
