package translate

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"pgregory.net/rapid"
)

func TestConvertSameFormatSkipsParsingAndLookup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Malformed commit header that would fail cross-format conversion must be
	// preserved untouched when srcFormat == dstFormat (REQ-object-translate-convert-same).
	weird := []byte("unknown-header not-an-id\n\nbody\n")
	lookupCalled := false
	res, err := ConvertObject(ctx, object.KindCommit, weird, object.SHA1, object.SHA1, func(context.Context, object.ID, object.Format) (object.ID, error) {
		lookupCalled = true
		return object.ID{}, nil
	})
	if err != nil {
		t.Fatalf("ConvertObject same format: %v", err)
	}
	if lookupCalled {
		t.Fatalf("lookup should not be called when srcFormat == dstFormat")
	}
	if !bytes.Equal(res.Content, weird) {
		t.Fatalf("content changed on same-format conversion")
	}
	wantID, err := object.HashObject(ctx, object.SHA1, object.KindCommit, int64(len(weird)), bytes.NewReader(weird))
	if err != nil {
		t.Fatalf("HashObject: %v", err)
	}
	if res.ID != wantID || res.Kind != object.KindCommit {
		t.Fatalf("got (%v, %v), want (%v, %v)", res.Kind, res.ID, object.KindCommit, wantID)
	}
}

func TestConvertBlobAndTreeWireRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	blobPayload := []byte("hello\x00world\xff\n")
	bRes, err := ConvertObject(ctx, object.KindBlob, blobPayload, object.SHA1, object.SHA256, nil)
	if err != nil {
		t.Fatalf("ConvertObject blob: %v", err)
	}
	if !bytes.Equal(bRes.Content, blobPayload) {
		t.Fatalf("blob bytes changed")
	}

	sBlobID := mustID(t, object.SHA1, 0x11)
	kBlobID := mustID(t, object.SHA256, 0xaa)
	sSubID := mustID(t, object.SHA1, 0x22)
	kSubID := mustID(t, object.SHA256, 0xbb)
	sNull, _ := object.SHA1.NullID()
	kNull, _ := object.SHA256.NullID()

	// Include non-canonical "040000" spelling, unsorted order, 160000 gitlink,
	// and embedded null digest (REQ-object-translate-tree, REQ-object-translate-gitlink, REQ-object-translate-null-dependency).
	var srcTree bytes.Buffer
	srcTree.Write(makeRawTreeEntry(t, "040000", "z-dir", sBlobID))
	srcTree.Write(makeRawTreeEntry(t, "160000", "submod", sSubID))
	srcTree.Write(makeRawTreeEntry(t, "100644", "a-null", sNull))

	pairs := map[object.ID]object.ID{
		sBlobID: kBlobID,
		sSubID:  kSubID,
	}
	lookup := func(_ context.Context, id object.ID, dst object.Format) (object.ID, error) {
		if id.IsNull() {
			t.Fatalf("lookup MUST NOT be invoked on null ID (REQ-object-translate-null-dependency)")
		}
		if mapped, ok := pairs[id]; ok && mapped.Format() == dst {
			return mapped, nil
		}
		return object.ID{}, &UnmappedIDError{ID: id, TargetFormat: dst}
	}

	tRes, err := ConvertObject(ctx, object.KindTree, srcTree.Bytes(), object.SHA1, object.SHA256, lookup)
	if err != nil {
		t.Fatalf("ConvertObject tree: %v", err)
	}

	var wantTree bytes.Buffer
	wantTree.Write(makeRawTreeEntry(t, "040000", "z-dir", kBlobID))
	wantTree.Write(makeRawTreeEntry(t, "160000", "submod", kSubID))
	wantTree.Write(makeRawTreeEntry(t, "100644", "a-null", kNull))
	if !bytes.Equal(tRes.Content, wantTree.Bytes()) {
		t.Fatalf("tree conversion mismatch:\ngot:  %x\nwant: %x", tRes.Content, wantTree.Bytes())
	}

	// Unmapped gitlink must fail with ErrUnmappedID (REQ-object-translate-gitlink).
	delete(pairs, sSubID)
	_, err = ConvertObject(ctx, object.KindTree, srcTree.Bytes(), object.SHA1, object.SHA256, lookup)
	var ue *UnmappedIDError
	if !errors.As(err, &ue) || ue.ID != sSubID || ue.TargetFormat != object.SHA256 {
		t.Fatalf("unmapped gitlink err = %v, want UnmappedIDError for %s", err, sSubID)
	}

	// Undecodable tree framing must fail with ErrUntranslatableObject (REQ-object-translate-tree-grammar).
	_, err = ConvertObject(ctx, object.KindTree, []byte("100644 broken-no-nul"), object.SHA1, object.SHA256, lookup)
	var uo *UntranslatableObjectError
	if !errors.As(err, &uo) || uo.Kind != object.KindTree || !uo.HasOffset {
		t.Fatalf("malformed tree err = %v, want UntranslatableObjectError with offset", err)
	}
}

func TestConvertCommitAndMergetagWireRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sTree := mustID(t, object.SHA1, 0x31)
	kTree := mustID(t, object.SHA256, 0xc1)
	sParent := mustID(t, object.SHA1, 0x32)
	kParent := mustID(t, object.SHA256, 0xc2)
	sTagObj := mustID(t, object.SHA1, 0x33)
	kTagObj := mustID(t, object.SHA256, 0xc3)

	lookup := func(_ context.Context, id object.ID, dst object.Format) (object.ID, error) {
		switch id {
		case sTree:
			return kTree, nil
		case sParent:
			return kParent, nil
		case sTagObj:
			return kTagObj, nil
		case kTree:
			return sTree, nil
		case kParent:
			return sParent, nil
		case kTagObj:
			return sTagObj, nil
		default:
			return object.ID{}, &UnmappedIDError{ID: id, TargetFormat: dst}
		}
	}

	// Uppercase hex in tree/parent, multi-line gpgsig, and mergetag with SSH signature.
	commitIn := "tree " + strings.ToUpper(sTree.String()) + "\n" +
		"parent " + strings.ToUpper(sParent.String()) + "\n" +
		"author Alice <alice@example.com> 1700000000 +0000\n" +
		"committer Bob <bob@example.com> 1700000001 +0000\n" +
		"encoding UTF-8\n" +
		"mergetag object " + sTagObj.String() + "\n" +
		" type commit\n" +
		" tag v1.0\n" +
		" tagger Carol <carol@example.com> 1700000002 +0000\n" +
		" \n" +
		" Merge tag body\n" +
		" -----BEGIN SSH SIGNATURE-----\n" +
		" U1NIU0lH\n" +
		" -----END SSH SIGNATURE-----\n" +
		"gpgsig -----BEGIN PGP SIGNATURE-----\n" +
		" \n" +
		" iQEzBAABCAAdFiEE\n" +
		" -----END PGP SIGNATURE-----\n" +
		"\n" +
		"Commit message\n"

	cRes, err := ConvertObject(ctx, object.KindCommit, []byte(commitIn), object.SHA1, object.SHA256, lookup)
	if err != nil {
		t.Fatalf("ConvertObject commit: %v", err)
	}
	outStr := string(cRes.Content)
	if !strings.HasPrefix(outStr, "tree "+kTree.String()+"\nparent "+kParent.String()+"\n") {
		t.Fatalf("unexpected converted commit prefix:\n%s", outStr)
	}
	if !strings.Contains(outStr, "mergetag object "+kTagObj.String()+"\n") {
		t.Fatalf("mergetag object id was not converted:\n%s", outStr)
	}
	if !strings.Contains(outStr, " gpgsig -----BEGIN SSH SIGNATURE-----\n") {
		t.Fatalf("mergetag SHA-1 trailer signature did not move into folded gpgsig header:\n%s", outStr)
	}
	if !strings.Contains(outStr, "\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n iQEzBAABCAAdFiEE\n -----END PGP SIGNATURE-----\n\nCommit message\n") {
		t.Fatalf("commit gpgsig header or message altered:\n%s", outStr)
	}

	// Commit ending right after complete header line without blank separator is allowed (REQ-object-translate-commit-message).
	hdrOnly := "tree " + sTree.String() + "\n"
	hRes, err := ConvertObject(ctx, object.KindCommit, []byte(hdrOnly), object.SHA1, object.SHA256, lookup)
	if err != nil {
		t.Fatalf("ConvertObject header-only commit: %v", err)
	}
	if string(hRes.Content) != "tree "+kTree.String()+"\n" {
		t.Fatalf("unexpected header-only commit result: %q", string(hRes.Content))
	}

	// Space-led continuation after tree/parent is copied verbatim (REQ-object-translate-conversion-oracle).
	treeCont := "tree " + sTree.String() + "\n cont-line\n\nbody\n"
	tcRes, err := ConvertObject(ctx, object.KindCommit, []byte(treeCont), object.SHA1, object.SHA256, lookup)
	if err != nil {
		t.Fatalf("ConvertObject commit with tree continuation: %v", err)
	}
	if string(tcRes.Content) != "tree "+kTree.String()+"\n cont-line\n\nbody\n" {
		t.Fatalf("unexpected commit with tree continuation result: %q", string(tcRes.Content))
	}

	// Unknown commit header, orphan continuation, wrong hex width, and missing LF must fail with ErrUntranslatableObject (REQ-object-translate-commit-unknown).
	badCommits := []string{
		"tree " + sTree.String(),
		"tree 1234\n",
		"tree " + strings.Repeat("z", 40) + "\n",
		" orphan continuation\n",
		"otherhdr something\n",
		"gpgsig -----BEGIN PGP SIGNATURE-----\n missing-lf",
	}
	for _, bc := range badCommits {
		_, bErr := ConvertObject(ctx, object.KindCommit, []byte(bc), object.SHA1, object.SHA256, lookup)
		if !errors.Is(bErr, ErrUntranslatableObject) {
			t.Fatalf("bad commit %q err = %v, want ErrUntranslatableObject", bc, bErr)
		}
	}
}

func TestConvertTagSignatureMovementAndRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sTarget := mustID(t, object.SHA1, 0x44)
	kTarget := mustID(t, object.SHA256, 0xd4)
	lookup := func(_ context.Context, id object.ID, dst object.Format) (object.ID, error) {
		switch id {
		case sTarget:
			return kTarget, nil
		case kTarget:
			return sTarget, nil
		default:
			return object.ID{}, &UnmappedIDError{ID: id, TargetFormat: dst}
		}
	}

	// Minimal tag ending immediately after object line (REQ-object-translate-tag-object).
	minTag := "object " + strings.ToUpper(sTarget.String()) + "\n"
	mRes, err := ConvertObject(ctx, object.KindTag, []byte(minTag), object.SHA1, object.SHA256, lookup)
	if err != nil {
		t.Fatalf("minimal tag: %v", err)
	}
	if string(mRes.Content) != "object "+kTarget.String()+"\n" {
		t.Fatalf("minimal tag got %q", string(mRes.Content))
	}

	// Dual-signed tag round-trip SHA-1 -> SHA-256 -> SHA-1 (REQ-object-translate-tag-signatures, REQ-object-translate-tag-payload).
	sha1Tag := "object " + sTarget.String() + "\n" +
		"type commit\n" +
		"tag v2.0\n" +
		"tagger Dave <dave@example.com> 1700000010 +0000\n" +
		"x-custom kept-header\n" +
		"gpgsig-sha256 -----BEGIN SSH SIGNATURE-----\n" +
		" c2hhMjU2LXNpZw==\n" +
		" -----END SSH SIGNATURE-----\n" +
		"\n" +
		"Annotated tag body\n" +
		"-----BEGIN SSH SIGNATURE-----\n" +
		"c2hhMS1zaWc=\n" +
		"-----END SSH SIGNATURE-----\n"

	to256, err := ConvertObject(ctx, object.KindTag, []byte(sha1Tag), object.SHA1, object.SHA256, lookup)
	if err != nil {
		t.Fatalf("tag SHA1->SHA256: %v", err)
	}

	want256 := "object " + kTarget.String() + "\n" +
		"type commit\n" +
		"tag v2.0\n" +
		"tagger Dave <dave@example.com> 1700000010 +0000\n" +
		"x-custom kept-header\n" +
		"gpgsig -----BEGIN SSH SIGNATURE-----\n" +
		" c2hhMS1zaWc=\n" +
		" -----END SSH SIGNATURE-----\n" +
		"\n" +
		"Annotated tag body\n" +
		"-----BEGIN SSH SIGNATURE-----\n" +
		"c2hhMjU2LXNpZw==\n" +
		"-----END SSH SIGNATURE-----\n"
	if string(to256.Content) != want256 {
		t.Fatalf("tag SHA1->SHA256 mismatch:\ngot:\n%s\nwant:\n%s", string(to256.Content), want256)
	}

	backTo1, err := ConvertObject(ctx, object.KindTag, to256.Content, object.SHA256, object.SHA1, lookup)
	if err != nil {
		t.Fatalf("tag SHA256->SHA1: %v", err)
	}
	if string(backTo1.Content) != sha1Tag {
		t.Fatalf("tag round-trip mismatch:\ngot:\n%s\nwant:\n%s", string(backTo1.Content), sha1Tag)
	}

	// NUL byte in detached suffix truncates header insertion at NUL and searches
	// LF-LF only before output's first NUL (REQ-object-translate-tag-signatures, REQ-object-translate-conversion-bounds).
	nulTag := "object " + sTarget.String() + "\n" +
		"type blob\n\x00\n\n" +
		"-----BEGIN PGP MESSAGE-----\n" +
		"abc\x00ignored\n"
	nRes, err := ConvertObject(ctx, object.KindTag, []byte(nulTag), object.SHA1, object.SHA256, lookup)
	if err != nil {
		t.Fatalf("NUL tag conversion failed: %v", err)
	}
	if bytes.Contains(nRes.Content, []byte("ignored")) {
		t.Fatalf("suffix bytes after NUL should not be copied into header: %q", string(nRes.Content))
	}

	// Truncated or incomplete tag buffers must fail with ErrUntranslatableObject
	// without reading out of bounds (REQ-object-translate-conversion-bounds).
	boundsTags := []string{
		"object 1234",
		"object " + sTarget.String(),
		"object " + sTarget.String() + "\ntype blob\ntag v1\n\nhi\n-----BEGIN ",
		"object " + sTarget.String() + "\ngpgsig-sha256",
		"object " + sTarget.String() + "\ngpg",
	}
	for _, bt := range boundsTags {
		res, bErr := ConvertObject(ctx, object.KindTag, []byte(bt), object.SHA1, object.SHA256, lookup)
		var uo *UntranslatableObjectError
		if !errors.As(bErr, &uo) || uo.Kind != object.KindTag || !uo.HasOffset || len(res.Content) != 0 {
			t.Fatalf("bounds tag %q = (%v, %v), want UntranslatableObjectError with offset and empty result", bt, res, bErr)
		}
	}
}

