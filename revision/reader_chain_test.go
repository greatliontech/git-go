package revision_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision"
)

type stubObjReachAccelReader struct {
	object.Reader
}

func (r *stubObjReachAccelReader) UnwrapStore() object.Reader { return r.Reader }

func (r *stubObjReachAccelReader) AccelerateObjectWalk(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
	return revision.ObjectAccelerationPlan{}, false, nil
}

type stubShallowReader struct {
	object.Reader
	boundary []object.ID
}

func (r *stubShallowReader) UnwrapStore() object.Reader { return r.Reader }

func (r *stubShallowReader) ShallowBoundary(context.Context) ([]object.ID, error) {
	return r.boundary, nil
}

type stubNilShallowFuncReader struct {
	object.Reader
	shallow.SourceFunc
}

func (r *stubNilShallowFuncReader) UnwrapStore() object.Reader { return r.Reader }

func TestReaderChainUnwrapAuthoritativeProvenanceAndReplacements(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if revision.UnwrapAuthoritativeReader(nil) != nil {
		t.Fatal("UnwrapAuthoritativeReader(nil) != nil")
	}
	base := newMemObjectStore(object.SHA1)
	idA := mustParseSHA1(t, "1111111111111111111111111111111111111111")
	idB := mustParseSHA1(t, "2222222222222222222222222222222222222222")
	sha256ID, err := object.ParseID(object.SHA256, "3333333333333333333333333333333333333333333333333333333333333333")
	if err != nil {
		t.Fatal(err)
	}

	// UnwrapAuthoritativeReader steps past ObjectReachabilityAccelerator AND shallow.Source!
	withBitmap := &stubObjReachAccelReader{Reader: base}
	withShallow := &stubShallowReader{Reader: withBitmap, boundary: []object.ID{idA}}
	if got := revision.UnwrapAuthoritativeReader(withShallow); got != base {
		t.Fatalf("UnwrapAuthoritativeReader(shallow -> bitmap -> base) = %T, want base", got)
	}

	// HasActiveReplacements detects active replace.Reader and ignores empty maps.
	emptyMap, err := replace.NewMap(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	inactiveRepl := replace.MustNewReader(base, emptyMap)
	if revision.HasActiveReplacements(inactiveRepl, object.SHA1) {
		t.Fatal("HasActiveReplacements(inactive) = true, want false")
	}
	activeMap, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: idA, TargetID: idB})
	if err != nil {
		t.Fatal(err)
	}
	activeRepl := replace.MustNewReader(withBitmap, activeMap)
	if !revision.HasActiveReplacements(activeRepl, object.SHA1) {
		t.Fatal("HasActiveReplacements(active) = false, want true")
	}

	// InspectReaderProvenanceRoot ignores nil shallow.SourceFunc and rejects wrong-format shallow IDs.
	nilFuncWrap := &stubNilShallowFuncReader{Reader: base}
	root, hasOverlay, err := revision.InspectReaderProvenanceRoot(ctx, object.SHA1, nilFuncWrap)
	if err != nil || hasOverlay || root != base {
		t.Fatalf("InspectReaderProvenanceRoot(nil SourceFunc) = (%T, %v, %v)", root, hasOverlay, err)
	}
	badShallow := &stubShallowReader{Reader: base, boundary: []object.ID{sha256ID}}
	if _, _, err := revision.InspectReaderProvenanceRoot(ctx, object.SHA1, badShallow); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("InspectReaderProvenanceRoot(wrong-format shallow ID) = %v, want ErrFormatMismatch", err)
	}

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("expected nil-context panic in %s", name)
			}
		}()
		fn()
	}
	assertPanics("LookupShallowBoundaryIfPresent", func() {
		_, _, _ = revision.LookupShallowBoundaryIfPresent(nil, object.SHA1, base) //nolint:staticcheck // testing nil context guard
	})
	assertPanics("InspectReaderProvenanceRoot", func() {
		_, _, _ = revision.InspectReaderProvenanceRoot(nil, object.SHA1, base) //nolint:staticcheck // testing nil context guard
	})
}

func mustParseSHA1(t *testing.T, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(object.SHA1, hexStr)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
