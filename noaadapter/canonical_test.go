package noaadapter

import (
	"encoding/json"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

func TestProjectCanonicalToolInputStableAcrossFormattingAndTranscript(t *testing.T) {
	pretty := assistantWith(
		llm.ContentBlock{Type: llm.BlockThinking, Thinking: "plan", Signature: "sig"},
		toolUse("call_1", "Read", "{\n  \"file_path\" : \"/src/app.go\",\n  \"n\" : 1\n}"),
	)
	compactReordered := assistantWith(
		llm.ContentBlock{Type: llm.BlockThinking, Thinking: "plan", Signature: "sig"},
		toolUse("call_1", "Read", `{"n":1,"file_path":"/src/app.go"}`),
	)
	msgs := []llm.Message{userText("task"), pretty}
	other := []llm.Message{userText("task"), compactReordered}

	cores, _ := Project(msgs)
	otherCores, _ := Project(other)
	if len(cores) != 3 || len(otherCores) != 3 {
		t.Fatalf("core counts = %d/%d, want 3", len(cores), len(otherCores))
	}
	for i := range cores {
		if cores[i].ID != otherCores[i].ID {
			t.Fatalf("core %d id changed with JSON formatting: %s vs %s (text %q vs %q)",
				i, cores[i].ID, otherCores[i].ID, cores[i].Text, otherCores[i].Text)
		}
	}

	// The transcript marshals json.RawMessage compactly; reloading must not
	// change any id.
	root := t.TempDir()
	store := transcript.NewStore(root)
	path := store.MainPath("sess")
	var recs []transcript.Record
	for i, m := range msgs {
		mm := m
		recs = append(recs, transcript.Record{
			UUID: string(rune('a' + i)), SessionID: "sess", Type: "message", Message: &mm,
		})
	}
	if err := store.Append(path, recs...); err != nil {
		t.Fatalf("append transcript: %v", err)
	}
	loaded, err := store.Load(path)
	if err != nil {
		t.Fatalf("load transcript: %v", err)
	}
	var restored []llm.Message
	for _, r := range loaded {
		if r.Message != nil {
			restored = append(restored, *r.Message)
		}
	}
	restoredCores, _ := Project(restored)
	if len(restoredCores) != len(cores) {
		t.Fatalf("restored cores = %d, want %d", len(restoredCores), len(cores))
	}
	for i := range cores {
		if restoredCores[i].ID != cores[i].ID {
			t.Fatalf("core %d id changed after transcript round trip: %s -> %s",
				i, cores[i].ID, restoredCores[i].ID)
		}
	}
}

func TestRebuildBlockPreservesSignatureOnFormattingOnlyDifference(t *testing.T) {
	msgs := []llm.Message{
		userText("task"),
		assistantWith(
			llm.ContentBlock{Type: llm.BlockThinking, Thinking: "plan", Signature: "sig-1"},
			llm.ContentBlock{Type: llm.BlockToolUse, ID: "c1", Name: "Read",
				Input:            json.RawMessage("{\n  \"file_path\" : \"/x.go\"\n}"),
				ThoughtSignature: "thought-1"},
		),
		toolResult("c1", "ok"),
	}
	cores, sc := Project(msgs)
	out := Reassemble(cores, msgs, sc, ReassembleOptions{})
	if len(out) != 3 || len(out[1].Content) != 2 {
		t.Fatalf("reassembled = %+v", out)
	}
	tool := out[1].Content[1]
	if tool.ThoughtSignature != "thought-1" {
		t.Fatalf("whitespace-only JSON diff cleared ThoughtSignature: %q", tool.ThoughtSignature)
	}
	if !sameToolInput(string(tool.Input), string(msgs[1].Content[1].Input)) {
		t.Fatalf("input semantics changed: %s", tool.Input)
	}
	if got := out[1].Content[0].Signature; got != "sig-1" {
		t.Fatalf("thinking signature = %q", got)
	}
}

// TestReassembleRewritesChangedArgumentsAndDropsStaleSignature pins that a real
// rewrite still replaces the payload and invalidates a signature for the old
// arguments.
func TestReassembleRewritesChangedArgumentsAndDropsStaleSignature(t *testing.T) {
	msgs := []llm.Message{
		userText("task"),
		assistantWith(
			llm.ContentBlock{Type: llm.BlockToolUse, ID: "c1", Name: "Read",
				Input: json.RawMessage(`{"file_path":"/x.go"}`), ThoughtSignature: "thought-1"},
		),
		toolResult("c1", "ok"),
	}
	cores, sc := Project(msgs)
	cores[1].Text = `{"file_path":"/rewritten.go"}`
	out := Reassemble(cores, msgs, sc, ReassembleOptions{})
	if len(out) != 3 || len(out[1].Content) != 1 {
		t.Fatalf("reassembled = %+v", out)
	}
	tool := out[1].Content[0]
	if string(tool.Input) != `{"file_path":"/rewritten.go"}` {
		t.Fatalf("rewritten input = %s", tool.Input)
	}
	if tool.ThoughtSignature != "" {
		t.Fatalf("stale signature survived a real argument rewrite: %q", tool.ThoughtSignature)
	}
}

func TestPairToolBlocksAfterDropKeepsStrictShape(t *testing.T) {
	// Sanity check that Reassemble still pairs messages after our canonical
	// projection change; no dangling tool_use is produced.
	msgs := []llm.Message{
		userText("task"),
		assistantWith(toolUse("c1", "Read", `{"path":"/a"}`)),
	}
	cores, sc := Project(msgs)
	out := Reassemble(cores, msgs, sc, ReassembleOptions{})
	for _, m := range out {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolUse && b.ID == "c1" {
				found := false
				for _, m2 := range out {
					for _, b2 := range m2.Content {
						if b2.Type == llm.BlockToolResult && b2.ToolUseID == "c1" {
							found = true
						}
					}
				}
				if !found {
					t.Fatal("dangling tool_use survived reassembly")
				}
			}
		}
	}
}
