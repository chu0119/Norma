package noaadapter

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// canonicalJSON returns a deterministic representation of a JSON value.
//
// Message identity is content-addressed, so the bytes entering the hash must
// not depend on how a provider or the transcript happened to format the same
// JSON. encoding/json compacts json.RawMessage when the transcript is written,
// which changes whitespace (and escapes) between the live turn and a resumed
// one; hashing raw bytes therefore produced a different id after every resume
// and orphaned every block that referenced the old id.
//
// Decoding with UseNumber and re-encoding normalises whitespace, object key
// order, string escaping and number spelling while preserving numeric
// precision. Values that are not valid JSON fall back to trimmed text: a
// malformed payload must still keep its own identity rather than collapse to a
// shared empty value.
func canonicalJSON(raw string) string {
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return strings.TrimSpace(raw)
	}
	// Reject trailing garbage: "{} trailing" is not the same value as "{}".
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return strings.TrimSpace(raw)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	return string(out)
}

// sameToolInput reports whether two tool-call argument payloads are the same
// logical JSON value. Formatting-only differences do not count as a rewrite.
func sameToolInput(a, b string) bool {
	return canonicalJSON(a) == canonicalJSON(b)
}
