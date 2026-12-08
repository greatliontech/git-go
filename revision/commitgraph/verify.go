package commitgraph

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
)

// FindingKind classifies a structural or object-correspondence verification finding.
type FindingKind string

const (
	// FindingInvalidHeader indicates a truncated or malformed commit-graph header.
	FindingInvalidHeader FindingKind = "invalid-header"
	// FindingFormatMismatch indicates a hash-format mismatch across layers or against the object store.
	FindingFormatMismatch FindingKind = "format-mismatch"
	// FindingInvalidChunkTable indicates a truncated, unsorted, duplicate, or out-of-bounds chunk table.
	FindingInvalidChunkTable FindingKind = "invalid-chunk-table"
	// FindingMissingRequiredChunk indicates that OIDF, OIDL, or CDAT is absent.
	FindingMissingRequiredChunk FindingKind = "missing-required-chunk"
	// FindingInvalidChunkSize indicates a chunk byte length incompatible with its record layout or commit count.
	FindingInvalidChunkSize FindingKind = "invalid-chunk-size"
	// FindingChecksumMismatch indicates that a layer's trailing checksum does not match its preceding bytes.
	FindingChecksumMismatch FindingKind = "checksum-mismatch"
	// FindingFanoutOrder indicates non-monotonic entries in the 256-entry OIDF fanout table.
	FindingFanoutOrder FindingKind = "fanout-order"
	// FindingFanoutMismatch indicates disagreement between OIDF fanout counts and OIDL object-ID first bytes.
	FindingFanoutMismatch FindingKind = "fanout-mismatch"
	// FindingIDOrder indicates unsorted or duplicate commit IDs in OIDL.
	FindingIDOrder FindingKind = "id-order"
	// FindingInvalidParentPosition indicates a parent graph position outside the layer and its base layers.
	FindingInvalidParentPosition FindingKind = "invalid-parent-position"
	// FindingInvalidExtraEdges indicates an out-of-bounds or unterminated octopus parent list in EDGE.
	FindingInvalidExtraEdges FindingKind = "invalid-extra-edges"
	// FindingInvalidGenerationData indicates malformed GDA2/GDO2 generation-data or overflow tables.
	FindingInvalidGenerationData FindingKind = "invalid-generation-data"
	// FindingInvalidBloomChunk indicates mismatched or out-of-bounds BIDX/BDAT changed-path Bloom chunks.
	FindingInvalidBloomChunk FindingKind = "invalid-bloom-chunk"
	// FindingChainFormat indicates a malformed commit-graph-chain manifest file.
	FindingChainFormat FindingKind = "chain-format"
	// FindingMissingLayer indicates that a split-chain layer referenced by the manifest is absent.
	FindingMissingLayer FindingKind = "missing-layer"
	// FindingBaseMismatch indicates that a layer's BASE chunk disagrees with the preceding chain layers.
	FindingBaseMismatch FindingKind = "base-mismatch"
	// FindingCommitMissing indicates that a graphed commit is absent from the authoritative object store.
	FindingCommitMissing FindingKind = "commit-missing"
	// FindingCommitUnreadable indicates an operational or corruption error reading an authoritative commit.
	FindingCommitUnreadable FindingKind = "commit-unreadable"
	// FindingTreeMismatch indicates that a commit record's root tree ID disagrees with the commit object.
	FindingTreeMismatch FindingKind = "tree-mismatch"
	// FindingParentCountMismatch indicates that a commit record's parent count disagrees with the commit object.
	FindingParentCountMismatch FindingKind = "parent-count-mismatch"
	// FindingParentMismatch indicates that a commit record's parent IDs or order disagree with the commit object.
	FindingParentMismatch FindingKind = "parent-mismatch"
	// FindingCommitterTimeMismatch indicates that a commit record's 34-bit timestamp disagrees with the commit object.
	FindingCommitterTimeMismatch FindingKind = "committer-time-mismatch"
	// FindingMixedZeroGeneration indicates mixed zero and non-zero topological levels within a graph.
	FindingMixedZeroGeneration FindingKind = "mixed-zero-generation"
	// FindingTopologicalLevelMismatch indicates an invalid or non-monotonic topological generation level.
	FindingTopologicalLevelMismatch FindingKind = "topological-level-mismatch"
	// FindingCorrectedDateMismatch indicates an invalid or non-monotonic corrected committer date.
	FindingCorrectedDateMismatch FindingKind = "corrected-date-mismatch"
	// FindingCycle indicates a directed cycle in the commit graph's parent edges.
	FindingCycle FindingKind = "graph-cycle"
	// FindingBloomFalseNegative indicates that a commit's Bloom filter answered definitely-not for an actually changed path.
	FindingBloomFalseNegative FindingKind = "bloom-false-negative"
)

// Finding records a single verification defect on a commit-graph file, chain,
// or commit record. Record is -1 when the finding applies to the file or chain
// as a whole rather than a specific local commit record.
type Finding struct {
	Kind     FindingKind
	Location string
	Record   int
	CommitID object.ID
	Path     string
	Expected string
	Observed string
	Detail   string
}

// VerifyOptions configures commit-graph verification.
type VerifyOptions struct {
	// Shallow examines only the newest tip layer of a split chain, leaving base
	// layers unexamined and reported in VerifyReport.UnexaminedLayers.
	Shallow bool
}

// DefaultVerifyOptions returns [VerifyOptions] configured for full chain verification.
func DefaultVerifyOptions() VerifyOptions {
	return VerifyOptions{}
}

