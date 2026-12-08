package static_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOpenStaticDiscoveryHeadRecognitionAndFormat(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-static-open",
		"REQ-static-transport-open",
		"REQ-static-transport-refs",
		"REQ-static-transport-head",
		"REQ-static-transport-format",
		"REQ-static-transport-recognition",
		"REQ-static-transport-observation",
	)

	ctx := context.Background()
	blob := mustTestBlob(t, object.SHA256, "sha256 payload\n")
	tree := mustTestTree(t, object.SHA256, "doc.txt", blob)
	commit := mustTestCommit(t, object.SHA256, tree, "sha256 commit\n")
	tag := mustTestTag(t, object.SHA256, commit, "v2.0", "sha256 tag\n")

	objs := newFakeObjectStore(object.SHA256, blob, tree, commit, tag)
	refs := newFakeRefStore(object.SHA256)
	refs.putDirect("refs/heads/main", commit.ID())
	refs.putDirect("refs/tags/v2.0", tag.ID())

	infoRefsBytes, err := static.EncodeInfoRefs(ctx, refs, objs)
	if err != nil {
		t.Fatalf("EncodeInfoRefs: %v", err)
	}

	// 1. Missing or inaccessible info/refs retains unknown recognition beside its error.
	emptyTree := newMemPathReader()
	missingView, err := static.Open(ctx, emptyTree, static.DefaultOpenOptions())
	if !errors.Is(err, static.ErrNoEntry) || missingView.Recognized() {
		t.Fatalf("OpenStatic(missing info/refs) = (%v, %v), want ErrNoEntry and !Recognized", missingView, err)
	}

	inaccTree := newMemPathReader()
	inaccTree.setErr("info/refs", &static.CarrierFailureError{Path: "info/refs", Reason: "HTTP 403"})
	inaccView, err := static.Open(ctx, inaccTree, static.DefaultOpenOptions())
	if !errors.Is(err, static.ErrCarrierFailure) || inaccView.Recognized() {
		t.Fatalf("OpenStatic(403 info/refs) = (%v, %v), want ErrCarrierFailure and !Recognized", inaccView, err)
	}

	// 2. Fallback DiscoveryInfoRefs used directly without reading "info/refs" from tree,
	// inferring SHA-256 format, resolving symbolic HEAD, and retaining peeled IDs separately.
	pr := newMemPathReader()
	pr.setErr("info/refs", &static.CarrierFailureError{Path: "info/refs", Reason: "should not be fetched"})
	pr.put("HEAD", []byte("ref: refs/heads/main  \r\n"))

	opts := static.DefaultOpenOptions()
	opts.DiscoveryInfoRefs = infoRefsBytes

	view, err := static.Open(ctx, pr, opts)
	if err != nil {
		t.Fatalf("OpenStatic(DiscoveryInfoRefs): %v", err)
	}
	if !view.Recognized() || view.Format() != object.SHA256 {
		t.Fatalf("view meta = (Recognized=%v, Format=%v), want (true, sha256)", view.Recognized(), view.Format())
	}
	if slices.Contains(pr.readLog(), "info/refs") {
		t.Fatalf("OpenStatic read info/refs from tree despite HasDiscoveryInfoRefs=true: %v", pr.readLog())
	}

	headVal, headID, hasHead, unborn := view.Head()
	if !hasHead || unborn || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/main" || headID != commit.ID() {
		t.Fatalf("Head() = (%v, %s, has=%v, unborn=%v)", headVal, headID, hasHead, unborn)
	}

	peeled, ok := view.PeeledID(reference.MustNewName("refs/tags/v2.0"))
	if !ok || peeled != commit.ID() {
		t.Fatalf("PeeledID(v2.0) = (%s, %v), want (%s, true)", peeled, ok, commit.ID())
	}
	if _, hasBranchPeel := view.PeeledID(reference.MustNewName("refs/heads/main")); hasBranchPeel {
		t.Fatal("expected HasPeeled=false on non-tag branch ref")
	}
	headsOnly := view.AdvertisedRefsPrefix("refs/heads/")
	if len(headsOnly) != 1 || headsOnly[0].Name.String() != "refs/heads/main" {
		t.Fatalf("AdvertisedRefsPrefix(refs/heads/) = %+v", headsOnly)
	}

	// 3. Unborn symbolic HEAD reports unborn=true without inventing an ID.
	pr.put("HEAD", []byte("ref: refs/heads/unborn\n"))
	unbornView, err := static.Open(ctx, pr, opts)
	if err != nil {
		t.Fatalf("OpenStatic(unborn HEAD): %v", err)
	}
	_, uID, uHas, uUnborn := unbornView.Head()
	if !uHas || !uUnborn || uID.IsSet() {
		t.Fatalf("unborn Head() = (id=%v, has=%v, unborn=%v), want (unset, true, true)", uID, uHas, uUnborn)
	}

	// 4. Absent HEAD is retained as absent metadata.
	absentHeadTree := newMemPathReader()
	absentHeadTree.put("info/refs", infoRefsBytes)
	absentView, err := static.Open(ctx, absentHeadTree, static.DefaultOpenOptions())
	if err != nil || absentView.HasHead() {
		t.Fatalf("OpenStatic(absent HEAD) = (HasHead=%v, err=%v), want (false, nil)", absentView.HasHead(), err)
	}

	// 5. Detached direct HEAD in uppercase hex succeeds; mismatched supplied format fails
	// with *object.FormatMismatchError; malformed present HEAD fails with *CorruptError.
	absentHeadTree.put("HEAD", []byte(strings.ToUpper(commit.ID().String())+"\n"))
	detachedView, err := static.Open(ctx, absentHeadTree, static.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("OpenStatic(detached HEAD): %v", err)
	}
	dVal, dID, dHas, dUnborn := detachedView.Head()
	if !dHas || dUnborn || !dVal.IsDirect() || dID != commit.ID() {
		t.Fatalf("detached Head() = (%v, %s, %v, %v)", dVal, dID, dHas, dUnborn)
	}

	sha1Blob := mustTestBlob(t, object.SHA1, "sha1")
	absentHeadTree.put("HEAD", []byte(sha1Blob.ID().String()+"\n"))
	supplied256Opts := static.DefaultOpenOptions()
	supplied256Opts.Format = object.SHA256
	if _, err := static.Open(ctx, absentHeadTree, supplied256Opts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("OpenStatic(SHA256 supplied, SHA1 HEAD) = %v, want ErrFormatMismatch", err)
	}

	for _, badHead := range []string{
		"",
		"   \n",
		"ref:\trefs/heads/main\n", // must be exact "ref: "
		"ref: bad..ref\n",
		"ref: singlelevel\n",
		"ref: refs/heads/ma\x00in\n",
		"not-a-hex-oid\n",
	} {
		absentHeadTree.put("HEAD", []byte(badHead))
		if _, err := static.Open(ctx, absentHeadTree, static.DefaultOpenOptions()); !errors.Is(err, static.ErrCorrupt) {
			t.Fatalf("OpenStatic(HEAD=%q) = %v, want ErrCorrupt", badHead, err)
		}
	}
}

