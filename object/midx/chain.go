package midx

import (
	"bytes"
	"cmp"
	"math"
	"math/bits"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

// ParseChain parses a multi-pack-index-chain file into its ordered layer checksums.
func ParseChain(format object.Format, data []byte) ([]object.ID, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if len(data) == 0 {
		return nil, nil
	}
	hexSize := format.HexSize()
	lineLen := hexSize + 1
	if len(data)%lineLen != 0 {
		return nil, &pack.InvalidError{Offset: 0, Reason: "multi-pack-index-chain length is not a multiple of checksum line length"}
	}
	count := len(data) / lineLen
	out := make([]object.ID, 0, count)
	for i := range count {
		line := data[i*lineLen : (i+1)*lineLen]
		if line[hexSize] != '\n' {
			return nil, &pack.InvalidError{Offset: uint64(i*lineLen + hexSize), Reason: "multi-pack-index-chain line missing trailing LF"}
		}
		id, err := object.ParseIDBytes(format, bytes.ToLower(line[:hexSize]))
		if err != nil {
			return nil, &pack.InvalidError{Offset: uint64(i * lineLen), Reason: "invalid hexadecimal checksum in multi-pack-index-chain"}
		}
		out = append(out, id)
	}
	return out, nil
}

// FormatChain formats layer checksums as a multi-pack-index-chain file.
func FormatChain(checksums []object.ID) []byte {
	var buf bytes.Buffer
	for _, id := range checksums {
		buf.WriteString(id.String() + "\n")
	}
	return buf.Bytes()
}

// PackCandidate describes an indexed packfile considered for MIDX selection.
type PackCandidate struct {
	IdxName string
	Mtime   time.Time
	Entries []pack.IndexEntry
}

// SelectLocations selects the preferred pack and per-object locations across packs.
func SelectLocations(packs []PackCandidate, version uint8, preferredPack string, wantRevOrBitmap bool, excludedIDs map[object.ID]struct{}) (packNames []string, entries []Entry, preferredIdx int, err error) {
	if len(packs) == 0 {
		return nil, nil, -1, &InvalidOptionsError{Field: "Packs", Value: "0", Reason: "no pack files to index"}
	}
	ordered := slices.Clone(packs)
	if version == Version1 {
		slices.SortFunc(ordered, func(a, b PackCandidate) int { return strings.Compare(a.IdxName, b.IdxName) })
	}
	preferredIdx = -1
	if preferredPack != "" {
		normPref := strings.TrimSuffix(preferredPack, ".pack")
		if !strings.HasSuffix(normPref, ".idx") {
			normPref += ".idx"
		}
		for i, p := range ordered {
			if p.IdxName == normPref || p.IdxName == preferredPack {
				if len(p.Entries) == 0 {
					return nil, nil, -1, &InvalidOptionsError{Field: "PreferredPack", Value: preferredPack, Reason: "preferred pack has no objects"}
				}
				preferredIdx = i
				break
			}
		}
		if preferredIdx < 0 {
			return nil, nil, -1, &InvalidOptionsError{Field: "PreferredPack", Value: preferredPack, Reason: "preferred pack is not in the selected pack set"}
		}
	} else if wantRevOrBitmap {
		for i, p := range ordered {
			if len(p.Entries) > 0 && (preferredIdx < 0 || p.Mtime.Before(ordered[preferredIdx].Mtime) || (p.Mtime.Equal(ordered[preferredIdx].Mtime) && p.IdxName < ordered[preferredIdx].IdxName)) {
				preferredIdx = i
			}
		}
	}
	packNames, lexicalOrder := make([]string, len(ordered)), make([]int, len(ordered))
	for i, p := range ordered {
		packNames[i], lexicalOrder[i] = p.IdxName, i
	}
	slices.SortFunc(lexicalOrder, func(a, b int) int { return strings.Compare(ordered[a].IdxName, ordered[b].IdxName) })
	lexicalRank := make([]int, len(ordered))
	for rank, idx := range lexicalOrder {
		lexicalRank[idx] = rank
	}
	selected := make(map[object.ID]Entry)
	for packPos, p := range ordered {
		for _, ie := range p.Entries {
			if _, omitted := excludedIDs[ie.ID]; omitted {
				continue
			}
			cand := Entry{ID: ie.ID, PackIndex: uint32(packPos), Offset: ie.Offset}
			if cur, exists := selected[ie.ID]; !exists {
				selected[ie.ID] = cand
			} else if !(preferredIdx >= 0 && int(cur.PackIndex) == preferredIdx) {
				curMtime := ordered[cur.PackIndex].Mtime
				if (preferredIdx >= 0 && packPos == preferredIdx) || p.Mtime.After(curMtime) || (p.Mtime.Equal(curMtime) && lexicalRank[packPos] < lexicalRank[cur.PackIndex]) {
					selected[ie.ID] = cand
				}
			}
		}
	}
	if len(selected) == 0 {
		return nil, nil, -1, &InvalidOptionsError{Field: "Entries", Value: "0", Reason: "multi-pack-index selection contains no indexed objects"}
	}
	entries = make([]Entry, 0, len(selected))
	for _, e := range selected {
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b Entry) int { return object.CompareID(a.ID, b.ID) })
	return packNames, entries, preferredIdx, nil
}

// RepackCandidate describes a packfile considered for MIDX batch repacking.
type RepackCandidate struct {
	IdxName                              string
	Mtime                                time.Time
	EntryCount, SelectedCount, PackBytes uint64
	Cruft, Keep, Excluded                bool
}

// SelectRepackBatch selects the .idx names for a MIDX batch repack within batchSize.
func SelectRepackBatch(candidates []RepackCandidate, batchSize uint64) []string {
	var eligible []RepackCandidate
	for _, c := range candidates {
		if c.EntryCount > 0 && !c.Cruft && !c.Keep && !c.Excluded {
			eligible = append(eligible, c)
		}
	}
	slices.SortFunc(eligible, func(a, b RepackCandidate) int {
		return cmp.Or(a.Mtime.Compare(b.Mtime), strings.Compare(a.IdxName, b.IdxName))
	})
	if batchSize == 0 {
		if len(eligible) < 2 {
			return nil
		}
		out := make([]string, len(eligible))
		for i, c := range eligible {
			out[i] = c.IdxName
		}
		return out
	}
	var selected []string
	var accumulated uint64
	for _, c := range eligible {
		estimate := estimateRepackCandidateBytes(c)
		if estimate >= batchSize {
			continue
		}
		selected = append(selected, c.IdxName)
		if estimate >= batchSize-accumulated {
			break
		}
		accumulated += estimate
	}
	if len(selected) < 2 {
		return nil
	}
	return selected
}

func estimateRepackCandidateBytes(c RepackCandidate) uint64 {
	if c.EntryCount == 0 {
		return 0
	}
	if c.SelectedCount >= c.EntryCount {
		return c.PackBytes
	}
	// Exact nearest-integer rational scaling: round(SelectedCount * PackBytes / EntryCount),
	// saturating at math.MaxUint64 if quotient would overflow uint64.
	hi, lo := bits.Mul64(c.SelectedCount, c.PackBytes)
	lo, carry := bits.Add64(lo, c.EntryCount/2, 0)
	hi += carry
	if hi >= c.EntryCount {
		return math.MaxUint64
	}
	q, _ := bits.Div64(hi, lo, c.EntryCount)
	return q
}