func FuzzConvertObject(f *testing.F) {
	s1 := bytes.Repeat([]byte{0x11}, 20)
	id1, _ := object.IDFromRawBytes(object.SHA1, s1)
	id2, _ := object.IDFromRawBytes(object.SHA256, bytes.Repeat([]byte{0x22}, 32))

	f.Add(uint8(object.KindBlob), []byte("hello"), true)
	f.Add(uint8(object.KindTree), append([]byte("100644 f\x00"), s1...), true)
	f.Add(uint8(object.KindCommit), []byte("tree "+id1.String()+"\n\nmsg\n"), true)
	f.Add(uint8(object.KindTag), []byte("object "+id1.String()+"\ntype blob\ntag t\n\n-----BEGIN SSH SIGNATURE-----\nsig\n"), true)
	f.Add(uint8(object.KindCommit), []byte("tree "+id2.String()+"\nauthor a <b> 1 +0000\n"), false)

	f.Fuzz(func(t *testing.T, rawKind uint8, data []byte, sha1To256 bool) {
		kind := object.Kind((rawKind % 4) + 1)
		srcFmt, dstFmt := object.SHA1, object.SHA256
		if !sha1To256 {
			srcFmt, dstFmt = object.SHA256, object.SHA1
		}
		lookup := func(_ context.Context, srcID object.ID, target object.Format) (object.ID, error) {
			// Deterministic synthetic bijection on first 20 bytes for fuzzing grammar & bounds.
			raw := make([]byte, target.RawSize())
			copy(raw, srcID.RawBytes())
			if raw[0] == 0 {
				raw[0] = 1
			}
			return object.IDFromRawBytes(target, raw)
		}
		res, err := ConvertObject(context.Background(), kind, data, srcFmt, dstFmt, lookup)
		if err != nil {
			if !errors.Is(err, ErrUntranslatableObject) && !errors.Is(err, ErrUnmappedID) {
				t.Fatalf("unexpected ConvertObject error type: %T (%v)", err, err)
			}
			return
		}
		if res.Kind != kind {
			t.Fatalf("kind mismatch: got %v, want %v", res.Kind, kind)
		}
		wantID, hErr := object.HashObject(context.Background(), dstFmt, kind, int64(len(res.Content)), bytes.NewReader(res.Content))
		if hErr != nil {
			t.Fatalf("HashObject failed: %v", hErr)
		}
		if res.ID != wantID {
			t.Fatalf("ID mismatch: got %s, want %s", res.ID, wantID)
		}
		if kind == object.KindCommit {
			inSigs := countCommitSigHeaders(data)
			outSigs := countCommitSigHeaders(res.Content)
			if inSigs != outSigs {
				t.Fatalf("commit signature headers altered: in=%v out=%v", inSigs, outSigs)
			}
		}
	})
}

