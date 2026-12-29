package tool

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeFakeRG(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// ripgrepState returns the cached ripgrep resolution state under the lock.
func ripgrepState() (path string, done bool) {
	rgMu.Lock()
	defer rgMu.Unlock()
	return rgPath, rgDone
}

// withRipgrepPath overrides the resolved ripgrep path for the duration of the
// test and restores the exact previous resolution state on cleanup.
func withRipgrepPath(t *testing.T, path string) {
	t.Helper()
	rgMu.Lock()
	prevPath, prevDone := rgPath, rgDone
	rgPath, rgDone = path, true
	rgMu.Unlock()
	t.Cleanup(func() {
		rgMu.Lock()
		rgPath, rgDone = prevPath, prevDone
		rgMu.Unlock()
	})
}

func TestRipgrepEarlyStopKillsProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	dir := t.TempDir()
	scriptDir := t.TempDir()
	marker := filepath.Join(scriptDir, "marker")
	body := "i=0\n" +
		"while [ $i -lt 200000 ]; do\n" +
		"  echo 'f.txt:1:match'\n" +
		"  i=$((i+1))\n" +
		"done\n" +
		"touch '" + marker + "'\n"
	rg := writeFakeRG(t, scriptDir, "rg-slow", body)

	headLimit := 2
	start := time.Now()
	res, ok := runWithRipgrep(context.Background(), rg, ripgrepReq{
		pattern: "match", mode: "content", showLines: true, root: dir, headLimit: &headLimit,
	}, &ToolContext{WorkingDir: dir})
	elapsed := time.Since(start)
	if !ok {
		t.Fatalf("runWithRipgrep ok=false: %q", res.Flatten())
	}
	out := res.Flatten()
	if strings.Count(out, "f.txt:1:match") != 2 {
		t.Fatalf("expected 2 kept lines, got %q", out)
	}
	if !strings.Contains(out, "more result") {
		t.Fatalf("missing paging hint: %q", out)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("early stop took %v", elapsed)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("marker exists: rg script was not killed early")
	}
}

func TestRipgrepFailureReturnsFallbackSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	dir := t.TempDir()
	rg := writeFakeRG(t, t.TempDir(), "rg-fail", "exit 2\n")
	if res, ok := runWithRipgrep(context.Background(), rg, ripgrepReq{pattern: "x", mode: "content", root: dir}, &ToolContext{WorkingDir: dir}); ok {
		t.Fatalf("exit 2 should signal fallback, got %q", res.Flatten())
	}
}

func TestRipgrepExitOneMeansNoMatches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	dir := t.TempDir()
	rg := writeFakeRG(t, t.TempDir(), "rg-one", "exit 1\n")
	res, ok := runWithRipgrep(context.Background(), rg, ripgrepReq{pattern: "x", mode: "content", root: dir}, &ToolContext{WorkingDir: dir})
	if !ok || !strings.Contains(res.Flatten(), "No matches found") {
		t.Fatalf("exit 1: ok=%v out=%q", ok, res.Flatten())
	}
}

func TestRipgrepCanceledContext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	dir := t.TempDir()
	rg := writeFakeRG(t, t.TempDir(), "rg-sleep", "exec sleep 5\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, ok := runWithRipgrep(ctx, rg, ripgrepReq{pattern: "x", mode: "content", root: dir}, &ToolContext{WorkingDir: dir})
	elapsed := time.Since(start)
	if ok {
		t.Fatal("canceled ctx must return ok=false")
	}
	if elapsed > 4*time.Second {
		t.Fatalf("canceled run took %v", elapsed)
	}
}

func TestGrepFallsBackWhenRipgrepFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := writeFakeRG(t, t.TempDir(), "rg-fail", "exit 2\n")
	withRipgrepPath(t, fake)

	out := run(t, NewGrep(), dir, map[string]any{"pattern": "work", "output_mode": "content"}).Flatten()
	if !strings.Contains(out, "a.txt:1:work") {
		t.Fatalf("expected Go fallback results, got %q", out)
	}
}

func TestWithRipgrepPathRestoresState(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	beforePath, beforeDone := ripgrepState()
	t.Run("override", func(t *testing.T) {
		withRipgrepPath(t, "/fake/rg")
		if got := RipgrepPath(); got != "/fake/rg" {
			t.Fatalf("RipgrepPath() = %q, want override", got)
		}
	})
	afterPath, afterDone := ripgrepState()
	if beforePath != afterPath || beforeDone != afterDone {
		t.Fatalf("state leaked: before=(%q,%v) after=(%q,%v)", beforePath, beforeDone, afterPath, afterDone)
	}
}

