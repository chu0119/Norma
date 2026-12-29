package tool

import (
	"bytes"
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var skipDirs = map[string]bool{".git": true, "node_modules": true, "vendor": true}

// NewGlob builds the Glob tool: find files by pattern, newest first.
func NewGlob() CoreTool {
	return Build(Spec{
		Name:        "Glob",
		Description: "Finds files whose path matches a glob pattern (supports ** for any depth, e.g. \"**/*.go\"). Returns paths sorted by modification time, newest first.",
		Prompt:      "Use this instead of `find`. The pattern matches paths relative to the search directory.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Glob pattern, e.g. src/**/*.go"},
				"path":    map[string]any{"type": "string", "description": "Directory to search (default working dir)."},
			},
			"required": []any{"pattern"},
		},
		ReadOnly:    always,
		Concurrent:  always,
		Permissions: allowReadOnly,
		Run:         runGlob,
	})
}

func runGlob(ctx context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	var in struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{}, err
	}
	root := tc.WorkingDir
	if in.Path != "" {
		root = resolvePath(tc, in.Path)
	}
	if root == "" {
		root = "."
	}
	var matches globMatchHeap
	truncated := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			rel = p
		}
		if matchGlob(in.Pattern, rel) {
			var mod int64
			if info, e := d.Info(); e == nil {
				mod = info.ModTime().UnixNano()
			}
			m := globMatch{p, mod}
			if len(matches) < maxGlobResults {
				heap.Push(&matches, m)
				return nil
			}
			truncated = true
			if m.newerThan(matches[0]) {
				matches[0] = m
				heap.Fix(&matches, 0)
			}
		}
		return nil
	})
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].newerThan(matches[j]) })
	if len(matches) > maxGlobResults {
		matches = matches[:maxGlobResults]
	}
	if len(matches) == 0 {
		return Text("No files found"), nil
	}
	var b strings.Builder
	for _, m := range matches {
		b.WriteString(m.path)
		b.WriteByte('\n')
	}
	if truncated {
		fmt.Fprintf(&b, "... [results truncated: showing first %d matches; refine the pattern for fewer results] ...\n", maxGlobResults)
	}
	return Text(Capture(tc, b.String())), nil
}

type globMatch struct {
	path string
	mod  int64
}

func (m globMatch) newerThan(o globMatch) bool {
	if m.mod != o.mod {
		return m.mod > o.mod
	}
	return m.path < o.path
}

// globMatchHeap keeps the newest matches with the worst candidate at the root.
type globMatchHeap []globMatch