func countCommitSigHeaders(data []byte) [2]int {
	var counts [2]int
	pos := 0
	for pos < len(data) && data[pos] != '\n' {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			break
		}
		line := data[pos : pos+nl]
		pos += nl + 1
		if bytes.HasPrefix(line, []byte("gpgsig-sha256 ")) {
			counts[1]++
		} else if bytes.HasPrefix(line, []byte("gpgsig ")) {
			counts[0]++
		}
		for pos < len(data) && data[pos] == ' ' {
			cNL := bytes.IndexByte(data[pos:], '\n')
			if cNL < 0 {
				pos = len(data)
				break
			}
			pos += cNL + 1
		}
	}
	return counts
}

func TestConvertObjectWithOptionsAndRapidDAGRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Custom signature.Format and UnknownCommitHeaderFunc via ConvertObjectWithOptions.
	customSigFmt, err := signature.NewArmorFormat("minisign", signature.ArmorBlock{
		OpenMarker:  "-----BEGIN MINISIGN-----",
		CloseMarker: "-----END MINISIGN-----",
	})
	if err != nil {
		t.Fatalf("NewArmorFormat: %v", err)
	}
	sTarget := mustID(t, object.SHA1, 0x21)
	dTarget := mustID(t, object.SHA256, 0xb1)
	sExtra := mustID(t, object.SHA1, 0x22)
	dExtra := mustID(t, object.SHA256, 0xb2)
	lookup := func(_ context.Context, srcID object.ID, target object.Format) (object.ID, error) {
		switch {
		case srcID == sTarget && target == object.SHA256:
			return dTarget, nil
		case srcID == dTarget && target == object.SHA1:
			return sTarget, nil
		case srcID == sExtra && target == object.SHA256:
			return dExtra, nil
		case srcID == dExtra && target == object.SHA1:
			return sExtra, nil
		default:
			return object.ID{}, &UnmappedIDError{ID: srcID, TargetFormat: target}
		}
	}

	opts := ConvertOptions{
		Formats: []signature.Format{customSigFmt},
		UnknownCommitHeader: func(ctx context.Context, line, continuation []byte, src, dst object.Format, lk LookupFunc) ([]byte, error) {
			if bytes.HasPrefix(line, []byte("x-ref-oid ")) {
				prefix := "x-ref-oid "
				hexStr := strings.TrimPrefix(string(line), prefix)
				parsed, err := object.ParseID(src, hexStr)
				if err != nil {
					return nil, err
				}
				mapped, err := lk(ctx, parsed, dst)
				if err != nil {
					return nil, err
				}
				return append([]byte(prefix+mapped.String()+"\n"), continuation...), nil
			}
			return append(append([]byte{}, line...), append([]byte("\n"), continuation...)...), nil
		},
	}

	commitSrc := "tree " + sTarget.String() + "\n" +
		"author A <a@b.c> 1 +0000\n" +
		"committer A <a@b.c> 1 +0000\n" +
		"x-ref-oid " + sExtra.String() + "\n\n" +
		"custom commit\n"
	c256, err := ConvertObjectWithOptions(ctx, object.KindCommit, []byte(commitSrc), object.SHA1, object.SHA256, lookup, opts)
	if err != nil {
		t.Fatalf("ConvertObjectWithOptions commit -> SHA256: %v", err)
	}
	if !bytes.Contains(c256.Content, []byte("x-ref-oid "+dExtra.String()+"\n")) {
		t.Fatalf("expected rewritten x-ref-oid header in %q", string(c256.Content))
	}
	cBack, err := ConvertObjectWithOptions(ctx, object.KindCommit, c256.Content, object.SHA256, object.SHA1, lookup, opts)
	if err != nil || string(cBack.Content) != commitSrc {
		t.Fatalf("ConvertObjectWithOptions commit round-trip = (%q, %v), want %q", string(cBack.Content), err, commitSrc)
	}

	tagSrc := "object " + sTarget.String() + "\n" +
		"type commit\n" +
		"tag v1.0\n" +
		"tagger A <a@b.c> 1 +0000\n\n" +
		"annotated body\n" +
		"-----BEGIN MINISIGN-----\n" +
		"sig-line\n" +
		"-----END MINISIGN-----\n"
	t256, err := ConvertObjectWithOptions(ctx, object.KindTag, []byte(tagSrc), object.SHA1, object.SHA256, lookup, opts)
	if err != nil {
		t.Fatalf("ConvertObjectWithOptions tag -> SHA256: %v", err)
	}
	if !bytes.Contains(t256.Content, []byte("\ngpgsig ")) {
		t.Fatalf("expected custom tag signature to move into gpgsig header: %q", string(t256.Content))
	}
	tBack, err := ConvertObjectWithOptions(ctx, object.KindTag, t256.Content, object.SHA256, object.SHA1, lookup, opts)
	if err != nil || string(tBack.Content) != tagSrc {
		t.Fatalf("ConvertObjectWithOptions tag round-trip = (%q, %v), want %q", string(tBack.Content), err, tagSrc)
	}

	// 2. Rapid property: bilateral SHA-1 <-> SHA-256 DAG round-trip across blobs, trees, commits, and tags.
	rapid.Check(t, func(rt *rapid.T) {
		blobPayload := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "blobPayload")
		commitMsg := rapid.StringMatching(`[a-zA-Z0-9 _.-]{1,32}`).Draw(rt, "commitMsg") + "\n"
		tagMsg := rapid.StringMatching(`[a-zA-Z0-9 _.-]{1,32}`).Draw(rt, "tagMsg") + "\n"

		forward := make(map[object.ID]object.ID)
		reverse := make(map[object.ID]object.ID)
		dagLookup := func(_ context.Context, srcID object.ID, target object.Format) (object.ID, error) {
			if target == object.SHA256 {
				if id, ok := forward[srcID]; ok {
					return id, nil
				}
			} else {
				if id, ok := reverse[srcID]; ok {
					return id, nil
				}
			}
			return object.ID{}, &UnmappedIDError{ID: srcID, TargetFormat: target}
		}

		// Blob
		b1, err := object.HashObject(ctx, object.SHA1, object.KindBlob, int64(len(blobPayload)), bytes.NewReader(blobPayload))
		if err != nil {
			rt.Fatalf("HashObject blob: %v", err)
		}
		b2Res, err := ConvertObject(ctx, object.KindBlob, blobPayload, object.SHA1, object.SHA256, dagLookup)
		if err != nil {
			rt.Fatalf("ConvertObject blob -> 256: %v", err)
		}
		forward[b1] = b2Res.ID
		reverse[b2Res.ID] = b1
		b1Back, err := ConvertObject(ctx, object.KindBlob, b2Res.Content, object.SHA256, object.SHA1, dagLookup)
		if err != nil || b1Back.ID != b1 || !bytes.Equal(b1Back.Content, blobPayload) {
			rt.Fatalf("blob round-trip mismatch: (%v, %v)", b1Back.ID, err)
		}

		// Tree
		treeWire1 := makeRawTreeEntry(t, "100644", "file.bin", b1)
		t1, err := object.HashObject(ctx, object.SHA1, object.KindTree, int64(len(treeWire1)), bytes.NewReader(treeWire1))
		if err != nil {
			rt.Fatalf("HashObject tree: %v", err)
		}
		t2Res, err := ConvertObject(ctx, object.KindTree, treeWire1, object.SHA1, object.SHA256, dagLookup)
		if err != nil {
			rt.Fatalf("ConvertObject tree -> 256: %v", err)
		}
		forward[t1] = t2Res.ID
		reverse[t2Res.ID] = t1
		t1Back, err := ConvertObject(ctx, object.KindTree, t2Res.Content, object.SHA256, object.SHA1, dagLookup)
		if err != nil || t1Back.ID != t1 || !bytes.Equal(t1Back.Content, treeWire1) {
			rt.Fatalf("tree round-trip mismatch: (%v, %v)", t1Back.ID, err)
		}

		// Commit
		commitWire1 := []byte("tree " + t1.String() + "\n" +
			"author A <a@b.c> 1700000000 +0000\n" +
			"committer A <a@b.c> 1700000000 +0000\n\n" +
			commitMsg)
		c1, err := object.HashObject(ctx, object.SHA1, object.KindCommit, int64(len(commitWire1)), bytes.NewReader(commitWire1))
		if err != nil {
			rt.Fatalf("HashObject commit: %v", err)
		}
		c2Res, err := ConvertObject(ctx, object.KindCommit, commitWire1, object.SHA1, object.SHA256, dagLookup)
		if err != nil {
			rt.Fatalf("ConvertObject commit -> 256: %v", err)
		}
		forward[c1] = c2Res.ID
		reverse[c2Res.ID] = c1
		c1Back, err := ConvertObject(ctx, object.KindCommit, c2Res.Content, object.SHA256, object.SHA1, dagLookup)
		if err != nil || c1Back.ID != c1 || !bytes.Equal(c1Back.Content, commitWire1) {
			rt.Fatalf("commit round-trip mismatch: (%v, %v)", c1Back.ID, err)
		}

		// Tag
		tagWire1 := []byte("object " + c1.String() + "\n" +
			"type commit\n" +
			"tag v1\n" +
			"tagger A <a@b.c> 1700000000 +0000\n\n" +
			tagMsg)
		tg1, err := object.HashObject(ctx, object.SHA1, object.KindTag, int64(len(tagWire1)), bytes.NewReader(tagWire1))
		if err != nil {
			rt.Fatalf("HashObject tag: %v", err)
		}
		tg2Res, err := ConvertObject(ctx, object.KindTag, tagWire1, object.SHA1, object.SHA256, dagLookup)
		if err != nil {
			rt.Fatalf("ConvertObject tag -> 256: %v", err)
		}
		tg1Back, err := ConvertObject(ctx, object.KindTag, tg2Res.Content, object.SHA256, object.SHA1, dagLookup)
		if err != nil || tg1Back.ID != tg1 || !bytes.Equal(tg1Back.Content, tagWire1) {
			rt.Fatalf("tag round-trip mismatch: (%v, %v)", tg1Back.ID, err)
		}
	})
}
