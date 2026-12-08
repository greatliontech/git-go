package static_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDecodeInfoRefsFormatPrecedenceInvalidRecordsAndBounds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-info-refs-decode",
		"REQ-repository-directory-info-refs-invalid",
		"REQ-repository-directory-static-decode-endings",
	)

	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Invalid format and negative bounds fail ahead of cancellation without reading r.
	if dec, err := static.DecodeInfoRefs(cancelledCtx, object.Format(99), panicOnReadReader{}, static.DefaultDecodeBounds()); !errors.Is(err, object.ErrInvalidID) || dec.Recognized {
		t.Fatalf("DecodeInfoRefs(Format(99)) = (%+v, %v), want ErrInvalidID and !Recognized", dec, err)
	}
	if dec, err := static.DecodeInfoRefs(cancelledCtx, object.FormatUnset, panicOnReadReader{}, static.DecodeBounds{MaxBytes: -1}); !errors.Is(err, static.ErrInvalidOptions) || dec.Recognized {
		t.Fatalf("DecodeInfoRefs(negative MaxBytes) = (%+v, %v), want ErrInvalidOptions ahead of cancellation", dec, err)
	}
	if dec, err := static.DecodeInfoRefs(cancelledCtx, object.FormatUnset, panicOnReadReader{}, static.DefaultDecodeBounds()); !errors.Is(err, context.Canceled) || dec.Recognized {
		t.Fatalf("DecodeInfoRefs(cancelledCtx) = (%+v, %v), want context.Canceled", dec, err)
	}

	// Empty input establishes recognition and defaults FormatUnset -> SHA1 (or retains supplied format).
	emptyUnset, err := static.DecodeInfoRefs(ctx, object.FormatUnset, bytes.NewReader(nil), static.DecodeBounds{})
	if err != nil || !emptyUnset.Recognized || emptyUnset.Format != object.SHA1 || len(emptyUnset.Refs) != 0 {
		t.Fatalf("DecodeInfoRefs(empty, FormatUnset) = (%+v, %v)", emptyUnset, err)
	}
	empty256, err := static.DecodeInfoRefs(ctx, object.SHA256, bytes.NewReader(nil), static.DecodeBounds{})
	if err != nil || !empty256.Recognized || empty256.Format != object.SHA256 {
		t.Fatalf("DecodeInfoRefs(empty, SHA256) = (%+v, %v)", empty256, err)
	}

	sha1A, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x11}, 20))
	sha1B, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x22}, 20))
	sha256A, _ := object.IDFromRawBytes(object.SHA256, bytes.Repeat([]byte{0x33}, 32))
	nullSHA1, _ := object.SHA1.NullID()

	// Unsorted input with uppercase hex and peeled record decodes and infers format.
	unsorted := strings.ToUpper(sha1A.String()) + "\trefs/tags/v1.0\n" +
		sha1B.String() + "\trefs/tags/v1.0^{}\n" +
		sha1B.String() + "\trefs/heads/main\n"
	dec, err := static.DecodeInfoRefs(ctx, object.FormatUnset, strings.NewReader(unsorted), static.DefaultDecodeBounds())
	if err != nil || !dec.Recognized || dec.Format != object.SHA1 || len(dec.Refs) != 2 {
		t.Fatalf("DecodeInfoRefs(unsorted) = (%+v, %v)", dec, err)
	}
	if dec.Refs[0].Name.String() != "refs/tags/v1.0" || dec.Refs[0].ID != sha1A || !dec.Refs[0].HasPeeled || dec.Refs[0].PeeledID != sha1B {
		t.Fatalf("unexpected decoded tag ref: %+v", dec.Refs[0])
	}
	if dec.Refs[1].Name.String() != "refs/heads/main" || dec.Refs[1].ID != sha1B || dec.Refs[1].HasPeeled {
		t.Fatalf("unexpected decoded branch ref: %+v", dec.Refs[1])
	}

	// CRITICAL PRECEDENCE: supplied format disagreement fails with *object.FormatMismatchError
	// AHEAD of *CorruptError, even when the reference name on the same line is invalid!
	mismatchLine := sha256A.String() + "\tbad..name\n"
	_, mmErr := static.DecodeInfoRefs(ctx, object.SHA1, strings.NewReader(mismatchLine), static.DefaultDecodeBounds())
	if !errors.Is(mmErr, object.ErrFormatMismatch) || errors.Is(mmErr, static.ErrCorrupt) {
		t.Fatalf("supplied SHA1 vs SHA256 hex = %v, want FormatMismatchError ahead of ErrCorrupt", mmErr)
	}

	// Conversely, mixed widths when FormatUnset was inferred from first record fail as *CorruptError.
	mixedInferred := sha1A.String() + "\trefs/heads/main\n" + sha256A.String() + "\trefs/heads/next\n"
	if decMixed, err := static.DecodeInfoRefs(ctx, object.FormatUnset, strings.NewReader(mixedInferred), static.DefaultDecodeBounds()); !errors.Is(err, static.ErrCorrupt) || decMixed.Recognized {
		t.Fatalf("mixed inferred widths = (%+v, %v), want ErrCorrupt and !Recognized", decMixed, err)
	}

	// Malformed cases all fail as *CorruptError with File=="info/refs" and non-empty Field.
	corruptInputs := []struct {
		name      string
		payload   string
		wantField string
	}{
		{"missing final LF", sha1A.String() + "\trefs/heads/main", "line"},
		{"embedded NUL", sha1A.String() + "\trefs/heads/ma\x00in\n", "line"},
		{"missing TAB", sha1A.String() + " refs/heads/main\n", "line"},
		{"invalid hex", strings.Repeat("z", 40) + "\trefs/heads/main\n", "id"},
		{"null oid", nullSHA1.String() + "\trefs/heads/main\n", "id"},
		{"empty refname", sha1A.String() + "\t\n", "name"},
		{"single component refname", sha1A.String() + "\tonlyone\n", "name"},
		{"dot-dot in refname", sha1A.String() + "\trefs/heads/a..b\n", "name"},
		{"space in refname", sha1A.String() + "\trefs/heads/bad name\n", "name"},
		{"extra tab in refname", sha1A.String() + "\trefs/heads/a\tb\n", "name"},
		{"lock suffix in refname", sha1A.String() + "\trefs/heads/main.lock\n", "name"},
		{"duplicate refname", sha1A.String() + "\trefs/heads/main\n" + sha1B.String() + "\trefs/heads/main\n", "name"},
		{"leading orphan peeled", sha1A.String() + "\trefs/tags/v1^{}\n", "name"},
		{"mismatched peeled name", sha1A.String() + "\trefs/tags/v1\n" + sha1B.String() + "\trefs/tags/v2^{}\n", "name"},
		{"duplicate peeled", sha1A.String() + "\trefs/tags/v1\n" + sha1B.String() + "\trefs/tags/v1^{}\n" + sha1B.String() + "\trefs/tags/v1^{}\n", "name"},
	}
	for _, tc := range corruptInputs {
		decBad, bErr := static.DecodeInfoRefs(ctx, object.SHA1, strings.NewReader(tc.payload), static.DefaultDecodeBounds())
		if !errors.Is(bErr, static.ErrCorrupt) || decBad.Recognized {
			t.Fatalf("%s: got (%+v, %v), want ErrCorrupt and !Recognized", tc.name, decBad, bErr)
		}
		var cErr *static.CorruptError
		if !errors.As(bErr, &cErr) || cErr.File != "info/refs" || cErr.Field != tc.wantField {
			t.Fatalf("%s: CorruptError = %+v, want File=info/refs Field=%s", tc.name, cErr, tc.wantField)
		}
	}

	// Bound exhaustion: 1 tag with peeled line = 2 lines, 1 record.
	twoLineOneRec := sha1A.String() + "\trefs/tags/v1\n" + sha1B.String() + "\trefs/tags/v1^{}\n"
	if _, err := static.DecodeInfoRefs(ctx, object.SHA1, strings.NewReader(twoLineOneRec), static.DecodeBounds{MaxBytes: 4096, MaxLines: 2, MaxRecords: 1}); err != nil {
		t.Fatalf("expected 2 lines / 1 record within bounds to succeed, got %v", err)
	}
	if _, err := static.DecodeInfoRefs(ctx, object.SHA1, strings.NewReader(twoLineOneRec), static.DecodeBounds{MaxBytes: 4096, MaxLines: 1, MaxRecords: 1}); !errors.Is(err, static.ErrCorrupt) {
		t.Fatalf("expected MaxLines=1 exhaustion ErrCorrupt, got %v", err)
	}
	if _, err := static.DecodeInfoRefs(ctx, object.SHA1, strings.NewReader(unsorted), static.DecodeBounds{MaxBytes: 4096, MaxLines: 10, MaxRecords: 1}); !errors.Is(err, static.ErrCorrupt) {
		t.Fatalf("expected MaxRecords=1 exhaustion ErrCorrupt, got %v", err)
	}
}