func TestStaticViewObjectLooseAndPackFallbackVerificationAndObservations(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-static-open",
		"REQ-static-transport-open",
		"REQ-static-transport-packs",
		"REQ-static-transport-observation",
	)

	ctx := context.Background()
	looseBlob := mustTestBlob(t, object.SHA1, "stored as loose object\n")
	packedBlob := mustTestBlob(t, object.SHA1, "stored inside pack 2\n")
	otherBlob := mustTestBlob(t, object.SHA1, "stored inside pack 1 (unrequested)\n")
	tree := mustTestTree(t, object.SHA1, "packed.txt", packedBlob)
	commit := mustTestCommit(t, object.SHA1, tree, "commit in pack 2\n")
	missingBlob := mustTestBlob(t, object.SHA1, "nowhere on remote\n")

	pack1Name, pack1Bytes, idx1Bytes := mustBuildPackAndIdx(t, object.SHA1, otherBlob)
	pack2Name, pack2Bytes, idx2Bytes := mustBuildPackAndIdx(t, object.SHA1, packedBlob, tree, commit)
	_, badPackBytes, badIdxBytes := mustBuildPackAndIdx(t, object.SHA1, packedBlob)
	corruptPackBytes := bytes.Clone(badPackBytes)
	corruptPackBytes[len(corruptPackBytes)-1] ^= 0xff // break pack trailer checksum
	badPackName := "pack-" + strings.Repeat("ab", 20) + ".pack"

	pr := newMemPathReader()
	pr.put("info/refs", []byte(commit.ID().String()+"\trefs/heads/main\n"))
	pr.put("HEAD", []byte("ref: refs/heads/main\n"))

	// Put valid looseBlob at its loose path.
	loosePath, looseBytes := mustEncodeLooseObject(t, looseBlob)
	pr.put(loosePath, looseBytes)

	// Put corrupt loose bytes at packedBlob's loose path AND HTTP 403 at commit's loose path:
	// both MUST fall through to advertised packs!
	packedLoosePath, _ := mustEncodeLooseObject(t, packedBlob)
	pr.put(packedLoosePath, looseBytes) // valid zlib loose object, but wrong SHA-1 identity!
	commitLoosePath, _ := mustEncodeLooseObject(t, commit)
	pr.setErr(commitLoosePath, &static.CarrierFailureError{Path: commitLoosePath, Reason: "HTTP 410 Gone"})

	// Advertise 3 packs in objects/info/packs:
	//   1) pack1: valid .idx NOT containing packedBlob -> pack1.pack MUST NOT be fetched!
	//   2) badPack: .idx contains packedBlob, but .pack has corrupt trailer -> MUST fall back to pack2!
	//   3) pack2: valid .idx + valid .pack containing packedBlob, tree, and commit -> succeeds!
	pr.put("objects/info/packs", static.FormatInfoPacks([]string{pack1Name, badPackName, pack2Name}))
	pr.put("objects/pack/"+strings.TrimSuffix(pack1Name, ".pack")+".idx", idx1Bytes)
	pr.put("objects/pack/"+pack1Name, pack1Bytes)
	pr.put("objects/pack/"+strings.TrimSuffix(badPackName, ".pack")+".idx", badIdxBytes)
	pr.put("objects/pack/"+badPackName, corruptPackBytes)
	pr.put("objects/pack/"+strings.TrimSuffix(pack2Name, ".pack")+".idx", idx2Bytes)
	pr.put("objects/pack/"+pack2Name, pack2Bytes)

	view, err := static.Open(ctx, pr, static.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("OpenStatic: %v", err)
	}

	// 1. Loose hit does not even read objects/info/packs.
	gotLoose, err := view.Object(ctx, looseBlob.ID())
	if err != nil {
		t.Fatalf("Object(looseBlob): %v", err)
	}
	gotLooseData, err := object.ReadAll(ctx, gotLoose)
	if err != nil || string(gotLooseData) != "stored as loose object\n" {
		t.Fatalf("ReadAll(looseBlob) = (%q, %v)", string(gotLooseData), err)
	}
	if slices.Contains(pr.readLog(), "objects/info/packs") {
		t.Fatal("expected loose hit not to read objects/info/packs")
	}

	// 2. Corrupt loose identity + corrupt first matching pack falls back to pack2 and succeeds!
	gotPacked, err := view.Object(ctx, packedBlob.ID())
	if err != nil {
		t.Fatalf("Object(packedBlob) after fallback: %v", err)
	}
	gotPackedData, err := object.ReadAll(ctx, gotPacked)
	if err != nil || string(gotPackedData) != "stored inside pack 2\n" {
		t.Fatalf("ReadAll(packedBlob) = (%q, %v)", string(gotPackedData), err)
	}
	// Verify pack1.pack was NEVER fetched because idx1 did not contain packedBlob!
	if slices.Contains(pr.readLog(), "objects/pack/"+pack1Name) {
		t.Fatalf("pack1.pack was fetched despite idx1 lacking requested ID! reads=%v", pr.readLog())
	}

	// 3. Commit whose loose path returned 410 falls back to cached pack2 and its bound
	// Reader navigates Commit -> Tree -> Blob seamlessly across StaticView!
	gotCommitObj, err := view.Object(ctx, commit.ID())
	if err != nil {
		t.Fatalf("Object(commit): %v", err)
	}
	gotCommit := gotCommitObj.(object.Commit)
	gotTree, err := gotCommit.Tree(ctx)
	if err != nil || gotTree.ID() != tree.ID() {
		t.Fatalf("gotCommit.Tree() = (%v, %v)", gotTree, err)
	}

	// 4. Looking up missingBlob: badPack's .idx lacks missingBlob, pack1 & pack2 lack missingBlob,
	// and loose returned clean 404 -> returns *object.MissingObjectError!
	if _, err := view.Object(ctx, missingBlob.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Object(missingBlob) = %v, want object.ErrNotFound", err)
	}

	// 5. If an advertised pack's .idx is corrupt/missing and no pack supplies missingBlob,
	// Object returns *FetchIncompleteError carrying the candidate failure!
	brokenPackTree := newMemPathReader()
	brokenPackTree.put("info/refs", []byte(commit.ID().String()+"\trefs/heads/main\n"))
	brokenPackTree.put("objects/info/packs", static.FormatInfoPacks([]string{pack1Name}))
	brokenPackTree.put("objects/pack/"+strings.TrimSuffix(pack1Name, ".pack")+".idx", []byte("corrupt idx"))
	brokenView, err := static.Open(ctx, brokenPackTree, static.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("OpenStatic(brokenView): %v", err)
	}
	_, incErr := brokenView.Object(ctx, missingBlob.ID())
	var fInc *static.FetchIncompleteError
	if !errors.Is(incErr, static.ErrFetchIncomplete) || !errors.As(incErr, &fInc) || len(fInc.Candidates) != 1 {
		t.Fatalf("Object(with corrupt advertised .idx) = %v (%+v), want FetchIncompleteError with 1 candidate", incErr, fInc)
	}

	// 6. Terminal errors (URL policy refusal and carrier bound exhaustion) MUST NOT fall back!
	polTree := newMemPathReader()
	polTree.put("info/refs", []byte(commit.ID().String()+"\trefs/heads/main\n"))
	polTree.put("objects/info/packs", static.FormatInfoPacks([]string{pack2Name}))
	polRefusal := &stubPolicyRefusalError{msg: "url refused by policy"}
	polTree.setErr(packedLoosePath, polRefusal)
	polView, _ := static.Open(ctx, polTree, static.DefaultOpenOptions())
	if _, err := polView.Object(ctx, packedBlob.ID()); !errors.Is(err, polRefusal) {
		t.Fatalf("expected URL policy refusal to stop fallback immediately, got %v", err)
	}
	if slices.Contains(polTree.readLog(), "objects/info/packs") {
		t.Fatal("URL policy refusal fell through to objects/info/packs")
	}

	boundTree := newMemPathReader()
	boundTree.put("info/refs", []byte(commit.ID().String()+"\trefs/heads/main\n"))
	boundTree.put("objects/info/packs", static.FormatInfoPacks([]string{pack2Name}))
	boundTree.setErr(packedLoosePath, &static.CarrierFailureError{
		Path:     packedLoosePath,
		Bound:    "MaxAggregateBytes",
		Limit:    1024,
		Observed: 2048,
	})
	boundView, _ := static.Open(ctx, boundTree, static.DefaultOpenOptions())
	if _, err := boundView.Object(ctx, packedBlob.ID()); !errors.Is(err, static.ErrCarrierFailure) {
		t.Fatalf("expected bound exhaustion to stop fallback immediately, got %v", err)
	}
	if slices.Contains(boundTree.readLog(), "objects/info/packs") {
		t.Fatal("bound exhaustion fell through to objects/info/packs")
	}

	// 7. Concurrent Object + Observations access is race-free and preserves chronological observations.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, cErr := view.Object(ctx, looseBlob.ID()); cErr != nil {
				t.Errorf("concurrent Object(loose): %v", cErr)
			}
			if _, cErr := view.Object(ctx, packedBlob.ID()); cErr != nil {
				t.Errorf("concurrent Object(packed): %v", cErr)
			}
			if obs := view.Observations(); len(obs) == 0 {
				t.Error("expected non-empty Observations()")
			}
		})
	}
	wg.Wait()

	// 8. PathReaderFunc.ReadPath panics on nil context and checks ctx.Err() even when nil.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected PathReaderFunc(nil).ReadPath(nil, ...) to panic")
			}
		}()
		_, _ = static.PathReaderFunc(nil).ReadPath(nil, "HEAD") //nolint:staticcheck // intentional nil-context misuse check
	}()
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := static.PathReaderFunc(nil).ReadPath(cCtx, "HEAD"); !errors.Is(err, context.Canceled) {
		t.Fatalf("PathReaderFunc(nil).ReadPath(cancelled) = %v, want context.Canceled", err)
	}
}
