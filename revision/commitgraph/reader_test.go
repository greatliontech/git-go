package commitgraph_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
)

type readTierAdapter struct {
	object.Reader
	mem *memStore
}

func (a readTierAdapter) Format() object.Format { return a.mem.Format() }
func (a readTierAdapter) Has(ctx context.Context, id object.ID) (bool, error) {
	return a.mem.Has(ctx, id)
}
func (a readTierAdapter) Each(ctx context.Context, fn func(object.ID) error) error {
	return a.mem.Each(ctx, fn)
}
func (a readTierAdapter) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	var out []object.ID
	_ = a.mem.Each(ctx, func(id object.ID) error {
		if strings.HasPrefix(id.String(), hexPrefix) {
			out = append(out, id)
		}
		return nil
	})
	out = object.NormalizeIDSet(out)
	if len(out) == 1 {
		return out[0], nil
	}
	return object.ID{}, &object.MissingObjectError{}
}
func (a readTierAdapter) Persist(_ context.Context, objs ...object.Object) error {
	for _, o := range objs {
		a.mem.putWire(nil, o)
	}
	return nil
}
func (a readTierAdapter) UnwrapStore() object.Reader { return a.Reader }

type interceptingShallowReader struct {
	object.ReaderDecorator
	shallowSrc shallow.Source
}

func (r interceptingShallowReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.Base.Object(ctx, id)
}

func (r interceptingShallowReader) InterceptedCapabilities() []any {
	return []any{r.shallowSrc}
}

