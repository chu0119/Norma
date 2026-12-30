package noaadapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/noa"
)

// legacyDeriveMessageID mirrors the v1 Project identity: raw tool-input bytes,
// before canonicalJSON was introduced.
func legacyDeriveMessageID(role noa.Role, ct noa.ContentType, text, toolCallID, toolName string) string {
	return DeriveMessageID(role, ct, text, toolCallID, toolName)
}

func TestLegacyStateIDsMigrateToCanonicalIDs(t *testing.T) {
	rawInput := "{\n  \"file_path\" : \"/src/app.go\",\n  \"mode\" : \"ro\"\n}"
	msgs := []llm.Message{
		userText("the task"),
		assistantWith(toolUse("call_legacy", "Read", rawInput)),
		toolResult("call_legacy", "file contents"),
		userText("recent question"),
	}
	oldTask := legacyDeriveMessageID(noa.RoleUser, noa.CTText, "the task", "", "")
	oldCall := legacyDeriveMessageID(noa.RoleAssistant, noa.CTToolCall, rawInput, "call_legacy", "Read")
	oldResult := legacyDeriveMessageID(noa.RoleTool, noa.CTToolResult, "file contents", "call_legacy", "Read")
	oldRecent := legacyDeriveMessageID(noa.RoleUser, noa.CTText, "recent question", "", "")

	refs := map[string]string{
		oldTask: "m00001", oldCall: "m00002", oldResult: "m00003", oldRecent: "m00004",
	}
	byRef := map[string]string{
		"m00001": oldTask, "m00002": oldCall, "m00003": oldResult, "m00004": oldRecent,
	}
	archiveRoot := t.TempDir()
	f := stateFile{
		Version:     1,
		SessionID:   "legacy",
		NextBlockID: 2,
		Blocks: []blockJSON{{
			BlockID:             "b1",
			Tier:                1,
			Summary:             "read app.go",
			DirectMessageIDs:    []string{oldCall, oldResult},
			EffectiveMessageIDs: []string{oldCall, oldResult},
			CompressedTokens:    1000,
			StartRef:            "m00002",
			EndRef:              "m00003",
			Active:              true,
			CompressCallID:      "tc",
		}},
		MessageRefs:   refMapJSON{ByRaw: refs, ByRef: byRef},
		TokenSnapshot: map[string]int{"m00001": 3, "m00002": 20, "m00003": 3, "m00004": 4},
		Stats:         statsJSON{TokensCompressed: 1000, CompressionCount: 1},
	}
	dir := filepath.Join(archiveRoot, "legacy")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	var warns []string
	sess, err := newSession(Options{
		ArchiveBaseDir: archiveRoot, SessionID: "legacy",
		OnWarn: func(m string) { warns = append(warns, m) },
	})
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	if !sess.needsMigration {
		t.Fatal("v1 state did not set needsMigration")
	}
	view := sess.View(msgs)
	if len(view) == 0 {
		t.Fatal("empty view")
	}

	cur, _ := Project(msgs)
	var curCall, curResult string
	for _, c := range cur {
		if c.ToolCallID == "call_legacy" {
			switch c.ContentType {
			case noa.CTToolCall:
				curCall = c.ID
			case noa.CTToolResult:
				curResult = c.ID
			}
		}
	}
	if curCall == "" || curCall == oldCall {
		t.Fatalf("canonical call id = %q (old %q); expected a different canonical id", curCall, oldCall)
	}
	st := sess.State()
	if len(st.Blocks) != 1 {
		t.Fatalf("blocks = %d, want 1", len(st.Blocks))
	}
	got := st.Blocks[0].EffectiveMessageIDs
	want := []string{curCall, curResult}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("migrated effective ids = %v, want %v (warns=%v)", got, want, warns)
	}
	if st.MessageRefs.ByRef["m00002"] != curCall || st.MessageRefs.ByRef["m00003"] != curResult {
		t.Fatalf("refs not remapped: %+v", st.MessageRefs.ByRef)
	}
	if st.MessageRefs.ByRaw[curCall] != "m00002" || st.MessageRefs.ByRaw[curResult] != "m00003" {
		t.Fatalf("ByRaw not remapped: %+v", st.MessageRefs.ByRaw)
	}

	// The covered call/result must be hidden behind the summary in the view.
	foundSummary := false
	for _, m := range view {
		txt := m.Text()
		if contains(txt, "[Compressed conversation section]") {
			foundSummary = true
		}
		if contains(txt, "file contents") {
			t.Fatalf("covered tool result survived migration: %q", txt)
		}
	}
	if !foundSummary {
		t.Fatalf("summary missing from migrated view: %+v", view)
	}

	// Persisted as v2; a second session loads it without migration warnings.
	var disk stateFile
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &disk); err != nil {
		t.Fatal(err)
	}
	if disk.Version != 2 {
		t.Fatalf("state file version = %d, want 2", disk.Version)
	}

	var warns2 []string
	sess2, err := newSession(Options{
		ArchiveBaseDir: archiveRoot, SessionID: "legacy",
		OnWarn: func(m string) { warns2 = append(warns2, m) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if sess2.needsMigration {
		t.Fatal("v2 state still requested migration")
	}
	if len(warns2) > 0 {
		t.Fatalf("v2 load warned unexpectedly: %v", warns2)
	}
	view2 := sess2.View(msgs)
	if len(view2) != len(view) {
		t.Fatalf("second view length = %d, want %d", len(view2), len(view))
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