func TestRipgrepSkipsOversizeSingleFileRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	dir := t.TempDir()
	big := filepath.Join(dir, "big.txt")
	writeSparseTextFile(t, big, "needle at start\n", int64(maxGrepFileBytes)+(1<<20))
	scriptDir := t.TempDir()
	marker := filepath.Join(scriptDir, "ran")
	fake := writeFakeRG(t, scriptDir, "rg-oversize", "touch '"+marker+"'\necho 'big.txt:1:needle'\n")
	withRipgrepPath(t, fake)

	if _, ok := runWithRipgrep(context.Background(), fake, ripgrepReq{
		pattern: "needle", mode: "content", showLines: true, root: big,
	}, &ToolContext{WorkingDir: dir}); ok {
		t.Fatal("oversize single-file root must not run through rg")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("fake rg was launched for an oversize single-file root")
	}

	out := run(t, NewGrep(), dir, map[string]any{"pattern": "needle", "path": "big.txt"}).Flatten()
	if !strings.Contains(out, "No matches found") || !strings.Contains(out, "1 file(s) skipped") || !strings.Contains(out, "16 MiB") {
		t.Fatalf("expected Go skip message, got %q", out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("fake rg was launched during Go fallback")
	}
}

func TestRipgrepAllowsSmallSingleFileRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := writeFakeRG(t, t.TempDir(), "rg-small",
		"found=0\n"+
			"for a in \"$@\"; do\n"+
			"  if [ \"$a\" = \"--with-filename\" ]; then found=1; fi\n"+
			"done\n"+
			"if [ \"$found\" != \"1\" ]; then exit 2; fi\n"+
			"echo 'small.txt:1:fake-hit'\n")
	withRipgrepPath(t, fake)

	out := run(t, NewGrep(), dir, map[string]any{"pattern": "work", "path": "small.txt", "output_mode": "content"}).Flatten()
	if !strings.Contains(out, "small.txt:1:fake-hit") {
		t.Fatalf("small single file should go through rg with filename prefix, got %q", out)
	}
}

func TestRipgrepDefaultHeadLimitEarlyStops(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	dir := t.TempDir()
	scriptDir := t.TempDir()
	marker := filepath.Join(scriptDir, "marker")
	body := "i=0\n" +
		"while [ $i -lt 200000 ]; do\n" +
		"  echo 'f.txt:1:match'\n" +
		"  i=$((i+1))\n" +
		"done\n" +
		"touch '" + marker + "'\n"
	rg := writeFakeRG(t, scriptDir, "rg-default", body)

	start := time.Now()
	res, ok := runWithRipgrep(context.Background(), rg, ripgrepReq{
		pattern: "match", mode: "content", showLines: true, root: dir,
	}, &ToolContext{WorkingDir: dir, MaxOutputChars: 1 << 20})
	elapsed := time.Since(start)
	if !ok {
		t.Fatalf("runWithRipgrep ok=false: %q", res.Flatten())
	}
	out := res.Flatten()
	if strings.Count(out, "f.txt:1:match") != 250 {
		t.Fatalf("expected 250 kept lines, got %d", strings.Count(out, "f.txt:1:match"))
	}
	if !strings.Contains(out, "results truncated: more result(s) exist") {
		t.Fatalf("missing paging hint: %q", out)
	}
	if strings.Contains(out, "exceeded 8 MiB") {
		t.Fatalf("default head_limit should not hit the stdout budget: %q", out)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("default head_limit early stop took %v", elapsed)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("marker exists: rg script was not killed early")
	}
}

func TestRipgrepHeadLimitZeroReadsUntilBudget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	if _, err := exec.LookPath("yes"); err != nil {
		t.Skip("yes not available")
	}
	dir := t.TempDir()
	rg := writeFakeRG(t, t.TempDir(), "rg-yes", "exec yes 'f.txt:1:match'\n")
	zero := 0
	start := time.Now()
	res, ok := runWithRipgrep(context.Background(), rg, ripgrepReq{
		pattern: "match", mode: "content", showLines: true, root: dir, headLimit: &zero,
	}, &ToolContext{WorkingDir: dir, MaxOutputChars: 1 << 30})
	elapsed := time.Since(start)
	if !ok {
		t.Fatalf("runWithRipgrep ok=false: %q", res.Flatten())
	}
	out := res.Flatten()
	if !strings.Contains(out, "output truncated: exceeded 8 MiB") {
		t.Fatalf("head_limit=0 should read until the stdout budget, tail=%q", out[max(0, len(out)-200):])
	}
	if strings.Contains(out, "more result") {
		t.Fatal("head_limit=0 must stay unlimited")
	}
	if elapsed > 15*time.Second {
		t.Fatalf("budget-bounded read took %v", elapsed)
	}
}

func TestRipgrepHeadLimitZeroNotCappedAtDefault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	dir := t.TempDir()
	body := "i=0\n" +
		"while [ $i -lt 300 ]; do\n" +
		"  echo 'f.txt:1:match'\n" +
		"  i=$((i+1))\n" +
		"done\n"
	rg := writeFakeRG(t, t.TempDir(), "rg-300", body)
	zero := 0
	res, ok := runWithRipgrep(context.Background(), rg, ripgrepReq{
		pattern: "match", mode: "content", showLines: true, root: dir, headLimit: &zero,
	}, &ToolContext{WorkingDir: dir, MaxOutputChars: 1 << 20})
	if !ok {
		t.Fatalf("runWithRipgrep ok=false: %q", res.Flatten())
	}
	out := res.Flatten()
	if n := strings.Count(out, "f.txt:1:match"); n != 300 {
		t.Fatalf("head_limit=0 kept %d lines, want 300", n)
	}
	if strings.Contains(out, "more result") {
		t.Fatalf("unexpected paging hint: %q", out)
	}
}

