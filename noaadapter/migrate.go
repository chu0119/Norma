package noaadapter

import (
	"sort"

	"github.com/Autumn-27/norma/noa"
)

// migrateLegacyState maps a v1 state's message ids (hashed from raw JSON input)
// onto the canonical IDs produced by Project.
//
// Non-tool messages hash their text verbatim and therefore keep their old id.
// Tool calls whose arguments contained whitespace or different escaping change
// id; their refs, however, are preserved and assigned in projection order, so
// the old ByRef sequence can be aligned with the current non-protected cores.
//
// The returned unresolved count is the number of block coverage ids that could
// not be mapped. Callers should try RebuildFromHistory when it is non-zero or
// when an exact anchor reveals a broken alignment. Such ids are removed from
// the returned state so it is never persisted with stale references.
func migrateLegacyState(st noa.CompressionState, cores []noa.CoreMessage, cfg noa.Config) (noa.CompressionState, []string, int, error) {
	out := noa.CloneState(st)
	var warnings []string

	oldByRaw := st.MessageRefs.ByRaw
	oldByRef := st.MessageRefs.ByRef
	newIDs := make(map[string]bool, len(cores))
	for _, c := range cores {
		newIDs[c.ID] = true
	}

	refs := make([]string, 0, len(oldByRef))
	for ref := range oldByRef {
		refs = append(refs, ref)
	}
	sort.Strings(refs)

	eligible := make([]noa.CoreMessage, 0, len(cores))
	for _, c := range cores {
		if noa.IsMessageProtected(c, cfg) {
			continue
		}
		eligible = append(eligible, c)
	}

	mapped := make(map[string]string, len(oldByRaw))
	for k := 0; k < len(refs) && k < len(eligible); k++ {
		ref := refs[k]
		oldID := oldByRef[ref]
		core := eligible[k]
		if oldID == "" {
			return out, warnings, len(out.Blocks), errLegacyAlignment(ref, "empty old id")
		}
		// A stable message (plain text or canonical tool call) doubles as an
		// anchor: if its old ref disagrees with the positional slot, the
		// transcript shape changed and positional mapping is unsafe.
		if oldRef, ok := oldByRaw[core.ID]; ok && oldRef != noa.BlockedRef && oldRef != ref {
			return out, warnings, len(out.Blocks), errLegacyAlignment(ref, "anchor "+core.ID+" was "+oldRef)
		}
		mapped[oldID] = core.ID
	}
	if len(refs) > len(eligible) {
		warnings = append(warnings, "legacy state has more refs than the transcript; unmapped refs dropped")
	}

	// Stable ids that are not in the ByRef sequence (for example a previously
	// protected message) still map to themselves.
	for oldID := range oldByRaw {
		if _, ok := mapped[oldID]; ok {
			continue
		}
		if ns, ok := oldByRaw[oldID]; ok && ns == noa.BlockedRef {
			continue
		}
		if newIDs[oldID] {
			mapped[oldID] = oldID
		}
	}

	newByRaw := make(map[string]string, len(out.MessageRefs.ByRaw))
	newByRef := make(map[string]string, len(out.MessageRefs.ByRef))
	for _, ref := range refs {
		oldID := oldByRef[ref]
		newID, ok := mapped[oldID]
		if !ok {
			continue
		}
		newByRaw[newID] = ref
		newByRef[ref] = newID
	}
	out.MessageRefs.ByRaw = newByRaw
	out.MessageRefs.ByRef = newByRef

	unresolved := 0
	remap := func(ids []string) []string {
		if len(ids) == 0 {
			return ids
		}
		seen := make(map[string]bool, len(ids))
		res := make([]string, 0, len(ids))
		for _, oldID := range ids {
			newID, ok := mapped[oldID]
			if !ok && newIDs[oldID] {
				newID, ok = oldID, true
			}
			if !ok {
				unresolved++
				continue
			}
			if !seen[newID] {
				seen[newID] = true
				res = append(res, newID)
			}
		}
		return res
	}
	for i := range out.Blocks {
		out.Blocks[i].DirectMessageIDs = remap(out.Blocks[i].DirectMessageIDs)
		out.Blocks[i].EffectiveMessageIDs = remap(out.Blocks[i].EffectiveMessageIDs)
	}
	if unresolved > 0 {
		warnings = append(warnings, "some legacy block message ids could not be mapped and were dropped")
	}
	return out, warnings, unresolved, nil
}

type legacyAlignError struct{ msg string }

func (e *legacyAlignError) Error() string { return "legacy state alignment: " + e.msg }

func errLegacyAlignment(ref, why string) error {
	return &legacyAlignError{msg: "ref " + ref + ": " + why}
}
