package tool

import (
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// NewLS builds the LS tool: lists the entries of a directory.
func NewLS() CoreTool {
	return Build(Spec{
		Name:        "LS",
		Description: "Lists the files and subdirectories of a directory (non-recursive). Use Glob to match by pattern across depth, or Grep to search contents.",
		Prompt:      "path may be absolute or relative to the working directory; defaults to the working directory.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Directory to list (default working directory)."},
			},
		},
		ReadOnly:    always,
		Concurrent:  always,
		Permissions: allowReadOnly,
		Run:         runLS,
	})
}

func runLS(ctx context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	var in struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{}, err
	}
	dir := tc.WorkingDir
	if in.Path != "" {
		dir = resolvePath(tc, in.Path)
	}
	if dir == "" {
		dir = "."
	}
	entries, total, err := readLSDir(ctx, dir)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return Result{}, cerr
		}
		return Errorf(fmt.Sprintf("Error listing %s: %v", in.Path, err)), nil
	}
	if total == 0 {
		return Text("(empty directory)"), nil
	}
	sort.Slice(entries, func(i, j int) bool {
		return lsEntryLess(entries[i], entries[j])
	})
	var b strings.Builder
	for _, e := range entries {
		if e.IsDir() {
			fmt.Fprintf(&b, "%s/\n", e.Name())
			continue
		}
		var size int64
		if info, err := e.Info(); err == nil {
			size = info.Size()
		}
		fmt.Fprintf(&b, "%s\t%d bytes\n", e.Name(), size)
	}
	if omitted := total - len(entries); omitted > 0 {
		fmt.Fprintf(&b, "... [%d more entries omitted] ...\n", omitted)
	}
	return Text(Capture(tc, b.String())), nil
}

const lsReadBatch = 256

func lsEntryLess(a, b os.DirEntry) bool {
	if a.IsDir() != b.IsDir() {
		return a.IsDir() // directories first
	}
	return a.Name() < b.Name()
}

// lsEntryHeap keeps the first maxGlobResults entries in lsEntryLess order,
// with the worst retained entry at the root, so LS memory stays bounded.
type lsEntryHeap []os.DirEntry

func (h lsEntryHeap) Len() int           { return len(h) }
func (h lsEntryHeap) Less(i, j int) bool { return lsEntryLess(h[j], h[i]) }
func (h lsEntryHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *lsEntryHeap) Push(x any)        { *h = append(*h, x.(os.DirEntry)) }
func (h *lsEntryHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func readLSDir(ctx context.Context, dir string) ([]os.DirEntry, int, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	kept := make(lsEntryHeap, 0, maxGlobResults)
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		batch, rerr := f.ReadDir(lsReadBatch)
		for _, e := range batch {
			total++
			if len(kept) < maxGlobResults {
				heap.Push(&kept, e)
				continue
			}
			if lsEntryLess(e, kept[0]) {
				kept[0] = e
				heap.Fix(&kept, 0)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, 0, rerr
		}
		if len(batch) == 0 {
			break
		}
	}
	return []os.DirEntry(kept), total, nil
}