func TestWrapReaderValidationAbsentAndMembership(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-absent",
		"REQ-commit-graph-membership",
		"REQ-commit-graph-fields",
		"REQ-commit-graph-format",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)

	if _, err := commitgraph.WrapReader(nil, nil, commitgraph.DefaultReaderOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WrapReader(nil) err = %v, want ErrCapabilityUnavailable", err)
	}
	badTrust := commitgraph.DefaultReaderOptions()
	badTrust.Trust = commitgraph.TrustMode(99)
	if _, err := commitgraph.WrapReader(store, nil, badTrust); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("WrapReader(bad Trust) err = %v, want ErrInvalidOptions", err)
	}
	badDamage := commitgraph.DefaultReaderOptions()
	badDamage.Damage = commitgraph.DamagePolicy(99)
	if _, err := commitgraph.WrapReader(store, nil, badDamage); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("WrapReader(bad Damage) err = %v, want ErrInvalidOptions", err)
	}
	mismatchOpts := commitgraph.DefaultReaderOptions()
	mismatchOpts.Format = object.SHA256
	if _, err := commitgraph.WrapReader(store, nil, mismatchOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("WrapReader(format mismatch) err = %v, want ErrFormatMismatch", err)
	}

	enc := "ISO-8859-1"
	c1 := makeCommit(t, store, 1_700_000_100, nil, commitSpecOpts{
		authorSec:    1_700_000_050,
		hasAuthorSec: true,
		authorName:   "Custom Author",
		message:      "initial commit message\n",
		files:        map[string]string{"dir/a.txt": "v1"},
		encoding:     &enc,
		extraHeaders: []object.Header{{Name: "gpgsig", Value: "sig-body"}},
	})
	c2 := makeCommit(t, store, 1_700_000_200, []object.Commit{c1}, commitSpecOpts{
		files: map[string]string{"dir/a.txt": "v2", "other.txt": "added"},
	})

	// Absent graph (nil Source and nil SourceFunc) falls back transparently to base.
	var nilSourceFn commitgraph.SourceFunc
	rAbsent, err := commitgraph.WrapReader(store, nilSourceFn, commitgraph.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader(absent): %v", err)
	}
	objAbsent, err := rAbsent.Object(ctx, c2.ID())
	if err != nil || objAbsent.ID() != c2.ID() {
		t.Fatalf("rAbsent.Object(c2) = (%v, %v)", objAbsent, err)
	}
	if _, _, ok, err := rAbsent.CommitGeneration(ctx, objAbsent.ID()); err != nil || ok {
		t.Fatalf("absent graph CommitGeneration = (%v, %v)", ok, err)
	}

	// Build certified graph from store: accelerated Tree, Parents, CommitterTime, Generation, and Bloom
	// require ZERO raw commit wire opens!
	wOpts := commitgraph.DefaultWriteOptions()
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	built, err := commitgraph.Build(ctx, store, nil, wOpts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	store.resetCounters()
	r, err := commitgraph.WrapReader(store, built.File, commitgraph.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader: %v", err)
	}
	c2Obj, err := r.Object(ctx, c2.ID())
	if err != nil {
		t.Fatalf("r.Object(c2): %v", err)
	}
	c2Graph := c2Obj.(object.Commit)
	tr2, err := c2Graph.Tree(ctx)
	if err != nil {
		t.Fatalf("c2.Tree: %v", err)
	}
	origTr2, _ := c2.Tree(ctx)
	if tr2.ID() != origTr2.ID() {
		t.Fatalf("c2.Tree().ID() = %s, want %s", tr2.ID(), origTr2.ID())
	}
	store.resetCounters() // clear origTr2 open
	c2Obj, _ = r.Object(ctx, c2.ID())
	c2Graph = c2Obj.(object.Commit)
	_, err = c2Graph.Tree(ctx)
	if err != nil {
		t.Fatalf("c2Graph.Tree: %v", err)
	}
	parents, err := c2Graph.Parents(ctx)
	if err != nil || len(parents) != 1 || parents[0].ID() != c1.ID() {
		t.Fatalf("c2Graph.Parents = (%v, %v)", parents, err)
	}
	// Calling Tree(ctx) and Parents(ctx) on the lazy parent handle also resolves through Reader without raw open!
	p1Tree, err := parents[0].Tree(ctx)
	if err != nil {
		t.Fatalf("parent[0].Tree: %v", err)
	}
	p1Parents, err := parents[0].Parents(ctx)
	if err != nil || len(p1Parents) != 0 {
		t.Fatalf("parent[0].Parents = (%v, %v)", p1Parents, err)
	}
	sec, ok, err := r.CommitterTime(ctx, c2Graph.ID())
	if err != nil || !ok || sec != 1_700_000_200 {
		t.Fatalf("CommitterTime(c2) = (%d, %v, %v)", sec, ok, err)
	}
	topo, corr, ok, err := r.CommitGeneration(ctx, c2Graph.ID())
	if err != nil || !ok || topo == 0 || corr == 0 {
		t.Fatalf("CommitGeneration(c2) = (%d, %d, %v, %v)", topo, corr, ok, err)
	}
	mayChanged, err := r.MayContainChangedPath(ctx, c2Graph.ID(), "dir/a.txt")
	if err != nil || !mayChanged {
		t.Fatalf("MayContainChangedPath(dir/a.txt) = (%v, %v)", mayChanged, err)
	}
	mayUnchanged, err := r.MayContainChangedPath(ctx, c2Graph.ID(), "nonexistent/file.rs")
	if err != nil || mayUnchanged {
		t.Fatalf("MayContainChangedPath(nonexistent) = (%v, %v)", mayUnchanged, err)
	}
	if opens := store.totalOpenCalls(); opens != 0 {
		t.Fatalf("expected 0 raw commit opens for certified graph queries, got %d (p1Tree=%s)", opens, p1Tree.ID())
	}

	// Non-cached commit fields lazily delegate to authoritative object bytes cleanly.
	c1Obj, err := r.Object(ctx, c1.ID())
	if err != nil {
		t.Fatalf("r.Object(c1): %v", err)
	}
	c1Graph := c1Obj.(object.Commit)
	author, err := c1Graph.Author(ctx)
	if err != nil || author.Name != "Custom Author" || author.When.Seconds != 1_700_000_050 {
		t.Fatalf("Author = (%+v, %v)", author, err)
	}
	committer, err := c1Graph.Committer(ctx)
	if err != nil || committer.When.Seconds != 1_700_000_100 {
		t.Fatalf("Committer = (%+v, %v)", committer, err)
	}
	gotEnc, hasEnc, err := c1Graph.Encoding(ctx)
	if err != nil || !hasEnc || gotEnc != enc {
		t.Fatalf("Encoding = (%q, %v, %v)", gotEnc, hasEnc, err)
	}
	hdrs, err := c1Graph.ExtraHeaders(ctx)
	if err != nil || len(hdrs) != 1 || hdrs[0].Name != "gpgsig" {
		t.Fatalf("ExtraHeaders = (%v, %v)", hdrs, err)
	}
	msgContent, err := c1Graph.Message(ctx)
	if err != nil {
		t.Fatalf("Message: %v", err)
	}
	msgRc, err := msgContent.Open(ctx)
	if err != nil {
		t.Fatalf("Message.Open: %v", err)
	}
	msgBytes, _ := io.ReadAll(msgRc)
	_ = msgRc.Close()
	if string(msgBytes) != "initial commit message\n" {
		t.Fatalf("Message = %q", msgBytes)
	}

	// Membership gating: pruning c2 from store MUST return MissingObjectError (never resurrecting c2 from graph),
	// and marking c1 promised MUST return PromisedError!
	store.deleteObject(c2.ID())
	if _, err := r.Object(ctx, c2.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("pruned commit must return ErrObjectNotFound, got %v", err)
	}
	store.markPromised(c1.ID(), "origin")
	var promErr *promisor.PromisedError
	if _, err := r.Object(ctx, c1.ID()); !errors.As(err, &promErr) {
		t.Fatalf("promised commit must return PromisedError, got %v", err)
	}

	// Base without object.Checker still delegates cleanly.
	storeNoCheck := readerWithoutChecker{base: newMemStore(object.SHA1)}
	rNoCheck, err := commitgraph.WrapReader(storeNoCheck, built.File, commitgraph.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader(no Checker): %v", err)
	}
	if _, err := rNoCheck.Object(ctx, c2.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("rNoCheck missing object err = %v", err)
	}

	// Wrong-format Graph returned dynamically from Source: treated as graph damage (fallback or CorruptError).
	sha256Store := newMemStore(object.SHA256)
	makeCommit(t, sha256Store, 1000, nil, commitSpecOpts{files: map[string]string{"k": "v"}})
	sha256Res, err := commitgraph.Build(ctx, sha256Store, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Build(sha256): %v", err)
	}
	freshStore := newMemStore(object.SHA1)
	freshC := makeCommit(t, freshStore, 500, nil, commitSpecOpts{files: map[string]string{"x": "1"}})
	rFmtFallback, err := commitgraph.WrapReader(freshStore, sha256Res.File, commitgraph.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader: %v", err)
	}
	if gotObj, err := rFmtFallback.Object(ctx, freshC.ID()); err != nil || gotObj.ID() != freshC.ID() {
		t.Fatalf("DamageFallback on wrong-format graph = (%v, %v)", gotObj, err)
	}
	errPolicyOpts := commitgraph.DefaultReaderOptions()
	errPolicyOpts.Damage = commitgraph.DamageError
	rFmtErr, err := commitgraph.WrapReader(freshStore, sha256Res.File, errPolicyOpts)
	if err != nil {
		t.Fatalf("WrapReader(DamageError): %v", err)
	}
	if _, err := rFmtErr.Object(ctx, freshC.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("DamageError on wrong-format graph err = %v, want ErrCorrupt", err)
	}
}