func TestEncodeInfoRefsSortingPeelingDanglingAndPromisorSuppression(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-info-refs",
		"REQ-repository-directory-info-refs-peel",
		"REQ-repository-directory-info-refs-check",
	)

	ctx := context.Background()
	blob := mustTestBlob(t, object.SHA1, "hello static world\n")
	tree := mustTestTree(t, object.SHA1, "hello.txt", blob)
	commit := mustTestCommit(t, object.SHA1, tree, "initial commit\n")
	innerTag := mustTestTag(t, object.SHA1, commit, "v1-inner", "inner tag\n")
	outerTag := mustTestTag(t, object.SHA1, innerTag, "v1.0.0", "outer tag of tag\n")

	objs := newFakeObjectStore(object.SHA1, blob, tree, commit, innerTag, outerTag)
	refs := newFakeRefStore(object.SHA1)
	refs.putSymbolic("HEAD", "refs/heads/main")
	refs.putDirect("ORIG_HEAD", commit.ID())
	refs.putDirect("refs/heads/zed", commit.ID())
	refs.putDirect("refs/heads/main", commit.ID())
	refs.putSymbolic("refs/heads/alias", "refs/heads/main")
	refs.putSymbolic("refs/heads/dangling", "refs/heads/unborn")
	refs.putDirect("refs/tags/v1.0.0", outerTag.ID())
	refs.putDirect("refs/replace/"+blob.ID().String(), blob.ID())

	// Attach a Validator whose EnumerationFilter hides refs/replace/* to verify
	// EncodeInfoRefs reads through reference.RawView.
	filteredRefs := refs.WithValidator(hideReplaceValidator{})

	encoded, err := static.EncodeInfoRefs(ctx, filteredRefs, objs)
	if err != nil {
		t.Fatalf("EncodeInfoRefs: %v", err)
	}

	wantLines := []string{
		commit.ID().String() + "\trefs/heads/alias",
		commit.ID().String() + "\trefs/heads/main",
		commit.ID().String() + "\trefs/heads/zed",
		blob.ID().String() + "\trefs/replace/" + blob.ID().String(),
		outerTag.ID().String() + "\trefs/tags/v1.0.0",
		commit.ID().String() + "\trefs/tags/v1.0.0^{}",
	}
	if string(encoded) != strings.Join(wantLines, "\n")+"\n" {
		t.Fatalf("EncodeInfoRefs =\n%s\nwant:\n%s\n", string(encoded), strings.Join(wantLines, "\n")+"\n")
	}

	// Decorated ReferenceSource implementing reference.DecoratorUnwrapper preserves RawView (`reference.Store`) and Formatter mismatch detection!
	decEncoded, err := static.EncodeInfoRefs(ctx, unwrappedStaticRefSource{inner: filteredRefs}, objs)
	if err != nil || string(decEncoded) != string(encoded) {
		t.Fatalf("EncodeInfoRefs(decorated filteredRefs) = (%q, %v), want identical RawView output", string(decEncoded), err)
	}
	if _, err := static.EncodeInfoRefs(ctx, unwrappedStaticRefSource{inner: newFakeRefStore(object.SHA256)}, objs); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("EncodeInfoRefs(decorated SHA-256 refs vs SHA-1 objs) = %v, want ErrFormatMismatch", err)
	}

	// Empty refs under refs/ -> empty byte slice.
	onlyRootRefs := newFakeRefStore(object.SHA1)
	onlyRootRefs.putSymbolic("HEAD", "refs/heads/unborn")
	emptyOut, err := static.EncodeInfoRefs(ctx, onlyRootRefs, objs)
	if err != nil || len(emptyOut) != 0 {
		t.Fatalf("EncodeInfoRefs(only root refs) = (%q, %v), want empty", string(emptyOut), err)
	}

	// Symbolic reference cycle is NOT silently omitted!
	cycleRefs := newFakeRefStore(object.SHA1)
	cycleRefs.putSymbolic("refs/heads/a", "refs/heads/b")
	cycleRefs.putSymbolic("refs/heads/b", "refs/heads/a")
	if _, err := static.EncodeInfoRefs(ctx, cycleRefs, objs); !errors.Is(err, reference.ErrCycle) {
		t.Fatalf("EncodeInfoRefs(symref cycle) = %v, want reference.ErrCycle", err)
	}

	// Broken reference is NOT silently omitted!
	brokenRefs := newFakeRefStore(object.SHA1)
	brokenRefs.putBroken("refs/heads/broken", "corrupt loose ref")
	if _, err := static.EncodeInfoRefs(ctx, brokenRefs, objs); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("EncodeInfoRefs(broken ref) = %v, want reference.ErrCorrupt", err)
	}

	// Missing direct target reports *MissingTargetError matching object.ErrNotFound.
	missingCommit := mustTestCommit(t, object.SHA1, tree, "unpersisted commit\n")
	missingRefs := newFakeRefStore(object.SHA1)
	missingRefs.putDirect("refs/heads/missing", missingCommit.ID())
	_, mErr := static.EncodeInfoRefs(ctx, missingRefs, objs)
	var mtErr *static.MissingTargetError
	if !errors.Is(mErr, object.ErrNotFound) || !errors.As(mErr, &mtErr) || mtErr.Ref.String() != "refs/heads/missing" || mtErr.MissingID != missingCommit.ID() {
		t.Fatalf("EncodeInfoRefs(missing direct target) = %v (%+v), want MissingTargetError", mErr, mtErr)
	}

	// Missing intermediate/final tag target reports *MissingTargetError naming the tag ref and missing target ID!
	tagToMissing := mustTestTag(t, object.SHA1, missingCommit, "v-missing", "points to missing commit\n")
	objsWithDanglingTag := newFakeObjectStore(object.SHA1, blob, tree, tagToMissing)
	tagRefs := newFakeRefStore(object.SHA1)
	tagRefs.putDirect("refs/tags/v-missing", tagToMissing.ID())
	_, tmErr := static.EncodeInfoRefs(ctx, tagRefs, objsWithDanglingTag)
	if !errors.Is(tmErr, object.ErrNotFound) || !errors.As(tmErr, &mtErr) || mtErr.Ref.String() != "refs/tags/v-missing" || mtErr.MissingID != missingCommit.ID() {
		t.Fatalf("EncodeInfoRefs(missing tag target) = %v (%+v), want MissingTargetError for %s", tmErr, mtErr, missingCommit.ID())
	}

	// Promised object MUST NOT trigger PromisorFetcher during EncodeInfoRefs (promisor.WithoutFetch)!
	fetchCalled := false
	baseStore := newFakeObjectStore(object.SHA1)
	baseStore.errs[commit.ID()] = &promisor.PromisedError{ID: commit.ID(), Reason: "promised commit"}
	promReader := promisor.NewReader(baseStore, promisor.FetcherFunc(func(_ context.Context, _ ...object.ID) error {
		fetchCalled = true
		return nil
	}))
	promRefs := newFakeRefStore(object.SHA1)
	promRefs.putDirect("refs/heads/promised", commit.ID())
	_, pErr := static.EncodeInfoRefs(ctx, promRefs, promReader)
	if fetchCalled {
		t.Fatal("EncodeInfoRefs invoked promisor Fetcher instead of suppressing fetch via promisor.WithoutFetch")
	}
	if !errors.Is(pErr, object.ErrNotFound) || !errors.Is(pErr, promisor.ErrPromised) {
		t.Fatalf("EncodeInfoRefs(promised target) = %v, want ErrNotFound + ErrPromised", pErr)
	}
}

