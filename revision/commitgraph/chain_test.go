package commitgraph_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestParseAndFormatChainFile(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-chain",
		"REQ-commit-graph-endings",
	)

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		id1 := makeSeedID(t, format, 0x11)
		id2 := makeSeedID(t, format, 0x22)

		formatted, err := commitgraph.FormatChainFile(format, []object.ID{id1, id2})
		if err != nil {
			t.Fatalf("FormatChainFile(%s): %v", format, err)
		}
		if bytes.Contains(formatted, []byte("\r")) {
			t.Fatalf("FormatChainFile emitted CR byte")
		}
		parsed, err := commitgraph.ParseChainFile(format, formatted, "chain-loc")
		if err != nil {
			t.Fatalf("ParseChainFile(%s): %v", format, err)
		}
		if len(parsed) != 2 || parsed[0] != id1 || parsed[1] != id2 {
			t.Fatalf("ParseChainFile got %v, want [%s, %s]", parsed, id1, id2)
		}

		// Uppercase hex is accepted on parse.
		upper := bytes.ToUpper(formatted)
		parsedUpper, err := commitgraph.ParseChainFile(format, upper, "chain-loc")
		if err != nil || len(parsedUpper) != 2 || parsedUpper[0] != id1 {
			t.Fatalf("ParseChainFile(upper) = (%v, %v)", parsedUpper, err)
		}

		// CRLF line endings, empty file, trailing garbage, non-hex, and all-zero checksum -> CorruptError.
		crlf := []byte(id1.String() + "\r\n")
		if _, err := commitgraph.ParseChainFile(format, crlf, "chain-loc"); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("CRLF chain must fail with ErrCorrupt, got %v", err)
		}
		if _, err := commitgraph.ParseChainFile(format, nil, "chain-loc"); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("empty chain must fail with ErrCorrupt, got %v", err)
		}
		badHex := bytes.Clone(formatted)
		badHex[0] = 'g'
		if _, err := commitgraph.ParseChainFile(format, badHex, "chain-loc"); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("non-hex chain must fail with ErrCorrupt, got %v", err)
		}
		nullLine := []byte(strings.Repeat("0", format.HexSize()) + "\n")
		if _, err := commitgraph.ParseChainFile(format, nullLine, "chain-loc"); !errors.Is(err, object.ErrCorrupt) {
			t.Fatalf("null checksum line must fail with ErrCorrupt, got %v", err)
		}

		// FormatChainFile validation errors.
		otherFmt := object.SHA256
		if format == object.SHA256 {
			otherFmt = object.SHA1
		}
		otherID := makeSeedID(t, otherFmt, 0x33)
		if _, err := commitgraph.FormatChainFile(format, []object.ID{otherID}); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("FormatChainFile(mismatch) = %v, want ErrFormatMismatch", err)
		}
		if _, err := commitgraph.FormatChainFile(format, []object.ID{{}}); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("FormatChainFile(unset) = %v, want ErrInvalidLookupArgument", err)
		}
	}
}