func TestReaderTruncatedTimestampAndExternalDamagePolicies(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-truncated-time",
		"REQ-commit-graph-damage",
		"REQ-commit-graph-generation-use",
		"REQ-commit-graph-bloom-safe",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	emptyTree := buildTree(t, store, nil)

	// Authoritative commit has committer timestamp >= 2^34: (1 << 34) + 777.
	const fullSec = int64(1<<34) + 777
	const truncatedSec = uint64(777)
	cTrunc := makeRawCommit(t, store, emptyTree.ID(), nil, 1000, fullSec, "far future commit\n")

	// Craft a trailer-valid external CGPH v1 file storing the low 34 bits (777).
	var oidf [1024]byte
	firstByte := int(cTrunc.ID().RawBytes()[0])
	for b := firstByte; b < 256; b++ {
		binary.BigEndian.PutUint32(oidf[b*4:(b+1)*4], 1)
	}
	oidl := bytes.Clone(cTrunc.ID().RawBytes())
	var cdat [36]byte
	copy(cdat[0:20], emptyTree.ID().RawBytes())
	binary.BigEndian.PutUint32(cdat[20:24], commitgraph.ParentNone)
	binary.BigEndian.PutUint32(cdat[24:28], commitgraph.ParentNone)
	binary.BigEndian.PutUint32(cdat[28:32], 1<<2)
	binary.BigEndian.PutUint32(cdat[32:36], uint32(truncatedSec))

	truncBytes := assembleCustomCGPH(t, object.SHA1, 1, 1, 0, []customChunk{
		{id: commitgraph.ChunkOIDFanout, data: oidf[:]},
		{id: commitgraph.ChunkOIDLookup, data: oidl},
		{id: commitgraph.ChunkCommitData, data: cdat[:]},
	})
	extFile, err := commitgraph.OpenFileAt(object.SHA1, truncBytes, "external-trunc-graph")
	if err != nil {
		t.Fatalf("OpenFileAt(truncBytes): %v", err)
	}

	// 1. TrustVerified + DamageFallback MUST detect truncation and preserve fullSec!
	verOpts := commitgraph.DefaultReaderOptions()
	verOpts.Trust = commitgraph.TrustVerified
	rVerified, err := commitgraph.WrapReader(store, extFile, verOpts)
	if err != nil {
		t.Fatalf("WrapReader(TrustVerified): %v", err)
	}
	objV, err := rVerified.Object(ctx, cTrunc.ID())
	if err != nil {
		t.Fatalf("rVerified.Object: %v", err)
	}
	commV, err := objV.(object.Commit).Committer(ctx)
	if err != nil || commV.When.Seconds != fullSec {
		t.Fatalf("TrustVerified Committer.When.Seconds = %d, want %d (err=%v)", commV.When.Seconds, fullSec, err)
	}
	if sec, ok, err := rVerified.CommitterTime(ctx, objV.ID()); err != nil || !ok || sec != fullSec {
		t.Fatalf("TrustVerified CommitterTime on truncated record = (%d, %v, %v), want (%d, true, nil)", sec, ok, err, fullSec)
	}

	// 2. TrustVerified + DamageError MUST fail with *object.CorruptError naming "external-trunc-graph"!
	extFileErr, _ := commitgraph.OpenFileAt(object.SHA1, truncBytes, "external-trunc-graph")
	errOpts := commitgraph.DefaultReaderOptions()
	errOpts.Trust = commitgraph.TrustVerified
	errOpts.Damage = commitgraph.DamageError
	rErr, err := commitgraph.WrapReader(store, extFileErr, errOpts)
	if err != nil {
		t.Fatalf("WrapReader(DamageError): %v", err)
	}
	var corrErr *object.CorruptError
	if _, err := rErr.Object(ctx, cTrunc.ID()); !errors.As(err, &corrErr) || corrErr.Location != "external-trunc-graph" {
		t.Fatalf("DamageError Object err = %v, want CorruptError at external-trunc-graph", err)
	}
	if _, _, err := rErr.CommitterTime(ctx, cTrunc.ID()); !errors.As(err, &corrErr) || corrErr.Location != "external-trunc-graph" {
		t.Fatalf("DamageError CommitterTime err = %v, want CorruptError at external-trunc-graph", err)
	}

	// 3. Default TrustNativeChecksum reproduces native checksum-trusting 34-bit truncation (777).
	rNative, err := commitgraph.WrapReader(store, extFile, commitgraph.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader(TrustNativeChecksum): %v", err)
	}
	objN, err := rNative.Object(ctx, cTrunc.ID())
	if err != nil {
		t.Fatalf("rNative.Object: %v", err)
	}
	if sec, ok, err := rNative.CommitterTime(ctx, objN.ID()); err != nil || !ok || sec != int64(truncatedSec) {
		t.Fatalf("TrustNativeChecksum CommitterTime = (%d, %v, %v), want (%d, true, nil)", sec, ok, err, truncatedSec)
	}

	// 4. Unverified external graph with forged Bloom false negative & forged topological level:
	// TrustVerified + DamageFallback MUST never skip commits or prune reachable ancestors!
	store2 := newMemStore(object.SHA1)
	base1 := makeCommit(t, store2, 1000, nil, commitSpecOpts{files: map[string]string{"secret.txt": "v1"}})
	tip2 := makeCommit(t, store2, 2000, []object.Commit{base1}, commitSpecOpts{files: map[string]string{"secret.txt": "v2"}})

	wOpts := commitgraph.DefaultWriteOptions()
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	validBuild, err := commitgraph.Build(ctx, store2, nil, wOpts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	// Forge BDAT bytes in validBuild.Bytes by zeroing all filter bitmasks (creating false negatives!)
	// and recompute the trailer checksum so OpenFile accepts it as an unverified external File.
	forgedRaw := bytes.Clone(validBuild.Bytes)
	bdatOff, bdatLen, ok := findChunkPayloadRange(validBuild.File, commitgraph.ChunkBloomData)
	if !ok {
		t.Fatalf("missing BDAT chunk")
	}
	for i := bdatOff + 12; i < bdatOff+bdatLen; i++ {
		forgedRaw[i] = 0x00 // empty-change sentinel -> claims tip2 changed ZERO paths!
	}
	forgedRaw = recomputeTrailer(t, object.SHA1, forgedRaw)
	forgedFile, err := commitgraph.OpenFileAt(object.SHA1, forgedRaw, "forged-bloom-graph")
	if err != nil {
		t.Fatalf("OpenFileAt(forged): %v", err)
	}

	safeOpts := commitgraph.DefaultReaderOptions()
	safeOpts.Trust = commitgraph.TrustVerified
	rSafe, err := commitgraph.WrapReader(store2, forgedFile, safeOpts)
	if err != nil {
		t.Fatalf("WrapReader(forged): %v", err)
	}
	tipSafeObj, _ := rSafe.Object(ctx, tip2.ID())
	may, err := rSafe.MayContainChangedPath(ctx, tipSafeObj.ID(), "secret.txt")
	if err != nil {
		t.Fatalf("MayContainChangedPath on forged external graph failed: %v", err)
	}
	if !may {
		t.Fatalf("TrustVerified served a false-negative Bloom answer from an unverified forged graph!")
	}
}

func TestReaderGenerationsShallowParentOverridesAndReplacements(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-shallow-read",
		"REQ-commit-graph-grafts",
		"REQ-commit-graph-generation-use",
	)

	ctx := context.Background()
	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 100, nil, commitSpecOpts{files: map[string]string{"a.txt": "1"}})
	c2 := makeCommit(t, store, 200, []object.Commit{c1}, commitSpecOpts{files: map[string]string{"a.txt": "2"}})
	c3 := makeCommit(t, store, 300, []object.Commit{c2}, commitSpecOpts{files: map[string]string{"b.txt": "3"}})
	cAlt := makeCommit(t, store, 250, nil, commitSpecOpts{files: map[string]string{"a.txt": "alt"}})

	wOpts := commitgraph.DefaultWriteOptions()
	wOpts.ChangedPaths = commitgraph.ChangedPathsEnabled
	built, err := commitgraph.Build(ctx, store, nil, wOpts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	graphReader, err := commitgraph.WrapReader(store, built.File, commitgraph.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader: %v", err)
	}

	// 1. Shallow boundary over commit-graph Reader: c2's parents become empty; IsAncestor(c1, c3) is false!
	shallowReader := shallow.WithBoundaries(graphReader, []object.ID{c2.ID()})
	c2ShallowObj, err := shallowReader.Object(ctx, c2.ID())
	if err != nil {
		t.Fatalf("shallowReader.Object(c2): %v", err)
	}
	ps, err := c2ShallowObj.(object.Commit).Parents(ctx)
	if err != nil || len(ps) != 0 {
		t.Fatalf("shallow boundary c2.Parents = (%v, %v), want empty", ps, err)
	}
	c1ShallowObj, _ := shallowReader.Object(ctx, c1.ID())
	c3ShallowObj, _ := shallowReader.Object(ctx, c3.ID())
	anc, err := revision.IsAncestor(ctx, c1ShallowObj.(object.Commit), c3ShallowObj.(object.Commit))
	if err != nil || anc.IsAncestor || !anc.Shallow {
		t.Fatalf("shallow IsAncestor(c1, c3) = %+v, err=%v", anc, err)
	}

	// 1b. WrapReader AROUND shallow.WithBoundaries (and CapabilityInterceptor) when
	// built.File was marked provenance-verified for store: provOK MUST be false so
	// Parents(ctx) on boundary commit c2 returns [] rather than leaking un-cut parent c1!
	readerOverShallow, err := commitgraph.WrapReader(
		shallow.WithBoundaries(store, []object.ID{c2.ID()}),
		built.File,
		commitgraph.DefaultReaderOptions(),
	)
	if err != nil {
		t.Fatalf("WrapReader(over shallow): %v", err)
	}
	c2OverShallow, err := readerOverShallow.Object(ctx, c2.ID())
	if err != nil {
		t.Fatalf("readerOverShallow.Object(c2): %v", err)
	}
	if psOver, err := c2OverShallow.(object.Commit).Parents(ctx); err != nil || len(psOver) != 0 {
		t.Fatalf("WrapReader over WithBoundaries leaked parents (%v, %v), want empty", psOver, err)
	}

	// Also verify ShallowSource exposed via CapabilityInterceptor suppresses provOK!
	interceptedBase := interceptingShallowReader{
		ReaderDecorator: object.ReaderDecorator{
			Base: shallow.WithParentOverrides(store, map[object.ID][]object.ID{c2.ID(): nil}),
		},
		shallowSrc: shallow.StaticSource(c2.ID()),
	}
	readerOverIntercepted, err := commitgraph.WrapReader(interceptedBase, built.File, commitgraph.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader(intercepted shallow): %v", err)
	}
	c2Intercepted, err := readerOverIntercepted.Object(ctx, c2.ID())
	if err != nil {
		t.Fatalf("readerOverIntercepted.Object(c2): %v", err)
	}
	if psInt, err := c2Intercepted.(object.Commit).Parents(ctx); err != nil || len(psInt) != 0 {
		t.Fatalf("WrapReader over CapabilityInterceptor shallow leaked parents (%v, %v), want empty", psInt, err)
	}

	// Outer non-overlay decorator (ClassifierReader) wrapping WithParentOverrides:
	// UnwrapAuthoritativeReader advances past WithParentOverrides so Build records c3's own parent c2!
	outerWrapped := promisor.NewClassifierReader(shallow.WithParentOverrides(store, map[object.ID][]object.ID{
		c3.ID(): {cAlt.ID()},
	}))
	builtThroughClassifier, err := commitgraph.Build(ctx, outerWrapped, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Build(ClassifierReader(WithParentOverrides)): %v", err)
	}
	pos3Built, ok := builtThroughClassifier.File.Lookup(c3.ID())
	if !ok {
		t.Fatal("c3 missing from builtThroughClassifier")
	}
	d3Built, err := builtThroughClassifier.File.CommitDataAt(pos3Built)
	if err != nil || len(d3Built.ParentIDs) != 1 || d3Built.ParentIDs[0] != c2.ID() {
		t.Fatalf("Build through outer ClassifierReader recorded parents %v (err=%v), want [%s]", d3Built.ParentIDs, err, c2.ID())
	}

	// 2. Parent overrides (grafts) over commit-graph Reader: graft c3's parent to cAlt (which has lower generation/no link in graph!).
	graftReader := shallow.WithParentOverrides(graphReader, map[object.ID][]object.ID{
		c3.ID(): {cAlt.ID()},
	})
	cAltGraft, _ := graftReader.Object(ctx, cAlt.ID())
	c3Graft, _ := graftReader.Object(ctx, c3.ID())
	ancGraft, err := revision.IsAncestor(ctx, cAltGraft.(object.Commit), c3Graft.(object.Commit))
	if err != nil || !ancGraft.IsAncestor {
		t.Fatalf("grafted IsAncestor(cAlt, c3) = %+v, err=%v; want true", ancGraft, err)
	}

	// 3. Active replace.Reader over commit-graph Reader: replace c2 -> cAlt, so c1 is no longer an ancestor of c3!
	repMap, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: c2.ID(),
		TargetID:   cAlt.ID(),
	})
	if err != nil {
		t.Fatalf("replace.NewMap: %v", err)
	}
	repReader := replace.MustNewReader(graphReader, repMap)
	c1Rep, _ := repReader.Object(ctx, c1.ID())
	c3Rep, _ := repReader.Object(ctx, c3.ID())
	ancRep, err := revision.IsAncestor(ctx, c1Rep.(object.Commit), c3Rep.(object.Commit))
	if err != nil || ancRep.IsAncestor {
		t.Fatalf("replaced IsAncestor(c1, c3) = %+v, err=%v; want false", ancRep, err)
	}

	// 4. Legacy 0 topological level and saturated 0x3fffffff topological level without GDA2:
	// Craft external file with level=0 on c1 and level=MaxTopologicalLevel on c2, c3 -> IsAncestor(c3, c2) false and IsAncestor(c1, c3) true!
	noGDA2Opts := commitgraph.DefaultWriteOptions()
	noGDA2Opts.DisableGenerationData = true
	rawNoGDA2, err := commitgraph.Build(ctx, store, nil, noGDA2Opts)
	if err != nil {
		t.Fatalf("Build(noGDA2): %v", err)
	}
	mutatedLevels := bytes.Clone(rawNoGDA2.Bytes)
	cdatOff, _, ok := findChunkPayloadRange(rawNoGDA2.File, commitgraph.ChunkCommitData)
	if !ok {
		t.Fatalf("missing CDAT")
	}
	// Set record 0 topological level = 0, and records 1..3 topological level = MaxTopologicalLevel (0x3fffffff).
	for i := uint32(0); i < rawNoGDA2.File.NumCommits(); i++ {
		rowOff := int(cdatOff) + int(i)*36
		wordA := binary.BigEndian.Uint32(mutatedLevels[rowOff+28 : rowOff+32])
		highTimeBits := wordA & 0x3
		var lvl uint32
		if i > 0 {
			lvl = commitgraph.MaxTopologicalLevel
		}
		binary.BigEndian.PutUint32(mutatedLevels[rowOff+28:rowOff+32], (lvl<<2)|highTimeBits)
	}
	mutatedLevels = recomputeTrailer(t, object.SHA1, mutatedLevels)
	lvlFile, err := commitgraph.OpenFile(object.SHA1, mutatedLevels)
	if err != nil {
		t.Fatalf("OpenFile(mutatedLevels): %v", err)
	}
	nativeTrust := commitgraph.DefaultReaderOptions()
	nativeTrust.Trust = commitgraph.TrustNativeChecksum
	rLvls, err := commitgraph.WrapReader(store, lvlFile, nativeTrust)
	if err != nil {
		t.Fatalf("WrapReader(rLvls): %v", err)
	}
	rec0ID, _ := lvlFile.CommitID(0)
	rec0Obj, _ := rLvls.Object(ctx, rec0ID)
	if topo0, corr0, genOK, err := rLvls.CommitGeneration(ctx, rec0Obj.ID()); err != nil || !genOK || topo0 != 0 || corr0 != 0 {
		t.Fatalf("legacy 0 topological level MUST return topoLevel=0 corr=0, got (%d, %d, %v, %v)", topo0, corr0, genOK, err)
	}
	c1Sat, _ := rLvls.Object(ctx, c1.ID())
	c3Sat, _ := rLvls.Object(ctx, c3.ID())
	ancSat, err := revision.IsAncestor(ctx, c1Sat.(object.Commit), c3Sat.(object.Commit))
	if err != nil || !ancSat.IsAncestor {
		t.Fatalf("saturated level IsAncestor(c1, c3) = %+v, err=%v; want true", ancSat, err)
	}

	// 5. Conditional CapabilityInterceptor for ReaderOptions.Shallow:
	// UnwrapAs[shallow.Source] is false when Shallow == nil over non-shallow base,
	// and true when Shallow != nil!
	if _, ok := object.UnwrapAs[shallow.Source](graphReader); ok {
		t.Fatal("non-shallow WrapReader must not advertise shallow.Source")
	}
	nilFnOpts := commitgraph.DefaultReaderOptions()
	nilFnOpts.Shallow = shallow.SourceFunc(nil)
	nilFnReader, err := commitgraph.WrapReader(store, built.File, nilFnOpts)
	if err != nil {
		t.Fatalf("WrapReader(ShallowSourceFunc(nil)): %v", err)
	}
	if _, ok := object.UnwrapAs[shallow.Source](nilFnReader); ok {
		t.Fatal("WrapReader with ShallowSourceFunc(nil) must not advertise shallow.Source")
	}

	externalFile, err := commitgraph.OpenFile(object.SHA1, bytes.Clone(built.Bytes))
	if err != nil {
		t.Fatalf("OpenFile(externalFile): %v", err)
	}
	passiveOpts := commitgraph.DefaultReaderOptions()
	passiveOpts.Shallow = shallow.StaticSource(c2.ID())
	passiveOpts.Damage = commitgraph.DamageError
	passiveReader, err := commitgraph.WrapReader(store, externalFile, passiveOpts)
	if err != nil {
		t.Fatalf("WrapReader(passive Shallow): %v", err)
	}
	if ss, ok := object.UnwrapAs[shallow.Source](passiveReader); !ok {
		t.Fatal("passiveReader with ReaderOptions.Shallow must advertise shallow.Source")
	} else if sb, err := ss.ShallowBoundary(ctx); err != nil || !slices.Equal(sb, []object.ID{c2.ID()}) {
		t.Fatalf("passiveReader ShallowBoundary = (%v, %v), want [%s]", sb, err, c2.ID())
	}
	c2PassiveObj, err := passiveReader.Object(ctx, c2.ID())
	if err != nil {
		t.Fatalf("passiveReader.Object(c2): %v", err)
	}
	if passiveParents, err := c2PassiveObj.(object.Commit).Parents(ctx); err != nil || len(passiveParents) != 1 || passiveParents[0].ID() != c1.ID() {
		t.Fatalf("passiveReader.Object(c2).Parents = (%v, %v), want stored parent [%s]", passiveParents, err, c1.ID())
	}
	c3PassiveObj, err := passiveReader.Object(ctx, c3.ID())
	if err != nil {
		t.Fatalf("passiveReader.Object(c3): %v", err)
	}
	passiveWalk, passiveRep, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts: []object.Commit{c3PassiveObj.(object.Commit)},
	})
	if err != nil || !passiveRep.Shallow || len(passiveWalk) != 2 || passiveWalk[0].Commit.ID() != c3.ID() || passiveWalk[1].Commit.ID() != c2.ID() {
		t.Fatalf("revision.Collect(passiveReader) = (%v, %+v, %v), want [c3, c2] Shallow=true", passiveWalk, passiveRep, err)
	}
	if _, _, ok, err := passiveReader.CommitGeneration(ctx, c3.ID()); err != nil || ok {
		t.Fatalf("passiveReader.CommitGeneration = (%v, %v), want (false, nil)", ok, err)
	}
	if may, err := passiveReader.MayContainChangedPath(ctx, c2.ID(), "never.txt"); err != nil || !may {
		t.Fatalf("passiveReader.MayContainChangedPath(boundary c2) = (%v, %v), want (true, nil)", may, err)
	}
	if may, err := passiveReader.MayContainChangedPath(ctx, c3.ID(), "never.txt"); err != nil || may {
		t.Fatalf("passiveReader.MayContainChangedPath(non-boundary c3) = (%v, %v), want (false, nil)", may, err)
	}

	// 6. Active reader-level overlays (WithBoundaries, WithParentOverrides, stacking orders,
	// and replace.Reader) UNDER WrapReader work identically under BOTH TrustVerified+DamageError
	// (zero false CorruptError!) AND TrustNativeChecksum!
	cAlt200 := makeCommit(t, store, 9999, nil, commitSpecOpts{files: map[string]string{"alt2.txt": "alt2"}})
	repMapC2, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: c2.ID(),
		TargetID:   cAlt200.ID(),
	})
	if err != nil {
		t.Fatalf("replace.NewMap(c2->cAlt200): %v", err)
	}

	for _, mode := range []commitgraph.ReaderOptions{
		{Trust: commitgraph.TrustVerified, Damage: commitgraph.DamageError},
		{Trust: commitgraph.TrustNativeChecksum, Damage: commitgraph.DamageError},
	} {
		freshGraph, err := commitgraph.OpenFile(object.SHA1, bytes.Clone(built.Bytes))
		if err != nil {
			t.Fatalf("OpenFile(freshGraph): %v", err)
		}

		// (a) Active WithBoundaries under WrapReader
		rSh, err := commitgraph.WrapReader(shallow.WithBoundaries(store, []object.ID{c2.ID()}), freshGraph, mode)
		if err != nil {
			t.Fatalf("WrapReader(WithBoundaries, %v): %v", mode, err)
		}
		c2ShObj, err := rSh.Object(ctx, c2.ID())
		if err != nil {
			t.Fatalf("rSh.Object(c2) under %+v failed with false error: %v", mode, err)
		}
		if ps, err := c2ShObj.(object.Commit).Parents(ctx); err != nil || len(ps) != 0 {
			t.Fatalf("rSh(c2).Parents under %+v = (%v, %v), want empty", mode, ps, err)
		}
		if _, _, ok, err := rSh.CommitGeneration(ctx, c3.ID()); err != nil || ok {
			t.Fatalf("rSh.CommitGeneration under %+v = (%v, %v), want (false, nil)", mode, ok, err)
		}
		if may, err := rSh.MayContainChangedPath(ctx, c2.ID(), "never.txt"); err != nil || !may {
			t.Fatalf("rSh.MayContainChangedPath(c2) under %+v = (%v, %v), want (true, nil)", mode, may, err)
		}

		// (b) Active WithParentOverrides & outermost-first stacking with WithBoundaries under WrapReader
		rOv, err := commitgraph.WrapReader(
			shallow.WithParentOverrides(
				shallow.WithBoundaries(store, []object.ID{c2.ID()}),
				map[object.ID][]object.ID{c2.ID(): {cAlt.ID()}},
			),
			freshGraph,
			mode,
		)
		if err != nil {
			t.Fatalf("WrapReader(WithParentOverrides(WithBoundaries), %v): %v", mode, err)
		}
		c2OvObj, err := rOv.Object(ctx, c2.ID())
		if err != nil {
			t.Fatalf("rOv.Object(c2) under %+v failed: %v", mode, err)
		}
		if ps, err := c2OvObj.(object.Commit).Parents(ctx); err != nil || len(ps) != 1 || ps[0].ID() != cAlt.ID() {
			t.Fatalf("rOv(c2).Parents under %+v = (%v, %v), want [%s]", mode, ps, err, cAlt.ID())
		}
		cAltOvObj, err := rOv.Object(ctx, cAlt.ID())
		if err != nil {
			t.Fatalf("rOv.Object(cAlt) under %+v failed: %v", mode, err)
		}
		ancOv, err := revision.IsAncestor(ctx, cAltOvObj.(object.Commit), c2OvObj.(object.Commit))
		if err != nil || !ancOv.IsAncestor {
			t.Fatalf("IsAncestor(cAlt, c2) on rOv under %+v = (%+v, %v), want IsAncestor=true", mode, ancOv, err)
		}
		ovWalk, _, err := revision.Collect(ctx, revision.WalkDefinition{
			Starts: []object.Commit{c2OvObj.(object.Commit)},
		})
		if err != nil || len(ovWalk) != 2 || ovWalk[0].Commit.ID() != c2.ID() || ovWalk[1].Commit.ID() != cAlt.ID() {
			t.Fatalf("Collect(c2) on rOv under %+v = (%v, %v), want [c2, cAlt]", mode, ovWalk, err)
		}
		if _, _, ok, err := rOv.CommitGeneration(ctx, c3.ID()); err != nil || ok {
			t.Fatalf("rOv.CommitGeneration under %+v = (%v, %v), want (false, nil)", mode, ok, err)
		}
		if may, err := rOv.MayContainChangedPath(ctx, c2.ID(), "never.txt"); err != nil || !may {
			t.Fatalf("rOv.MayContainChangedPath(c2) under %+v = (%v, %v), want (true, nil)", mode, may, err)
		}

		// Reverse stacking: outer WithBoundaries cuts inner WithParentOverrides!
		rRev, err := commitgraph.WrapReader(
			shallow.WithBoundaries(
				shallow.WithParentOverrides(store, map[object.ID][]object.ID{c2.ID(): {cAlt.ID()}}),
				[]object.ID{c2.ID()},
			),
			freshGraph,
			mode,
		)
		if err != nil {
			t.Fatalf("WrapReader(reverse stack, %v): %v", mode, err)
		}
		c2RevObj, err := rRev.Object(ctx, c2.ID())
		if err != nil {
			t.Fatalf("rRev.Object(c2) under %+v failed: %v", mode, err)
		}
		if ps, err := c2RevObj.(object.Commit).Parents(ctx); err != nil || len(ps) != 0 {
			t.Fatalf("rRev(c2).Parents under %+v = (%v, %v), want empty", mode, ps, err)
		}

		// (c) Active replace.Reader under WrapReader
		rRep, err := commitgraph.WrapReader(replace.MustNewReader(store, repMapC2), freshGraph, mode)
		if err != nil {
			t.Fatalf("WrapReader(replace.Reader, %v): %v", mode, err)
		}
		c2RepObj, err := rRep.Object(ctx, c2.ID())
		if err != nil {
			t.Fatalf("rRep.Object(c2) under %+v failed: %v", mode, err)
		}
		repTree, err := c2RepObj.(object.Commit).Tree(ctx)
		wantAltTree, _ := cAlt200.Tree(ctx)
		if err != nil || repTree.ID() != wantAltTree.ID() {
			t.Fatalf("rRep(c2).Tree under %+v = (%v, %v), want %s", mode, repTree, err, wantAltTree.ID())
		}
		if ps, err := c2RepObj.(object.Commit).Parents(ctx); err != nil || len(ps) != 0 {
			t.Fatalf("rRep(c2).Parents under %+v = (%v, %v), want empty", mode, ps, err)
		}
		if _, ok, err := rRep.CommitterTime(ctx, c2.ID()); err != nil || ok {
			t.Fatalf("rRep.CommitterTime(c2) under %+v = (%v, %v), want (false, nil)", mode, ok, err)
		}
		if _, _, ok, err := rRep.CommitGeneration(ctx, c3.ID()); err != nil || ok {
			t.Fatalf("rRep.CommitGeneration(c3) under %+v = (%v, %v), want (false, nil)", mode, ok, err)
		}
		if may, err := rRep.MayContainChangedPath(ctx, c2.ID(), "never.txt"); err != nil || !may {
			t.Fatalf("rRep.MayContainChangedPath(c2) under %+v = (%v, %v), want (true, nil)", mode, may, err)
		}
	}

	// 7. Composite multi.Union whose primary tier has WithBoundaries while fallback tier holds c1:
	// capability walking detects primary overlay without dropping fallback tier!
	primaryMem := newMemStore(object.SHA1)
	copyClosure := func(dst *memStore, c object.Commit) {
		rawC, _ := object.ReadAll(ctx, c)
		dst.putRawBytes(t, c.ID(), object.KindCommit, rawC)
		tr, _ := c.Tree(ctx)
		rawT, _ := object.ReadAll(ctx, tr)
		dst.putRawBytes(t, tr.ID(), object.KindTree, rawT)
	}
	copyClosure(primaryMem, c2)
	copyClosure(primaryMem, c3)
	fallbackMem := newMemStore(object.SHA1)
	copyClosure(fallbackMem, c1)

	primaryTier := readTierAdapter{
		Reader: shallow.WithBoundaries(primaryMem, []object.ID{c2.ID()}),
		mem:    primaryMem,
	}
	fallbackTier := readTierAdapter{
		Reader: fallbackMem,
		mem:    fallbackMem,
	}
	compositeStore, err := multi.NewStore(primaryTier, fallbackTier)
	if err != nil {
		t.Fatalf("multi.NewStore: %v", err)
	}
	rUnion, err := commitgraph.WrapReader(compositeStore, built.File, commitgraph.ReaderOptions{
		Trust:  commitgraph.TrustVerified,
		Damage: commitgraph.DamageError,
	})
	if err != nil {
		t.Fatalf("WrapReader(unionReader): %v", err)
	}
	if sb, err := shallow.ResolveBoundary(ctx, object.SHA1, nil, rUnion); err != nil || !slices.Equal(sb, []object.ID{c2.ID()}) {
		t.Fatalf("ResolveBoundary(rUnion) = (%v, %v), want [%s]", sb, err, c2.ID())
	}
	c2UnionObj, err := rUnion.Object(ctx, c2.ID())
	if err != nil {
		t.Fatalf("rUnion.Object(c2): %v", err)
	}
	if ps, err := c2UnionObj.(object.Commit).Parents(ctx); err != nil || len(ps) != 0 {
		t.Fatalf("rUnion(c2).Parents = (%v, %v), want empty", ps, err)
	}
	// Fallback tier object c1 remains reachable through unionReader!
	if c1UnionObj, err := rUnion.Object(ctx, c1.ID()); err != nil || c1UnionObj.ID() != c1.ID() {
		t.Fatalf("rUnion.Object(fallback c1) = (%v, %v), want c1", c1UnionObj, err)
	}
}

