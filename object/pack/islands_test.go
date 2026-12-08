package pack_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

func TestWriteIslandMarksAcrossNonCanonicalTreeMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newStubPackStore(object.SHA1)

	// Two pairs of similar blobs in distinct islands ("isl-A" vs "isl-B"), where isl-A's
	// root tree uses a non-canonical 100664 mode for extraA (which MUST still receive
	// "isl-A") and a 160000 gitlink pointing at blobB's ID (which MUST NOT leak "isl-A"
	// onto blobB).
	blobA, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shared island payload 0123456789abcdef0123456789abcdef\nvariant A\n"))
	blobB, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("shared island payload 0123456789abcdef0123456789abcdef\nB\n"))
	extraA, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("noncanonical mode zyxwvutsrqponmlkjihgfedcbazyxwvutsrq\nchoice 1\n"))
	extraB, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("noncanonical mode zyxwvutsrqponmlkjihgfedcbazyxwvutsrq\n2\n"))
	for _, b := range []object.Blob{blobA, blobB, extraA, extraB} {
		if err := st.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
	}

	var rawTreeA bytes.Buffer
	rawTreeA.WriteString("100664 a_noncanon.txt\x00")
	rawTreeA.Write(extraA.ID().RawBytes())
	rawTreeA.WriteString("160000 m_gitlink\x00")
	rawTreeA.Write(blobB.ID().RawBytes())
	rawTreeA.WriteString("100644 target.txt\x00")
	rawTreeA.Write(blobA.ID().RawBytes())
	treeAID, _ := object.ComputeID(ctx, object.SHA1, object.KindTree, object.NewBytesContent(rawTreeA.Bytes()))
	treeAObj, _ := object.NewLazyObject(treeAID, object.KindTree, object.NewBytesContent(rawTreeA.Bytes()), st)
	st.objs[treeAID] = treeAObj

	eExtraB, _ := object.NewEntry("a_noncanon.txt", object.ModeRegular, extraB)
	eTargetB, _ := object.NewEntry("target.txt", object.ModeRegular, blobB)
	treeB, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eExtraB, eTargetB})
	if err := st.Persist(ctx, treeB); err != nil {
		t.Fatal(err)
	}

	ident := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1000}}
	commitA, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      treeAObj.(object.Tree),
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("island A\n"),
	})
	commitB, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      treeB,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("island B\n"),
	})
	if err := st.Persist(ctx, commitA, commitB); err != nil {
		t.Fatal(err)
	}

	allIDs := []object.ID{
		commitA.ID(), commitB.ID(), treeAID, treeB.ID(), extraA.ID(), extraB.ID(), blobA.ID(), blobB.ID(),
	}
	baseOpts := pack.DefaultWriteOptions()
	baseOpts.ReuseObjects = false
	baseOpts.ReuseDeltas = false

	// Baseline without islands: verify delta search actually deltifies the matching blob pairs.
	noIslRes, err := pack.Write(ctx, st, allIDs, baseOpts)
	if err != nil {
		t.Fatalf("baseline pack.Write without islands: %v", err)
	}
	blobDeltasWithoutIslands := 0
	for _, e := range noIslRes.Entries {
		if (e.ID == blobA.ID() || e.ID == blobB.ID() || e.ID == extraA.ID() || e.ID == extraB.ID()) && e.IsDelta {
			blobDeltasWithoutIslands++
		}
	}
	if blobDeltasWithoutIslands < 2 {
		t.Fatalf("expected >= 2 blob deltas without island isolation, got %d", blobDeltasWithoutIslands)
	}

	islOpts := baseOpts
	islOpts.IslandRefs = map[string]object.ID{
		"refs/islands/A/head": commitA.ID(),
		"refs/islands/B/head": commitB.ID(),
	}
	islOpts.IslandClassifier = pack.IslandClassifierFunc(func(_ context.Context, refName string) ([]string, error) {
		switch refName {
		case "refs/islands/A/head":
			return []string{"isl-A"}, nil
		case "refs/islands/B/head":
			return []string{"isl-B"}, nil
		default:
			return nil, nil
		}
	})
	res, err := pack.Write(ctx, st, allIDs, islOpts)
	if err != nil {
		t.Fatalf("pack.Write with islands and 100664 tree: %v", err)
	}
	ing, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(res.PackBytes), pack.IngestOptions{
		RecordEntries: true,
	})
	if err != nil {
		t.Fatalf("Ingest island pack: %v", err)
	}
	// Because (blobA, extraA) belong exclusively to isl-A and (blobB, extraB) exclusively
	// to isl-B, none of the four blobs may deltify across island boundaries!
	isolatedBlobs := map[object.ID]bool{
		blobA.ID(): true, blobB.ID(): true, extraA.ID(): true, extraB.ID(): true,
	}
	for _, entry := range ing.Entries {
		if isolatedBlobs[entry.ID] {
			if entry.WireType == pack.EntryOFSDelta || entry.WireType == pack.EntryRefDelta {
				t.Fatalf("cross-island deltification occurred for %s (wireType=%v, base=%s)", entry.ID, entry.WireType, entry.BaseID)
			}
		}
	}
}

