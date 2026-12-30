package noaadapter

import (
	"fmt"
	"strings"
	"testing"
)

func TestProviderTokensBelowEstimateAreAuthoritative(t *testing.T) {
	sess, msgs := pressureSession(t)
	sess.View(msgs)
	cores, _ := Project(msgs)

	est := estimateProjectedTokens(cores, sess.state, sess.cfg)
	if est <= 0 {
		t.Fatalf("fixture estimate = %d", est)
	}
	low := est / 5
	sess.mu.Lock()
	sess.providerTokens = low
	sess.providerTokensAt = sess.state.Stats.CompressionCount
	sess.lastCompressAt = sess.state.Stats.CompressionCount
	sess.providerAdjusted = false
	got := sess.resolveTokenCount(cores)
	sess.mu.Unlock()
	if got != low {
		t.Fatalf("token count = %d, want provider figure %d (estimate %d must not win)", got, low, est)
	}
}

func TestPostCompressionStaleProviderSampleIsIgnored(t *testing.T) {
	sess, msgs := pressureSession(t)
	sess.View(msgs) // lastViewCompressionCount = 0

	sess.mu.Lock()
	sess.providerTokens = 70_000
	sess.providerTokensAt = 1
	sess.providerAdjusted = true
	sess.state.Stats.CompressionCount = 1
	sess.lastCompressAt = 1
	sess.mu.Unlock()

	// This report was produced by the request built before the compression.
	sess.noteProviderTokens(345_000)

	sess.mu.Lock()
	if sess.providerTokens != 70_000 || sess.providerTokensAt != 1 {
		t.Fatalf("stale provider sample overwrote baseline: tokens=%d at=%d",
			sess.providerTokens, sess.providerTokensAt)
	}
	sess.mu.Unlock()

	// A fresh sample from a view built after the compression is adopted.
	sess.mu.Lock()
	sess.lastViewCompressionCount = 1
	sess.mu.Unlock()
	sess.noteProviderTokens(80_000)
	sess.mu.Lock()
	if sess.providerTokens != 80_000 || sess.providerTokensAt != 1 || sess.providerAdjusted {
		t.Fatalf("fresh provider sample not adopted: tokens=%d at=%d adjusted=%v",
			sess.providerTokens, sess.providerTokensAt, sess.providerAdjusted)
	}
	sess.mu.Unlock()
}

func TestLowProviderCountSuppressesPressureNudge(t *testing.T) {
	sess, msgs := pressureSession(t)
	low := sess.cfg.ModelContextLimit / 4
	sess.mu.Lock()
	sess.providerTokens = low
	sess.providerTokensAt = sess.state.Stats.CompressionCount
	sess.lastCompressAt = sess.state.Stats.CompressionCount
	sess.providerAdjusted = false
	sess.mu.Unlock()

	view := sess.View(msgs)
	if viewHasNudge(view) {
		t.Fatal("nudged even though the provider reported a small request")
	}
	sess.mu.Lock()
	got := sess.lastTokenCount
	sess.mu.Unlock()
	if got != low {
		t.Fatalf("lastTokenCount = %d, want %d", got, low)
	}
}

func TestTokenDriftWarnsOnceAndDoesNotOverrideProvider(t *testing.T) {
	sess, msgs := pressureSession(t)
	var warns []string
	sess.onWarn = func(s string) { warns = append(warns, s) }
	sess.View(msgs)
	cores, _ := Project(msgs)

	sess.mu.Lock()
	est := estimateProjectedTokens(cores, sess.state, sess.cfg)
	low := max(est/4, 1)
	sess.providerTokens = low
	sess.providerTokensAt = 0
	sess.lastCompressAt = 0
	sess.providerAdjusted = false
	sess.driftStreak = 0
	sess.driftWarned = false
	got1 := sess.resolveTokenCount(cores)
	got2 := sess.resolveTokenCount(cores)
	got3 := sess.resolveTokenCount(cores)
	sess.mu.Unlock()

	if got1 != low || got2 != low || got3 != low {
		t.Fatalf("resolved counts = %d/%d/%d, want provider %d", got1, got2, got3, low)
	}
	driftWarns := 0
	for _, w := range warns {
		if strings.Contains(w, "token estimate drift") {
			driftWarns++
		}
	}
	if driftWarns != 1 {
		t.Fatalf("drift warnings = %d (%v), want exactly 1 rate-limited warning", driftWarns, warns)
	}
	if !strings.Contains(fmt.Sprint(warns), "provider count is authoritative") {
		t.Fatalf("warning does not explain precedence: %v", warns)
	}
}
