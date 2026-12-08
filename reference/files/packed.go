package files

import (
	"bytes"
	"context"
	"errors"
	"math/bits"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// PackedHeaderPrefix is the required prefix of a packed-refs trait header line.
const PackedHeaderPrefix = "# pack-refs with: "

// PackedTraits describes the header traits of a packed-refs file.
type PackedTraits struct {
	HasHeader   bool
	Sorted      bool
	Peeled      bool
	FullyPeeled bool
	Extra       []string
}

// PackedRecord is one direct reference entry (and optional peeled ID) in packed-refs.
type PackedRecord struct {
	Name     reference.Name
	ID       object.ID
	PeeledID object.ID
}

// Value converts r into an immutable [reference.Value].
func (r PackedRecord) Value() (reference.Value, error) {
	if r.PeeledID.IsSet() {
		return reference.NewDirectPeeled(r.ID, r.PeeledID)
	}
	return reference.NewDirect(r.ID)
}

// PackedFile holds the parsed traits and records of a packed-refs file.
type PackedFile struct {
	Traits  PackedTraits
	Records []PackedRecord
}

// ParsePackedRefs decodes packed-refs bytes.
func ParsePackedRefs(ctx context.Context, format object.Format, data []byte, v reference.Validator) (PackedFile, error) {
	if ctx == nil {
		panic("files: nil context.Context in ParsePackedRefs is misuse")
	}
	if !format.Valid() {
		return PackedFile{}, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return PackedFile{}, err
	}
	if len(data) == 0 {
		return PackedFile{}, nil
	}

	var out PackedFile
	rest := data
	if rest[0] == '#' {
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: "unterminated packed-refs header"}
		}
		hdrLine := string(rest[:nl])
		if !strings.HasPrefix(hdrLine, PackedHeaderPrefix) {
			return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: "invalid packed-refs header prefix"}
		}
		out.Traits = ParsePackedTraits(hdrLine[len(PackedHeaderPrefix):])
		rest = rest[nl+1:]
	}

	hexLen := format.HexSize()
	prevName := ""
	canHavePeel := false

	for len(rest) > 0 {
		if err := ctx.Err(); err != nil {
			return PackedFile{}, err
		}
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: "unterminated packed-refs record"}
		}
		line := rest[:nl]
		rest = rest[nl+1:]

		if len(line) > 0 && line[0] == '^' {
			if !canHavePeel || len(line) != 1+hexLen {
				return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: "invalid peeled packed-refs line"}
			}
			peeledID, err := object.ParseIDBytes(format, line[1:])
			if err != nil || peeledID.IsNull() {
				return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: "invalid peeled object ID"}
			}
			last := &out.Records[len(out.Records)-1]
			last.PeeledID = peeledID
			canHavePeel = false
			continue
		}

		if len(line) <= hexLen+1 || line[hexLen] != ' ' {
			return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: "malformed packed-refs record"}
		}
		id, err := object.ParseIDBytes(format, line[:hexLen])
		if err != nil || id.IsNull() {
			return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: "invalid packed-refs object ID"}
		}
		rawName := string(line[hexLen+1:])
		name, err := reference.NewName(rawName)
		if err != nil {
			return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: err.Error()}
		}
		if err := reference.ValidateName(ctx, reference.ValidateOpLookup, name, v); err != nil {
			if !errors.Is(err, reference.ErrInvalidName) {
				return PackedFile{}, err
			}
			return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: err.Error()}
		}
		if out.Traits.Sorted && prevName != "" && rawName <= prevName {
			return PackedFile{}, &reference.CorruptError{Location: "packed-refs", Detail: "unsorted or duplicate packed-refs entry"}
		}
		prevName = rawName
		out.Records = append(out.Records, PackedRecord{
			Name: name,
			ID:   id,
		})
		canHavePeel = true
	}

	return out, nil
}

// ParsePackedTraits parses the space-separated trait list following
// [PackedHeaderPrefix] on a packed-refs header line.
func ParsePackedTraits(raw string) PackedTraits {
	t := PackedTraits{HasHeader: true}
	for _, field := range strings.Fields(raw) {
		switch field {
		case "sorted":
			t.Sorted = true
		case "peeled":
			t.Peeled = true
		case "fully-peeled":
			t.FullyPeeled = true
		default:
			t.Extra = append(t.Extra, field)
		}
	}
	return t
}