func TestIslandSupersetOrderingDiamondPropagationAndThinAdmissibility(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newStubPackStore(object.SHA1)
	ident := object.Identity{Name: "Test", Email: "test@example.com", When: object.RecordedTime{Seconds: 1700000000}}

	// Shared 2 KiB core payload so any pair of blobs can deltify if ordered & admissible.
	sharedCore := bytes.Repeat([]byte("superset-island-delta-search-payload-0123456789\n"), 48)
	mkBlob := func(suffix string) object.Blob {
		t.Helper()
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(sharedCore), []byte(suffix)...)))
		if err != nil {
			t.Fatalf("NewBlob(%q): %v", suffix, err)
		}
		if err := st.Persist(ctx, b); err != nil {
			t.Fatalf("Persist blob: %v", err)
		}
		return b
	}
	mkSingleFileCommit := func(blob object.Blob, parents ...object.Commit) (object.Tree, object.Commit) {
		t.Helper()
		ent, err := object.NewEntry("file.txt", object.ModeRegular, blob)
		if err != nil {
			t.Fatalf("NewEntry: %v", err)
		}
		tr, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
		if err != nil {
			t.Fatalf("NewTree: %v", err)
		}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent("commit\n"),
		})
		if err != nil {
			t.Fatalf("NewCommit: %v", err)
		}
		if err := st.Persist(ctx, tr, cm); err != nil {
			t.Fatalf("Persist tree/commit: %v", err)
		}
		return tr, cm
	}

	// 1. Shared ancestor blobRoot ({"one","two"}, LARGER than blobOne and blobUnmarked)
	//    must precede fork blobs ({"one"}, {"two"}) and unmarked blob ({}) in delta search
	//    under both PathWalk=false and PathWalk=true without CoreIsland.
	blobUnmarked := mkBlob("u\n")                                                     // smallest
	blobOne := mkBlob("one-short\n")                                                  // smaller than blobRoot
	blobRoot := mkBlob("root-longer-shared-ancestor-tail-padding-0123456789abcdef\n") // larger than blobOne & blobUnmarked
	blobTwo := mkBlob("two-longest-fork-tail-padding-0123456789abcdef-extra-bytes\n") // largest

	tRoot, cRoot := mkSingleFileCommit(blobRoot)
	tOne, cOne := mkSingleFileCommit(blobOne, cRoot)
	tTwo, cTwo := mkSingleFileCommit(blobTwo, cRoot)

	// Request tips BEFORE root so requestedIDs order puts fork blobs ahead of blobRoot.
	forkGraphIDs := []object.ID{
		cOne.ID(), tOne.ID(), blobOne.ID(),
		cTwo.ID(), tTwo.ID(), blobTwo.ID(),
		cRoot.ID(), tRoot.ID(), blobRoot.ID(),
		blobUnmarked.ID(),
	}
	forkClassifier := pack.IslandClassifierFunc(func(_ context.Context, refName string) ([]string, error) {
		switch refName {
		case "refs/remotes/one/main":
			return []string{"one"}, nil
		case "refs/remotes/two/main":
			return []string{"two"}, nil
		default:
			return nil, nil
		}
	})
	for _, pathWalk := range []bool{false, true} {
		opts := pack.DefaultWriteOptions()
		opts.PathWalk = pathWalk
		opts.IslandRefs = map[string]object.ID{
			"refs/remotes/one/main": cOne.ID(),
			"refs/remotes/two/main": cTwo.ID(),
		}
		opts.IslandClassifier = forkClassifier
		res, err := pack.Write(ctx, st, forkGraphIDs, opts)
		if err != nil {
			t.Fatalf("Write(pathWalk=%v): %v", pathWalk, err)
		}
		byID := make(map[object.ID]pack.WrittenEntry, len(res.Entries))
		for _, e := range res.Entries {
			byID[e.ID] = e
		}
		if byID[blobRoot.ID()].IsDelta {
			t.Fatalf("pathWalk=%v: superset blobRoot must not deltify against subset/unmarked blobs: %+v", pathWalk, byID[blobRoot.ID()])
		}
		if !byID[blobOne.ID()].IsDelta || byID[blobOne.ID()].BaseID != blobRoot.ID() {
			t.Fatalf("pathWalk=%v: smaller fork blobOne failed to delta against larger superset blobRoot: %+v", pathWalk, byID[blobOne.ID()])
		}
		if !byID[blobTwo.ID()].IsDelta || byID[blobTwo.ID()].BaseID != blobRoot.ID() {
			t.Fatalf("pathWalk=%v: fork blobTwo failed to delta against superset blobRoot: %+v", pathWalk, byID[blobTwo.ID()])
		}
		if !pathWalk && !byID[blobUnmarked.ID()].IsDelta {
			t.Fatalf("pathWalk=false: smaller unmarked blob failed to delta against marked blob: %+v", byID[blobUnmarked.ID()])
		}
	}

	// 2. Equal-cardinality overlapping non-subset marks ({"shared","fork-1"} vs {"shared","fork-2"})
	//    share "shared" (non-empty intersection) yet neither is a subset of the other -> zero deltas!
	overlapA := mkBlob("overlap-a\n")
	overlapB := mkBlob("overlap-b-longer\n")
	overlapOpts := pack.DefaultWriteOptions()
	overlapOpts.IslandMarks = map[object.ID][]string{
		overlapA.ID(): {"shared", "fork-1"},
		overlapB.ID(): {"shared", "fork-2"},
	}
	overlapRes, err := pack.Write(ctx, st, []object.ID{overlapA.ID(), overlapB.ID()}, overlapOpts)
	if err != nil {
		t.Fatalf("Write overlapping non-subset islands: %v", err)
	}
	for _, e := range overlapRes.Entries {
		if e.IsDelta {
			t.Fatalf("expected non-subset overlapping islands to forbid deltification, got %s -> %s", e.ID, e.BaseID)
		}
	}

	// 3. Multi-hop diamond propagation in ComputeIslandMarks: cShared is popped early with "isl-A"
	//    and later reached via 3-hop chain cB0 -> cB1 -> cB2 -> cShared carrying "isl-B".
	blobDiamond := mkBlob("diamond-shared-blob\n")
	_, cShared := mkSingleFileCommit(blobDiamond)
	_, cB2 := mkSingleFileCommit(mkBlob("b2\n"), cShared)
	_, cB1 := mkSingleFileCommit(mkBlob("b1\n"), cB2)
	_, cB0 := mkSingleFileCommit(mkBlob("b0\n"), cB1)

	dMarks, err := pack.ComputeIslandMarks(ctx, st, map[object.ID][]string{
		cShared.ID(): {"isl-A"},
		cB0.ID():     {"isl-B"},
	}, nil, nil)
	if err != nil {
		t.Fatalf("ComputeIslandMarks diamond: %v", err)
	}
	if !dMarks.Has(blobDiamond.ID(), "isl-A") {
		t.Fatalf("diamond blob missing isl-A: %v", dMarks.Islands(blobDiamond.ID()))
	}
	if !dMarks.Has(blobDiamond.ID(), "isl-B") {
		t.Fatalf("diamond blob missing isl-B after multi-hop re-enqueue: %v", dMarks.Islands(blobDiamond.ID()))
	}

	// 4. Thin-pack ReceiverHasIDs candidate island marks in runDeltaSearch:
	//    targetBlob ({"isl-1"}) may delta against extSuperset ({"isl-1","isl-2"}) but never extOther ({"isl-2"}).
	extOther := mkBlob("thin-ext-other\n")
	extSuperset := mkBlob("thin-ext-superset\n")
	thinTarget := mkBlob("thin-target\n")

	thinRejectOpts := pack.DefaultWriteOptions()
	thinRejectOpts.AllowThin = true
	thinRejectOpts.ReceiverHasIDs = []object.ID{extOther.ID()}
	thinRejectOpts.IslandMarks = map[object.ID][]string{
		extOther.ID():   {"isl-2"},
		thinTarget.ID(): {"isl-1"},
	}
	thinRejectRes, err := pack.Write(ctx, st, []object.ID{thinTarget.ID()}, thinRejectOpts)
	if err != nil {
		t.Fatalf("Write thin reject: %v", err)
	}
	if len(thinRejectRes.Entries) != 1 || thinRejectRes.Entries[0].IsDelta {
		t.Fatalf("expected cross-island thin ReceiverHasIDs base to be rejected: %+v", thinRejectRes.Entries)
	}

	thinAllowOpts := pack.DefaultWriteOptions()
	thinAllowOpts.AllowThin = true
	thinAllowOpts.ReceiverHasIDs = []object.ID{extOther.ID(), extSuperset.ID()}
	thinAllowOpts.IslandMarks = map[object.ID][]string{
		extOther.ID():    {"isl-2"},
		extSuperset.ID(): {"isl-1", "isl-2"},
		thinTarget.ID():  {"isl-1"},
	}
	thinAllowRes, err := pack.Write(ctx, st, []object.ID{thinTarget.ID()}, thinAllowOpts)
	if err != nil {
		t.Fatalf("Write thin allow: %v", err)
	}
	if len(thinAllowRes.Entries) != 1 || !thinAllowRes.Entries[0].IsDelta || thinAllowRes.Entries[0].BaseID != extSuperset.ID() {
		t.Fatalf("expected thin target to delta against superset ReceiverHasIDs base %s: %+v", extSuperset.ID(), thinAllowRes.Entries)
	}
}

