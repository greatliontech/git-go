package object

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

type readerNoFormat struct{}

func (readerNoFormat) Object(context.Context, ID) (Object, error) {
	return nil, &MissingObjectError{}
}

type readerFormatOnly struct {
	format Format
}

func (r readerFormatOnly) Format() Format { return r.format }
func (r readerFormatOnly) Object(context.Context, ID) (Object, error) {
	return nil, &MissingObjectError{}
}

type memResolveStore struct {
	format       Format
	objs         map[ID]Object
	objErr       error
	resolveErr   error
	objectReads  int
	resolveCalls int
}

func newMemResolveStore(format Format, objs ...Object) *memResolveStore {
	m := make(map[ID]Object, len(objs))
	for _, o := range objs {
		m[o.ID()] = o
	}
	return &memResolveStore{format: format, objs: m}
}

func (s *memResolveStore) Format() Format { return s.format }

func (s *memResolveStore) Object(ctx context.Context, id ID) (Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.objectReads++
	if s.objErr != nil {
		return nil, s.objErr
	}
	obj, ok := s.objs[id]
	if !ok {
		return nil, &MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *memResolveStore) ResolvePrefix(ctx context.Context, hexPrefix string) (ID, error) {
	norm, err := AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return ID{}, err
	}
	s.resolveCalls++
	if s.resolveErr != nil {
		return ID{}, s.resolveErr
	}
	var matches []ID
	for id := range s.objs {
		if MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	SortIDs(matches)
	switch len(matches) {
	case 0:
		return ID{}, &MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return ID{}, &AmbiguousPrefixError{Prefix: norm, Candidates: matches}
	}
}

func (s *memResolveStore) Each(ctx context.Context, fn func(ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ids := make([]ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	SortIDs(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

type scannerOnlyStore struct {
	inner   *memResolveStore
	scanErr error
}

func (s *scannerOnlyStore) Format() Format { return s.inner.Format() }

func (s *scannerOnlyStore) Object(ctx context.Context, id ID) (Object, error) {
	return s.inner.Object(ctx, id)
}

func (s *scannerOnlyStore) Each(ctx context.Context, fn func(ID) error) error {
	if s.scanErr != nil {
		return s.scanErr
	}
	return s.inner.Each(ctx, fn)
}

type decoratedResolveReader struct {
	ReaderDecorator
}

func (d decoratedResolveReader) Object(ctx context.Context, id ID) (Object, error) {
	return d.Base.Object(ctx, id)
}

func mustSyntheticObject(t testing.TB, format Format, hexID string, kind Kind) Object {
	t.Helper()
	id, err := ParseID(format, hexID)
	if err != nil {
		t.Fatalf("ParseID(%v, %q): %v", format, hexID, err)
	}
	obj, err := NewLazyObject(id, kind, NewBytesContent([]byte("payload")), nil)
	if err != nil {
		t.Fatalf("NewLazyObject(%s, %v): %v", id, kind, err)
	}
	return obj
}

func TestResolveKindMisuseAndErrorPrecedence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	store := newMemResolveStore(SHA1)

	t.Run("nil context panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context")
			}
		}()
		var nilCtx context.Context
		_, _ = ResolvePrefixKind(nilCtx, store, "abcd", KindBlob)
	})

	t.Run("nil reader panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil reader")
			}
		}()
		_, _ = ResolvePrefixKind(ctx, nil, "abcd", KindBlob)
	})

	t.Run("invalid kind precedes canceled context and missing formatter", func(t *testing.T) {
		_, err := ResolvePrefixKind(canceledCtx, readerNoFormat{}, "xx", KindInvalid)
		if !errors.Is(err, ErrInvalidKind) {
			t.Fatalf("got %v, want ErrInvalidKind", err)
		}
	})

	t.Run("missing formatter capability", func(t *testing.T) {
		_, err := ResolvePrefixKind(canceledCtx, readerNoFormat{}, "abcd", KindBlob)
		var capErr *CapabilityUnavailableError
		if !errors.Is(err, ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "object.Formatter" {
			t.Fatalf("got %v (%#v), want CapabilityUnavailableError(object.Formatter)", err, capErr)
		}
	})

	t.Run("unset format fails with ErrInvalidID ahead of cancellation", func(t *testing.T) {
		_, err := ResolvePrefixKind(canceledCtx, readerFormatOnly{format: FormatUnset}, "abcd", KindBlob)
		if !errors.Is(err, ErrInvalidID) {
			t.Fatalf("got %v, want ErrInvalidID", err)
		}
	})

	t.Run("invalid prefix precedes canceled context", func(t *testing.T) {
		for _, bad := range []string{"", "abc", "zzzz", strings.Repeat("a", SHA1HexSize+1)} {
			_, err := ResolvePrefixKind(canceledCtx, store, bad, KindBlob)
			if !errors.Is(err, ErrInvalidPrefix) {
				t.Fatalf("ResolveKind(%q) got %v, want ErrInvalidPrefix", bad, err)
			}
		}
	})

	t.Run("canceled context after prefix admission", func(t *testing.T) {
		_, err := ResolvePrefixKind(canceledCtx, store, "abcd", KindBlob)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	})

	t.Run("missing PrefixResolver and Scanner fails with CapabilityUnavailableError", func(t *testing.T) {
		_, err := ResolvePrefixKind(ctx, readerFormatOnly{format: SHA1}, "abcd", KindBlob)
		var capErr *CapabilityUnavailableError
		if !errors.Is(err, ErrCapabilityUnavailable) || !errors.As(err, &capErr) || capErr.Capability != "object.PrefixResolver" {
			t.Fatalf("got %v (%#v), want CapabilityUnavailableError(object.PrefixResolver)", err, capErr)
		}
	})
}

func TestResolveKindDisambiguationAndScannerFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	commit1 := mustSyntheticObject(t, SHA1, "abcd011111111111111111111111111111111111", KindCommit)
	blob1 := mustSyntheticObject(t, SHA1, "abcd022222222222222222222222222222222222", KindBlob)
	blob2 := mustSyntheticObject(t, SHA1, "abcd033333333333333333333333333333333333", KindBlob)
	blob3 := mustSyntheticObject(t, SHA1, "abcd044444444444444444444444444444444444", KindBlob)
	soloTree := mustSyntheticObject(t, SHA1, "dcba000000000000000000000000000000000000", KindTree)

	buildStores := func() (Reader, Reader, *memResolveStore, *memResolveStore) {
		withResolver := newMemResolveStore(SHA1, commit1, blob1, blob2, blob3, soloTree)
		scanInner := newMemResolveStore(SHA1, commit1, blob1, blob2, blob3, soloTree)
		withScanner := decoratedResolveReader{
			ReaderDecorator: ReaderDecorator{Base: &scannerOnlyStore{inner: scanInner}},
		}
		return decoratedResolveReader{ReaderDecorator: ReaderDecorator{Base: withResolver}}, withScanner, withResolver, scanInner
	}

	t.Run("unique prefix match of expected kind and uppercase normalization", func(t *testing.T) {
		rStore, sStore, _, _ := buildStores()
		for name, src := range map[string]Reader{"resolver": rStore, "scanner": sStore} {
			got, err := ResolvePrefixKind(ctx, src, "DCBA00", KindTree)
			if err != nil || got != soloTree.ID() {
				t.Fatalf("%s: ResolveKind(DCBA00, KindTree) = (%s, %v), want (%s, nil)", name, got, err, soloTree.ID())
			}
		}
	})

	t.Run("unique prefix match of wrong kind returns UnexpectedObjectTypeError", func(t *testing.T) {
		rStore, sStore, _, _ := buildStores()
		for name, src := range map[string]Reader{"resolver": rStore, "scanner": sStore} {
			_, err := ResolvePrefixKind(ctx, src, "dcba00", KindCommit)
			var typeErr *UnexpectedObjectTypeError
			if !errors.Is(err, ErrUnexpectedObjectType) || !errors.As(err, &typeErr) {
				t.Fatalf("%s: got %v, want UnexpectedObjectTypeError", name, err)
			}
			if typeErr.ID != soloTree.ID() || typeErr.Expected != KindCommit || typeErr.Actual != KindTree {
				t.Fatalf("%s: unexpected fields %+v", name, typeErr)
			}
		}
	})

	t.Run("missing prefix returns ErrNotFound", func(t *testing.T) {
		rStore, sStore, _, _ := buildStores()
		for name, src := range map[string]Reader{"resolver": rStore, "scanner": sStore} {
			_, err := ResolvePrefixKind(ctx, src, "ffff00", KindBlob)
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: got %v, want ErrNotFound", name, err)
			}
		}
	})

	t.Run("ambiguous prefix uniquely disambiguated by expected kind", func(t *testing.T) {
		rStore, sStore, _, _ := buildStores()
		for name, src := range map[string]Reader{"resolver": rStore, "scanner": sStore} {
			got, err := ResolvePrefixKind(ctx, src, "ABCD", KindCommit)
			if err != nil || got != commit1.ID() {
				t.Fatalf("%s: ResolveKind(ABCD, KindCommit) = (%s, %v), want (%s, nil)", name, got, err, commit1.ID())
			}
		}
	})

	t.Run("ambiguous prefix with >=2 matching expected kind stops early", func(t *testing.T) {
		rStore, sStore, rRaw, sRaw := buildStores()

		_, rErr := ResolvePrefixKind(ctx, rStore, "ABCD", KindBlob)
		var rAmb *AmbiguousPrefixError
		if !errors.Is(rErr, ErrAmbiguousPrefix) || !errors.As(rErr, &rAmb) {
			t.Fatalf("resolver: got %v, want AmbiguousPrefixError", rErr)
		}
		wantMatched := []ID{blob1.ID(), blob2.ID()}
		if rAmb.Prefix != "abcd" || !slices.Equal(rAmb.Candidates, wantMatched) {
			t.Fatalf("resolver: got prefix=%q candidates=%v, want abcd %v", rAmb.Prefix, rAmb.Candidates, wantMatched)
		}
		// commit1 (abcd01) + blob1 (abcd02) + blob2 (abcd03) = 3 Object() reads; blob3 (abcd04) must not be opened.
		if rRaw.objectReads != 3 {
			t.Fatalf("resolver: Object() read count = %d, want 3 (early stop at 2 matching blobs)", rRaw.objectReads)
		}

		_, sErr := ResolvePrefixKind(ctx, sStore, "ABCD", KindBlob)
		var sAmb *AmbiguousPrefixError
		if !errors.Is(sErr, ErrAmbiguousPrefix) || !errors.As(sErr, &sAmb) {
			t.Fatalf("scanner: got %v, want AmbiguousPrefixError", sErr)
		}
		if sAmb.Prefix != "abcd" || !slices.Equal(sAmb.Candidates, wantMatched) {
			t.Fatalf("scanner: got prefix=%q candidates=%v, want abcd %v", sAmb.Prefix, sAmb.Candidates, wantMatched)
		}
		if sRaw.objectReads != 3 {
			t.Fatalf("scanner: Object() read count = %d, want 3 (early stop at 2 matching blobs)", sRaw.objectReads)
		}
	})

	t.Run("ambiguous prefix with >=2 candidates and 0 matching expected kind returns AmbiguousPrefixError", func(t *testing.T) {
		rStore, sStore, _, _ := buildStores()
		wantAll := []ID{commit1.ID(), blob1.ID(), blob2.ID(), blob3.ID()}
		SortIDs(wantAll)

		for name, src := range map[string]Reader{"resolver": rStore, "scanner": sStore} {
			_, err := ResolvePrefixKind(ctx, src, "ABCD", KindTag)
			var amb *AmbiguousPrefixError
			if !errors.Is(err, ErrAmbiguousPrefix) || !errors.As(err, &amb) {
				t.Fatalf("%s: got %v, want AmbiguousPrefixError", name, err)
			}
			if amb.Prefix != "abcd" || !slices.Equal(amb.Candidates, wantAll) {
				t.Fatalf("%s: got prefix=%q candidates=%v, want abcd %v", name, amb.Prefix, amb.Candidates, wantAll)
			}
		}
	})

	t.Run("store error propagation from Object, ResolvePrefix, and Scanner", func(t *testing.T) {
		boom := errors.New("storage read failed")

		s1 := newMemResolveStore(SHA1, soloTree)
		s1.objErr = boom
		if _, err := ResolvePrefixKind(ctx, s1, "dcba", KindTree); !errors.Is(err, boom) {
			t.Fatalf("Object error on unique match: got %v, want boom", err)
		}

		s2 := newMemResolveStore(SHA1, commit1, blob1)
		s2.objErr = boom
		if _, err := ResolvePrefixKind(ctx, s2, "abcd", KindCommit); !errors.Is(err, boom) {
			t.Fatalf("Object error during disambiguation: got %v, want boom", err)
		}

		s3 := newMemResolveStore(SHA1, soloTree)
		s3.resolveErr = boom
		if _, err := ResolvePrefixKind(ctx, s3, "dcba", KindTree); !errors.Is(err, boom) {
			t.Fatalf("ResolvePrefix error: got %v, want boom", err)
		}

		s4 := &scannerOnlyStore{inner: newMemResolveStore(SHA1, soloTree), scanErr: boom}
		if _, err := ResolvePrefixKind(ctx, s4, "dcba", KindTree); !errors.Is(err, boom) {
			t.Fatalf("Scanner error: got %v, want boom", err)
		}
	})
}