// FormatPackedRefs serializes records into canonical sorted packed-refs bytes
// with lowercase hex IDs.
func FormatPackedRefs(format object.Format, records []PackedRecord, peeled, fullyPeeled bool) ([]byte, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	sorted := slices.Clone(records)
	slices.SortFunc(sorted, func(a, b PackedRecord) int {
		return reference.Compare(a.Name, b.Name)
	})

	var buf bytes.Buffer
	buf.WriteString(PackedHeaderPrefix)
	if peeled {
		buf.WriteString("peeled ")
	}
	if fullyPeeled {
		buf.WriteString("fully-peeled ")
	}
	buf.WriteString("sorted \n")

	for i, rec := range sorted {
		if i > 0 && rec.Name == sorted[i-1].Name {
			return nil, &reference.DuplicateUpdateError{Target: rec.Name, Reason: "duplicate packed-refs record"}
		}
		if !rec.ID.IsSet() || rec.ID.IsNull() || rec.ID.Format() != format {
			return nil, &reference.InvalidNewValueError{Name: rec.Name, Reason: "invalid packed-refs record ID"}
		}
		if _, err := reference.NewName(rec.Name.String()); err != nil {
			return nil, err
		}
		buf.WriteString(rec.ID.String())
		buf.WriteByte(' ')
		buf.WriteString(rec.Name.String())
		buf.WriteByte('\n')
		if rec.PeeledID.IsSet() {
			if rec.PeeledID.IsNull() || rec.PeeledID.Format() != format {
				return nil, &reference.InvalidNewValueError{Name: rec.Name, Reason: "invalid packed-refs peeled ID"}
			}
			buf.WriteByte('^')
			buf.WriteString(rec.PeeledID.String())
			buf.WriteByte('\n')
		}
	}
	return buf.Bytes(), nil
}

// DefaultAutoPackMinRefs is the baseline loose-reference count threshold used
// by [DefaultAutoPackPolicy] when packed-refs is absent or smaller than 2 KiB.
const DefaultAutoPackMinRefs = 16

// AutoPackPolicy determines the loose-reference count threshold at which
// automatic reference packing becomes due given the observed packed-refs byte
// size.
type AutoPackPolicy interface {
	AutoPackThreshold(packedBytes int64) int
}

// AutoPackPolicyFunc adapts a plain function to [AutoPackPolicy].
type AutoPackPolicyFunc func(packedBytes int64) int

// AutoPackThreshold invokes f(packedBytes), or delegates to
// [DefaultAutoPackPolicy] when f is nil.
func (f AutoPackPolicyFunc) AutoPackThreshold(packedBytes int64) int {
	if f == nil {
		return defaultAutoPackThreshold(packedBytes)
	}
	return f(packedBytes)
}

// DefaultAutoPackPolicy returns a monotonic logarithmic auto-pack policy with
// a minimum floor of [DefaultAutoPackMinRefs] that grows by 4 references per
// doubling of packed-refs kibibyte size above 1 KiB.
func DefaultAutoPackPolicy() AutoPackPolicy {
	return AutoPackPolicyFunc(defaultAutoPackThreshold)
}

func defaultAutoPackThreshold(packedBytes int64) int {
	if packedBytes < 1024 {
		return DefaultAutoPackMinRefs
	}
	kib := uint64(packedBytes / 1024)
	return DefaultAutoPackMinRefs + 4*(bits.Len64(kib)-1)
}

// PackedMergeInput configures a pure packed-refs merge and trait transition
// calculation over an existing [PackedFile] and a loose-reference snapshot.
type PackedMergeInput struct {
	Original       PackedFile
	HadPacked      bool
	Loose          map[string]reference.SnapshotEntry
	AcceptLoose    func(name reference.Name) bool
	Peel           func(ctx context.Context, id object.ID) (peeledID object.ID, isTag bool, err error)
	PeelTraitMatch func(rawName string) bool
}

// PackedMergeOutput holds the merged, byte-sorted packed-refs records,
// resulting header traits, and loose direct references eligible for pruning.
type PackedMergeOutput struct {
	Records         []PackedRecord
	Peeled          bool
	FullyPeeled     bool
	PruneCandidates []reference.Name
}

