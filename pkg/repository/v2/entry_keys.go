package v2

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
)

// An entry key identifies what a durable log entry was asked for. A replaying invocation whose
// request at a node has another key than the entry there has diverged from the run it replays.

// RunEntryKey is a spawn's key: the workflow and its input, the input's object keys in order so
// that an input built from an earlier result (whose keys the database reordered) still matches.
func RunEntryKey(workflow string, input []byte) string {
	return entryKey(DurableEntryKindRun, []byte(workflow), canonicalJSON(input))
}

// WaitEntryKey is a wait's key: its conditions, in a fixed order, without their deadlines (a
// sleep's end moves with the invocation; its duration does not).
func WaitEntryKey(conditions []WaitCondition) string {
	sorted := slices.Clone(conditions)

	slices.SortFunc(sorted, func(a, b WaitCondition) int {
		return cmp.Or(
			cmp.Compare(a.Expression, b.Expression),
			cmp.Compare(a.ReadableDataKey, b.ReadableDataKey),
			cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.SleepFor, b.SleepFor),
			cmp.Compare(a.EventKey, b.EventKey),
		)
	})

	parts := make([][]byte, 0, len(sorted))

	for _, c := range sorted {
		parts = append(parts, []byte(c.Expression+"\x00"+c.ReadableDataKey+"\x00"+string(c.Kind)+"\x00"+c.SleepFor+"\x00"+c.EventKey))
	}

	return entryKey(DurableEntryKindWait, parts...)
}

// MemoEntryKey is a memo's key: the key the worker computed from the memoized call.
func MemoEntryKey(key []byte) string {
	return entryKey(DurableEntryKindMemo, key)
}

func entryKey(kind string, parts ...[]byte) string {
	h := sha256.New()
	h.Write([]byte(kind))

	for _, p := range parts {
		h.Write([]byte{0})
		h.Write(p)
	}

	return hex.EncodeToString(h.Sum(nil))
}

func canonicalJSON(data []byte) []byte {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()

	var v any

	if err := d.Decode(&v); err != nil {
		return data
	}

	out, err := json.Marshal(v)

	if err != nil {
		return data
	}

	return out
}
