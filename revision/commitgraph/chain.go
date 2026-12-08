package commitgraph

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/object"
)

const maxChainLayers = 256

// ParseChainFile parses a commit-graph-chain byte buffer into its ordered layer
// trailer checksums (oldest base layer first).
func ParseChainFile(format object.Format, data []byte, location string) ([]object.ID, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if len(data) == 0 {
		return nil, &object.CorruptError{
			Location: location,
			Detail:   "commit-graph-chain file is empty",
		}
	}
	hexSize := format.HexSize()
	lineLen := hexSize + 1
	if len(data)%lineLen != 0 {
		return nil, &object.CorruptError{
			Location: location,
			Detail:   "commit-graph-chain length is not a multiple of checksum line length",
		}
	}
	count := len(data) / lineLen
	out := make([]object.ID, 0, count)
	for i := range count {
		line := data[i*lineLen : (i+1)*lineLen]
		if line[hexSize] != '\n' {
			return nil, &object.CorruptError{
				Location: location,
				Detail:   fmt.Sprintf("commit-graph-chain line %d missing trailing LF", i+1),
			}
		}
		if hasInvalidChainHex(line[:hexSize]) {
			return nil, &object.CorruptError{
				Location: location,
				Detail:   fmt.Sprintf("invalid hexadecimal checksum on line %d of commit-graph-chain", i+1),
			}
		}
		id, err := object.ParseIDBytes(format, bytes.ToLower(line[:hexSize]))
		if err != nil || id.IsNull() {
			return nil, &object.CorruptError{
				Location: location,
				Detail:   fmt.Sprintf("invalid checksum on line %d of commit-graph-chain", i+1),
			}
		}
		out = append(out, id)
	}
	return out, nil
}

func hasInvalidChainHex(b []byte) bool {
	for _, ch := range b {
		isDigit := ch >= '0' && ch <= '9'
		isLower := ch >= 'a' && ch <= 'f'
		isUpper := ch >= 'A' && ch <= 'F'
		if !isDigit && !isLower && !isUpper {
			return true
		}
	}
	return false
}