// MergePackedRefs merges eligible loose direct references from in.Loose over
// in.Original, optionally peeling tag targets via in.Peel and computing the
// resulting peeled/fully-peeled header traits and sorted prune candidates.
func MergePackedRefs(ctx context.Context, in PackedMergeInput) (PackedMergeOutput, error) {
	if ctx == nil {
		panic("files: nil context.Context in MergePackedRefs is misuse")
	}
	if err := ctx.Err(); err != nil {
		return PackedMergeOutput{}, err
	}

	merged := make(map[string]PackedRecord, len(in.Original.Records)+len(in.Loose))
	knownPeelComplete := make(map[string]bool, len(in.Original.Records)+len(in.Loose))
	for _, r := range in.Original.Records {
		k := r.Name.String()
		merged[k] = r
		// Only PeeledID.IsSet() or FullyPeeled proves a packed record's peel status across
		// arbitrary per-call PeelTraitMatch predicates: packed-refs headers do not
		// record which namespace pattern produced a prior "peeled" trait, so an
		// unpeeled record in a non-FullyPeeled file cannot be assumed verified when
		// Peel == nil and PeelTraitMatch may differ from the prior writer's matcher.
		if r.PeeledID.IsSet() || in.Original.Traits.FullyPeeled {
			knownPeelComplete[k] = true
		}
	}

	if in.Peel != nil {
		origKeys := make([]string, 0, len(merged))
		for k := range merged {
			origKeys = append(origKeys, k)
		}
		slices.Sort(origKeys)
		for _, k := range origKeys {
			if err := ctx.Err(); err != nil {
				return PackedMergeOutput{}, err
			}
			r := merged[k]
			if !r.PeeledID.IsSet() {
				pID, isTag, pErr := in.Peel(ctx, r.ID)
				if pErr != nil {
					return PackedMergeOutput{}, pErr
				}
				if isTag && pID.IsSet() && !pID.IsNull() {
					r.PeeledID = pID
					merged[k] = r
				}
			}
			knownPeelComplete[k] = true
		}
	}

	var pruneCandidates []reference.Name
	looseNames := make([]string, 0, len(in.Loose))
	for k := range in.Loose {
		looseNames = append(looseNames, k)
	}
	slices.Sort(looseNames)

	for _, k := range looseNames {
		if err := ctx.Err(); err != nil {
			return PackedMergeOutput{}, err
		}
		se := in.Loose[k]
		if se.Broken || se.ExcludedFromEach || !se.Value.IsDirect() {
			continue
		}
		nameObj, nErr := reference.NewName(k)
		if nErr != nil || (in.AcceptLoose != nil && !in.AcceptLoose(nameObj)) {
			continue
		}

		rec := PackedRecord{
			Name: nameObj,
			ID:   se.Value.TargetID(),
		}
		complete := false
		if peeled, hasPeeled := se.Value.PeeledID(); hasPeeled {
			rec.PeeledID = peeled
			complete = true
		} else if in.Peel != nil {
			pID, isTag, pErr := in.Peel(ctx, rec.ID)
			if pErr != nil {
				return PackedMergeOutput{}, pErr
			}
			if isTag && pID.IsSet() && !pID.IsNull() {
				rec.PeeledID = pID
			}
			complete = true
		} else if prev, hadPrev := merged[k]; hadPrev && prev.ID == rec.ID {
			if prev.PeeledID.IsSet() {
				rec.PeeledID = prev.PeeledID
			}
			complete = knownPeelComplete[k]
		}
		merged[k] = rec
		knownPeelComplete[k] = complete
		pruneCandidates = append(pruneCandidates, nameObj)
	}

	records := make([]PackedRecord, 0, len(merged))
	for _, r := range merged {
		records = append(records, r)
	}
	slices.SortFunc(records, func(a, b PackedRecord) int {
		return reference.Compare(a.Name, b.Name)
	})

	peeledTrait := false
	fullyPeeledTrait := false
	if in.Peel != nil {
		peeledTrait = true
		fullyPeeledTrait = true
	} else {
		if len(records) > 0 || (in.HadPacked && in.Original.Traits.FullyPeeled) {
			fullyPeeledTrait = true
			for _, r := range records {
				if !knownPeelComplete[r.Name.String()] {
					fullyPeeledTrait = false
					break
				}
			}
		}
		if in.PeelTraitMatch != nil && (len(records) > 0 || (in.HadPacked && (in.Original.Traits.Peeled || in.Original.Traits.FullyPeeled))) {
			peeledTrait = true
			for _, r := range records {
				if in.PeelTraitMatch(r.Name.String()) && !knownPeelComplete[r.Name.String()] {
					peeledTrait = false
					break
				}
			}
		}
	}

	return PackedMergeOutput{
		Records:         records,
		Peeled:          peeledTrait,
		FullyPeeled:     fullyPeeledTrait,
		PruneCandidates: pruneCandidates,
	}, nil
}
