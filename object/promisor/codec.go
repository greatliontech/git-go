package promisor

import (
	"bytes"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// Ref represents one "<oid> <refname>" line in a .promisor companion file.
type Ref struct {
	ID      object.ID
	RefName string
}

// FormatFile encodes a .promisor companion file: empty when refs is
// empty, or one "<hex-id> <refname>\n" line per entry.
func FormatFile(format object.Format, refs []Ref) ([]byte, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	for _, r := range refs {
		if !r.ID.IsSet() || r.ID.IsNull() {
			return nil, &object.InvalidLookupArgumentError{ID: r.ID}
		}
		if format.Valid() && r.ID.Format() != format {
			return nil, &object.FormatMismatchError{Expected: format, Actual: r.ID.Format(), ID: r.ID}
		}
		if strings.ContainsAny(r.RefName, "\n\r\x00") {
			return nil, &InvalidRefError{RefName: r.RefName, Reason: "promisor ref name contains invalid characters"}
		}
		buf.WriteString(r.ID.String())
		buf.WriteByte(' ')
		buf.WriteString(r.RefName)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// ParseFile parses any valid "<oid> <refname>" lines in a .promisor
// companion file, ignoring unparseable lines.
func ParseFile(format object.Format, data []byte) []Ref {
	if len(data) == 0 || !format.Valid() {
		return nil
	}
	var refs []Ref
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		sp := strings.IndexByte(line, ' ')
		if sp <= 0 || sp == len(line)-1 {
			continue
		}
		id, err := object.ParseID(format, strings.ToLower(line[:sp]))
		if err != nil || id.IsNull() {
			continue
		}
		refs = append(refs, Ref{ID: id, RefName: line[sp+1:]})
	}
	return refs
}

// UnionRefs returns the deduplicated union of promisor reference slices
// in encounter order, skipping entries with unset/null IDs or empty ref names.
func UnionRefs(groups ...[]Ref) []Ref {
	type key struct {
		id  object.ID
		ref string
	}
	var out []Ref
	seen := make(map[key]struct{})
	for _, g := range groups {
		for _, r := range g {
			if r.ID.IsSet() && !r.ID.IsNull() && r.RefName != "" {
				k := key{id: r.ID, ref: r.RefName}
				if _, exists := seen[k]; !exists {
					seen[k], out = struct{}{}, append(out, r)
				}
			}
		}
	}
	return out
}

// CollectDirectLinks extracts the outgoing direct object IDs referenced by an
// object payload of the given format and kind, returning nil for blobs or
// unparseable payloads.
func CollectDirectLinks(format object.Format, kind object.Kind, payload []byte) []object.ID {
	if !format.Valid() || kind == object.KindBlob {
		return nil
	}
	links, err := object.ReadLinks(format, kind, payload)
	if err != nil || len(links) == 0 {
		return nil
	}
	ids := make([]object.ID, len(links))
	for i, link := range links {
		ids[i] = link.ID
	}
	return object.NormalizeIDSet(ids)
}

// RecordPromisedLinks records each outgoing direct link of sourceID into dst
// (mapping targetID -> sourceID when targetID is not already recorded in dst).
func RecordPromisedLinks(dst map[object.ID]object.ID, format object.Format, sourceID object.ID, kind object.Kind, payload []byte) {
	if dst == nil || !format.Valid() || kind == object.KindBlob {
		return
	}
	links, err := object.ReadLinks(format, kind, payload)
	if err != nil {
		return
	}
	for _, link := range links {
		if _, exists := dst[link.ID]; !exists {
			dst[link.ID] = sourceID
		}
	}
}