// FormatChainFile formats ordered layer trailer checksums (oldest base first)
// as a commit-graph-chain byte buffer with lowercase hexadecimal and LF per line.
func FormatChainFile(format object.Format, checksums []object.ID) ([]byte, error) {
	for _, id := range checksums {
		if id.IsSet() && id.Format() != format && format.Valid() {
			return nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   id.Format(),
				ID:       id,
			}
		}
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	for _, id := range checksums {
		if !id.IsSet() || id.IsNull() {
			return nil, &object.InvalidLookupArgumentError{ID: id}
		}
	}
	if len(checksums) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	buf.Grow(len(checksums) * (format.HexSize() + 1))
	for _, id := range checksums {
		buf.WriteString(id.String())
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// LayerInput describes one commit-graph layer supplied to [OpenChain] or [BuildSplit].
type LayerInput struct {
	File     *File
	Location string
	Local    bool
}

type chainLayer struct {
	file         *File
	location     string
	local        bool
	baseCommits  uint32
	bloomEnabled bool
}

// Chain is an immutable, validated multi-layer split commit-graph chain.
type Chain struct {
	format            object.Format
	layers            []chainLayer
	totalCommits      uint32
	useCorrectedDates bool
	hasBloomSettings  bool
	bloomSettings     BloomSettings

	verifiedMu      sync.RWMutex
	verifiedReaders []object.Reader
}

var (
	_ object.Formatter = (*Chain)(nil)
	_ Graph            = (*Chain)(nil)
	_ Source           = (*Chain)(nil)
)

// OpenChain validates and links layers (in oldest-base-first order) into a [Chain],
// verifying BASE checksums, global commit-count bounds, absence of forward-layer
// parent references, mixed-generation fallback, and Bloom header compatibility.
func OpenChain(format object.Format, layers []LayerInput) (*Chain, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if len(layers) == 0 {
		return nil, &object.CorruptError{Detail: "commit-graph chain has no layers"}
	}
	if len(layers) > maxChainLayers {
		return nil, &object.CorruptError{
			Detail: fmt.Sprintf("commit-graph chain layer count %d exceeds maximum %d", len(layers), maxChainLayers),
		}
	}

	built := make([]chainLayer, len(layers))
	var cumulative uint32
	allHaveGDA2 := true

	for idx, li := range layers {
		if li.File == nil {
			return nil, &object.CorruptError{
				Location: li.Location,
				Detail:   fmt.Sprintf("nil commit-graph file at chain index %d", idx),
			}
		}
		loc := li.Location
		if loc == "" {
			loc = li.File.Location()
		}
		if li.File.Format() != format {
			return nil, &object.FormatMismatchError{
				Expected: format,
				Actual:   li.File.Format(),
			}
		}
		if int(li.File.NumBaseGraphs()) != idx {
			return nil, &object.CorruptError{
				Location: loc,
				Detail:   fmt.Sprintf("layer %d declares %d base graphs, expected %d", idx, li.File.NumBaseGraphs(), idx),
			}
		}
		bases := li.File.BaseChecksums()
		if len(bases) != idx {
			return nil, &object.CorruptError{
				Location: loc,
				Detail:   fmt.Sprintf("layer %d BASE chunk holds %d checksums, expected %d", idx, len(bases), idx),
			}
		}
		for b := range idx {
			if bases[b] != built[b].file.Checksum() {
				return nil, &object.CorruptError{
					Location: loc,
					Detail:   fmt.Sprintf("layer %d BASE[%d] = %s does not match base layer checksum %s", idx, b, bases[b], built[b].file.Checksum()),
				}
			}
		}

		nextTotal := uint64(cumulative) + uint64(li.File.NumCommits())
		if nextTotal >= uint64(MaxCommitCount) {
			return nil, &object.CorruptError{
				Location: loc,
				Detail:   fmt.Sprintf("cumulative chain commit count %d reaches format ceiling %d", nextTotal, MaxCommitCount),
			}
		}
		limit := uint32(nextTotal)

		// Verify every parent position in this layer lies in [0, limit) with no forward-layer reference.
		for localPos := uint32(0); localPos < li.File.NumCommits(); localPos++ {
			rec, err := li.File.Record(localPos)
			if err != nil {
				return nil, &object.CorruptError{Location: loc, Detail: err.Error()}
			}
			for _, ppos := range rec.ParentPositions {
				if ppos >= limit || ppos > MaxParentPosition {
					return nil, &object.CorruptError{
						ID:       rec.CommitID,
						Location: loc,
						Detail:   fmt.Sprintf("parent position %d out of valid chain domain [0, %d)", ppos, limit),
					}
				}
			}
		}

		if !li.File.HasGenerationData() {
			allHaveGDA2 = false
		}
		built[idx] = chainLayer{
			file:        li.File,
			location:    loc,
			local:       li.Local,
			baseCommits: cumulative,
		}
		cumulative = limit
	}

	// Determine chain Bloom settings from the newest layer carrying usable Bloom
	// data, disregarding older layers whose 3 header words differ.
	var (
		hasChainBloom bool
		chainBloom    BloomSettings
	)
	for i := len(built) - 1; i >= 0; i-- {
		settings, ok := built[i].file.BloomSettings()
		if !ok {
			continue
		}
		if !hasChainBloom {
			hasChainBloom = true
			chainBloom = settings
			built[i].bloomEnabled = true
			continue
		}
		if settings == chainBloom {
			built[i].bloomEnabled = true
		}
	}

	return &Chain{
		format:            format,
		layers:            built,
		totalCommits:      cumulative,
		useCorrectedDates: allHaveGDA2,
		hasBloomSettings:  hasChainBloom,
		bloomSettings:     chainBloom,
	}, nil
}

// openChainForVerify constructs a positional *Chain over layers for verification.
// When shallow is true and len(layers) > 1, parent-position domain validation runs
// only on the examined tip layer so unexamined base layers are not scanned.
// Base-count/checksum mismatches already recorded by VerifyChainBytes do not
// block constructing the positional Chain for object correspondence checks.
func openChainForVerify(format object.Format, layers []LayerInput, shallow bool) (*Chain, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if len(layers) == 0 {
		return nil, &object.CorruptError{Detail: "empty commit-graph chain"}
	}

	startIdx := 0
	if shallow && len(layers) > 1 {
		startIdx = len(layers) - 1
	}

	built := make([]chainLayer, len(layers))
	var cumulative uint32
	allHaveGDA2 := true

	for idx, li := range layers {
		if li.File == nil {
			return nil, &object.CorruptError{
				Location: li.Location,
				Detail:   fmt.Sprintf("nil commit-graph file at chain index %d", idx),
			}
		}
		loc := li.Location
		if loc == "" {
			loc = li.File.Location()
		}
		nextTotal := uint64(cumulative) + uint64(li.File.NumCommits())
		if nextTotal >= uint64(MaxCommitCount) {
			return nil, &object.CorruptError{
				Location: loc,
				Detail:   fmt.Sprintf("cumulative chain commit count %d reaches format ceiling %d", nextTotal, MaxCommitCount),
			}
		}
		limit := uint32(nextTotal)

		if idx >= startIdx {
			for localPos := uint32(0); localPos < li.File.NumCommits(); localPos++ {
				rec, err := li.File.Record(localPos)
				if err != nil {
					return nil, &object.CorruptError{Location: loc, Detail: err.Error()}
				}
				for _, ppos := range rec.ParentPositions {
					if ppos >= limit || ppos > MaxParentPosition {
						return nil, &object.CorruptError{
							ID:       rec.CommitID,
							Location: loc,
							Detail:   fmt.Sprintf("parent position %d out of valid chain domain [0, %d)", ppos, limit),
						}
					}
				}
			}
		}

		if !li.File.HasGenerationData() {
			allHaveGDA2 = false
		}
		built[idx] = chainLayer{
			file:        li.File,
			location:    loc,
			local:       li.Local,
			baseCommits: cumulative,
		}
		cumulative = limit
	}

	var (
		hasChainBloom bool
		chainBloom    BloomSettings
	)
	for i := len(built) - 1; i >= 0; i-- {
		settings, ok := built[i].file.BloomSettings()
		if !ok {
			continue
		}
		if !hasChainBloom {
			hasChainBloom = true
			chainBloom = settings
			built[i].bloomEnabled = true
			continue
		}
		if settings == chainBloom {
			built[i].bloomEnabled = true
		}
	}

	return &Chain{
		format:            format,
		layers:            built,
		totalCommits:      cumulative,
		useCorrectedDates: allHaveGDA2,
		hasBloomSettings:  hasChainBloom,
		bloomSettings:     chainBloom,
	}, nil
}

func (c *Chain) markVerifiedForReader(r object.Reader) {
	if c == nil || r == nil {
		return
	}
	rv := reflect.ValueOf(r)
	if !rv.IsValid() || !rv.Comparable() {
		return
	}
	c.verifiedMu.Lock()
	for _, existing := range c.verifiedReaders {
		if sameComparableReader(existing, r) {
			c.verifiedMu.Unlock()
			return
		}
	}
	c.verifiedReaders = append(c.verifiedReaders, r)
	c.verifiedMu.Unlock()

	for _, l := range c.layers {
		l.file.markVerifiedForReader(r)
	}
}

func (c *Chain) isVerifiedForReader(r object.Reader) bool {
	if c == nil || r == nil {
		return false
	}
	c.verifiedMu.RLock()
	defer c.verifiedMu.RUnlock()
	for _, existing := range c.verifiedReaders {
		if sameComparableReader(existing, r) {
			return true
		}
	}
	return false
}

// Format returns the hash format of c.
func (c *Chain) Format() object.Format { return c.format }

// NumLayers returns the number of layers in c.
func (c *Chain) NumLayers() int { return len(c.layers) }

// NumCommits returns the sum of commit counts across all layers in c
// (note: cross-layer duplicate IDs occupy separate positional slots).
func (c *Chain) NumCommits() uint32 { return c.totalCommits }

// UsesCorrectedDates reports whether every layer in c carries usable GDA2
// generation offsets; when false, readers use CDAT topological levels across all layers.
func (c *Chain) UsesCorrectedDates() bool { return c.useCorrectedDates }

// BloomSettings returns the BDAT settings of the newest layer in c carrying
// usable Bloom data, or false when no layer carries usable Bloom data.
func (c *Chain) BloomSettings() (BloomSettings, bool) {
	if !c.hasBloomSettings {
		return BloomSettings{}, false
	}
	return c.bloomSettings, true
}

// Layers returns the ordered [*File] layers of c from oldest base to newest tip.
func (c *Chain) Layers() []*File {
	if c == nil {
		return nil
	}
	out := make([]*File, len(c.layers))
	for i, l := range c.layers {
		out[i] = l.file
	}
	return out
}

// LayerInputs returns a copy of the ordered [LayerInput] descriptors of c.
func (c *Chain) LayerInputs() []LayerInput {
	if c == nil {
		return nil
	}
	out := make([]LayerInput, len(c.layers))
	for i, l := range c.layers {
		out[i] = LayerInput{
			File:     l.file,
			Location: l.location,
			Local:    l.local,
		}
	}
	return out
}

// Checksums returns the ordered trailer checksums of c's layers from oldest base to newest tip.
func (c *Chain) Checksums() []object.ID {
	if c == nil {
		return nil
	}
	out := make([]object.ID, len(c.layers))
	for i, l := range c.layers {
		out[i] = l.file.Checksum()
	}
	return out
}

// CommitGraph implements [Source], returning c after checking ctx.
func (c *Chain) CommitGraph(ctx context.Context) (Graph, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if c == nil {
		return nil, nil
	}
	return c, nil
}

// Lookup searches c from newest tip layer to oldest base layer, returning the
// global position in the newest layer containing id.
func (c *Chain) Lookup(id object.ID) (uint32, bool) {
	if c == nil || !id.IsSet() || id.Format() != c.format {
		return 0, false
	}
	for i := len(c.layers) - 1; i >= 0; i-- {
		layer := c.layers[i]
		if localPos, ok := layer.file.Lookup(id); ok {
			return layer.baseCommits + localPos, true
		}
	}
	return 0, false
}

// ResolveGlobalPosition maps globalPos in [0, c.NumCommits()) to its owning
// layer index and local position within that layer.
func (c *Chain) ResolveGlobalPosition(globalPos uint32) (layerIndex int, localPos uint32, err error) {
	if c == nil || globalPos >= c.totalCommits {
		return 0, 0, &object.CorruptError{
			Detail: fmt.Sprintf("global commit position %d out of chain range [0, %d)", globalPos, c.totalCommits),
		}
	}
	for i := len(c.layers) - 1; i >= 0; i-- {
		if globalPos >= c.layers[i].baseCommits {
			local := globalPos - c.layers[i].baseCommits
			if local < c.layers[i].file.NumCommits() {
				return i, local, nil
			}
		}
	}
	return 0, 0, &object.CorruptError{
		Detail: fmt.Sprintf("global commit position %d maps to empty layer", globalPos),
	}
}

// CommitID returns the commit ID at globalPos, retaining the encoded layer entry.
func (c *Chain) CommitID(globalPos uint32) (object.ID, error) {
	layerIdx, localPos, err := c.ResolveGlobalPosition(globalPos)
	if err != nil {
		return object.ID{}, err
	}
	return c.layers[layerIdx].file.CommitID(localPos)
}

func (c *Chain) rawCommitterTimeAt(globalPos uint32) (uint64, error) {
	layerIdx, localPos, err := c.ResolveGlobalPosition(globalPos)
	if err != nil {
		return 0, err
	}
	return c.layers[layerIdx].file.localRawCommitterTime(localPos)
}

// CommitDataAt decodes the commit record at globalPos, resolving parent IDs
// through their encoded global positions and applying mixed-generation chain rules.
func (c *Chain) CommitDataAt(globalPos uint32) (CommitData, error) {
	layerIdx, localPos, err := c.ResolveGlobalPosition(globalPos)
	if err != nil {
		return CommitData{}, err
	}
	layer := c.layers[layerIdx]
	rec, err := layer.file.Record(localPos)
	if err != nil {
		return CommitData{}, err
	}
	parentIDs := make([]object.ID, len(rec.ParentPositions))
	for i, ppos := range rec.ParentPositions {
		pid, err := c.CommitID(ppos)
		if err != nil {
			return CommitData{}, err
		}
		parentIDs[i] = pid
	}

	var corrDate uint64
	var hasCorr bool
	if c.useCorrectedDates && rec.HasCorrectedDate {
		corrDate = rec.CorrectedDate
		hasCorr = true
	}

	return CommitData{
		GlobalPosition:   globalPos,
		LayerIndex:       layerIdx,
		LocalPosition:    localPos,
		Location:         layer.location,
		CommitID:         rec.CommitID,
		TreeID:           rec.TreeID,
		ParentPositions:  slices.Clone(rec.ParentPositions),
		ParentIDs:        parentIDs,
		RawCommitterTime: rec.RawCommitterTime,
		TopologicalLevel: rec.TopologicalLevel,
		CorrectedDate:    corrDate,
		HasCorrectedDate: hasCorr,
	}, nil
}

// BloomFilterFor returns the usable [BloomFilter] at globalPos when its layer's
// header settings agree with the newest Bloom-bearing layer in c.
func (c *Chain) BloomFilterFor(globalPos uint32) (BloomFilter, bool) {
	layerIdx, localPos, err := c.ResolveGlobalPosition(globalPos)
	if err != nil {
		return BloomFilter{}, false
	}
	layer := c.layers[layerIdx]
	if !layer.bloomEnabled {
		return BloomFilter{}, false
	}
	raw, settings, ok := layer.file.bloomSliceAt(localPos)
	if !ok {
		return BloomFilter{}, false
	}
	return viewBloomFilter(raw, settings), true
}

func (c *Chain) reusableBloomForCommit(id object.ID) ([]byte, BloomSettings, bool) {
	if c == nil {
		return nil, BloomSettings{}, false
	}
	for i := len(c.layers) - 1; i >= 0; i-- {
		f := c.layers[i].file
		localPos, found := f.Lookup(id)
		if !found {
			continue
		}
		raw, settings, ok := f.bloomSliceAt(localPos)
		if ok && len(raw) > 0 {
			return raw, settings, true
		}
	}
	return nil, BloomSettings{}, false
}
