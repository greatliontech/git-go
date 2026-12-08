package object

import (
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"testing"

	"pgregory.net/rapid"
)

func TestPeelTag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cctx, cancel := context.WithCancel(ctx)
	cancel()

	assertPanics(t, func() { _, _ = PeelTag(ctx, nil) })

	ident := Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  RecordedTime{Seconds: 1700000000, OffsetMinutes: 120},
	}

	blob, err := NewBlob(ctx, SHA1, NewBytesContent([]byte("hello world\n")))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := NewEntry("README.md", ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := NewTree(ctx, SHA1, []Entry{entry})
	if err != nil {
		t.Fatal(err)
	}
	commit, err := NewCommit(ctx, SHA1, CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   NewStringContent("initial\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Non-Tag capabilities pass through unchanged even on cancelled context.
	for _, nonTag := range []Object{blob, tree, commit} {
		got, err := PeelTag(cctx, nonTag)
		if err != nil || got != nonTag {
			t.Fatalf("PeelTag(%s) = (%v, %v), want (%v, nil)", nonTag.Kind(), got, err, nonTag)
		}
	}

	innerTag, err := NewTag(ctx, SHA1, TagSpec{
		Target:  commit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: NewStringContent("release v1.0.0\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	outerTag, err := NewTag(ctx, SHA1, TagSpec{
		Target:  innerTag,
		Name:    "v1.0.0-outer",
		Tagger:  opt.Of(ident),
		Message: NewStringContent("outer tag\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	peeled, err := PeelTag(ctx, outerTag)
	if err != nil || peeled.ID() != commit.ID() || peeled.Kind() != KindCommit {
		t.Fatalf("PeelTag(outerTag) = (%v, %v), want commit %v", peeled, err, commit.ID())
	}
	if _, err := PeelTag(cctx, outerTag); !errors.Is(err, context.Canceled) {
		t.Fatalf("PeelTag(cancelled, outerTag) = %v, want context.Canceled", err)
	}

	// 1-node self-referential tag cycle.
	id1 := mustParseTestID(t, SHA1, "1111111111111111111111111111111111111111")
	id2 := mustParseTestID(t, SHA1, "2222222222222222222222222222222222222222")
	store := newMapReader(SHA1)
	selfTag, err := NewLazyObject(id1, KindTag, NewStringContent("object "+id1.String()+"\ntype tag\ntag self\n\n"), store)
	if err != nil {
		t.Fatal(err)
	}
	store.objects[id1] = selfTag
	if _, err := PeelTag(ctx, selfTag); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("PeelTag(1-node cycle) = %v, want ErrMalformedObject", err)
	}

	// 2-node tag cycle.
	tagA, _ := NewLazyObject(id1, KindTag, NewStringContent("object "+id2.String()+"\ntype tag\ntag tA\n\n"), store)
	tagB, _ := NewLazyObject(id2, KindTag, NewStringContent("object "+id1.String()+"\ntype tag\ntag tB\n\n"), store)
	store.objects[id1] = tagA
	store.objects[id2] = tagB
	if _, err := PeelTag(ctx, tagA); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("PeelTag(2-node cycle) = %v, want ErrMalformedObject", err)
	}

	// Malformed target header propagates Target() error.
	badTag, _ := NewLazyObject(id1, KindTag, NewStringContent("object bad\ntype blob\ntag v1\n\n"), nil)
	if _, err := PeelTag(ctx, badTag); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("PeelTag(badTag) = %v, want ErrMalformedObject", err)
	}

	// Regression: nil context panics even for non-tag, cancelled context fails on synthetic tag ignoring ctx, and unset-ID synthetic tag cycle fails with ErrMalformedObject.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected PeelTag(nil, blob) to panic")
			}
		}()
		b, _ := NewBlob(ctx, SHA1, NewStringContent("x"))
		_, _ = PeelTag(nil, b)
	}()
	unsetCycle := &syntheticUnsetTag{}
	unsetCycle.target = unsetCycle
	if _, err := PeelTag(cctx, unsetCycle); !errors.Is(err, context.Canceled) {
		t.Fatalf("PeelTag(cancelled, syntheticTag) = %v, want context.Canceled", err)
	}
	if _, err := PeelTag(ctx, unsetCycle); !errors.Is(err, ErrMalformedObject) {
		t.Fatalf("PeelTag(unsetCycle) = %v, want ErrMalformedObject", err)
	}

	// Dynamically uncomparable value Tag (struct{ payload any }{payload: []int{1}}) with unset ID never panics in PeelTag.
	dynTag := dynUncomparableUnsetTag{payload: []int{1}, target: blob}
	gotDyn, err := PeelTag(ctx, dynTag)
	if err != nil || gotDyn != blob {
		t.Fatalf("PeelTag(dynUncomparableUnsetTag) = (%v, %v), want (%v, nil)", gotDyn, err, blob)
	}
}

type dynUncomparableUnsetTag struct {
	payload any
	target  Object
}

