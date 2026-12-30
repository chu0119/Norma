package noa

import (
	"strings"
	"testing"
)

// A successfully consumed Compress exchange must not keep its reasoning run in
// the view. Previously hide-compress-calls ran after prune, so the call that
// prune kept (and its reasoning) accumulated on every compression and became
// permanently uncompressible.
func TestProcessTurnDropsConsumedCompressExchangeAndReasoning(t *testing.T) {
	st := CreateInitialState("s", "/archive")
	b := block("b1", 1, "old1", "old2")
	b.CompressCallID = "tc"
	st.Blocks = []CompressionBlock{b}

	msgs := []CoreMessage{
		msg("u0", RoleUser, CTText, "the task"),
		msg("old1", RoleAssistant, CTText, strings.Repeat("old work ", 100)),
		msg("old2", RoleAssistant, CTText, strings.Repeat("more old work ", 100)),
		{ID: "think-c", Role: RoleAssistant, ContentType: CTReasoning, Text: "reasoning before compress"},
		compressCall("ccall", "tc", strings.Repeat("summary text ", 200)),
		compressResult("cres", "tc"),
		msg("recent", RoleUser, CTText, "latest question"),
	}
	got := ProcessTurn(ProcessTurnInput{Messages: msgs, State: st, Config: DefaultConfig(200000)})

	idset := map[string]bool{}
	for _, m := range got.Messages {
		idset[m.ID] = true
	}
	for _, hidden := range []string{"old1", "old2", "think-c", "ccall", "cres"} {
		if idset[hidden] {
			t.Fatalf("view still contains %s: %v", hidden, ids(got.Messages))
		}
	}
	for _, kept := range []string{"u0", SummaryMessageID("b1"), "recent"} {
		if !idset[kept] {
			t.Fatalf("view lost %s: %v", kept, ids(got.Messages))
		}
	}
	// Strict-shape sanity: no tool call survives without a result.
	haveResult := map[string]bool{}
	for _, m := range got.Messages {
		if m.ContentType == CTToolResult {
			haveResult[m.ToolCallID] = true
		}
	}
	for _, m := range got.Messages {
		if m.ContentType == CTToolCall && !haveResult[m.ToolCallID] {
			t.Fatalf("orphaned tool call %s survived: %v", m.ID, ids(got.Messages))
		}
	}
}

func TestProcessTurnKeepsRecentFailedCompressExchangeWithReasoning(t *testing.T) {
	st := CreateInitialState("s", "/archive")
	msgs := []CoreMessage{
		msg("u0", RoleUser, CTText, "the task"),
		{ID: "think-f", Role: RoleAssistant, ContentType: CTReasoning, Text: "tried to compress"},
		compressCall("fcall", "tf", strings.Repeat("bad range summary ", 50)),
		compressResult("fres", "tf"),
		msg("recent", RoleUser, CTText, "latest question"),
	}
	got := ProcessTurn(ProcessTurnInput{Messages: msgs, State: st, Config: DefaultConfig(200000)})
	idset := map[string]bool{}
	for _, m := range got.Messages {
		idset[m.ID] = true
	}
	for _, kept := range []string{"think-f", "fcall", "fres"} {
		if !idset[kept] {
			t.Fatalf("recent failed Compress feedback lost %s: %v", kept, ids(got.Messages))
		}
	}
}

func TestProjectedTokenCountDropsConsumedCompressReasoning(t *testing.T) {
	st := CreateInitialState("s", "/archive")
	b := block("b1", 1, "old1")
	b.CompressCallID = "tc"
	st.Blocks = []CompressionBlock{b}

	big := strings.Repeat("thinking ", 2000)
	msgs := []CoreMessage{
		msg("u0", RoleUser, CTText, "task"),
		msg("old1", RoleAssistant, CTText, strings.Repeat("old ", 100)),
		{ID: "think-c", Role: RoleAssistant, ContentType: CTReasoning, Text: big},
		compressCall("ccall", "tc", big),
		compressResult("cres", "tc"),
		msg("recent", RoleUser, CTText, "question"),
	}
	withCompress := ProjectedTokenCount(msgs, st, DefaultConfig(200000), nil)
	base := []CoreMessage{msgs[0], msgs[1], msgs[len(msgs)-1]}
	without := ProjectedTokenCount(base, st, DefaultConfig(200000), nil)
	if withCompress > without+1000 {
		t.Fatalf("projected count retained consumed Compress reasoning/call: with=%d without=%d",
			withCompress, without)
	}
}