func TestReaderObjectBoundTo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilReader *commitgraph.Reader
	if _, err := nilReader.ObjectBoundTo(ctx, object.SHA1.EmptyBlobID(), nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("(*Reader)(nil).ObjectBoundTo = %v, want ErrCapabilityUnavailable", err)
	}

	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, nil, commitSpecOpts{files: map[string]string{"hello.txt": "hello bound"}})
	t1, err := c1.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	built, err := commitgraph.Build(ctx, store, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}

	r, err := commitgraph.WrapReader(store, built.File, commitgraph.DefaultReaderOptions())
	if err != nil {
		t.Fatal(err)
	}

	// Nil bound defaults to r.
	defObj, err := r.ObjectBoundTo(ctx, c1.ID(), nil)
	if err != nil {
		t.Fatalf("ObjectBoundTo(c1, nil): %v", err)
	}
	if !object.SameReader(object.BoundReader(defObj), r) {
		t.Fatalf("ObjectBoundTo(c1, nil) bound = %T, want r", object.BoundReader(defObj))
	}

	// Explicit target bound binds both graph-covered commits and base-delegated trees directly.
	customBound := newMemStore(object.SHA1)
	cObj, err := r.ObjectBoundTo(ctx, c1.ID(), customBound)
	if err != nil {
		t.Fatalf("ObjectBoundTo(c1, customBound): %v", err)
	}
	if !object.SameReader(object.BoundReader(cObj), customBound) {
		t.Fatalf("ObjectBoundTo(c1, customBound) bound = %T, want customBound", object.BoundReader(cObj))
	}
	tObj, err := r.ObjectBoundTo(ctx, t1.ID(), customBound)
	if err != nil {
		t.Fatalf("ObjectBoundTo(t1, customBound): %v", err)
	}
	if !object.SameReader(object.BoundReader(tObj), customBound) {
		t.Fatalf("ObjectBoundTo(t1, customBound) bound = %T, want customBound", object.BoundReader(tObj))
	}
}