func (h globMatchHeap) Len() int           { return len(h) }
func (h globMatchHeap) Less(i, j int) bool { return h[j].newerThan(h[i]) }
func (h globMatchHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *globMatchHeap) Push(x any)        { *h = append(*h, x.(globMatch)) }
func (h *globMatchHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func matchGlob(pattern, path string) bool {
	pattern = filepath.ToSlash(pattern)
	path = filepath.ToSlash(path)
	if !strings.Contains(pattern, "/") {
		if ok, _ := filepath.Match(pattern, filepath.Base(path)); ok {
			return true
		}
	}
	return globSegments(strings.Split(pattern, "/"), strings.Split(path, "/"))
}

func globSegments(pat, name []string) bool {
	if len(pat) == 0 {
		return len(name) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(name); i++ {
			if globSegments(pat[1:], name[i:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	if ok, _ := filepath.Match(pat[0], name[0]); !ok {
		return false
	}
	return globSegments(pat[1:], name[1:])
}

// NewGrep builds the Grep tool: regex content search (RE2).
const grepDescription = "A powerful search tool built on ripgrep\n" +
	"\n" +
	"Usage:\n" +
	"- ALWAYS use Grep for search tasks. NEVER invoke `grep` or `rg` as a Bash command. The Grep tool has been optimized for correct permissions and access.\n" +
	"- Supports full regex syntax (e.g., \"log.*Error\", \"function\\s+\\w+\")\n" +
	"- Filter files with glob parameter (e.g., \"*.js\", \"**/*.tsx\") or type parameter (e.g., \"js\", \"py\", \"rust\")\n" +
	"- Output modes: \"content\" shows matching lines, \"files_with_matches\" shows only file paths (default), \"count\" shows match counts\n" +
	"- Use Agent tool for open-ended searches requiring multiple rounds\n" +
	"- Pattern syntax: Uses ripgrep (not grep) - literal braces need escaping (use `interface\\{\\}` to find `interface{}` in Go code)\n" +
	"- Prefer `head_limit` to avoid large result sets.\n" +
	"- Multiline matching: By default patterns match within single lines only. For cross-line patterns like `struct \\{[\\s\\S]*?field`, use `multiline: true`\n" +
	"- Prefer Grep over terminal rg/grep for codebase search unless you specifically need shell features."

func NewGrep() CoreTool {
	return Build(Spec{
		Name:        "Grep",
		Description: grepDescription,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":     map[string]any{"type": "string", "description": "RE2 regular expression to search for."},
				"path":        map[string]any{"type": "string", "description": "File or directory to search. Defaults to the working directory."},
				"glob":        map[string]any{"type": "string", "description": "Only search files matching this glob, e.g. *.go or *.{ts,tsx}"},
				"type":        map[string]any{"type": "string", "description": "Only search a file type, e.g. go, py, js, ts, rust, java. Unknown types are treated as an extension (type:foo → *.foo)."},
				"output_mode": map[string]any{"type": "string", "description": "files_with_matches (default) | content | count"},
				"-i":          map[string]any{"type": "boolean", "description": "Case-insensitive."},
				"-n":          map[string]any{"type": "boolean", "description": "Show line numbers (content mode). Default true."},
				"-A":          map[string]any{"type": "integer", "description": "Lines of context to show after each match (content mode; clamped to 10)."},
				"-B":          map[string]any{"type": "integer", "description": "Lines of context to show before each match (content mode; clamped to 10)."},
				"-C":          map[string]any{"type": "integer", "description": "Lines of context before and after each match (content mode; clamped to 10)."},
				"multiline":   map[string]any{"type": "boolean", "description": "Multiline mode: . matches newlines and patterns may span lines. Default false."},
				"head_limit":  map[string]any{"type": "integer", "description": "Limit output to the first N results (lines/files/counts). Default 250; pass 0 for no result-count limit (output is still capped at about 8 MiB)."},
				"offset":      map[string]any{"type": "integer", "description": "Skip the first N results before applying head_limit (paging). Default 0."},
			},
			"required": []any{"pattern"},
		},
		ReadOnly:    always,
		Concurrent:  always,
		Permissions: allowReadOnly,
		Run:         runGrep,
	})
}

func runGrep(ctx context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	var in struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Glob       string `json:"glob"`
		Type       string `json:"type"`
		OutputMode string `json:"output_mode"`
		IgnoreCase bool   `json:"-i"`
		LineNums   *bool  `json:"-n"`
		After      int    `json:"-A"`
		Before     int    `json:"-B"`
		Context    int    `json:"-C"`
		Multiline  bool   `json:"multiline"`
		HeadLimit  *int   `json:"head_limit"`
		Offset     int    `json:"offset"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{}, err
	}
	clampContext := func(n int) int {
		if n < 0 {
			return 0
		}
		if n > maxGrepContextLines {
			return maxGrepContextLines
		}
		return n
	}
	rawBefore, rawAfter := in.Before, in.After
	if in.Context > 0 {
		rawBefore, rawAfter = in.Context, in.Context
	}
	before, after := clampContext(rawBefore), clampContext(rawAfter)
	contextClamped := rawBefore > maxGrepContextLines || rawAfter > maxGrepContextLines
	// RE2 inline flags: (?i) case-insensitive, (?s) dotall for multiline.
	flags := ""
	if in.IgnoreCase {
		flags += "i"
	}
	if in.Multiline {
		flags += "s"
	}
	pat := in.Pattern
	if flags != "" {
		pat = "(?" + flags + ")" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return Errorf(fmt.Sprintf("Error: invalid regex: %v", err)), nil
	}
	root := tc.WorkingDir
	if in.Path != "" {
		root = resolvePath(tc, in.Path)
	}
	if root == "" {
		root = "."
	}
	mode := in.OutputMode
	if mode == "" {
		mode = "files_with_matches"
	}
	showLines := true
	if in.LineNums != nil {
		showLines = *in.LineNums
	}
	headLimit := 250
	if in.HeadLimit != nil {
		headLimit = *in.HeadLimit
	}
	contextNote := ""
	if mode == "content" && contextClamped {
		contextNote = fmt.Sprintf("... [context lines clamped to %d] ...\n", maxGrepContextLines)
	}

	// Prefer the ripgrep binary when available; fall back to the Go walk below.
	rg, rerr := ripgrepPath(ctx)
	if rerr != nil {
		return Result{}, rerr
	}
	if rg != "" {
		if res, ok := runWithRipgrep(ctx, rg, ripgrepReq{
			pattern: in.Pattern, glob: in.Glob, typ: in.Type, mode: mode,
			ignoreCase: in.IgnoreCase, multiline: in.Multiline, showLines: showLines,
			before: before, after: after, root: root, headLimit: in.HeadLimit, offset: in.Offset,
			skipAudit: true, contextNote: contextNote,
		}, tc); ok {
			return res, nil
		}
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
	}

	typeGlobs := rgTypeGlobs(in.Type)
	limit := int64(maxGrepFileBytes)
	limitMiB := 16
	if in.Multiline {
		limit = maxGrepMultilineFileBytes
		limitMiB = 4
	}
	budget := pageBudget(headLimit, in.Offset)
	outBudget := &grepOutputBudget{}
	var results []grepHit
	collected := 0
	skippedLarge := 0
	budgetExceeded := false
	resultsTruncated := false
	scan := func(p, base string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		size, isRegular, err := statRegularFile(p)
		if err != nil || !isRegular {
			return nil
		}
		if size > limit {
			skippedLarge++
			return nil
		}
		remaining := -1
		if budget > 0 {
			remaining = budget - collected
			if remaining <= 0 {
				resultsTruncated = true
				return fs.SkipAll
			}
		}
		maxLines := remaining
		if maxLines > 0 && mode == "content" {
			// Leave room for one full context group plus its "--" separator so a
			// line-budget stop always collects past the page sentinel and
			// applyHeadOffset can report the remaining results.
			const maxInt = int(^uint(0) >> 1)
			extra := before + after + 2
			if maxLines > maxInt-extra {
				maxLines = maxInt
			} else {
				maxLines += extra
			}
		}
		fh, err := scanFile(ctx, p, base, re, mode, showLines, in.Multiline, before, after, maxLines, limit, outBudget)
		if err != nil {
			return err
		}
		if fh != nil {
			if mode != "content" {
				line := fh.path
				if mode == "count" {
					line = fmt.Sprintf("%s: %d", fh.path, fh.count)
				}
				if !outBudget.chargeLine(line) {
					budgetExceeded = true
					return fs.SkipAll
				}
			}
			results = append(results, *fh)
			if mode == "content" {
				collected += len(fh.lines)
			} else {
				collected++
			}
		}
		if outBudget.exceeded || (fh != nil && fh.truncatedByBudget) {
			budgetExceeded = true
			return fs.SkipAll
		}
		if budget > 0 && collected >= budget {
			resultsTruncated = true
			return fs.SkipAll
		}
		return nil
	}
	info, statErr := os.Stat(root)
	if statErr != nil {
		return Errorf(fmt.Sprintf("Error: %v", statErr)), nil
	}
	if info.IsDir() {
		_ = walkGrepOrdered(ctx, root, func(p string) error {
			base := filepath.Base(p)
			if in.Glob != "" {
				if ok, _ := filepath.Match(in.Glob, base); !ok {
					return nil
				}
			}
			if len(typeGlobs) > 0 && !matchAnyGlob(typeGlobs, base) {
				return nil
			}
			return scan(p, root)
		})
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
	} else {
		if err := scan(root, filepath.Dir(root)); err != nil && err != fs.SkipAll {
			return Result{}, err
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
	}
	if len(results) == 0 && !budgetExceeded {
		notes := ""
		if skippedLarge > 0 {
			notes += fmt.Sprintf("... [%d file(s) skipped: larger than %d MiB] ...\n", skippedLarge, limitMiB)
		}
		notes += contextNote
		if notes != "" {
			return Text(Capture(tc, "No matches found\n"+notes)), nil
		}
		return Text("No matches found"), nil
	}
	sort.Slice(results, func(i, j int) bool { return results[i].path < results[j].path })

	// Flatten to output entries per mode, then page with offset + head_limit.
	var lines []string
	switch mode {
	case "content":
		for _, r := range results {
			lines = append(lines, r.lines...)
		}
	case "count":
		for _, r := range results {
			lines = append(lines, fmt.Sprintf("%s: %d", r.path, r.count))
		}
	default: // files_with_matches
		for _, r := range results {
			lines = append(lines, r.path)
		}
	}
	kept, more := applyHeadOffset(lines, headLimit, in.Offset)
	out := strings.Join(kept, "\n")
	if len(kept) > 0 {
		out += "\n"
	}
	if more > 0 {
		if resultsTruncated || budgetExceeded {
			out += fmt.Sprintf("... [results truncated: more result(s) exist — page with offset=%d, or head_limit=0 for all] ...\n", in.Offset+len(kept))
		} else {
			out += fmt.Sprintf("... [%d more result(s) — page with offset=%d, or head_limit=0 for all] ...\n", more, in.Offset+len(kept))
		}
	}
	if skippedLarge > 0 {
		out += fmt.Sprintf("... [%d file(s) skipped: larger than %d MiB] ...\n", skippedLarge, limitMiB)
	}
	if budgetExceeded {
		out += fmt.Sprintf("... [output truncated: exceeded %d MiB] ...\n", maxGrepOutputBytes>>20)
	}
	if contextNote != "" {
		out += contextNote
	}
	return Text(Capture(tc, out)), nil
}

// rgFileTypes maps a ripgrep-style file type to its globs (common subset).
var rgFileTypes = map[string][]string{
	"go":       {"*.go"},
	"py":       {"*.py", "*.pyi"},
	"python":   {"*.py", "*.pyi"},
	"js":       {"*.js", "*.jsx", "*.mjs", "*.cjs", "*.vue"},
	"ts":       {"*.ts", "*.tsx", "*.mts", "*.cts"},
	"rust":     {"*.rs"},
	"java":     {"*.java"},
	"kotlin":   {"*.kt", "*.kts"},
	"c":        {"*.c", "*.h"},
	"cpp":      {"*.cpp", "*.cc", "*.cxx", "*.hpp", "*.hh", "*.hxx", "*.h"},
	"cs":       {"*.cs"},
	"rb":       {"*.rb"},
	"ruby":     {"*.rb"},
	"php":      {"*.php"},
	"swift":    {"*.swift"},
	"sh":       {"*.sh", "*.bash", "*.zsh"},
	"html":     {"*.html", "*.htm"},
	"css":      {"*.css", "*.scss", "*.sass", "*.less"},
	"json":     {"*.json"},
	"yaml":     {"*.yaml", "*.yml"},
	"toml":     {"*.toml"},
	"xml":      {"*.xml"},
	"md":       {"*.md", "*.markdown"},
	"markdown": {"*.md", "*.markdown"},
	"sql":      {"*.sql"},
	"proto":    {"*.proto"},
}

// rgTypeGlobs resolves a type name to its globs; an unknown type falls back to
// treating it as a bare extension (type:foo → *.foo). Empty type → nil.
func rgTypeGlobs(t string) []string {
	if t == "" {
		return nil
	}
	if g, ok := rgFileTypes[strings.ToLower(t)]; ok {
		return g
	}
	return []string{"*." + t}
}

func matchAnyGlob(globs []string, name string) bool {
	for _, g := range globs {
		if ok, _ := filepath.Match(g, name); ok {
			return true
		}
	}
	return false
}

// applyHeadOffset skips the first offset entries then keeps at most limit (0 =
// unlimited). more is the number of entries beyond the kept window.
func applyHeadOffset(lines []string, limit, offset int) (kept []string, more int) {
	if offset > 0 {
		if offset >= len(lines) {
			return nil, 0
		}
		lines = lines[offset:]
	}
	if limit > 0 && len(lines) > limit {
		return lines[:limit], len(lines) - limit
	}
	return lines, 0
}

// pageBudget returns how many output entries to collect to serve one page:
// offset + limit + 1 (the extra entry reveals whether more exist). limit<=0
// means no cap (-1).
func pageBudget(limit, offset int) int {
	if limit <= 0 {
		return -1
	}
	if offset < 0 {
		offset = 0
	}
	const maxInt = int(^uint(0) >> 1)
	if offset > maxInt-limit-1 {
		return maxInt
	}
	return offset + limit + 1
}

// grepOutputBudget bounds the formatted output collected by the Go grep
// backend using the same byte budget and per-line overhead as the rg backend.
type grepOutputBudget struct {
	used     int
	exceeded bool
}

func grepOutputLineBytes(line string) int {
	return len(line) + 1 + maxRipgrepLineOverhead
}

func (b *grepOutputBudget) charge(cost int) bool {
	if b.exceeded || b.used+cost > maxGrepOutputBytes {
		b.exceeded = true
		return false
	}
	b.used += cost
	return true
}

func (b *grepOutputBudget) chargeLine(line string) bool {
	return b.charge(grepOutputLineBytes(line))
}

// grepWalkItem is one entry on the ordered traversal frontier. Directory keys
// carry a trailing separator so that all descendants of a directory sort as a
// contiguous block, matching string order on full relative paths.
type grepWalkItem struct {
	key  string
	rel  string
	path string
	dir  bool
}

type grepWalkHeap []grepWalkItem

func (h grepWalkHeap) Len() int           { return len(h) }
func (h grepWalkHeap) Less(i, j int) bool { return h[i].key < h[j].key }
func (h grepWalkHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *grepWalkHeap) Push(x any)        { *h = append(*h, x.(grepWalkItem)) }
func (h *grepWalkHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// walkGrepOrdered visits entries under root in the lexicographic order of their
// relative path strings (what a full-walk sort by relative path yields), using
// only a frontier-sized heap so early stopping stays bounded. It mirrors
// filepath.WalkDir on skipDirs (including a skipped root), unreadable entries
// and symlinked directories, and stops when visit returns fs.SkipAll.
func walkGrepOrdered(ctx context.Context, root string, visit func(path string) error) error {
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return nil
	}
	if !rootInfo.IsDir() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(root); err != nil && err != fs.SkipAll {
			return err
		}
		return nil
	}
	if skipDirs[filepath.Base(root)] {
		return nil
	}
	sep := string(filepath.Separator)
	h := &grepWalkHeap{{key: "", path: root, dir: true}}
	for h.Len() > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		it := heap.Pop(h).(grepWalkItem)
		if it.dir {
			entries, derr := os.ReadDir(it.path)
			if derr != nil {
				continue
			}
			for _, e := range entries {
				rel := e.Name()
				if it.rel != "" {
					rel = it.rel + sep + e.Name()
				}
				p := filepath.Join(it.path, e.Name())
				if e.IsDir() {
					if skipDirs[e.Name()] {
						continue
					}
					heap.Push(h, grepWalkItem{key: rel + sep, rel: rel, path: p, dir: true})
					continue
				}
				heap.Push(h, grepWalkItem{key: rel, rel: rel, path: p})
			}
			continue
		}
		if verr := visit(it.path); verr != nil {
			if verr == fs.SkipAll {
				return nil
			}
			return verr
		}
	}
	return nil
}

// grepHit holds one file's grep results.
type grepHit struct {
	path              string
	lines             []string
	count             int
	truncatedByBudget bool
}

// scanFile searches one file with bounded memory. err is non-nil only on
// context cancellation; unreadable files are skipped.
func scanFile(ctx context.Context, path, base string, re *regexp.Regexp, mode string, showLines, multiline bool, before, after, maxLines int, limit int64, out *grepOutputBudget) (*grepHit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	rel := path
	if r, e := filepath.Rel(base, path); e == nil {
		rel = r
	}
	if multiline {
		return scanFileMultiline(ctx, f, rel, re, mode, showLines, before, after, maxLines, limit, out)
	}
	prefix := make([]byte, 8000)
	n, rerr := io.ReadFull(f, prefix)
	if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	prefix = prefix[:n]
	if isBinary(prefix) {
		return nil, nil
	}
	remaining := limit - int64(len(prefix))
	if remaining < 0 {
		remaining = 0
	}
	reader := io.MultiReader(bytes.NewReader(prefix), io.LimitReader(f, remaining))
	return scanFileStream(ctx, reader, rel, re, mode, showLines, before, after, maxLines, out)
}

type ringLine struct {
	idx       int
	text      string
	truncated bool
}

func scanFileStream(ctx context.Context, r io.Reader, rel string, re *regexp.Regexp, mode string, showLines bool, before, after, maxLines int, out *grepOutputBudget) (*grepHit, error) {
	cur := newLineCursor(r, maxGrepLineBytes)
	hit := &grepHit{path: rel}
	if mode != "content" {
		isCount := mode == "count"
		matched := 0
		for {
			_, _, isMatch, eof, err := cur.nextWithMatch(ctx, re)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, nil
			}
			if eof {
				break
			}
			if isMatch {
				matched++
				if !isCount {
					break
				}
			}
		}
		if matched == 0 {
			return nil, nil
		}
		hit.count = matched
		return hit, nil
	}

	hasContext := before > 0 || after > 0
	prev := -2
	afterRem := 0
	matched := 0
	idx := -1
	var ring []ringLine
	pushRing := func(i int, text string, trunc bool) {
		if before <= 0 {
			return
		}
		ring = append(ring, ringLine{i, text, trunc})
		if len(ring) > before {
			ring = ring[len(ring)-before:]
		}
	}
	appendLine := func(i int, text string, trunc bool, sep string) bool {
		hasSep := hasContext && prev >= 0 && i != prev+1
		need := 1
		if hasSep {
			need++
		}
		if maxLines > 0 && len(hit.lines)+need > maxLines {
			return false
		}
		if trunc {
			text += "… [line truncated]"
		}
		var line string
		if showLines {
			line = fmt.Sprintf("%s%s%d%s%s", rel, sep, i+1, sep, text)
		} else {
			line = fmt.Sprintf("%s%s%s", rel, sep, text)
		}
		cost := grepOutputLineBytes(line)
		if hasSep {
			cost += grepOutputLineBytes("--")
		}
		if !out.charge(cost) {
			return false
		}
		if hasSep {
			hit.lines = append(hit.lines, "--")
		}
		hit.lines = append(hit.lines, line)
		prev = i
		return true
	}
	for {
		if maxLines > 0 && len(hit.lines) >= maxLines {
			break
		}
		line, truncated, isMatch, eof, err := cur.nextWithMatch(ctx, re)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, nil
		}
		if eof {
			break
		}
		idx++
		if isMatch {
			matched++
			ok := true
			for _, rl := range ring {
				if rl.idx <= prev {
					continue
				}
				if !appendLine(rl.idx, rl.text, rl.truncated, "-") {
					ok = false
					break
				}
			}
			if !ok {
				break
			}
			if !appendLine(idx, line, truncated, ":") {
				break
			}
			pushRing(idx, line, truncated)
			afterRem = after
			continue
		}
		if afterRem > 0 {
			if !appendLine(idx, line, truncated, "-") {
				break
			}
			afterRem--
		}
		pushRing(idx, line, truncated)
	}
	if matched == 0 {
		return nil, nil
	}
	hit.count = matched
	if out.exceeded {
		hit.truncatedByBudget = true
		if len(hit.lines) == 0 {
			return nil, nil
		}
	}
	return hit, nil
}

func scanFileMultiline(ctx context.Context, f *os.File, rel string, re *regexp.Regexp, mode string, showLines bool, before, after, maxLines int, limit int64, out *grepOutputBudget) (*grepHit, error) {
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) > int(limit) {
		data = data[:int(limit)]
	}
	if isBinary(data) {
		return nil, nil
	}
	lines := strings.Split(string(data), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1] // drop the empty element from a trailing newline
	}
	lineStart := make([]int, len(lines))
	lineEnd := make([]int, len(lines))
	off := 0
	for i, ln := range lines {
		lineStart[i] = off
		lineEnd[i] = off + len(ln)
		off += len(ln) + 1 // + newline
	}
	hit := make([]bool, len(lines))
	for _, loc := range re.FindAllIndex(data, -1) {
		s, e := loc[0], loc[1]
		i := sort.Search(len(lines), func(k int) bool { return lineEnd[k] >= s })
		for ; i < len(lines) && lineStart[i] < e; i++ {
			hit[i] = true
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var matches []int
	for i, h := range hit {
		if h {
			matches = append(matches, i)
		}
	}
	if len(matches) == 0 {
		return nil, nil
	}
	res := &grepHit{path: rel, count: len(matches)}
	if mode != "content" {
		return res, nil
	}
	// matches are ascending, so the context ranges [m-before, m+after] are
	// ascending too: build the ordered unique line list directly.
	order := make([]int, 0, len(matches))
	nextIdx := 0
	for _, m := range matches {
		lo, hi := m-before, m+after
		if lo < 0 {
			lo = 0
		}
		if hi >= len(lines) {
			hi = len(lines) - 1
		}
		start := lo
		if start < nextIdx {
			start = nextIdx
		}
		for j := start; j <= hi; j++ {
			order = append(order, j)
		}
		if hi+1 > nextIdx {
			nextIdx = hi + 1
		}
		if maxLines > 0 && len(order) >= maxLines {
			break
		}
	}
	hasContext := before > 0 || after > 0
	prev := -2
	for _, j := range order {
		hasSep := hasContext && prev >= 0 && j != prev+1
		need := 1
		if hasSep {
			need++
		}
		if maxLines > 0 && len(res.lines)+need > maxLines {
			break
		}
		sep := "-" // context line
		if hit[j] {
			sep = ":" // matching line
		}
		text, trunc := truncateUTF8(lines[j], maxGrepLineBytes)
		if trunc {
			text += "… [line truncated]"
		}
		var line string
		if showLines {
			line = fmt.Sprintf("%s%s%d%s%s", rel, sep, j+1, sep, text)
		} else {
			line = fmt.Sprintf("%s%s%s", rel, sep, text)
		}
		cost := grepOutputLineBytes(line)
		if hasSep {
			cost += grepOutputLineBytes("--")
		}
		if !out.charge(cost) {
			break
		}
		if hasSep {
			res.lines = append(res.lines, "--")
		}
		res.lines = append(res.lines, line)
		prev = j
	}
	if out.exceeded {
		res.truncatedByBudget = true
		if len(res.lines) == 0 {
			return nil, nil
		}
	}
	return res, nil
}
