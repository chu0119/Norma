package tool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxRipgrepStdoutBytes caps how much rg stdout is read into memory.
const maxRipgrepStdoutBytes = maxGrepOutputBytes

// maxRipgrepLineOverhead charges a per-line fixed cost (slice element, string
// header and allocator rounding) against the stdout budget so many short lines
// cannot grow heap usage far past maxRipgrepStdoutBytes.
const maxRipgrepLineOverhead = 24

// Ripgrep integration: the Grep tool prefers the ripgrep binary when available
// (faster, .gitignore-aware, full ripgrep syntax) and falls back to the pure-Go
// implementation otherwise. Resolution runs once:
//
//  1. an `rg` already on PATH is used as-is;
//  2. otherwise a best-effort `npm install -g @vscode/ripgrep` runs (npm is
//     assumed present) and the installed binary is located;
//  3. on any failure — no npm, install error, binary not found — the pure-Go
//     grep is used, so search always works.
//
// Env controls:
//   - NORMA_DISABLE_RIPGREP=1     force the pure-Go implementation (also used by tests)
//   - NORMA_RIPGREP_NO_INSTALL=1  use an existing rg but never auto-install

var (
	rgMu        sync.Mutex
	rgDone      bool
	rgPath      string
	rgResolving chan struct{}
)

// RipgrepPath returns the resolved ripgrep binary path, or "" when the pure-Go
// grep should be used. The heavy resolution (detect + optional npm install) runs
// at most once per process.
func RipgrepPath() string {
	p, _ := ripgrepPath(context.Background())
	return p
}