func TestPropertyResolveKindDifferential(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	allKinds := []Kind{KindCommit, KindTree, KindBlob, KindTag}

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]Format{SHA1, SHA256}).Draw(rt, "format")
		sharedPrefix := rapid.StringMatching(`[0-9a-f]{4,8}`).Draw(rt, "sharedPrefix")
		n := rapid.IntRange(0, 10).Draw(rt, "numObjects")

		var objs []Object
		seenID := make(map[ID]struct{}, n)
		for i := range n {
			cluster := rapid.Bool().Draw(rt, fmt.Sprintf("cluster_%d", i))
			var pfx string
			if cluster {
				pfx = sharedPrefix
			} else {
				pfx = rapid.StringMatching(`[0-9a-f]{4,8}`).Draw(rt, fmt.Sprintf("otherPrefix_%d", i))
			}
			remLen := format.HexSize() - len(pfx)
			tail := fmt.Sprintf("%0*x", remLen, i+1)
			if len(tail) > remLen {
				tail = tail[:remLen]
			}
			fullHex := pfx + tail
			id, err := ParseID(format, fullHex)
			if err != nil {
				rt.Fatalf("ParseID(%q): %v", fullHex, err)
			}
			if _, dup := seenID[id]; dup {
				continue
			}
			seenID[id] = struct{}{}
			kind := rapid.SampledFrom(allKinds).Draw(rt, fmt.Sprintf("kind_%d", i))
			obj, err := NewLazyObject(id, kind, NewBytesContent([]byte("x")), nil)
			if err != nil {
				rt.Fatalf("NewLazyObject: %v", err)
			}
			objs = append(objs, obj)
		}

		queryPrefix := rapid.SampledFrom([]string{
			sharedPrefix[:4],
			strings.ToUpper(sharedPrefix),
			"ffff",
		}).Draw(rt, "queryPrefix")
		expectedKind := rapid.SampledFrom(allKinds).Draw(rt, "expectedKind")

		normQuery := strings.ToLower(queryPrefix)
		var refAll []ID
		var refMatched []ID
		var singleActual Kind
		for _, o := range objs {
			if MatchesPrefix(o.ID(), normQuery) {
				if len(refAll) == 0 {
					singleActual = o.Kind()
				}
				refAll = append(refAll, o.ID())
				if o.Kind() == expectedKind {
					refMatched = append(refMatched, o.ID())
				}
			}
		}

		resStore := newMemResolveStore(format, objs...)
		scanStore := &scannerOnlyStore{inner: newMemResolveStore(format, objs...)}

		gotResID, resErr := ResolvePrefixKind(ctx, resStore, queryPrefix, expectedKind)
		gotScanID, scanErr := ResolvePrefixKind(ctx, scanStore, queryPrefix, expectedKind)

		switch {
		case len(refAll) == 0:
			if !errors.Is(resErr, ErrNotFound) || !errors.Is(scanErr, ErrNotFound) {
				rt.Fatalf("0 matches: resolver=%v scanner=%v, want ErrNotFound", resErr, scanErr)
			}
		case len(refAll) == 1 && len(refMatched) == 0:
			var rType, sType *UnexpectedObjectTypeError
			if !errors.As(resErr, &rType) || !errors.As(scanErr, &sType) {
				rt.Fatalf("1 wrong-kind match: resolver=%v scanner=%v, want UnexpectedObjectTypeError", resErr, scanErr)
			}
			if rType.ID != refAll[0] || rType.Actual != singleActual || rType.Expected != expectedKind {
				rt.Fatalf("resolver typeErr=%+v, want ID=%s expected=%v actual=%v", rType, refAll[0], expectedKind, singleActual)
			}
			if *sType != *rType {
				rt.Fatalf("scanner typeErr=%+v != resolver typeErr=%+v", sType, rType)
			}
		case len(refMatched) == 1:
			if resErr != nil || scanErr != nil || gotResID != refMatched[0] || gotScanID != refMatched[0] {
				rt.Fatalf("unique kind match: resolver=(%s, %v) scanner=(%s, %v), want (%s, nil)",
					gotResID, resErr, gotScanID, scanErr, refMatched[0])
			}
		default:
			if !errors.Is(resErr, ErrAmbiguousPrefix) || !errors.Is(scanErr, ErrAmbiguousPrefix) {
				rt.Fatalf("ambiguous match (all=%d matched=%d): resolver=%v scanner=%v, want ErrAmbiguousPrefix",
					len(refAll), len(refMatched), resErr, scanErr)
			}
		}
	})
}