func TestReaderCommitterTimeRejectsStandaloneSplitLayer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, nil, commitSpecOpts{files: map[string]string{"f.txt": "1"}})
	opts0 := commitgraph.DefaultWriteOptions()
	opts0.Split = commitgraph.SplitNoMerge
	split0, err := commitgraph.BuildSplit(ctx, store, nil, opts0)
	if err != nil {
		t.Fatal(err)
	}

	wantHighTime := int64(1)<<33 + 42
	c2 := makeCommit(t, store, wantHighTime, []object.Commit{c1}, commitSpecOpts{files: map[string]string{"f.txt": "2"}})
	opts1 := commitgraph.DefaultWriteOptions()
	opts1.Split = commitgraph.SplitNoMerge
	split1, err := commitgraph.BuildSplit(ctx, store, []commitgraph.LayerInput{{File: split0.NewLayer, Location: "layer-0", Local: true}}, opts1)
	if err != nil {
		t.Fatal(err)
	}

	// Wrapping a split layer File standalone (without its Chain) must report DamageError / fallback cleanly.
	rErr, err := commitgraph.WrapReader(store, split1.NewLayer, commitgraph.ReaderOptions{
		Trust:  commitgraph.TrustNativeChecksum,
		Damage: commitgraph.DamageError,
	})
	if err != nil {
		t.Fatalf("WrapReader(DamageError): %v", err)
	}
	if _, _, err := rErr.CommitterTime(ctx, c2.ID()); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("CommitterTime(standalone split layer, DamageError) = %v, want object.ErrCorrupt", err)
	}

	rFallback, err := commitgraph.WrapReader(store, split1.NewLayer, commitgraph.ReaderOptions{
		Trust:  commitgraph.TrustNativeChecksum,
		Damage: commitgraph.DamageFallback,
	})
	if err != nil {
		t.Fatalf("WrapReader(DamageFallback): %v", err)
	}
	ts, ok, err := rFallback.CommitterTime(ctx, c2.ID())
	if err != nil || ok {
		t.Fatalf("CommitterTime(standalone split layer, DamageFallback) = (%d, %v, %v), want (0, false, nil)", ts, ok, err)
	}

	// Full Chain and standalone File both decode full 34-bit committer time directly from CDAT.
	rChain, err := commitgraph.WrapReader(store, split1.Chain, commitgraph.ReaderOptions{
		Trust:  commitgraph.TrustNativeChecksum,
		Damage: commitgraph.DamageError,
	})
	if err != nil {
		t.Fatalf("WrapReader(Chain): %v", err)
	}
	tsChain, ok, err := rChain.CommitterTime(ctx, c2.ID())
	if err != nil || !ok || tsChain != wantHighTime {
		t.Fatalf("CommitterTime(Chain) = (%d, %v, %v), want (%d, true, nil)", tsChain, ok, err, wantHighTime)
	}

	single, err := commitgraph.Build(ctx, store, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	rSingle, err := commitgraph.WrapReader(store, single.File, commitgraph.ReaderOptions{
		Trust:  commitgraph.TrustNativeChecksum,
		Damage: commitgraph.DamageError,
	})
	if err != nil {
		t.Fatal(err)
	}
	tsSingle, ok, err := rSingle.CommitterTime(ctx, c2.ID())
	if err != nil || !ok || tsSingle != wantHighTime {
		t.Fatalf("CommitterTime(File) = (%d, %v, %v), want (%d, true, nil)", tsSingle, ok, err, wantHighTime)
	}
}