// ripgrepPath resolves the rg path, allowing callers with a context to cancel
// a slow npm auto-install. The resolution itself runs without holding rgMu so
// other callers and cancellations are not serialized behind it.
func ripgrepPath(ctx context.Context) (string, error) {
	if os.Getenv("NORMA_DISABLE_RIPGREP") != "" {
		return "", nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		rgMu.Lock()
		if rgDone {
			p := rgPath
			rgMu.Unlock()
			return p, nil
		}
		if wait := rgResolving; wait != nil {
			rgMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		wait := make(chan struct{})
		rgResolving = wait
		rgMu.Unlock()

		p := resolveRipgrep(ctx)

		rgMu.Lock()
		if p != "" || ctx.Err() == nil {
			rgPath = p
			rgDone = true
		}
		if rgResolving == wait {
			rgResolving = nil
		}
		close(wait)
		done, resolved := rgDone, rgPath
		rgMu.Unlock()
		if done {
			return resolved, nil
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
}

// EnsureRipgrep warms ripgrep resolution so the cost (including a possible npm
// install) is paid at startup rather than on the first Grep call. Hosts may call
// it once at boot. Returns the resolved path ("" = Go fallback).
func EnsureRipgrep() string { return RipgrepPath() }

func resolveRipgrep(ctx context.Context) string {
	if err := ctx.Err(); err != nil {
		return ""
	}
	if p, err := exec.LookPath("rg"); err == nil {
		return p
	}
	if os.Getenv("NORMA_RIPGREP_NO_INSTALL") != "" {
		return ""
	}
	return installRipgrepViaNpm(ctx)
}

func installRipgrepViaNpm(ctx context.Context) string {
	if _, err := exec.LookPath("npm"); err != nil {
		return "" // no npm → Go fallback
	}
	cmd := exec.CommandContext(ctx, "npm", "install", "-g", "@vscode/ripgrep")
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return ""
	}
	if err := ctx.Err(); err != nil {
		return ""
	}
	if p, err := exec.LookPath("rg"); err == nil {
		return p
	}
	return npmGlobalRipgrep(ctx)
}

// npmGlobalRipgrep locates the rg binary vendored by @vscode/ripgrep in the npm
// global root (it exposes no `rg` command, so we resolve the path directly).
func npmGlobalRipgrep(ctx context.Context) string {
	cmd := exec.CommandContext(ctx, "npm", "root", "-g")
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	name := "rg"
	if runtime.GOOS == "windows" {
		name = "rg.exe"
	}
	p := filepath.Join(strings.TrimSpace(string(out)), "@vscode", "ripgrep", "bin", name)
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	return ""
}

// ripgrepReq carries the parsed Grep parameters for the ripgrep backend.
type ripgrepReq struct {
	pattern, glob, typ, mode         string
	ignoreCase, multiline, showLines bool
	before, after                    int
	root                             string
	headLimit                        *int
	offset                           int
	skipAudit                        bool
	contextNote                      string
}

// countOversizeGrepFiles mirrors the Go backend's size gate so the rg path can
// report the same skipped-file notice when --max-filesize omits large files.
func countOversizeGrepFiles(ctx context.Context, root, glob, typ string, limit int64) (int, error) {
	typeGlobs := rgTypeGlobs(typ)
	count := 0
	err := walkGrepOrdered(ctx, root, func(p string) error {
		base := filepath.Base(p)
		if glob != "" {
			if ok, _ := filepath.Match(glob, base); !ok {
				return nil
			}
		}
		if len(typeGlobs) > 0 && !matchAnyGlob(typeGlobs, base) {
			return nil
		}
		if size, isRegular, err := statRegularFile(p); err == nil && isRegular && size > limit {
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// normalizeRipgrepCountLine converts rg's count format ("path:N") to the Go
// backend's format ("path: N") so mode=count output is backend-independent.
func normalizeRipgrepCountLine(line string) string {
	i := strings.LastIndexByte(line, ':')
	if i <= 0 || i == len(line)-1 {
		return line
	}
	for _, c := range line[i+1:] {
		if c < '0' || c > '9' {
			return line
		}
	}
	return line[:i] + ": " + line[i+1:]
}

// runWithRipgrep runs the query through the rg binary and formats the result.
// Returns ok=false when rg failed for a real reason (not "no matches") or the
// context was cancelled, so the caller can fall back to the Go implementation.
func runWithRipgrep(ctx context.Context, rg string, r ripgrepReq, tc *ToolContext) (Result, bool) {
	fileLimit := int64(maxGrepFileBytes)
	if r.multiline {
		fileLimit = maxGrepMultilineFileBytes
	}
	args := []string{"--color", "never", "--sort", "path", "--max-filesize", strconv.FormatInt(fileLimit, 10)}
	if r.ignoreCase {
		args = append(args, "-i")
	}
	if r.multiline {
		args = append(args, "-U", "--multiline-dotall")
	}
	switch r.mode {
	case "files_with_matches":
		args = append(args, "-l")
	case "count":
		args = append(args, "-c")
	default: // content
		args = append(args, "--no-heading")
		if r.showLines {
			args = append(args, "-n")
		}
		if r.before > 0 {
			args = append(args, "-B", strconv.Itoa(r.before))
		}
		if r.after > 0 {
			args = append(args, "-A", strconv.Itoa(r.after))
		}
	}
	if r.glob != "" {
		args = append(args, "--glob", r.glob)
	}
	if r.typ != "" {
		if _, known := rgFileTypes[strings.ToLower(r.typ)]; known {
			args = append(args, "--type", r.typ)
		} else {
			args = append(args, "--glob", "*."+r.typ) // unknown type → extension glob
		}
	}
	// Run inside root so printed paths are root-relative (matching the Go impl).
	dir, target := r.root, "."
	rootIsDir := false
	if st, err := os.Stat(r.root); err == nil {
		if st.IsDir() {
			rootIsDir = true
		} else {
			// --max-filesize does not apply to an explicit file argument, so apply
			// the same gate as the Go backend here; falling back produces the same
			// skip/error messages.
			if !st.Mode().IsRegular() || st.Size() > fileLimit {
				return Result{}, false
			}
			dir, target = filepath.Dir(r.root), filepath.Base(r.root)
			// Explicit single-file targets otherwise omit the filename prefix,
			// unlike the Go backend and directory searches.
			args = append(args, "--with-filename")
		}
	}
	// `-e pattern --` keeps a pattern/path starting with '-' from being read as a flag.
	args = append(args, "-e", r.pattern, "--", target)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, rg, args...)
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, false
	}
	if err := cmd.Start(); err != nil {
		return Result{}, false
	}
	// Closing our read end lets a blocked read return when ctx is cancelled,
	// even if a wrapper script or shim keeps stdout open in a grandchild.
	stopClose := context.AfterFunc(runCtx, func() { _ = stdout.Close() })
	defer stopClose()

	headLimit := 250
	if r.headLimit != nil {
		headLimit = *r.headLimit
	}
	lineCap := -1
	if headLimit > 0 {
		lineCap = pageBudget(headLimit, r.offset)
	}
	cur := newLineCursor(stdout, maxGrepLineBytes)
	var lines []string
	totalBytes := 0
	earlyStop := false
	budgetExceeded := false
	for {
		line, truncated, eof, err := cur.next(runCtx)
		if err != nil {
			break
		}
		if eof {
			break
		}
		if truncated {
			line += "… [line truncated]"
		}
		if r.mode == "count" {
			line = normalizeRipgrepCountLine(line)
		}
		lineBytes := len(line) + 1 + maxRipgrepLineOverhead
		if totalBytes+lineBytes > maxRipgrepStdoutBytes {
			budgetExceeded = true
			cancel()
			break
		}
		totalBytes += lineBytes
		lines = append(lines, line)
		if lineCap > 0 && len(lines) >= lineCap {
			earlyStop = true
			cancel()
			break
		}
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return Result{}, false
	}
	noMatches := false
	if !earlyStop && !budgetExceeded && waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) && ee.ExitCode() == 1 {
			noMatches = true // rg exit 1 = no matches
		} else {
			return Result{}, false // real failure → Go fallback
		}
	}
	if len(lines) == 0 && !budgetExceeded {
		noMatches = true
	}
	skipNote := ""
	if r.skipAudit && rootIsDir {
		if n, aerr := countOversizeGrepFiles(ctx, r.root, r.glob, r.typ, fileLimit); aerr == nil && n > 0 {
			skipNote = fmt.Sprintf("... [%d file(s) skipped: larger than %d MiB] ...\n", n, fileLimit>>20)
		} else if aerr != nil && ctx.Err() != nil {
			return Result{}, false
		}
	}
	notes := skipNote + r.contextNote
	if noMatches {
		if notes == "" {
			return Text("No matches found"), true
		}
		return Text(Capture(tc, "No matches found\n"+notes)), true
	}
	kept, more := applyHeadOffset(lines, headLimit, r.offset)
	res := strings.Join(kept, "\n")
	if len(kept) > 0 {
		res += "\n"
	}
	if more > 0 {
		if earlyStop || budgetExceeded {
			res += fmt.Sprintf("... [results truncated: more result(s) exist — page with offset=%d, or head_limit=0 for all] ...\n", r.offset+len(kept))
		} else {
			res += fmt.Sprintf("... [%d more result(s) — page with offset=%d, or head_limit=0 for all] ...\n", more, r.offset+len(kept))
		}
	}
	if budgetExceeded {
		res += fmt.Sprintf("... [output truncated: exceeded %d MiB] ...\n", maxRipgrepStdoutBytes>>20)
	}
	res += notes
	return Text(Capture(tc, res)), true
}