// VerifyReport holds the complete outcome of a commit-graph verification pass.
type VerifyReport struct {
	Absent           bool
	ExaminedLayers   []string
	UnexaminedLayers []string
	Findings         []Finding
}

// StoreVerifier is implemented by object stores that support read-only
// commit-graph verification against authoritative objects.
type StoreVerifier interface {
	VerifyCommitGraph(ctx context.Context, opts VerifyOptions) (VerifyReport, error)
}

// Clean reports whether zero verification findings were recorded.
func (r VerifyReport) Clean() bool {
	return len(r.Findings) == 0
}

// RawLayerData supplies raw layer file bytes (or Missing: true) for [VerifyChainBytes].
type RawLayerData struct {
	ExpectedChecksum object.ID
	Location         string
	Data             []byte
	Missing          bool
}

// LayerLoader loads raw split commit-graph layer bytes by layer checksum during
// [VerifyChainBytes] and [VerifyChainBytesAgainstObjects].
//
// LoadLayer is invoked sequentially on the caller's goroutine with no internal
// package locks held, must honor ctx cancellation, and may return any error
// (which aborts verification and propagates to the caller). Returned
// [RawLayerData.Data] slices are treated as read-only and cloned before
// retention. When a layer file does not exist in any source, LoadLayer returns
// RawLayerData{ExpectedChecksum: checksum, Location: ..., Missing: true}, nil.
type LayerLoader interface {
	LoadLayer(ctx context.Context, checksum object.ID) (RawLayerData, error)
}

// LayerLoaderFunc adapts a function to [LayerLoader]. Calling LoadLayer on a
// nil LayerLoaderFunc panics if ctx is nil, returns ctx.Err() if cancelled, and
// otherwise returns [*object.CapabilityUnavailableError].
type LayerLoaderFunc func(ctx context.Context, checksum object.ID) (RawLayerData, error)

// LoadLayer invokes f(ctx, checksum), guarding nil ctx and nil f.
func (f LayerLoaderFunc) LoadLayer(ctx context.Context, checksum object.ID) (RawLayerData, error) {
	if err := checkContext(ctx); err != nil {
		return RawLayerData{}, err
	}
	if f == nil {
		return RawLayerData{}, &object.CapabilityUnavailableError{
			Capability: "commitgraph.LayerLoader",
			Subject:    "commitgraph.LayerLoaderFunc.LoadLayer",
		}
	}
	return f(ctx, checksum)
}

// VerifyBytes validates the envelope, chunk spans, trailer checksum, fanout,
// OIDL order, and record bounds of a single commit-graph byte buffer, returning
// structured findings rather than failing on damaged content.
func VerifyBytes(format object.Format, data []byte, location string) ([]Finding, *File, error) {
	if !format.Valid() {
		return nil, nil, &object.InvalidIDError{Format: format}
	}
	findings, f, err := decodeAndValidateFile(format, slices.Clone(data), location, false)
	if err != nil {
		return nil, nil, err
	}
	// Also report unpaired BIDX/BDAT or unsupported BloomSettings during explicit verification.
	if f != nil {
		extra := checkExtraLayerFindings(f)
		findings = append(findings, extra...)
		if len(extra) > 0 {
			return findings, nil, nil
		}
		for _, fd := range findings {
			if fd.Kind != FindingChecksumMismatch {
				return findings, nil, nil
			}
		}
		if len(findings) > 0 {
			// Return nil *File from VerifyBytes so callers never mistake a checksum-damaged
			// file for a valid File, while VerifyBytesAgainstObjects can still inspect records.
			return findings, nil, nil
		}
	} else {
		// Check whether InspectBytes spotted unpaired Bloom chunks on a checksum-damaged file.
		findings = append(findings, checkRawBloomPairing(data, location)...)
	}
	return findings, f, nil
}

// VerifyBytesAgainstObjects validates raw single-file commit-graph bytes both
// structurally (envelope, chunks, checksum, fanout, OIDL, positions) and against
// authoritative objects in base whenever record spans decode safely.
func VerifyBytesAgainstObjects(
	ctx context.Context,
	format object.Format,
	data []byte,
	location string,
	base object.Reader,
	opts VerifyOptions,
) (VerifyReport, error) {
	if ctx == nil {
		panic("commitgraph: nil context.Context is misuse")
	}
	if base == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "commitgraph.VerifyBytesAgainstObjects",
		}
	}
	if !format.Valid() {
		return VerifyReport{}, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}
	findings, safeFile, err := decodeAndValidateFile(format, slices.Clone(data), location, false)
	if err != nil {
		return VerifyReport{}, err
	}
	if safeFile == nil {
		findings = append(findings, checkRawBloomPairing(data, location)...)
		return VerifyReport{
			ExaminedLayers: []string{location},
			Findings:       findings,
		}, nil
	}
	extra := checkExtraLayerFindings(safeFile)
	if len(findings) == 0 && len(extra) == 0 {
		return VerifyAgainstObjects(ctx, safeFile, base, opts)
	}
	// Structural spans decoded safely (e.g. checksum mismatch only): run object
	// verification too without marking safeFile verified for transparent reads.
	objRep, err := verifyGraphAgainstObjectsInternal(ctx, safeFile, base, opts, false, true)
	if err != nil {
		return VerifyReport{}, err
	}
	combined := make([]Finding, 0, len(findings)+len(extra)+len(objRep.Findings))
	combined = append(combined, findings...)
	combined = append(combined, extra...)
	combined = append(combined, objRep.Findings...)
	objRep.Findings = combined
	return objRep, nil
}