func (s dynUncomparableUnsetTag) Format() Format                              { return SHA1 }
func (s dynUncomparableUnsetTag) Kind() Kind                                  { return KindTag }
func (s dynUncomparableUnsetTag) ID() ID                                      { return ID{} }
func (s dynUncomparableUnsetTag) Size(context.Context) (uint64, error)        { return 0, nil }
func (s dynUncomparableUnsetTag) Open(context.Context) (io.ReadCloser, error) { return nil, nil }
func (s dynUncomparableUnsetTag) Target(context.Context) (Object, error)      { return s.target, nil }
func (s dynUncomparableUnsetTag) Name(context.Context) (string, error)        { return "v", nil }
func (s dynUncomparableUnsetTag) Tagger(context.Context) (Identity, bool, error) {
	return Identity{}, false, nil
}
func (s dynUncomparableUnsetTag) ExtraHeaders(context.Context) ([]Header, error) { return nil, nil }
func (s dynUncomparableUnsetTag) Message(context.Context) (Content, error) {
	return NewStringContent(""), nil
}

type syntheticUnsetTag struct {
	target Object
}

func (s *syntheticUnsetTag) Format() Format                              { return SHA1 }
func (s *syntheticUnsetTag) Kind() Kind                                  { return KindTag }
func (s *syntheticUnsetTag) ID() ID                                      { return ID{} }
func (s *syntheticUnsetTag) Size(context.Context) (uint64, error)        { return 0, nil }
func (s *syntheticUnsetTag) Open(context.Context) (io.ReadCloser, error) { return nil, nil }
func (s *syntheticUnsetTag) Target(context.Context) (Object, error)      { return s.target, nil }
func (s *syntheticUnsetTag) Name(context.Context) (string, error)        { return "v", nil }
func (s *syntheticUnsetTag) Tagger(context.Context) (Identity, bool, error) {
	return Identity{}, false, nil
}
func (s *syntheticUnsetTag) ExtraHeaders(context.Context) ([]Header, error) { return nil, nil }
func (s *syntheticUnsetTag) Message(context.Context) (Content, error) {
	return NewStringContent(""), nil
}

func TestPeelTagRapidChainsAndCycles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ident := Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]Format{SHA1, SHA256}).Draw(rt, "format")
		leafKind := rapid.SampledFrom([]Kind{KindBlob, KindTree, KindCommit}).Draw(rt, "leafKind")
		blob, err := NewBlob(ctx, format, NewBytesContent(rapid.SliceOfN(rapid.Byte(), 0, 32).Draw(rt, "payload")))
		if err != nil {
			rt.Fatal(err)
		}
		var leaf Object = blob
		if leafKind == KindTree || leafKind == KindCommit {
			e, err := NewEntry("f.txt", ModeRegular, blob)
			if err != nil {
				rt.Fatal(err)
			}
			tr, err := NewTree(ctx, format, []Entry{e})
			if err != nil {
				rt.Fatal(err)
			}
			leaf = tr
			if leafKind == KindCommit {
				cm, err := NewCommit(ctx, format, CommitSpec{
					Tree:      tr,
					Author:    ident,
					Committer: ident,
					Message:   NewStringContent("msg\n"),
				})
				if err != nil {
					rt.Fatal(err)
				}
				leaf = cm
			}
		}

		depth := rapid.IntRange(0, 6).Draw(rt, "depth")
		cur := leaf
		for i := 0; i < depth; i++ {
			tg, err := NewTag(ctx, format, TagSpec{
				Target:  cur,
				Name:    fmt.Sprintf("tag-%d", i),
				Tagger:  opt.Of(ident),
				Message: NewStringContent("tag\n"),
			})
			if err != nil {
				rt.Fatal(err)
			}
			cur = tg
		}

		got, err := PeelTag(ctx, cur)
		if err != nil {
			rt.Fatalf("PeelTag(depth=%d) failed: %v", depth, err)
		}
		if got.ID() != leaf.ID() || got.Kind() != leafKind {
			rt.Fatalf("PeelTag(depth=%d) = (%s, %s), want (%s, %s)", depth, got.Kind(), got.ID(), leafKind, leaf.ID())
		}

		// Also verify multi-node lazy tag cycle of length 1..5 fails with ErrMalformedObject.
		cycleLen := rapid.IntRange(1, 5).Draw(rt, "cycleLen")
		store := newMapReader(format)
		ids := make([]ID, cycleLen)
		for i := 0; i < cycleLen; i++ {
			raw := make([]byte, format.RawSize())
			raw[0] = byte(i + 1)
			id, err := IDFromRawBytes(format, raw)
			if err != nil {
				rt.Fatal(err)
			}
			ids[i] = id
		}
		for i := 0; i < cycleLen; i++ {
			nextID := ids[(i+1)%cycleLen]
			wire := fmt.Sprintf("object %s\ntype tag\ntag cycle-%d\n\n", nextID.String(), i)
			lazyObj, err := NewLazyObject(ids[i], KindTag, NewStringContent(wire), store)
			if err != nil {
				rt.Fatal(err)
			}
			store.objects[ids[i]] = lazyObj
		}
		_, err = PeelTag(ctx, store.objects[ids[0]])
		var mal *MalformedObjectError
		if !errors.Is(err, ErrMalformedObject) || !errors.As(err, &mal) || mal.Field != "object" {
			rt.Fatalf("PeelTag(cycleLen=%d) = %v, want *MalformedObjectError{Field: \"object\"}", cycleLen, err)
		}
	})
}