type blobReadRefusingReader struct {
	object.Reader
	format          object.Format
	blobObjectReads int
}

func (r *blobReadRefusingReader) Format() object.Format { return r.format }

func (r *blobReadRefusingReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Reader.Object(ctx, id)
	if err == nil && obj.Kind() == object.KindBlob {
		r.blobObjectReads++
	}
	return obj, err
}

func TestIslandMarksMultiWordBitsetAndZeroBlobReadsOnPropagation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newStubPackStore(object.SHA1)
	ident := object.Identity{Name: "Test", Email: "test@example.com", When: object.RecordedTime{Seconds: 1700000000}}

	// Build 80 distinct islands (> 64 inline bitset capacity) to exercise overflow words.
	const islandCount = 80
	allIslands := make([]string, islandCount)
	for i := range islandCount {
		allIslands[i] = fmt.Sprintf("island-%03d", i)
	}

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("blob-1"))
	b2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("blob-2"))
	b3, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("blob-3"))
	e1, _ := object.NewEntry("b1.txt", object.ModeRegular, b1)
	e2, _ := object.NewEntry("b2.txt", object.ModeRegular, b2)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1, e2})
	cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tr, Author: ident, Committer: ident, Message: object.NewStringContent("c\n"),
	})
	if err := st.Persist(ctx, b1, b2, b3, tr, cm); err != nil {
		t.Fatal(err)
	}

	marks := pack.NewIslandMarks(map[object.ID][]string{
		b1.ID(): allIslands,
		b2.ID(): {allIslands[0], allIslands[79]},
		b3.ID(): {allIslands[0]}, // identical w0 to b2, missing overflow bit 79!
	})
	if marks.IsEmpty() || marks.Len() != 3 || len(marks.IslandNames()) != islandCount {
		t.Fatalf("unexpected IslandMarks counts: empty=%v len=%d names=%d", marks.IsEmpty(), marks.Len(), len(marks.IslandNames()))
	}
	s1 := marks.SetFor(b1.ID())
	s2 := marks.SetFor(b2.ID())
	s3 := marks.SetFor(b3.ID())
	if s1.Len() != islandCount || s2.Len() != 2 || s3.Len() != 1 {
		t.Fatalf("unexpected IslandSet lengths: s1=%d s2=%d s3=%d", s1.Len(), s2.Len(), s3.Len())
	}
	if !s2.SubsetOf(s1) || s1.SubsetOf(s2) || !s3.SubsetOf(s2) || s2.SubsetOf(s3) {
		t.Fatalf("multi-word SubsetOf mismatch: s2<=s1=%v s1<=s2=%v s3<=s2=%v s2<=s3=%v", s2.SubsetOf(s1), s1.SubsetOf(s2), s3.SubsetOf(s2), s2.SubsetOf(s3))
	}
	if !s2.Has(allIslands[79]) || s2.Has(allIslands[50]) {
		t.Fatalf("multi-word Has mismatch on overflow word")
	}

	// Verify ComputeIslandMarks propagates marks onto tree blob entries WITHOUT calling src.Object on blobs!
	spy := &blobReadRefusingReader{Reader: st, format: object.SHA1}
	propMarks, err := pack.ComputeIslandMarks(ctx, spy, map[object.ID][]string{
		cm.ID(): {allIslands[0], allIslands[75]},
	}, nil, nil)
	if err != nil {
		t.Fatalf("ComputeIslandMarks: %v", err)
	}
	if spy.blobObjectReads != 0 {
		t.Fatalf("expected 0 src.Object calls on tree blobs during ComputeIslandMarks, got %d", spy.blobObjectReads)
	}
	for _, id := range []object.ID{cm.ID(), tr.ID(), b1.ID(), b2.ID()} {
		if !propMarks.Has(id, allIslands[0]) || !propMarks.Has(id, allIslands[75]) {
			t.Fatalf("object %s missing propagated multi-word islands: %v", id, propMarks.Islands(id))
		}
	}
}