type hideReplaceValidator struct{}

func (hideReplaceValidator) Validate(context.Context, reference.ValidationRequest) error {
	return nil
}

func (hideReplaceValidator) IncludeInScan(raw string) bool {
	return !strings.HasPrefix(raw, "refs/replace/")
}

func TestRapidEncodeDecodeInfoRefsRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-info-refs",
		"REQ-repository-directory-info-refs-peel",
		"REQ-repository-directory-info-refs-decode",
		"REQ-repository-directory-static-decode-endings",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		blob := mustTestBlob(t, format, rapid.StringMatching(`[a-z0-9]{1,24}`).Draw(rt, "blob"))
		tree := mustTestTree(t, format, "f.txt", blob)
		commit := mustTestCommit(t, format, tree, "msg\n")
		tag1 := mustTestTag(t, format, commit, "t1", "tag1\n")
		tag2 := mustTestTag(t, format, tag1, "t2", "tag2\n")

		objs := newFakeObjectStore(format, blob, tree, commit, tag1, tag2)
		refs := newFakeRefStore(format)

		numRefs := rapid.IntRange(0, 8).Draw(rt, "num_refs")
		usedNames := make(map[string]bool)
		var expected []static.AdvertisedRef

		for i := range numRefs {
			ns := rapid.SampledFrom([]string{"refs/heads/", "refs/tags/", "refs/remotes/origin/"}).Draw(rt, fmt.Sprintf("ns_%d", i))
			leaf := rapid.StringMatching(`[a-z][a-z0-9_-]{1,8}`).Draw(rt, fmt.Sprintf("leaf_%d", i))
			fullName := ns + leaf
			if usedNames[fullName] {
				continue
			}
			usedNames[fullName] = true

			kindChoice := rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("kind_%d", i))
			switch kindChoice {
			case 0:
				refs.putDirect(fullName, commit.ID())
				expected = append(expected, static.AdvertisedRef{
					Name: reference.MustNewName(fullName),
					ID:   commit.ID(),
				})
			case 1:
				refs.putDirect(fullName, tag1.ID())
				expected = append(expected, static.AdvertisedRef{
					Name:      reference.MustNewName(fullName),
					ID:        tag1.ID(),
					PeeledID:  commit.ID(),
					HasPeeled: true,
				})
			case 2:
				refs.putDirect(fullName, tag2.ID())
				expected = append(expected, static.AdvertisedRef{
					Name:      reference.MustNewName(fullName),
					ID:        tag2.ID(),
					PeeledID:  commit.ID(),
					HasPeeled: true,
				})
			}
		}

		slices.SortFunc(expected, func(a, b static.AdvertisedRef) int {
			return reference.Compare(a.Name, b.Name)
		})

		encoded, err := static.EncodeInfoRefs(ctx, refs, objs)
		if err != nil {
			rt.Fatalf("EncodeInfoRefs: %v", err)
		}

		decoded, err := static.DecodeInfoRefs(ctx, format, bytes.NewReader(encoded), static.DefaultDecodeBounds())
		if err != nil {
			rt.Fatalf("DecodeInfoRefs: %v", err)
		}
		if !decoded.Recognized || decoded.Format != format {
			rt.Fatalf("DecodeInfoRefs meta = (%v, %v), want (true, %v)", decoded.Recognized, decoded.Format, format)
		}
		if !slices.Equal(decoded.Refs, expected) {
			rt.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded.Refs, expected)
		}
	})

	// Malformed scanned ref name in EncodeInfoRefs wraps reference.ErrInvalidName as CorruptError.Cause.
	corruptRefs := newFakeRefStore(object.SHA1)
	corruptRefs.refs["refs/heads/bad\x00name"] = reference.Ref{
		Name:  "refs/heads/bad\x00name",
		Value: reference.MustDirect(mustTestBlob(t, object.SHA1, "x").ID()),
	}
	_, encErr := static.EncodeInfoRefs(ctx, corruptRefs, newFakeObjectStore(object.SHA1))
	if !errors.Is(encErr, reference.ErrCorrupt) || !errors.Is(encErr, reference.ErrInvalidName) {
		t.Fatalf("EncodeInfoRefs(invalid ref name) = %v, want ErrCorrupt wrapping ErrInvalidName", encErr)
	}
}