func TestLazyGraphCommitForwardsSizedOpener(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newMemStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, nil, commitSpecOpts{files: map[string]string{"f.txt": "base\n"}})
	c2 := makeCommit(t, store, 2000, []object.Commit{c1}, commitSpecOpts{files: map[string]string{"f.txt": "child\n"}})
	wantC1Raw, err := object.ReadAll(ctx, c1)
	if err != nil {
		t.Fatal(err)
	}

	built, err := commitgraph.Build(ctx, store, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	r, err := commitgraph.WrapReader(store, built.File, commitgraph.ReaderOptions{
		Trust:  commitgraph.TrustNativeChecksum,
		Damage: commitgraph.DamageError,
	})
	if err != nil {
		t.Fatal(err)
	}

	c2Obj, err := r.Object(ctx, c2.ID())
	if err != nil {
		t.Fatal(err)
	}
	parents, err := c2Obj.(object.Commit).Parents(ctx)
	if err != nil || len(parents) != 1 {
		t.Fatalf("c2.Parents = (%v, %v), want 1 parent", parents, err)
	}
	if _, ok := parents[0].(object.SizedOpener); !ok {
		t.Fatalf("parent handle %T does not implement object.SizedOpener", parents[0])
	}
	rc, sz, err := object.OpenContentSized(ctx, parents[0])
	if err != nil || sz != uint64(len(wantC1Raw)) {
		t.Fatalf("OpenContentSized(lazyGraphCommit) = (%d, %v), want %d", sz, err, len(wantC1Raw))
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, wantC1Raw) {
		t.Fatalf("OpenContentSized ReadAll mismatch: err=%v", err)
	}
}