func checkExtraLayerFindings(f *File) []Finding {
	var out []Finding
	var hasBIDX, hasBDAT bool
	for _, sp := range f.Chunks() {
		if sp.ID == ChunkBloomIndexes {
			hasBIDX = true
		}
		if sp.ID == ChunkBloomData {
			hasBDAT = true
		}
	}
	if hasBIDX != hasBDAT {
		out = append(out, Finding{
			Kind:     FindingInvalidBloomChunk,
			Location: f.Location(),
			Record:   -1,
			Detail:   "unpaired BIDX or BDAT chunk",
		})
	} else if settings, ok := f.RawBloomSettings(); ok && !settings.Supported() {
		out = append(out, Finding{
			Kind:     FindingInvalidBloomChunk,
			Location: f.Location(),
			Record:   -1,
			Detail:   fmt.Sprintf("unsupported Bloom settings (version=%d, hashes=%d, bits=%d)", settings.HashVersion, settings.NumHashes, settings.BitsPerEntry),
		})
	}
	return out
}

func isUnreadableObjectFindingErr(err error) bool {
	return errors.Is(err, object.ErrCorrupt) ||
		errors.Is(err, object.ErrMalformedObject) ||
		errors.Is(err, object.ErrMissingField) ||
		errors.Is(err, object.ErrDuplicateField) ||
		errors.Is(err, object.ErrTimeOutOfRange) ||
		errors.Is(err, object.ErrUnexpectedObjectType) ||
		errors.Is(err, object.ErrInvalidKind) ||
		errors.Is(err, object.ErrLengthMismatch) ||
		errors.Is(err, object.ErrCollisionDetected)
}

func isMissingOrUnreadableSubObjectErr(err error) bool {
	return errors.Is(err, object.ErrNotFound) ||
		errors.Is(err, promisor.ErrPromised) ||
		isUnreadableObjectFindingErr(err)
}

func checkRawBloomPairing(data []byte, location string) []Finding {
	rep := InspectBytes(data)
	var hasBIDX, hasBDAT bool
	for _, sp := range rep.Chunks {
		if sp.ID == ChunkBloomIndexes {
			hasBIDX = true
		}
		if sp.ID == ChunkBloomData {
			hasBDAT = true
		}
	}
	if hasBIDX != hasBDAT {
		return []Finding{{
			Kind:     FindingInvalidBloomChunk,
			Location: location,
			Record:   -1,
			Detail:   "unpaired BIDX or BDAT chunk",
		}}
	}
	return nil
}

// VerifyFile checks structural invariants on an already-opened [*File].
func VerifyFile(f *File) ([]Finding, error) {
	if f == nil {
		return nil, nil
	}
	findings, _, err := VerifyBytes(f.Format(), f.Bytes(), f.Location())
	return findings, err
}

// VerifyChain checks structural and cross-layer invariants on an already-opened [*Chain].
func VerifyChain(c *Chain, opts VerifyOptions) (VerifyReport, error) {
	if c == nil {
		return VerifyReport{Absent: true}, nil
	}
	layers := c.Layers()
	var rep VerifyReport
	startIdx := 0
	if opts.Shallow && len(layers) > 1 {
		startIdx = len(layers) - 1
		for i := range startIdx {
			rep.UnexaminedLayers = append(rep.UnexaminedLayers, layers[i].Location())
		}
	}
	for i := startIdx; i < len(layers); i++ {
		rep.ExaminedLayers = append(rep.ExaminedLayers, layers[i].Location())
		fFindings, err := VerifyFile(layers[i])
		if err != nil {
			return VerifyReport{}, err
		}
		rep.Findings = append(rep.Findings, fFindings...)
	}
	return rep, nil
}

// VerifyChainBytes validates a raw commit-graph-chain file and its raw layer
// files, returning structural/checksum/base findings as data and, when clean
// with zero unexamined layers, the opened [*Chain].
func VerifyChainBytes(
	ctx context.Context,
	format object.Format,
	chainData []byte,
	chainLocation string,
	loader LayerLoader,
	opts VerifyOptions,
) (VerifyReport, *Chain, error) {
	if ctx == nil {
		panic("commitgraph: nil context.Context is misuse")
	}
	if fn, ok := loader.(LayerLoaderFunc); ok && fn == nil {
		loader = nil
	}
	if loader == nil {
		return VerifyReport{}, nil, &object.CapabilityUnavailableError{
			Capability: "commitgraph.LayerLoader",
			Subject:    "commitgraph.VerifyChainBytes",
		}
	}
	if !format.Valid() {
		return VerifyReport{}, nil, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, nil, err
	}
	rep, safeChain, err := verifyChainBytesInternal(ctx, format, chainData, chainLocation, loader, opts)
	if err != nil || len(rep.Findings) > 0 || len(rep.UnexaminedLayers) > 0 {
		return rep, nil, err
	}
	return rep, safeChain, nil
}

