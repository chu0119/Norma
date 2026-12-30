package noa

import (
	"encoding/json"
	"strings"
)

// hideCompressCalls trims the historical Compress calls still sitting in the
// view.
//
// A successful Compress exchange is pure overhead once its block exists: the
// summary is already rendered in context and stored in the archive, while the
// call still carries its arguments and the model's reasoning for that turn.
// Keeping the call alive also pinned its reasoning run in place forever — prune
// treats a visible assistant act as a reason to rescue its reasoning, and
// Compress is hard-protected, so every compression added a new uncompressible
// thinking turn. That feedback loop is why long sessions kept compressing and
// filling back up.
//
// Therefore every call that produced a block (active or later absorbed) is
// dropped together with its result. Prune runs after this stage and strips the
// now-orphaned reasoning. Failure feedback still matters: the last few calls
// with no block at all (calls that just failed) remain visible with their
// arguments stubbed so the model can see what it got wrong without re-reading a
// full summary.
func hideCompressCalls(io NodeIO, _ PipelineContext) NodeIO {
	blockCallIDs := map[string]bool{}
	for _, b := range io.State.Blocks {
		if b.CompressCallID != "" {
			blockCallIDs[b.CompressCallID] = true
		}
	}

	// A call with no block yet is one that just failed. Keeping the last couple
	// lets the model see its own mistake and correct it; keeping more would
	// accumulate noise.
	orphanKeep := map[string]bool{}
	kept := 0
	for i := len(io.Messages) - 1; i >= 0 && kept < KeepLastOrphaned; i-- {
		m := io.Messages[i]
		if m.ContentType == CTToolCall && m.ToolName == CompressToolName &&
			m.ToolCallID != "" && !blockCallIDs[m.ToolCallID] {
			orphanKeep[m.ToolCallID] = true
			kept++
		}
	}

	// Identify the exchanges to remove wholesale.
	dropCallIDs := map[string]bool{}
	for _, m := range io.Messages {
		if m.ContentType == CTToolCall && m.ToolName == CompressToolName &&
			m.ToolCallID != "" && !orphanKeep[m.ToolCallID] {
			dropCallIDs[m.ToolCallID] = true
		}
	}

	out := make([]CoreMessage, 0, len(io.Messages))
	for _, m := range io.Messages {
		if m.ToolCallID != "" && dropCallIDs[m.ToolCallID] {
			continue // the call and its result go together
		}
		if m.ContentType == CTToolCall && m.ToolName == CompressToolName && m.ToolCallID != "" {
			m.Text = compactCompressText(m.Text)
		}
		out = append(out, m)
	}
	// Dropping a call can strand the reasoning run that preceded it. Clean it
	// here as well as in prune: prune is skipped when a session has no blocks,
	// but failed-orphan trimming still happens in that state.
	out = stripOrphanedReasoning(out)
	io.Messages = out
	return io
}

// compactCompressText stubs each summary inside a Compress call's arguments.
//
// Parsing is best-effort: anything it cannot understand is returned untouched.
// Mangling a call's arguments would be worse than leaving them long.
func compactCompressText(text string) string {
	brace := strings.Index(text, "{")
	if brace < 0 {
		return text
	}
	// Some providers prefix the arguments with prose; preserve it verbatim.
	prefix, body := text[:brace], text[brace:]

	var obj map[string]any
	if json.Unmarshal([]byte(body), &obj) != nil {
		return text
	}
	raw, ok := obj["content"]
	if !ok {
		return text
	}

	// content may be an array or a JSON-encoded string of one; it has to go back
	// in whichever form it arrived, or the shape changes under the model.
	contentWasString := false
	var arr []any
	switch v := raw.(type) {
	case []any:
		arr = v
	case string:
		if json.Unmarshal([]byte(v), &arr) != nil {
			return text
		}
		contentWasString = true
	default:
		return text
	}

	changed := false
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		s, ok := m["summary"].(string)
		if !ok {
			continue
		}
		if stub, cut := stubSummary(s); cut {
			m["summary"] = stub
			changed = true
		}
	}
	if !changed {
		return text
	}

	if contentWasString {
		encoded, err := json.Marshal(arr)
		if err != nil {
			return text
		}
		obj["content"] = string(encoded)
	} else {
		obj["content"] = arr
	}
	rebuilt, err := json.Marshal(obj)
	if err != nil {
		return text
	}
	return prefix + string(rebuilt)
}

// stubSummary shortens one summary, reporting whether it changed.
func stubSummary(s string) (string, bool) {
	r := []rune(s)
	if len(r) <= SummaryStubChars {
		return s, false
	}
	return string(r[:SummaryStubChars-1]) + "…", true
}

// hideCompressCallsNode is the pipeline stage wrapper.
func hideCompressCallsNode() PipelineNode {
	return nodeFunc{
		name: "hide-compress-calls",
		enabled: func(io NodeIO, _ PipelineContext) bool {
			for _, m := range io.Messages {
				if m.ContentType == CTToolCall && m.ToolName == CompressToolName {
					return true
				}
			}
			return false
		},
		run: hideCompressCalls,
	}
}