func TestOpenChainBaseVerificationGlobalPositionsAndDuplicateLayers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-base",
		"REQ-commit-graph-global-position",
		"REQ-commit-graph-duplicate-layers",
		"REQ-commit-graph-mixed-generation",
		"REQ-commit-graph-bloom-chain",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)

	// Layer 0 (base): c1 -> c2 (with GDA2 + Bloom v1).
	c1 := makeCommit(t, store, 1000, nil, commitSpecOpts{files: map[string]string{"a.txt": "1"}})
	c2 := makeCommit(t, store, 2000, []object.Commit{c1}, commitSpecOpts{files: map[string]string{"a.txt": "2"}})

	opts0 := commitgraph.DefaultWriteOptions()
	opts0.Split = commitgraph.SplitNoMerge
	opts0.ChangedPaths = commitgraph.ChangedPathsEnabled
	opts0.BloomHashVersion = commitgraph.BloomVersion1
	split0, err := commitgraph.BuildSplit(ctx, store, nil, opts0)
	if err != nil {
		t.Fatalf("BuildSplit(layer0): %v", err)
	}

	// Layer 1 (tip): add c3 -> c2.
	c3 := makeCommit(t, store, 3000, []object.Commit{c2}, commitSpecOpts{files: map[string]string{"b.txt": "3"}})
	opts1 := commitgraph.DefaultWriteOptions()
	opts1.Split = commitgraph.SplitNoMerge
	opts1.ChangedPaths = commitgraph.ChangedPathsEnabled
	opts1.BloomHashVersion = commitgraph.BloomVersion1
	baseInputs := []commitgraph.LayerInput{{File: split0.NewLayer, Location: "layer-0", Local: true}}
	split1, err := commitgraph.BuildSplit(ctx, store, baseInputs, opts1)
	if err != nil {
		t.Fatalf("BuildSplit(layer1): %v", err)
	}

	chain := split1.Chain
	if chain.NumCommits() != 3 {
		t.Fatalf("chain.NumCommits() = %d, want 3", chain.NumCommits())
	}
	if !chain.UsesCorrectedDates() {
		t.Fatalf("expected chain.UsesCorrectedDates() == true when all layers carry GDA2")
	}
	posC3, ok := chain.Lookup(c3.ID())
	if !ok || posC3 < 2 {
		t.Fatalf("Lookup(c3) = (%d, %v), want (>=2, true)", posC3, ok)
	}
	d3, err := chain.CommitDataAt(posC3)
	if err != nil {
		t.Fatalf("CommitDataAt(c3): %v", err)
	}
	if d3.LayerIndex != 1 || len(d3.ParentIDs) != 1 || d3.ParentIDs[0] != c2.ID() {
		t.Fatalf("unexpected c3 CommitData across layers: %+v", d3)
	}

	// Corrupted BASE checksum mismatch in tip layer -> CorruptError.
	wrongBaseStore := newMemStore(object.SHA1)
	makeCommit(t, wrongBaseStore, 9999, nil, commitSpecOpts{files: map[string]string{"z.txt": "z"}})
	wrongBaseRes, err := commitgraph.Build(ctx, wrongBaseStore, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Build(wrongBase): %v", err)
	}
	_, err = commitgraph.OpenChain(object.SHA1, []commitgraph.LayerInput{
		{File: wrongBaseRes.File, Location: "wrong-base", Local: true},
		{File: split1.NewLayer, Location: "layer-1", Local: true},
	})
	if !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("mismatched BASE checksum err = %v, want ErrCorrupt", err)
	}

	// Mixed generation chain: add a layer 2 without GDA2 -> chain disables corrected dates globally
	// while keeping CDAT topological levels.
	c4 := makeCommit(t, store, 4000, []object.Commit{c3}, commitSpecOpts{files: map[string]string{"c.txt": "4"}})
	opts2 := commitgraph.DefaultWriteOptions()
	opts2.Split = commitgraph.SplitNoMerge
	opts2.DisableGenerationData = true
	opts2.ChangedPaths = commitgraph.ChangedPathsEnabled
	opts2.BloomHashVersion = commitgraph.BloomVersion2 // Newer layer has v2 while older layers had v1!
	split2, err := commitgraph.BuildSplit(ctx, store, []commitgraph.LayerInput{
		{File: split0.NewLayer, Location: "layer-0", Local: true},
		{File: split1.NewLayer, Location: "layer-1", Local: true},
	}, opts2)
	if err != nil {
		t.Fatalf("BuildSplit(layer2 mixed gen + mixed Bloom): %v", err)
	}
	mixedChain := split2.Chain
	if mixedChain.UsesCorrectedDates() {
		t.Fatalf("mixed generation chain must disable corrected dates across the whole chain")
	}
	posC4, ok := mixedChain.Lookup(c4.ID())
	if !ok {
		t.Fatalf("Lookup(c4) failed")
	}
	d4, err := mixedChain.CommitDataAt(posC4)
	if err != nil {
		t.Fatalf("CommitDataAt(c4): %v", err)
	}
	if d4.HasCorrectedDate || d4.TopologicalLevel != 4 {
		t.Fatalf("d4 = %+v, want HasCorrectedDate=false and TopologicalLevel=4", d4)
	}
	posC2Mixed, _ := mixedChain.Lookup(c2.ID())
	d2Mixed, err := mixedChain.CommitDataAt(posC2Mixed)
	if err != nil || d2Mixed.HasCorrectedDate {
		t.Fatalf("older layer commit in mixed chain must also report HasCorrectedDate=false: %+v (err=%v)", d2Mixed, err)
	}

	// Bloom chain header rule: newest layer with usable Bloom (layer 2, v2) governs settings;
	// layers 0 and 1 (v1 != v2) must report no usable Bloom filter, while layer 2 (v2) remains usable!
	bSettings, hasB := mixedChain.BloomSettings()
	if !hasB || bSettings.HashVersion != uint32(commitgraph.BloomVersion2) {
		t.Fatalf("mixedChain.BloomSettings() = (%+v, %v), want v2", bSettings, hasB)
	}
	if _, ok := mixedChain.BloomFilterFor(posC2Mixed); ok {
		t.Fatalf("expected older v1 layer Bloom filter to be disabled under v2 chain header")
	}
	if bf4, ok := mixedChain.BloomFilterFor(posC4); !ok || bf4.QueryPath("c.txt") != commitgraph.BloomMaybe {
		t.Fatalf("expected newest v2 layer Bloom filter to remain active")
	}

	// Duplicate commit ID across layers: synthesize a tip layer duplicating c1 with a distinct tree ID,
	// while c2 in layer 0 still references c1's layer-0 global position (0 or 1).
	// Lookup(c1) MUST return the newest layer's global position, while CommitDataAt on c2's parent
	// position retains layer 0's encoded record!
	origPosC1, ok := split0.NewLayer.Lookup(c1.ID())
	if !ok {
		t.Fatalf("split0 Lookup(c1) failed")
	}
	altTree := makeSeedID(t, object.SHA1, 0xaa)
	var dupOIDF [1024]byte
	firstByte := int(c1.ID().RawBytes()[0])
	for b := firstByte; b < 256; b++ {
		binary.BigEndian.PutUint32(dupOIDF[b*4:(b+1)*4], 1)
	}
	dupOIDL := bytes.Clone(c1.ID().RawBytes())
	var dupCDAT [36]byte
	copy(dupCDAT[0:20], altTree.RawBytes())
	binary.BigEndian.PutUint32(dupCDAT[20:24], commitgraph.ParentNone)
	binary.BigEndian.PutUint32(dupCDAT[24:28], commitgraph.ParentNone)
	binary.BigEndian.PutUint32(dupCDAT[28:32], 1<<2)
	binary.BigEndian.PutUint32(dupCDAT[32:36], 1000)
	dupBase := bytes.Clone(split0.NewLayer.Checksum().RawBytes())

	dupTipBytes := assembleCustomCGPH(t, object.SHA1, 1, 1, 1, []customChunk{
		{id: commitgraph.ChunkOIDFanout, data: dupOIDF[:]},
		{id: commitgraph.ChunkOIDLookup, data: dupOIDL},
		{id: commitgraph.ChunkCommitData, data: dupCDAT[:]},
		{id: commitgraph.ChunkBaseGraphs, data: dupBase},
	})
	dupTipFile, err := commitgraph.OpenFile(object.SHA1, dupTipBytes)
	if err != nil {
		t.Fatalf("OpenFile(dupTip): %v", err)
	}
	dupChain, err := commitgraph.OpenChain(object.SHA1, []commitgraph.LayerInput{
		{File: split0.NewLayer, Location: "layer-0", Local: true},
		{File: dupTipFile, Location: "dup-tip", Local: true},
	})
	if err != nil {
		t.Fatalf("OpenChain(dup): %v", err)
	}

	gotDupPos, ok := dupChain.Lookup(c1.ID())
	if !ok || gotDupPos != 2 {
		t.Fatalf("dupChain.Lookup(c1) = (%d, %v), want newest-layer global pos 2", gotDupPos, ok)
	}
	newestData, err := dupChain.CommitDataAt(gotDupPos)
	if err != nil || newestData.TreeID != altTree {
		t.Fatalf("newest layer CommitDataAt(%d) TreeID = %s, want %s", gotDupPos, newestData.TreeID, altTree)
	}
	posC2InDup, _ := dupChain.Lookup(c2.ID())
	c2DataInDup, err := dupChain.CommitDataAt(posC2InDup)
	if err != nil || len(c2DataInDup.ParentPositions) != 1 || c2DataInDup.ParentPositions[0] != origPosC1 {
		t.Fatalf("c2 parent positions in dupChain = %v, want [%d]", c2DataInDup.ParentPositions, origPosC1)
	}
	encodedParentData, err := dupChain.CommitDataAt(c2DataInDup.ParentPositions[0])
	if err != nil || encodedParentData.TreeID == altTree {
		t.Fatalf("positional parent lookup must resolve layer-0 record, got %+v", encodedParentData)
	}

	// Uncomparable object.Reader struct value passed to BuildSplit / VerifyAgainstObjects / WrapReader
	// must guard dynamic comparability in (*Chain).markVerifiedForReader without panicking or leaking.
	uncompStore := uncomparableStoreReader{
		backing: store,
		tags:    map[string]int{"uncomparable": 1},
	}
	uncompSplitOpts := commitgraph.DefaultWriteOptions()
	uncompSplitOpts.Selection = commitgraph.SelectCommits
	uncompSplitOpts.Commits = []object.ID{c3.ID()}
	uncompSplitOpts.Split = commitgraph.SplitNoMerge
	uncompBuilt, err := commitgraph.BuildSplit(ctx, uncompStore, []commitgraph.LayerInput{
		{File: split0.NewLayer, Location: "layer-0", Local: true},
	}, uncompSplitOpts)
	if err != nil {
		t.Fatalf("BuildSplit(uncompStore): %v", err)
	}
	for range 3 {
		vRep, vErr := commitgraph.VerifyAgainstObjects(ctx, uncompBuilt.Chain, uncompStore, commitgraph.DefaultVerifyOptions())
		if vErr != nil || !vRep.Clean() {
			t.Fatalf("VerifyAgainstObjects(uncompBuilt.Chain, uncompStore) = (%+v, %v)", vRep, vErr)
		}
	}
	uncompReader, err := commitgraph.WrapReader(uncompStore, uncompBuilt.Chain, commitgraph.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader(uncompStore): %v", err)
	}
	if gotC3, err := uncompReader.Object(ctx, c3.ID()); err != nil || gotC3.ID() != c3.ID() {
		t.Fatalf("uncompReader.Object(c3) = (%v, %v)", gotC3, err)
	}
}