func verifyChainBytesInternal(
	ctx context.Context,
	format object.Format,
	chainData []byte,
	chainLocation string,
	loader LayerLoader,
	opts VerifyOptions,
) (VerifyReport, *Chain, error) {
	checksums, err := ParseChainFile(format, chainData, chainLocation)
	if err != nil {
		return VerifyReport{
			Findings: []Finding{{
				Kind:     FindingChainFormat,
				Location: chainLocation,
				Record:   -1,
				Detail:   err.Error(),
			}},
		}, nil, nil
	}
	if len(checksums) > maxChainLayers {
		return VerifyReport{
			Findings: []Finding{{
				Kind:     FindingChainFormat,
				Location: chainLocation,
				Record:   -1,
				Detail:   fmt.Sprintf("commit-graph-chain layer count %d exceeds %d", len(checksums), maxChainLayers),
			}},
		}, nil, nil
	}

	var rep VerifyReport
	startIdx := 0
	if opts.Shallow && len(checksums) > 1 {
		startIdx = len(checksums) - 1
	}

	inputs := make([]LayerInput, 0, len(checksums))
	allSafe := true
	for i, csum := range checksums {
		if err := ctx.Err(); err != nil {
			return VerifyReport{}, nil, err
		}
		rawLayer, sErr := loader.LoadLayer(ctx, csum)
		if sErr != nil {
			return VerifyReport{}, nil, sErr
		}
		loc := rawLayer.Location
		if loc == "" {
			loc = fmt.Sprintf("graph-%s.graph", csum)
		}
		if i < startIdx {
			rep.UnexaminedLayers = append(rep.UnexaminedLayers, loc)
			if rawLayer.Missing {
				allSafe = false
				rep.Findings = append(rep.Findings, Finding{
					Kind:     FindingMissingLayer,
					Location: loc,
					Record:   -1,
					Expected: csum.String(),
					Detail:   fmt.Sprintf("missing commit-graph chain layer %s", csum),
				})
				continue
			}
			// Shallow mode: decode only minimal header/TOC/OIDF count/OIDL-CDAT bounds
			// without hashing base payload or checking base OIDL/OIDF/BIDX/GDA2 invariants.
			minFindings, safeBase := decodeMinimalShallowBaseFile(format, slices.Clone(rawLayer.Data), loc)
			if safeBase == nil {
				allSafe = false
				rep.Findings = append(rep.Findings, minFindings...)
				continue
			}
			if safeBase.Checksum() != csum {
				rep.Findings = append(rep.Findings, Finding{
					Kind:     FindingChecksumMismatch,
					Location: loc,
					Record:   -1,
					Expected: csum.String(),
					Observed: safeBase.Checksum().String(),
					Detail:   "layer trailer checksum does not match commit-graph-chain entry",
				})
			}
			inputs = append(inputs, LayerInput{File: safeBase, Location: loc, Local: true})
			continue
		}

		rep.ExaminedLayers = append(rep.ExaminedLayers, loc)
		if rawLayer.Missing {
			allSafe = false
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingMissingLayer,
				Location: loc,
				Record:   -1,
				Expected: csum.String(),
				Detail:   fmt.Sprintf("missing commit-graph chain layer %s", csum),
			})
			continue
		}
		fFindings, safeFile, vErr := decodeAndValidateFile(format, slices.Clone(rawLayer.Data), loc, false)
		if vErr != nil {
			return VerifyReport{}, nil, vErr
		}
		rep.Findings = append(rep.Findings, fFindings...)
		if safeFile == nil {
			rep.Findings = append(rep.Findings, checkRawBloomPairing(rawLayer.Data, loc)...)
			allSafe = false
			continue
		}
		extra := checkExtraLayerFindings(safeFile)
		rep.Findings = append(rep.Findings, extra...)

		if safeFile.Checksum() != csum {
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingChecksumMismatch,
				Location: loc,
				Record:   -1,
				Expected: csum.String(),
				Observed: safeFile.Checksum().String(),
				Detail:   "layer trailer checksum does not match commit-graph-chain entry",
			})
		}
		if int(safeFile.NumBaseGraphs()) != i {
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingBaseMismatch,
				Location: loc,
				Record:   -1,
				Expected: fmt.Sprintf("%d", i),
				Observed: fmt.Sprintf("%d", safeFile.NumBaseGraphs()),
				Detail:   "layer base graph count does not match chain position",
			})
		} else {
			bases := safeFile.BaseChecksums()
			if len(bases) == i {
				for b := range i {
					if bases[b] != checksums[b] {
						rep.Findings = append(rep.Findings, Finding{
							Kind:     FindingBaseMismatch,
							Location: loc,
							Record:   -1,
							Expected: checksums[b].String(),
							Observed: bases[b].String(),
							Detail:   fmt.Sprintf("BASE[%d] does not match chain checksum", b),
						})
					}
				}
			}
		}
		inputs = append(inputs, LayerInput{File: safeFile, Location: loc, Local: true})
	}

	if !allSafe || len(inputs) != len(checksums) {
		return rep, nil, nil
	}
	chain, cErr := openChainForVerify(format, inputs, opts.Shallow)
	if cErr != nil {
		var ce *object.CorruptError
		loc := chainLocation
		detail := cErr.Error()
		var cid object.ID
		if errors.As(cErr, &ce) {
			if ce.Location != "" {
				loc = ce.Location
			}
			detail = ce.Detail
			cid = ce.ID
		}
		rep.Findings = append(rep.Findings, Finding{
			Kind:     FindingInvalidParentPosition,
			Location: loc,
			Record:   -1,
			CommitID: cid,
			Detail:   detail,
		})
		return rep, nil, nil
	}
	return rep, chain, nil
}