func TestRipgrepExplicitHeadLimitWithOffset(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	dir := t.TempDir()
	body := "i=1\n" +
		"while [ $i -le 10 ]; do\n" +
		"  echo \"f.txt:$i:match\"\n" +
		"  i=$((i+1))\n" +
		"done\n"
	rg := writeFakeRG(t, t.TempDir(), "rg-offset", body)
	limit := 3
	res, ok := runWithRipgrep(context.Background(), rg, ripgrepReq{
		pattern: "match", mode: "content", showLines: true, root: dir, headLimit: &limit, offset: 1,
	}, &ToolContext{WorkingDir: dir})
	if !ok {
		t.Fatalf("runWithRipgrep ok=false: %q", res.Flatten())
	}
	out := res.Flatten()
	for _, want := range []string{"f.txt:2:match", "f.txt:3:match", "f.txt:4:match", "results truncated: more result(s) exist", "offset=4"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q: %q", want, out)
		}
	}
	for _, bad := range []string{"f.txt:1:match", "f.txt:5:match"} {
		if strings.Contains(out, bad) {
			t.Fatalf("output leaked %q: %q", bad, out)
		}
	}
}

func TestRipgrepCancelsWhileWrapperHoldsStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	dir := t.TempDir()
	rg := writeFakeRG(t, t.TempDir(), "rg-wrapper", "sleep 5 &\nwait\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	done := make(chan bool, 1)
	go func() {
		_, ok := runWithRipgrep(ctx, rg, ripgrepReq{pattern: "x", mode: "content", root: dir}, &ToolContext{WorkingDir: dir})
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("canceled run must return ok=false")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("runWithRipgrep hung after cancel while wrapper child held stdout")
	}
}

func TestRipgrepPassesSortPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	body := "printf '%s\\n' \"$@\" > '" + argsFile + "'\n" +
		"echo 'f.txt:1:match'\n"
	rg := writeFakeRG(t, t.TempDir(), "rg-args", body)
	res, ok := runWithRipgrep(context.Background(), rg, ripgrepReq{
		pattern: "match", mode: "content", showLines: true, root: dir,
	}, &ToolContext{WorkingDir: dir})
	if !ok {
		t.Fatalf("runWithRipgrep ok=false: %q", res.Flatten())
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	if !strings.Contains(string(args), "--sort\npath\n") {
		t.Fatalf("rg args missing deterministic --sort path: %q", args)
	}
}

func TestRipgrepReportsOversizeSkippedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	dir := t.TempDir()
	writeSparseTextFile(t, filepath.Join(dir, "big.txt"), "needle at start\n", int64(maxGrepFileBytes)+(1<<20))
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), []byte("needle here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := writeFakeRG(t, t.TempDir(), "rg-match", "echo 'small.txt:1:needle'\n")
	withRipgrepPath(t, fake)
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "needle", "output_mode": "content"}).Flatten()
	if !strings.Contains(out, "small.txt:1:needle") || !strings.Contains(out, "1 file(s) skipped: larger than 16 MiB") {
		t.Fatalf("rg output missing matches or skipped-file note: %q", out)
	}
}

func TestRipgrepNoMatchesStillReportsSkippedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	dir := t.TempDir()
	writeSparseTextFile(t, filepath.Join(dir, "big.txt"), "needle at start\n", int64(maxGrepFileBytes)+(1<<20))
	fake := writeFakeRG(t, t.TempDir(), "rg-nomatch", "exit 1\n")
	withRipgrepPath(t, fake)
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "needle", "output_mode": "content"}).Flatten()
	if !strings.Contains(out, "No matches found") || !strings.Contains(out, "1 file(s) skipped: larger than 16 MiB") {
		t.Fatalf("rg no-match output missing skipped-file note: %q", out)
	}
}

func TestRipgrepNormalizesCountFormat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	dir := t.TempDir()
	fake := writeFakeRG(t, t.TempDir(), "rg-count", "echo 'f.txt:2'\n")
	withRipgrepPath(t, fake)
	out := strings.TrimSpace(run(t, NewGrep(), dir, map[string]any{"pattern": "needle", "output_mode": "count"}).Flatten())
	if out != "f.txt: 2" {
		t.Fatalf("rg count output = %q, want %q", out, "f.txt: 2")
	}
}

func TestRipgrepContextClampNote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rg shell script requires a unix shell")
	}
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	dir := t.TempDir()
	fake := writeFakeRG(t, t.TempDir(), "rg-ctx", "echo 'f.txt:25:MATCH'\n")
	withRipgrepPath(t, fake)
	out := run(t, NewGrep(), dir, map[string]any{"pattern": "MATCH", "output_mode": "content", "-C": 50}).Flatten()
	if !strings.Contains(out, "f.txt:25:MATCH") || !strings.Contains(out, "context lines clamped to 10") {
		t.Fatalf("rg context output missing clamp note: %q", out)
	}
}