// VerifyChainBytesAgainstObjects validates a raw commit-graph-chain file and
// its raw layer files both structurally and against authoritative objects in base.
func VerifyChainBytesAgainstObjects(
	ctx context.Context,
	format object.Format,
	chainData []byte,
	chainLocation string,
	loader LayerLoader,
	base object.Reader,
	opts VerifyOptions,
) (VerifyReport, error) {
	if ctx == nil {
		panic("commitgraph: nil context.Context is misuse")
	}
	if fn, ok := loader.(LayerLoaderFunc); ok && fn == nil {
		loader = nil
	}
	if loader == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "commitgraph.LayerLoader",
			Subject:    "commitgraph.VerifyChainBytesAgainstObjects",
		}
	}
	if base == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "commitgraph.VerifyChainBytesAgainstObjects",
		}
	}
	if !format.Valid() {
		return VerifyReport{}, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}
	rep, safeChain, err := verifyChainBytesInternal(ctx, format, chainData, chainLocation, loader, opts)
	if err != nil || safeChain == nil {
		return rep, err
	}
	objRep, err := verifyGraphAgainstObjectsInternal(ctx, safeChain, base, opts, len(rep.Findings) == 0 && !opts.Shallow, true)
	if err != nil {
		return VerifyReport{}, err
	}
	rep.Findings = append(rep.Findings, objRep.Findings...)
	return rep, nil
}

// VerifyAgainstObjects verifies src against authoritative objects in base,
// checking commit presence/readability, tree IDs, parent IDs (order and count),
// committer timestamps, recomputed topological levels and corrected dates,
// mixed zero/nonzero legacy levels, and changed-path Bloom filter membership.
func VerifyAgainstObjects(
	ctx context.Context,
	src Source,
	base object.Reader,
	opts VerifyOptions,
) (VerifyReport, error) {
	if ctx == nil {
		panic("commitgraph: nil context.Context is misuse")
	}
	if base == nil {
		return VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "commitgraph.VerifyAgainstObjects",
		}
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}
	if fn, ok := src.(SourceFunc); ok && fn == nil {
		src = nil
	}
	if src == nil {
		return VerifyReport{Absent: true}, nil
	}

	g, err := src.CommitGraph(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, object.ErrStorageFailure) {
			return VerifyReport{}, err
		}
		if errors.Is(err, object.ErrFormatMismatch) {
			return VerifyReport{
				Findings: []Finding{{
					Kind:   FindingFormatMismatch,
					Record: -1,
					Detail: err.Error(),
				}},
			}, nil
		}
		if errors.Is(err, object.ErrCorrupt) {
			var ce *object.CorruptError
			var loc string
			detail := err.Error()
			if errors.As(err, &ce) {
				loc = ce.Location
				detail = ce.Detail
			}
			return VerifyReport{
				Findings: []Finding{{
					Kind:     FindingInvalidHeader,
					Location: loc,
					Record:   -1,
					Detail:   detail,
				}},
			}, nil
		}
		return VerifyReport{}, err
	}
	if g == nil {
		return VerifyReport{Absent: true}, nil
	}
	return verifyGraphAgainstObjectsInternal(ctx, g, base, opts, true, false)
}

func verifyGraphAgainstObjectsInternal(
	ctx context.Context,
	g Graph,
	base object.Reader,
	opts VerifyOptions,
	allowMarkVerified bool,
	skipLayerStructuralVerify bool,
) (VerifyReport, error) {
	authBase := UnwrapAuthoritativeReader(base)
	if bf, ok := object.UnwrapAs[object.Formatter](authBase); ok && bf.Format().Valid() && g.Format() != bf.Format() {
		return VerifyReport{
			Findings: []Finding{{
				Kind:     FindingFormatMismatch,
				Location: graphLocation(g),
				Record:   -1,
				Expected: bf.Format().String(),
				Observed: g.Format().String(),
				Detail:   "commit-graph format does not match object source format",
			}},
		}, nil
	}

	// Standalone split layer missing its base chain layers.
	if f, isFile := g.(*File); isFile && f.NumBaseGraphs() > 0 {
		var rep VerifyReport
		rep.ExaminedLayers = []string{f.Location()}
		for _, bid := range f.BaseChecksums() {
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingMissingLayer,
				Location: f.Location(),
				Record:   -1,
				Expected: bid.String(),
				Detail:   fmt.Sprintf("missing base commit-graph layer %s", bid),
			})
		}
		return rep, nil
	}

	var rep VerifyReport
	layers := g.Layers()
	startLayerIdx := 0
	var startGlobalPos uint32
	if opts.Shallow && len(layers) > 1 {
		startLayerIdx = len(layers) - 1
		for i := range startLayerIdx {
			rep.UnexaminedLayers = append(rep.UnexaminedLayers, layers[i].Location())
			startGlobalPos += layers[i].NumCommits()
		}
	}
	for i := startLayerIdx; i < len(layers); i++ {
		rep.ExaminedLayers = append(rep.ExaminedLayers, layers[i].Location())
		if !skipLayerStructuralVerify {
			lFindings, lErr := VerifyFile(layers[i])
			if lErr != nil {
				return VerifyReport{}, lErr
			}
			rep.Findings = append(rep.Findings, lFindings...)
		}
	}

	totalCommits := g.NumCommits()
	type verifiedEntry struct {
		data       CommitData
		authCommit object.Commit
		authTree   object.Tree
		authPIDs   []object.ID
		authSec    int64
		authOK     bool
	}
	entries := make(map[uint32]*verifiedEntry, totalCommits-startGlobalPos)
	examinedPosByID := make(map[object.ID]uint32, totalCommits-startGlobalPos)

	// Per-layer mixed zero/nonzero topological level tracking.
	type layerZeroTracker struct {
		sawZero    bool
		zeroID     object.ID
		sawNonZero bool
		nonZeroID  object.ID
	}
	layerZeros := make(map[int]*layerZeroTracker)

	for pos := startGlobalPos; pos < totalCommits; pos++ {
		if err := ctx.Err(); err != nil {
			return VerifyReport{}, err
		}
		data, err := g.CommitDataAt(pos)
		if err != nil {
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingInvalidParentPosition,
				Location: graphLocation(g),
				Record:   int(pos),
				Detail:   err.Error(),
			})
			continue
		}

		zt := layerZeros[data.LayerIndex]
		if zt == nil {
			zt = &layerZeroTracker{}
			layerZeros[data.LayerIndex] = zt
		}
		if data.TopologicalLevel == 0 {
			if !zt.sawZero {
				zt.sawZero = true
				zt.zeroID = data.CommitID
			}
		} else {
			if !zt.sawNonZero {
				zt.sawNonZero = true
				zt.nonZeroID = data.CommitID
			}
		}

		ve := &verifiedEntry{data: data}
		entries[pos] = ve
		examinedPosByID[data.CommitID] = pos

		obj, oErr := authBase.Object(ctx, data.CommitID)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				rep.Findings = append(rep.Findings, Finding{
					Kind:     FindingCommitMissing,
					Location: data.Location,
					Record:   int(data.LocalPosition),
					CommitID: data.CommitID,
					Detail:   oErr.Error(),
				})
				continue
			}
			if isUnreadableObjectFindingErr(oErr) {
				rep.Findings = append(rep.Findings, Finding{
					Kind:     FindingCommitUnreadable,
					Location: data.Location,
					Record:   int(data.LocalPosition),
					CommitID: data.CommitID,
					Detail:   oErr.Error(),
				})
				continue
			}
			return VerifyReport{}, oErr
		}
		if obj.Kind() != object.KindCommit {
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingCommitUnreadable,
				Location: data.Location,
				Record:   int(data.LocalPosition),
				CommitID: data.CommitID,
				Expected: object.KindCommit.String(),
				Observed: obj.Kind().String(),
				Detail:   fmt.Sprintf("object %s has kind %s, expected commit", data.CommitID, obj.Kind()),
			})
			continue
		}

		authC := object.BindReader(obj, authBase).(object.Commit)
		authTree, tErr := authC.Tree(ctx)
		if tErr != nil {
			if !isMissingOrUnreadableSubObjectErr(tErr) {
				return VerifyReport{}, tErr
			}
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingCommitUnreadable,
				Location: data.Location,
				Record:   int(data.LocalPosition),
				CommitID: data.CommitID,
				Detail:   tErr.Error(),
			})
			continue
		}
		authParents, pErr := authC.Parents(ctx)
		if pErr != nil {
			if !isMissingOrUnreadableSubObjectErr(pErr) {
				return VerifyReport{}, pErr
			}
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingCommitUnreadable,
				Location: data.Location,
				Record:   int(data.LocalPosition),
				CommitID: data.CommitID,
				Detail:   pErr.Error(),
			})
			continue
		}
		authIdent, cErr := authC.Committer(ctx)
		if cErr != nil {
			if !isMissingOrUnreadableSubObjectErr(cErr) {
				return VerifyReport{}, cErr
			}
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingCommitUnreadable,
				Location: data.Location,
				Record:   int(data.LocalPosition),
				CommitID: data.CommitID,
				Detail:   cErr.Error(),
			})
			continue
		}

		ve.authCommit = authC
		ve.authTree = object.BindReader(authTree, authBase).(object.Tree)
		ve.authSec = authIdent.When.Seconds
		ve.authPIDs = make([]object.ID, len(authParents))
		for i, p := range authParents {
			ve.authPIDs[i] = p.ID()
		}
		ve.authOK = true

		if data.TreeID != authTree.ID() {
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingTreeMismatch,
				Location: data.Location,
				Record:   int(data.LocalPosition),
				CommitID: data.CommitID,
				Expected: authTree.ID().String(),
				Observed: data.TreeID.String(),
				Detail:   "root tree ID in commit-graph disagrees with commit object",
			})
		}

		commonLen := min(len(data.ParentIDs), len(ve.authPIDs))
		for i := range commonLen {
			if data.ParentIDs[i] != ve.authPIDs[i] {
				rep.Findings = append(rep.Findings, Finding{
					Kind:     FindingParentMismatch,
					Location: data.Location,
					Record:   int(data.LocalPosition),
					CommitID: data.CommitID,
					Expected: ve.authPIDs[i].String(),
					Observed: data.ParentIDs[i].String(),
					Detail:   fmt.Sprintf("parent[%d] in commit-graph disagrees with commit object", i),
				})
			}
		}
		if len(data.ParentIDs) != len(ve.authPIDs) {
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingParentCountMismatch,
				Location: data.Location,
				Record:   int(data.LocalPosition),
				CommitID: data.CommitID,
				Expected: fmt.Sprintf("%d", len(ve.authPIDs)),
				Observed: fmt.Sprintf("%d", len(data.ParentIDs)),
				Detail:   "parent list length in commit-graph disagrees with commit object",
			})
		}

		if ve.authSec < 0 || uint64(ve.authSec) > MaxCommitterTime || uint64(ve.authSec) != data.RawCommitterTime {
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingCommitterTimeMismatch,
				Location: data.Location,
				Record:   int(data.LocalPosition),
				CommitID: data.CommitID,
				Expected: fmt.Sprintf("%d", ve.authSec),
				Observed: fmt.Sprintf("%d", data.RawCommitterTime),
				Detail:   "committer timestamp in commit-graph disagrees with commit object",
			})
		}
	}

	// Report mixed zero/nonzero topological levels per examined layer.
	for layerIdx := startLayerIdx; layerIdx < max(len(layers), 1); layerIdx++ {
		zt := layerZeros[layerIdx]
		if zt != nil && zt.sawZero && zt.sawNonZero {
			var loc string
			if layerIdx < len(layers) {
				loc = layers[layerIdx].Location()
			}
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingMixedZeroGeneration,
				Location: loc,
				Record:   -1,
				CommitID: zt.zeroID,
				Detail:   fmt.Sprintf("commit-graph mixes zero (%s) and non-zero (%s) topological levels", zt.zeroID, zt.nonZeroID),
			})
		}
	}

	// Recompute topological levels and corrected committer dates across examined commits.
	const (
		genUnvisited uint8 = 0
		genVisiting  uint8 = 1
		genVisited   uint8 = 2
	)
	genState := make(map[uint32]uint8, totalCommits-startGlobalPos)
	recomputedTopo := make(map[uint32]uint32, totalCommits-startGlobalPos)
	recomputedCorr := make(map[uint32]uint64, totalCommits-startGlobalPos)
	inCycle := make(map[uint32]bool)

	var recompute func(pos uint32) (uint32, uint64, bool)
	recompute = func(pos uint32) (uint32, uint64, bool) {
		if pos < startGlobalPos {
			// Shallow mode boundary into unexamined base layers: read stored base record.
			baseData, bErr := g.CommitDataAt(pos)
			if bErr != nil {
				return 0, 0, false
			}
			var bCorr uint64
			if baseData.LayerIndex < len(layers) && layers[baseData.LayerIndex].HasGenerationData() {
				bRec, rErr := layers[baseData.LayerIndex].Record(baseData.LocalPosition)
				if rErr != nil || !bRec.HasCorrectedDate {
					return 0, 0, false
				}
				bCorr = bRec.CorrectedDate
			}
			return baseData.TopologicalLevel, bCorr, true
		}

		ve, ok := entries[pos]
		if !ok {
			return 0, 0, false
		}
		switch genState[pos] {
		case genVisited:
			return recomputedTopo[pos], recomputedCorr[pos], !inCycle[pos]
		case genVisiting:
			inCycle[pos] = true
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingCycle,
				Location: ve.data.Location,
				Record:   int(ve.data.LocalPosition),
				CommitID: ve.data.CommitID,
				Detail:   "cycle detected in commit-graph parent positions",
			})
			return 0, 0, false
		}

		genState[pos] = genVisiting
		var maxParentTopo uint32
		baseTime := ve.data.RawCommitterTime
		if ve.authOK && ve.authSec >= 0 {
			baseTime = uint64(ve.authSec)
		}
		maxCorr := max(baseTime, uint64(1))
		valid := true

		for _, ppos := range ve.data.ParentPositions {
			pTopo, pCorr, pOK := recompute(ppos)
			if !pOK {
				valid = false
				continue
			}
			if pTopo > maxParentTopo {
				maxParentTopo = pTopo
			}
			if pCorr < math.MaxUint64 && pCorr+1 > maxCorr {
				maxCorr = pCorr + 1
			}
		}

		genState[pos] = genVisited
		if !valid {
			inCycle[pos] = true
			return 0, 0, false
		}
		var wantTopo uint32 = 1
		if len(ve.data.ParentPositions) > 0 {
			if maxParentTopo >= MaxTopologicalLevel {
				wantTopo = MaxTopologicalLevel
			} else {
				wantTopo = maxParentTopo + 1
			}
		}
		recomputedTopo[pos] = wantTopo
		recomputedCorr[pos] = maxCorr
		return wantTopo, maxCorr, true
	}

	for pos := startGlobalPos; pos < totalCommits; pos++ {
		if err := ctx.Err(); err != nil {
			return VerifyReport{}, err
		}
		ve, ok := entries[pos]
		if !ok {
			continue
		}
		wantTopo, wantCorr, rOK := recompute(pos)
		if !rOK {
			continue
		}

		zt := layerZeros[ve.data.LayerIndex]
		allZeroLegacy := zt != nil && zt.sawZero && !zt.sawNonZero
		if !allZeroLegacy && ve.data.TopologicalLevel != 0 && ve.data.TopologicalLevel != wantTopo {
			// When shallow is enabled and base layers use all-zero legacy levels, skip level check if base parent was 0.
			skipShallowLegacyBase := false
			if opts.Shallow {
				for _, ppos := range ve.data.ParentPositions {
					if ppos < startGlobalPos {
						if bData, bErr := g.CommitDataAt(ppos); bErr == nil && bData.TopologicalLevel == 0 {
							skipShallowLegacyBase = true
							break
						}
					}
				}
			}
			if !skipShallowLegacyBase {
				rep.Findings = append(rep.Findings, Finding{
					Kind:     FindingTopologicalLevelMismatch,
					Location: ve.data.Location,
					Record:   int(ve.data.LocalPosition),
					CommitID: ve.data.CommitID,
					Expected: fmt.Sprintf("%d", wantTopo),
					Observed: fmt.Sprintf("%d", ve.data.TopologicalLevel),
					Detail:   "stored topological level disagrees with recomputed level",
				})
			}
		}

		// Check stored corrected date on every examined layer carrying GDA2.
		var hasLayerGDA2 bool
		var storedCorr uint64
		if ve.data.LayerIndex < len(layers) {
			lf := layers[ve.data.LayerIndex]
			if lf.HasGenerationData() {
				if lRec, rErr := lf.Record(ve.data.LocalPosition); rErr == nil && lRec.HasCorrectedDate {
					hasLayerGDA2 = true
					storedCorr = lRec.CorrectedDate
				}
			}
		} else if ve.data.HasCorrectedDate {
			hasLayerGDA2 = true
			storedCorr = ve.data.CorrectedDate
		}
		if hasLayerGDA2 && storedCorr != wantCorr {
			rep.Findings = append(rep.Findings, Finding{
				Kind:     FindingCorrectedDateMismatch,
				Location: ve.data.Location,
				Record:   int(ve.data.LocalPosition),
				CommitID: ve.data.CommitID,
				Expected: fmt.Sprintf("%d", wantCorr),
				Observed: fmt.Sprintf("%d", storedCorr),
				Detail:   "stored corrected committer date disagrees with recomputed value",
			})
		}
	}

	// Verify stored Bloom filters produce zero negative answers on actual
	// first-parent changed paths.
	for pos := startGlobalPos; pos < totalCommits; pos++ {
		if err := ctx.Err(); err != nil {
			return VerifyReport{}, err
		}
		ve, ok := entries[pos]
		if !ok || !ve.authOK {
			continue
		}
		var bf BloomFilter
		var hasBF bool
		if ve.data.LayerIndex < len(layers) {
			bf, hasBF = layers[ve.data.LayerIndex].BloomFilterAt(ve.data.LocalPosition)
		} else {
			bf, hasBF = g.BloomFilterFor(pos)
		}
		if !hasBF || bf.IsUncomputed() {
			continue
		}

		var firstParentTree object.Tree
		if len(ve.authPIDs) > 0 {
			pID := ve.authPIDs[0]
			if pPos, inExamined := examinedPosByID[pID]; inExamined {
				if pVE, pOK := entries[pPos]; pOK && pVE.authOK {
					firstParentTree = pVE.authTree
				}
			}
			if firstParentTree == nil {
				pObj, pErr := authBase.Object(ctx, pID)
				if pErr != nil {
					if !isMissingOrUnreadableSubObjectErr(pErr) {
						return VerifyReport{}, pErr
					}
					rep.Findings = append(rep.Findings, Finding{
						Kind:     FindingCommitUnreadable,
						Location: ve.data.Location,
						Record:   int(ve.data.LocalPosition),
						CommitID: ve.data.CommitID,
						Detail:   fmt.Sprintf("unable to read first parent %s: %v", pID, pErr),
					})
					continue
				}
				if pObj.Kind() != object.KindCommit {
					rep.Findings = append(rep.Findings, Finding{
						Kind:     FindingCommitUnreadable,
						Location: ve.data.Location,
						Record:   int(ve.data.LocalPosition),
						CommitID: ve.data.CommitID,
						Detail:   fmt.Sprintf("first parent %s has kind %s", pID, pObj.Kind()),
					})
					continue
				}
				pTree, tErr := object.BindReader(pObj, authBase).(object.Commit).Tree(ctx)
				if tErr != nil {
					if !isMissingOrUnreadableSubObjectErr(tErr) {
						return VerifyReport{}, tErr
					}
					rep.Findings = append(rep.Findings, Finding{
						Kind:     FindingCommitUnreadable,
						Location: ve.data.Location,
						Record:   int(ve.data.LocalPosition),
						CommitID: ve.data.CommitID,
						Detail:   fmt.Sprintf("unable to read tree of first parent %s: %v", pID, tErr),
					})
					continue
				}
				firstParentTree = object.BindReader(pTree, authBase).(object.Tree)
			}
		}

		keySet := make(map[string]struct{})
		walkFailed := false
		for d, wErr := range diff.WalkTrees(ctx, firstParentTree, ve.authTree, diff.DefaultTreeWalkOptions()) {
			if wErr != nil {
				if !isMissingOrUnreadableSubObjectErr(wErr) {
					return VerifyReport{}, wErr
				}
				rep.Findings = append(rep.Findings, Finding{
					Kind:     FindingCommitUnreadable,
					Location: ve.data.Location,
					Record:   int(ve.data.LocalPosition),
					CommitID: ve.data.CommitID,
					Detail:   wErr.Error(),
				})
				walkFailed = true
				break
			}
			addPathAndAncestors(keySet, d.Path)
		}
		if walkFailed {
			continue
		}

		sortedKeys := make([]string, 0, len(keySet))
		for k := range keySet {
			sortedKeys = append(sortedKeys, k)
		}
		slices.Sort(sortedKeys)
		for _, k := range sortedKeys {
			if bf.QueryPath(k) == BloomDefinitelyNot {
				rep.Findings = append(rep.Findings, Finding{
					Kind:     FindingBloomFalseNegative,
					Location: ve.data.Location,
					Record:   int(ve.data.LocalPosition),
					CommitID: ve.data.CommitID,
					Path:     k,
					Expected: "maybe or unusable",
					Observed: "definitely-not",
					Detail:   fmt.Sprintf("stored Bloom filter answered definitely-not for changed path %q", k),
				})
			}
		}
	}

	if allowMarkVerified && !opts.Shallow && len(rep.Findings) == 0 {
		if root, hasOv, rErr := inspectReaderProvenanceRoot(ctx, g.Format(), authBase); rErr == nil && !hasOv && root != nil {
			markGraphVerifiedFor(g, root)
		}
	}
	return rep, nil
}
