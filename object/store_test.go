package object_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func mustStoreID(t *testing.T, f object.Format, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(f, hexStr)
	if err != nil {
		t.Fatalf("ParseID(%q): %v", hexStr, err)
	}
	return id
}

func TestAdmitResolvePrefixAndAdmissionHelpers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Invalid format beats everything and returns empty prefix.
	if got, err := object.AdmitResolvePrefix(cancelledCtx, object.FormatUnset, 4, "abcd"); !errors.Is(err, object.ErrInvalidID) || got != "" {
		t.Fatalf("FormatUnset: got (%q, %v), want (\"\", ErrInvalidID)", got, err)
	}

	// Short, overlong, and non-hex prefixes fail with ErrInvalidPrefix ahead of cancellation.
	for _, bad := range []string{"", "a", "ab", "abc", "xyz1", strings.Repeat("a", 41)} {
		if got, err := object.AdmitResolvePrefix(cancelledCtx, object.SHA1, 4, bad); !errors.Is(err, object.ErrInvalidPrefix) || got != "" {
			t.Fatalf("AdmitResolvePrefix(%q) = (%q, %v), want (\"\", ErrInvalidPrefix)", bad, got, err)
		}
	}
	// minHexLen <= 0 admits zero-or-more hex characters (0..HexSize), normalizing to lowercase.
	if got, err := object.AdmitResolvePrefix(ctx, object.SHA1, 0, ""); err != nil || got != "" {
		t.Fatalf("AdmitResolvePrefix(minHexLen=0, \"\") = (%q, %v), want (\"\", nil)", got, err)
	}
	if got, err := object.AdmitResolvePrefix(ctx, object.SHA1, 0, "A"); err != nil || got != "a" {
		t.Fatalf("AdmitResolvePrefix(minHexLen=0, \"A\") = (%q, %v), want (\"a\", nil)", got, err)
	}
	if got, err := object.AdmitResolvePrefix(ctx, object.SHA1, 0, "abc"); err != nil || got != "abc" {
		t.Fatalf("AdmitResolvePrefix(minHexLen=0, \"abc\") = (%q, %v), want (\"abc\", nil)", got, err)
	}

	// Valid prefix on cancelled context fails with context.Canceled and empty string.
	if got, err := object.AdmitResolvePrefix(cancelledCtx, object.SHA1, 4, "ABCD"); !errors.Is(err, context.Canceled) || got != "" {
		t.Fatalf("cancelled valid prefix: got (%q, %v), want (\"\", context.Canceled)", got, err)
	}

	// Pure lowercase hex prefix covering 0-9 and a-f returns unchanged.
	if got, err := object.AdmitResolvePrefix(ctx, object.SHA1, 4, "0123456789abcdef"); err != nil || got != "0123456789abcdef" {
		t.Fatalf("AdmitResolvePrefix lowercase = (%q, %v), want 0123456789abcdef", got, err)
	}

	// Uppercase hex prefix normalizes to lowercase.
	got, err := object.AdmitResolvePrefix(ctx, object.SHA1, 0, "DeadBeef01")
	if err != nil || got != "deadbeef01" {
		t.Fatalf("AdmitResolvePrefix uppercase = (%q, %v), want deadbeef01", got, err)
	}

	// SHA-256 64-char full hex prefix succeeds.
	sha256Hex := strings.Repeat("F0", 32)
	got256, err := object.AdmitResolvePrefix(ctx, object.SHA256, 4, sha256Hex)
	if err != nil || got256 != strings.ToLower(sha256Hex) {
		t.Fatalf("AdmitResolvePrefix sha256 = (%q, %v)", got256, err)
	}

	// Direct lookup and prefix admission wrappers preserve precedence.
	id1 := mustStoreID(t, object.SHA1, "1111111111111111111111111111111111111111")
	id2 := mustStoreID(t, object.SHA1, "2222222222222222222222222222222222222222")

	if err := object.ValidateLookupID(object.SHA1, id1); err != nil {
		t.Fatalf("ValidateLookupID valid: %v", err)
	}
	if err := object.AdmitLookup(ctx, object.SHA1, id1); err != nil {
		t.Fatalf("AdmitLookup valid: %v", err)
	}
	if err := object.AdmitLookup(cancelledCtx, object.SHA1, id1); !errors.Is(err, context.Canceled) {
		t.Fatalf("AdmitLookup cancelled: got %v, want context.Canceled", err)
	}
	if err := object.ValidatePrefix(object.SHA1, "abcd"); err != nil {
		t.Fatalf("ValidatePrefix valid: %v", err)
	}
	if err := object.AdmitPrefix(ctx, object.SHA1, "abcd"); err != nil {
		t.Fatalf("AdmitPrefix valid: %v", err)
	}
	if err := object.AdmitPrefix(cancelledCtx, object.SHA1, "zz"); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("AdmitPrefix invalid ahead of cancel: got %v, want ErrInvalidPrefix", err)
	}

	if gotNil := object.NormalizeIDSet(nil); gotNil != nil {
		t.Fatalf("NormalizeIDSet(nil) = %v, want nil", gotNil)
	}
	norm := object.NormalizeIDSet([]object.ID{id2, id1, id2})
	if !slices.Equal(norm, []object.ID{id1, id2}) {
		t.Fatalf("NormalizeIDSet = %v, want [%v %v]", norm, id1, id2)
	}
}

type stubReader struct {
	format object.Format
}

func (s *stubReader) Format() object.Format { return s.format }
func (s *stubReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	return nil, &object.MissingObjectError{ID: id}
}

type durableReader struct {
	stubReader
	owner string
	tag   string
}

type volatileReader struct {
	stubReader
}

type decoratorReader struct {
	stubReader
	base object.Reader
}

func (d *decoratorReader) UnwrapStore() object.Reader { return d.base }

type interceptingDecoratorReader struct {
	stubReader
	base        object.Reader
	intercepted []any
}

func (d *interceptingDecoratorReader) UnwrapStore() object.Reader     { return d.base }
func (d *interceptingDecoratorReader) InterceptedCapabilities() []any { return d.intercepted }

type stubMemberUnion struct {
	stubReader
	primary object.Reader
	members []object.Reader
}

func (m *stubMemberUnion) UnwrapStore() object.Reader     { return m.primary }
func (m *stubMemberUnion) MemberReaders() []object.Reader { return m.members }

type stubContextMemberUnion struct {
	stubReader
	members []object.Reader
	err     error
}

func (m *stubContextMemberUnion) MemberReadersContext(ctx context.Context) ([]object.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.err != nil {
		return nil, m.err
	}
	return m.members, nil
}

type anyDecorator struct {
	base any
}

func (d *anyDecorator) UnwrapDecorator() any { return d.base }

func TestUnwrapAndAs(t *testing.T) {
	t.Parallel()

	dur1 := &durableReader{stubReader: stubReader{format: object.SHA1}, owner: "/repo/objects/pack", tag: "inner"}

	dec1 := &decoratorReader{stubReader: stubReader{format: object.SHA1}, base: dur1}
	dec2 := &decoratorReader{stubReader: stubReader{format: object.SHA1}, base: dec1}

	found, ok := object.UnwrapAs[*durableReader](dec2)
	if !ok || found != dur1 || found.tag != "inner" {
		t.Fatalf("As[*durableReader] = (%v, %v), want dur1", found, ok)
	}
	found2, ok := object.UnwrapAs[*durableReader](dec2)
	if !ok || found2 != dur1 {
		t.Fatalf("UnwrapAs[*durableReader] = (%v, %v), want dur1", found2, ok)
	}

	// Cyclic decorator terminates cleanly without infinite loop.
	cycA := &decoratorReader{}
	cycB := &decoratorReader{base: cycA}
	cycA.base = cycB
	if _, ok := object.UnwrapAs[*durableReader](cycA); ok {
		t.Fatalf("cyclic As unexpectedly matched")
	}

	if got := object.UnwrapStore(nil); got != nil {
		t.Fatalf("UnwrapStore(nil) = %v, want nil", got)
	}
	if found, ok := object.UnwrapAs[*durableReader](nil); ok || found != nil {
		t.Fatalf("As[*durableReader](nil) = (%v, %v), want (nil, false)", found, ok)
	}
	decNil := &decoratorReader{base: nil}
	if found, ok := object.UnwrapAs[*durableReader](decNil); ok || found != nil {
		t.Fatalf("As[*durableReader](decorator->nil) = (%v, %v), want (nil, false)", found, ok)
	}

	// CapabilityInterceptor wins over inner UnwrapStore() so decorators intercept optional capabilities cleanly.
	interceptedDur := &durableReader{stubReader: stubReader{format: object.SHA1}, owner: "intercepted", tag: "outer-hook"}
	interDec := &interceptingDecoratorReader{
		base:        dur1,
		intercepted: []any{nil, interceptedDur},
	}
	if gotInter, ok := object.UnwrapAs[*durableReader](interDec); !ok || gotInter != interceptedDur {
		t.Fatalf("UnwrapAs across CapabilityInterceptor = (%v, %v), want interceptedDur", gotInter, ok)
	}

	// MemberReaderProvider fallback members never leak through UnwrapAs; only primary UnwrapStore() is traversed.
	primaryVol := &volatileReader{stubReader: stubReader{format: object.SHA1}}
	fallbackDur := &durableReader{stubReader: stubReader{format: object.SHA1}, owner: "fallback", tag: "must-not-leak"}
	union := &stubMemberUnion{
		stubReader: stubReader{format: object.SHA1},
		primary:    primaryVol,
		members:    []object.Reader{primaryVol, fallbackDur},
	}
	if _, ok := object.UnwrapAs[*durableReader](union); ok {
		t.Fatal("UnwrapAs leaked fallback member capability across MemberReaderProvider")
	}
	if gotPri, ok := object.UnwrapAs[*volatileReader](union); !ok || gotPri != primaryVol {
		t.Fatalf("UnwrapAs primary on union = (%v, %v), want primaryVol", gotPri, ok)
	}
	if mrp, ok := object.UnwrapAs[object.MemberReaderProvider](&decoratorReader{base: union}); !ok || len(mrp.MemberReaders()) != 2 {
		t.Fatalf("UnwrapAs[MemberReaderProvider] = (%v, %v), want 2 members", mrp, ok)
	}
	ctxUnion := &stubContextMemberUnion{
		stubReader: stubReader{format: object.SHA1},
		members:    []object.Reader{primaryVol, fallbackDur},
	}
	if cmrp, ok := object.UnwrapAs[object.ContextMemberReaderProvider](&decoratorReader{base: ctxUnion}); !ok {
		t.Fatal("expected UnwrapAs[ContextMemberReaderProvider] to match")
	} else if gotMembers, err := cmrp.MemberReadersContext(context.Background()); err != nil || len(gotMembers) != 2 {
		t.Fatalf("MemberReadersContext = (%v, %v), want 2 members", gotMembers, err)
	}

	// AnyUnwrapper unwraps non-Reader capability decorators and terminates on cycles.
	anyDec := &anyDecorator{base: dur1}
	if gotAny, ok := object.UnwrapAs[*durableReader](anyDec); !ok || gotAny != dur1 {
		t.Fatalf("UnwrapAs across AnyUnwrapper = (%v, %v), want dur1", gotAny, ok)
	}
	anyCycA := &anyDecorator{}
	anyCycB := &anyDecorator{base: anyCycA}
	anyCycA.base = anyCycB
	if _, ok := object.UnwrapAs[*durableReader](anyCycA); ok {
		t.Fatalf("cyclic AnyUnwrapper unexpectedly matched")
	}
}

type mockFullSource struct {
	format object.Format
	ids    []object.ID
	objs   map[object.ID]object.Object
}

func (m *mockFullSource) Format() object.Format { return m.format }
func (m *mockFullSource) Has(_ context.Context, id object.ID) (bool, error) {
	_, ok := m.objs[id]
	return ok, nil
}
func (m *mockFullSource) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := m.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}
func (m *mockFullSource) Persist(_ context.Context, objs ...object.Object) error {
	for _, o := range objs {
		m.objs[o.ID()] = o
		m.ids = append(m.ids, o.ID())
	}
	return nil
}

func TestMatchesPrefixAndReaderDecorator(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("alpha")))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("beta")))
	if err != nil {
		t.Fatal(err)
	}
	src := &mockFullSource{
		format: object.SHA1,
		ids:    []object.ID{b1.ID(), b2.ID(), b1.ID()},
		objs: map[object.ID]object.Object{
			b1.ID(): b1,
			b2.ID(): b2,
		},
	}

	prefixUpper := strings.ToUpper(b1.ID().String()[:6])
	if !object.MatchesPrefix(b1.ID(), prefixUpper) {
		t.Fatalf("expected MatchesPrefix to match uppercase prefix %q for %s", prefixUpper, b1.ID())
	}
	if !object.MatchesPrefix(b1.ID(), "") || object.MatchesPrefix(object.ID{}, "") {
		t.Fatalf("unexpected MatchesPrefix boundary behavior")
	}

	dec := object.ReaderDecorator{Base: src}
	if chk, ok := object.UnwrapAs[object.Checker](dec); !ok {
		t.Fatal("expected UnwrapAs[Checker](ReaderDecorator{Base: src}) == true")
	} else if has, err := chk.Has(ctx, b1.ID()); err != nil || !has {
		t.Fatalf("UnwrapAs[Checker].Has got (%v, %v), want (true, nil)", has, err)
	}

	minDec := object.ReaderDecorator{Base: minimalReaderStub{obj: b1}}
	if _, ok := object.UnwrapAs[object.Formatter](minDec); ok {
		t.Fatal("ReaderDecorator over minimal Reader falsely advertised Formatter")
	}
	if _, ok := object.UnwrapAs[object.Checker](minDec); ok {
		t.Fatal("ReaderDecorator over minimal Reader falsely advertised Checker")
	}
	if _, ok := object.UnwrapAs[object.PrefixResolver](minDec); ok {
		t.Fatal("ReaderDecorator over minimal Reader falsely advertised PrefixResolver")
	}
	if _, ok := object.UnwrapAs[object.Scanner](minDec); ok {
		t.Fatal("ReaderDecorator over minimal Reader falsely advertised Scanner")
	}

	cyc := &cyclicDualUnwrapper{}
	if _, ok := object.UnwrapAs[object.Deleter](cyc); ok {
		t.Fatal("cyclic dual-unwrapper falsely matched Deleter")
	}
	if cyc.calls > 100 {
		t.Fatalf("cyclic dual-unwrapper executed %d calls, want linear bound <= 100", cyc.calls)
	}
}

type minimalReaderStub struct {
	obj object.Object
}

func (m minimalReaderStub) Object(_ context.Context, id object.ID) (object.Object, error) {
	if m.obj != nil && m.obj.ID() == id {
		return m.obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

type cyclicDualUnwrapper struct {
	calls int
}

func (c *cyclicDualUnwrapper) Object(context.Context, object.ID) (object.Object, error) {
	return nil, &object.MissingObjectError{}
}

func (c *cyclicDualUnwrapper) UnwrapDecorator() any {
	c.calls++
	return c
}

func (c *cyclicDualUnwrapper) UnwrapStore() object.Reader {
	c.calls++
	return c
}

func TestAdmissionAndSourceStreams(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	var unset object.ID
	sha1Null, _ := object.SHA1.NullID()
	sha1Low, _ := object.IDFromRawBytes(object.SHA1, append([]byte{0x00, 0x01}, make([]byte, 18)...))
	sha256Null, _ := object.SHA256.NullID()
	sha256Low, _ := object.IDFromRawBytes(object.SHA256, append([]byte{0x00, 0x01}, make([]byte, 30)...))

	if err := object.ValidateLookupID(object.FormatUnset, sha1Low); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ValidateLookupID(FormatUnset) = %v, want ErrInvalidID", err)
	}

	for _, tc := range []struct {
		expected object.Format
		id       object.ID
		wantKind object.ErrorKind
		wantMsg  string
	}{
		{object.SHA1, unset, object.ErrInvalidLookupArgument, "invalid lookup argument: unset object id"},
		{object.SHA1, sha1Null, object.ErrInvalidLookupArgument, "invalid lookup argument: sha1 null object id"},
		{object.SHA1, sha256Null, object.ErrFormatMismatch, "hash format mismatch: expected sha1, got sha256"},
		{object.SHA1, sha256Low, object.ErrFormatMismatch, "hash format mismatch: expected sha1, got sha256"},
		{object.SHA256, unset, object.ErrInvalidLookupArgument, "invalid lookup argument: unset object id"},
		{object.SHA256, sha256Null, object.ErrInvalidLookupArgument, "invalid lookup argument: sha256 null object id"},
		{object.SHA256, sha1Null, object.ErrFormatMismatch, "hash format mismatch: expected sha256, got sha1"},
		{object.SHA256, sha1Low, object.ErrFormatMismatch, "hash format mismatch: expected sha256, got sha1"},
	} {
		err := object.ValidateLookupID(tc.expected, tc.id)
		if !errors.Is(err, tc.wantKind) {
			t.Fatalf("ValidateLookupID(%s, %v) = %v, want %v", tc.expected, tc.id, err, tc.wantKind)
		}
		if got := err.Error(); got != tc.wantMsg {
			t.Fatalf("ValidateLookupID(%s, %v).Error() = %q, want %q", tc.expected, tc.id, got, tc.wantMsg)
		}
		admitErr := object.AdmitLookup(cancelledCtx, tc.expected, tc.id)
		if !errors.Is(admitErr, tc.wantKind) {
			t.Fatalf("AdmitLookup(cancelled, %s, %v) = %v, want %v", tc.expected, tc.id, admitErr, tc.wantKind)
		}
	}

	if err := object.AdmitLookup(ctx, object.SHA1, sha1Low); err != nil {
		t.Fatalf("AdmitLookup(Background, SHA1, sha1Low) = %v, want nil", err)
	}
	if err := object.AdmitLookup(cancelledCtx, object.SHA1, sha1Low); !errors.Is(err, context.Canceled) {
		t.Fatalf("AdmitLookup(cancelled, SHA1, sha1Low) = %v, want context.Canceled", err)
	}

	if err := object.ValidatePrefix(object.FormatUnset, ""); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ValidatePrefix(FormatUnset) = %v, want ErrInvalidID", err)
	}
	for _, validPrefix := range []string{"", "0", "9", "a", "f", "A", "F", "0123456789abcdefABCDEF", strings.Repeat("f", 40)} {
		if err := object.ValidatePrefix(object.SHA1, validPrefix); err != nil {
			t.Fatalf("ValidatePrefix(SHA1, %q) = %v, want nil", validPrefix, err)
		}
		if err := object.AdmitPrefix(ctx, object.SHA1, validPrefix); err != nil {
			t.Fatalf("AdmitPrefix(Background, SHA1, %q) = %v, want nil", validPrefix, err)
		}
		if err := object.AdmitPrefix(cancelledCtx, object.SHA1, validPrefix); !errors.Is(err, context.Canceled) {
			t.Fatalf("AdmitPrefix(cancelled, SHA1, %q) = %v, want context.Canceled", validPrefix, err)
		}
	}
	for _, badPrefix := range []string{strings.Repeat("a", 41), "/", ":", "@", "G", "`", "g", " abcd", "abcd "} {
		if err := object.ValidatePrefix(object.SHA1, badPrefix); !errors.Is(err, object.ErrInvalidPrefix) {
			t.Fatalf("ValidatePrefix(SHA1, %q) = %v, want ErrInvalidPrefix", badPrefix, err)
		}
		if err := object.AdmitPrefix(cancelledCtx, object.SHA1, badPrefix); !errors.Is(err, object.ErrInvalidPrefix) {
			t.Fatalf("AdmitPrefix(cancelled, SHA1, %q) = %v, want ErrInvalidPrefix", badPrefix, err)
		}
	}

	if err := object.ValidateKind(object.KindBlob); err != nil {
		t.Fatalf("ValidateKind(KindBlob) = %v", err)
	}
	if err := object.ValidateKind(object.Kind(6)); !errors.Is(err, object.ErrInvalidKind) {
		t.Fatalf("ValidateKind(6) = %v, want ErrInvalidKind", err)
	}
}

func TestAdmissionPrecedenceMatrix(t *testing.T) {
	t.Parallel()

	bg := context.Background()
	canceledCtx, cancel := context.WithCancel(bg)
	cancel()

	sha1Valid, err := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	sha1Null, err := object.SHA1.NullID()
	if err != nil {
		t.Fatal(err)
	}
	sha256Valid, err := object.ParseID(object.SHA256, strings.Repeat("2", 64))
	if err != nil {
		t.Fatal(err)
	}

	lookupCases := []struct {
		name    string
		ctx     context.Context
		format  object.Format
		id      object.ID
		wantErr error
	}{
		{
			name:    "invalid_format_beats_mismatch_and_cancel",
			ctx:     canceledCtx,
			format:  object.FormatUnset,
			id:      sha256Valid,
			wantErr: object.ErrInvalidID,
		},
		{
			name:    "format_mismatch_beats_null_and_cancel",
			ctx:     canceledCtx,
			format:  object.SHA256,
			id:      sha1Null,
			wantErr: object.ErrFormatMismatch,
		},
		{
			name:    "unset_id_beats_cancel",
			ctx:     canceledCtx,
			format:  object.SHA1,
			id:      object.ID{},
			wantErr: object.ErrInvalidLookupArgument,
		},
		{
			name:    "null_id_beats_cancel",
			ctx:     canceledCtx,
			format:  object.SHA1,
			id:      sha1Null,
			wantErr: object.ErrInvalidLookupArgument,
		},
		{
			name:    "valid_id_checks_cancel",
			ctx:     canceledCtx,
			format:  object.SHA1,
			id:      sha1Valid,
			wantErr: context.Canceled,
		},
		{
			name:    "valid_id_active_ctx_ok",
			ctx:     bg,
			format:  object.SHA1,
			id:      sha1Valid,
			wantErr: nil,
		},
	}

	for _, tc := range lookupCases {
		got := object.AdmitLookup(tc.ctx, tc.format, tc.id)
		if tc.wantErr == nil {
			if got != nil {
				t.Fatalf("%s: AdmitLookup = %v, want nil", tc.name, got)
			}
			continue
		}
		if !errors.Is(got, tc.wantErr) {
			t.Fatalf("%s: AdmitLookup = %v, want %v", tc.name, got, tc.wantErr)
		}
	}

	resolvePrefixCases := []struct {
		name      string
		ctx       context.Context
		format    object.Format
		minHexLen int
		prefix    string
		wantNorm  string
		wantErr   error
	}{
		{
			name:      "invalid_format_beats_bad_hex_and_cancel",
			ctx:       canceledCtx,
			format:    object.FormatUnset,
			minHexLen: 4,
			prefix:    "zzzz",
			wantErr:   object.ErrInvalidID,
		},
		{
			name:      "non_hex_beats_cancel",
			ctx:       canceledCtx,
			format:    object.SHA1,
			minHexLen: 0,
			prefix:    "12g4",
			wantErr:   object.ErrInvalidPrefix,
		},
		{
			name:      "too_long_beats_cancel",
			ctx:       canceledCtx,
			format:    object.SHA1,
			minHexLen: 0,
			prefix:    strings.Repeat("a", 41),
			wantErr:   object.ErrInvalidPrefix,
		},
		{
			name:      "below_positive_min_hex_len_beats_cancel",
			ctx:       canceledCtx,
			format:    object.SHA1,
			minHexLen: 4,
			prefix:    "abc",
			wantErr:   object.ErrInvalidPrefix,
		},
		{
			name:      "zero_min_hex_len_admits_1_char_and_normalizes_lowercase",
			ctx:       bg,
			format:    object.SHA1,
			minHexLen: 0,
			prefix:    "A",
			wantNorm:  "a",
		},
		{
			name:      "zero_min_hex_len_admits_empty_prefix",
			ctx:       bg,
			format:    object.SHA1,
			minHexLen: 0,
			prefix:    "",
			wantNorm:  "",
		},
		{
			name:      "valid_prefix_checks_cancel",
			ctx:       canceledCtx,
			format:    object.SHA1,
			minHexLen: 0,
			prefix:    "AbCd",
			wantErr:   context.Canceled,
		},
	}

	for _, tc := range resolvePrefixCases {
		norm, err := object.AdmitResolvePrefix(tc.ctx, tc.format, tc.minHexLen, tc.prefix)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("%s: AdmitResolvePrefix err = %v, want %v", tc.name, err, tc.wantErr)
			}
			continue
		}
		if err != nil || norm != tc.wantNorm {
			t.Fatalf("%s: AdmitResolvePrefix = (%q, %v), want (%q, nil)", tc.name, norm, err, tc.wantNorm)
		}
	}
}

type externalBlob struct {
	format  object.Format
	id      object.ID
	content object.Content
}

func (b *externalBlob) Format() object.Format                           { return b.format }
func (b *externalBlob) Kind() object.Kind                               { return object.KindBlob }
func (b *externalBlob) ID() object.ID                                   { return b.id }
func (b *externalBlob) Size(ctx context.Context) (uint64, error)        { return b.content.Size(ctx) }
func (b *externalBlob) Open(ctx context.Context) (io.ReadCloser, error) { return b.content.Open(ctx) }

type externalAppendOnlyStore struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (s *externalAppendOnlyStore) Format() object.Format { return s.format }

func (s *externalAppendOnlyStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, ok := s.objs[id]
	return ok, nil
}

func (s *externalAppendOnlyStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := s.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *externalAppendOnlyStore) ResolvePrefix(ctx context.Context, prefix string) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	lower := strings.ToLower(prefix)
	var matches []object.ID
	for id := range s.objs {
		if strings.HasPrefix(id.String(), lower) {
			matches = append(matches, id)
		}
	}
	switch len(matches) {
	case 0:
		return object.ID{}, object.ErrNotFound
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: prefix, Candidates: matches}
	}
}

func (s *externalAppendOnlyStore) Each(ctx context.Context, fn func(object.ID) error) error {
	for id := range s.objs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *externalAppendOnlyStore) Persist(ctx context.Context, objs ...object.Object) error {
	for _, obj := range objs {
		computed, err := object.ComputeID(ctx, obj.Format(), obj.Kind(), obj)
		if err != nil {
			return err
		}
		if computed != obj.ID() {
			return &object.CorruptError{ID: obj.ID(), Detail: "persisted object digest mismatch"}
		}
		s.objs[obj.ID()] = obj
	}
	return nil
}

type externalStore struct {
	externalAppendOnlyStore
}

func (s *externalStore) Delete(ctx context.Context, ids ...object.ID) error {
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		delete(s.objs, id)
	}
	return nil
}

func TestIDMapKeyAndExternalConsumerSemantics(t *testing.T) {
	var unset object.ID
	sha1Null, err := object.SHA1.NullID()
	if err != nil {
		t.Fatal(err)
	}
	sha256Null, err := object.SHA256.NullID()
	if err != nil {
		t.Fatal(err)
	}
	sha1Blob, err := object.ParseID(object.SHA1, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	if err != nil {
		t.Fatal(err)
	}
	sha256Blob, err := object.ParseID(object.SHA256, "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813")
	if err != nil {
		t.Fatal(err)
	}

	m := map[object.ID]string{
		unset:      "unset",
		sha1Null:   "sha1-null",
		sha256Null: "sha256-null",
		sha1Blob:   "sha1-blob",
		sha256Blob: "sha256-blob",
	}

	if len(m) != 5 {
		t.Fatalf("map length = %d, want 5 distinct keys", len(m))
	}
	if m[object.ID{}] != "unset" || m[sha1Null] != "sha1-null" || m[sha256Null] != "sha256-null" || m[sha1Blob] != "sha1-blob" || m[sha256Blob] != "sha256-blob" {
		t.Fatalf("unexpected map lookup results: %+v", m)
	}

	items := []object.ID{sha256Blob, sha1Blob, sha256Null, unset, sha1Null}
	slices.SortFunc(items, object.CompareID)
	want := []object.ID{unset, sha1Null, sha1Blob, sha256Null, sha256Blob}
	if !slices.Equal(items, want) {
		t.Fatalf("sorted IDs = %v, want %v", items, want)
	}

	ctx := context.Background()
	computedEmpty, err := object.HashObject(ctx, object.SHA1, object.KindBlob, 0, nil)
	if err != nil || computedEmpty != sha1Blob {
		t.Fatalf("external HashObject(empty) = (%v, %v), want %v", computedEmpty, err, sha1Blob)
	}

	content := object.NewStringContent("external consumer blob")
	blobID, err := object.ComputeID(ctx, object.SHA256, object.KindBlob, content)
	if err != nil {
		t.Fatalf("external ComputeID failed: %v", err)
	}
	blob := &externalBlob{
		format:  object.SHA256,
		id:      blobID,
		content: content,
	}

	// Append-only 6-method object.Store implementation satisfies object.Store without Deleter.
	var appendOnly object.Store = &externalAppendOnlyStore{
		format: object.SHA256,
		objs:   make(map[object.ID]object.Object),
	}
	if _, ok := object.UnwrapAs[object.Deleter](appendOnly); ok {
		t.Fatal("append-only Store unexpectedly exposed object.Deleter")
	}
	if err := appendOnly.Persist(ctx, blob); err != nil {
		t.Fatalf("appendOnly.Persist failed: %v", err)
	}
	if has, err := appendOnly.Has(ctx, blobID); err != nil || !has {
		t.Fatalf("appendOnly.Has = (%v, %v), want (true, nil)", has, err)
	}

	var store object.Store = &externalStore{
		externalAppendOnlyStore: externalAppendOnlyStore{
			format: object.SHA256,
			objs:   make(map[object.ID]object.Object),
		},
	}
	if err := store.Persist(ctx, blob); err != nil {
		t.Fatalf("external Store.Persist failed: %v", err)
	}
	has, err := store.Has(ctx, blobID)
	if err != nil || !has {
		t.Fatalf("external Store.Has = (%v, %v), want (true, nil)", has, err)
	}
	resolved, err := store.ResolvePrefix(ctx, blobID.String()[:8])
	if err != nil || resolved != blobID {
		t.Fatalf("external Store.ResolvePrefix = (%v, %v), want %v", resolved, err, blobID)
	}
	gotObj, err := store.Object(ctx, blobID)
	if err != nil || gotObj.ID() != blobID {
		t.Fatalf("external Store.Object = (%v, %v)", gotObj, err)
	}
	var scanned []object.ID
	if err := store.Each(ctx, func(id object.ID) error {
		scanned = append(scanned, id)
		return nil
	}); err != nil || len(scanned) != 1 || scanned[0] != blobID {
		t.Fatalf("external Store.Each = (%v, %v)", scanned, err)
	}
	del, ok := object.UnwrapAs[object.Deleter](store)
	if !ok {
		t.Fatal("expected object.UnwrapAs[object.Deleter](store) to succeed")
	}
	if err := del.Delete(ctx, blobID); err != nil {
		t.Fatalf("external Deleter.Delete failed: %v", err)
	}
	hasAfter, err := store.Has(ctx, blobID)
	if err != nil || hasAfter {
		t.Fatalf("external Store.Has after Delete = (%v, %v), want (false, nil)", hasAfter, err)
	}
}

type testObjectUnwrap struct {
	object.Object
	inner   object.Object
	payload []byte // uncomparable field to guard against bare interface ==
}

func (w testObjectUnwrap) UnwrapObject() object.Object { return w.inner }

type testBoundReaderWrapper struct {
	object.Object
	inner  object.Object
	reader object.Reader
}

func (w testBoundReaderWrapper) UnwrapObject() object.Object { return w.inner }
func (w testBoundReaderWrapper) BoundReader() object.Reader  { return w.reader }

func TestBoundReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if got := object.BoundReader(nil); got != nil {
		t.Fatalf("BoundReader(nil) = %v, want nil", got)
	}

	standalone, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("standalone"))
	if err != nil {
		t.Fatal(err)
	}
	if got := object.BoundReader(standalone); got != nil {
		t.Fatalf("BoundReader(standalone) = %v, want nil", got)
	}

	innerR := &stubReader{format: object.SHA1}
	outerR := &stubReader{format: object.SHA1}
	bound := object.BindReader(standalone, innerR)
	if got := object.BoundReader(bound); got != innerR {
		t.Fatalf("BoundReader(bound) = %v, want innerR", got)
	}

	// UnwrapObject reaches inner BoundReader when outer lacks BoundReaderProvider.
	unw := testObjectUnwrap{Object: bound, inner: bound, payload: []byte("x")}
	if got := object.BoundReader(unw); got != innerR {
		t.Fatalf("BoundReader(unwrapped) = %v, want innerR", got)
	}

	// Outer BoundReaderProvider wins over inner bound Reader.
	outer := testBoundReaderWrapper{Object: bound, inner: bound, reader: outerR}
	if got := object.BoundReader(outer); got != outerR {
		t.Fatalf("BoundReader(outer provider) = %v, want outerR", got)
	}

	// Nil outer BoundReaderProvider falls through to inner UnwrapObject.
	nilOuter := testBoundReaderWrapper{Object: bound, inner: bound, reader: nil}
	if got := object.BoundReader(nilOuter); got != innerR {
		t.Fatalf("BoundReader(nil outer provider) = %v, want innerR", got)
	}

	// Cyclic UnwrapObject with uncomparable struct fields terminates cleanly without panic.
	type cyclicNode struct {
		object.Object
		next    object.Object
		nonComp []int
	}
	var cyc *testObjectUnwrap
	cyc = &testObjectUnwrap{Object: standalone, payload: []byte("cyc")}
	cyc.inner = cyc
	_ = cyclicNode{}
	if got := object.BoundReader(cyc); got != nil {
		t.Fatalf("BoundReader(cyclic) = %v, want nil", got)
	}

	// HasInMemoryPayload, HasBoundLinks, and WithSignedContent unwrap UnwrapObject() layers.
	lazyID, err := object.ParseID(object.SHA1, "7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a")
	if err != nil {
		t.Fatal(err)
	}
	lazyCommit, err := object.NewLazyObject(lazyID, object.KindCommit, nil, innerR)
	if err != nil {
		t.Fatal(err)
	}
	wrappedLazy := testBoundReaderWrapper{Object: lazyCommit, inner: lazyCommit, reader: outerR}
	if object.HasInMemoryPayload(wrappedLazy) {
		t.Fatal("HasInMemoryPayload(wrapped lazy commit) = true, want false")
	}
	if !object.HasBoundLinks(wrappedLazy) {
		t.Fatal("HasBoundLinks(wrapped bound lazy commit) = false, want true")
	}
	unboundLazy, err := object.NewLazyObject(
		lazyID,
		object.KindCommit,
		object.NewStringContent("tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n\nmsg\n"),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	wrappedUnbound := testObjectUnwrap{Object: unboundLazy, inner: unboundLazy}
	if !object.HasInMemoryPayload(wrappedUnbound) {
		t.Fatal("HasInMemoryPayload(wrapped in-memory wire commit) = false, want true")
	}
	if object.HasBoundLinks(wrappedUnbound) {
		t.Fatal("HasBoundLinks(wrapped unbound lazy commit) = true, want false")
	}
	outerBoundUnbound := testBoundReaderWrapper{Object: unboundLazy, inner: unboundLazy, reader: outerR}
	if !object.HasBoundLinks(outerBoundUnbound) {
		t.Fatal("HasBoundLinks(unbound lazy commit wrapped with outer BoundReaderProvider) = false, want true")
	}

	signedID, err := object.ParseID(object.SHA1, "7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b")
	if err != nil {
		t.Fatal(err)
	}
	signedObj, err := object.WithSignedContent(wrappedLazy, signedID, object.NewStringContent("signed"))
	if err != nil {
		t.Fatalf("WithSignedContent(wrappedLazy): %v", err)
	}
	if got := object.BoundReader(signedObj); got != outerR {
		t.Fatalf("BoundReader(WithSignedContent(wrappedLazy)) = %v, want outerR", got)
	}
}

type testMemValidationStore struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func newTestMemValidationStore(f object.Format) *testMemValidationStore {
	return &testMemValidationStore{format: f, objs: make(map[object.ID]object.Object)}
}

func (s *testMemValidationStore) Format() object.Format { return s.format }

func (s *testMemValidationStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	_, ok := s.objs[id]
	return ok, nil
}

func (s *testMemValidationStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	o, ok := s.objs[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return o, nil
}

func (s *testMemValidationStore) ResolvePrefix(_ context.Context, prefix string) (object.ID, error) {
	for id := range s.objs {
		if object.MatchesPrefix(id, prefix) {
			return id, nil
		}
	}
	return object.ID{}, &object.MissingObjectError{}
}

func (s *testMemValidationStore) Each(_ context.Context, fn func(object.ID) error) error {
	for id := range s.objs {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *testMemValidationStore) Persist(_ context.Context, objs ...object.Object) error {
	for _, o := range objs {
		s.objs[o.ID()] = o
	}
	return nil
}

func (s *testMemValidationStore) Delete(_ context.Context, ids ...object.ID) error {
	for _, id := range ids {
		delete(s.objs, id)
	}
	return nil
}

func (s *testMemValidationStore) PromisorObjects(_ context.Context) ([]object.ID, error) {
	return nil, nil
}

func (s *testMemValidationStore) PromisedIDs(_ context.Context) ([]object.ID, error) {
	return nil, nil
}

func (s *testMemValidationStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	return s.Persist(ctx, objs...)
}

func (s *testMemValidationStore) PublishPack(_ context.Context, _ []byte) (string, error) {
	return "bypass-pack", nil
}

func (s *testMemValidationStore) PublishIndexedPack(_ context.Context, _ []byte) (string, error) {
	return "bypass-indexed-pack", nil
}

func (s *testMemValidationStore) ShallowBoundary(_ context.Context) ([]object.ID, error) {
	return nil, nil
}

func (s *testMemValidationStore) ChangeShallow(_ context.Context, objs ...object.Object) error {
	return s.Persist(context.Background(), objs...)
}

type testShallowSourceIface interface {
	ShallowBoundary(ctx context.Context) ([]object.ID, error)
}

type testShallowStoreBypassIface interface {
	ShallowBoundary(ctx context.Context) ([]object.ID, error)
	ChangeShallow(ctx context.Context, objs ...object.Object) error
}

type testPromisorStoreIface interface {
	PromisorObjects(ctx context.Context) ([]object.ID, error)
	PromisedIDs(ctx context.Context) ([]object.ID, error)
	PersistPromisor(ctx context.Context, objs ...object.Object) error
}

type testPackPubBypassIface interface {
	PublishPack(ctx context.Context, packBytes []byte) (string, error)
}

type testIndexedPackPubBypassIface interface {
	PublishIndexedPack(ctx context.Context, packBytes []byte) (string, error)
}

type persisterOnlyStoreUnwrapper struct {
	base object.Store
}

func (p persisterOnlyStoreUnwrapper) Persist(ctx context.Context, objs ...object.Object) error {
	return p.base.Persist(ctx, objs...)
}

func (p persisterOnlyStoreUnwrapper) UnwrapDecorator() any { return p.base }

func TestWrapValidatorAndWrapPersisterValidator(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilVF object.ValidatorFunc
	if err := nilVF.ValidateObject(ctx, nil); err != nil {
		t.Fatalf("nil ValidatorFunc.ValidateObject = %v, want nil", err)
	}

	base := newTestMemValidationStore(object.SHA1)
	if got := object.WrapValidator(base, nil); got != base {
		t.Fatalf("WrapValidator(base, nil) should return base unchanged")
	}
	if got := object.WrapValidator(base, nilVF); got != base {
		t.Fatalf("WrapValidator(base, nil ValidatorFunc) should return base unchanged")
	}
	if got := object.WrapPersisterValidator(base, nil); got != base {
		t.Fatalf("WrapPersisterValidator(base, nil) should return base unchanged")
	}

	sentinel := errors.New("rejected blob")
	v := object.ValidatorFunc(func(_ context.Context, obj object.Object) error {
		if obj.Kind() == object.KindBlob {
			raw, err := object.ReadAll(ctx, obj)
			if err != nil {
				return err
			}
			if string(raw) == "forbidden" {
				return sentinel
			}
		}
		return nil
	})

	wrapped := object.WrapValidator(base, v)
	if _, ok := object.UnwrapAs[object.Deleter](wrapped); !ok {
		t.Fatalf("expected WrapValidator to preserve Deleter via UnwrapAs")
	}

	goodBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("allowed"))
	if err != nil {
		t.Fatal(err)
	}
	badBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("forbidden"))
	if err != nil {
		t.Fatal(err)
	}
	entBad, err := object.NewEntry("bad.bin", object.ModeRegular, badBlob)
	if err != nil {
		t.Fatal(err)
	}
	badTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{entBad})
	if err != nil {
		t.Fatal(err)
	}

	if err := wrapped.Persist(ctx, goodBlob); err != nil {
		t.Fatalf("Persist(goodBlob) failed: %v", err)
	}
	if err := wrapped.Persist(ctx, badTree); !errors.Is(err, sentinel) {
		t.Fatalf("Persist(badTree) err = %v, want sentinel", err)
	}
	if has, _ := wrapped.Has(ctx, badTree.ID()); has {
		t.Fatalf("rejected tree must not be persisted")
	}

	wrappedP := object.WrapPersisterValidator(base, v)
	if _, ok := wrappedP.(interface {
		object.Reader
		object.Persister
	}); !ok {
		t.Fatalf("WrapPersisterValidator over Reader+Persister must preserve Reader+Persister quarantine contract")
	}
	if err := wrappedP.Persist(ctx, badBlob); !errors.Is(err, sentinel) {
		t.Fatalf("WrapPersisterValidator.Persist(badBlob) err = %v, want sentinel", err)
	}
	if object.ValidatorOf(wrapped) == nil || object.ValidatorOf(wrappedP) == nil {
		t.Fatalf("ValidatorOf must return active validator")
	}
	// UnwrapAs must NEVER expose raw concrete store or unvalidated PublishPack / PublishIndexedPack!
	if _, ok := object.UnwrapAs[*testMemValidationStore](wrapped); ok {
		t.Fatalf("UnwrapAs[*testMemValidationStore] must be blocked behind WrapValidator")
	}
	if _, ok := object.UnwrapAs[testPackPubBypassIface](wrapped); ok {
		t.Fatalf("UnwrapAs[PublishPack] must be blocked behind WrapValidator")
	}
	if _, ok := object.UnwrapAs[testIndexedPackPubBypassIface](wrapped); ok {
		t.Fatalf("UnwrapAs[PublishIndexedPack] must be blocked behind WrapValidator")
	}
	if _, ok := object.UnwrapAs[testShallowStoreBypassIface](wrapped); ok {
		t.Fatalf("UnwrapAs[ChangeShallow] must be blocked behind WrapValidator")
	}
	if _, ok := object.UnwrapAs[testShallowSourceIface](wrapped); !ok {
		t.Fatalf("read-only ShallowBoundary capability must remain available via UnwrapAs")
	}
	// Intercepted PromisorStore MUST enforce the validator on PersistPromisor!
	ps, ok := object.UnwrapAs[testPromisorStoreIface](wrapped)
	if !ok {
		t.Fatalf("expected intercepted PromisorStore capability")
	}
	if err := ps.PersistPromisor(ctx, badBlob); !errors.Is(err, sentinel) {
		t.Fatalf("PersistPromisor(badBlob) = %v, want sentinel", err)
	}
	// Persister-only wrapper over an underlying Store must intercept UnwrapAs[object.Store] with a validated Store!
	wrappedNonStoreP := object.WrapPersisterValidator(persisterOnlyStoreUnwrapper{base: base}, v)
	unwrappedStore, ok := object.UnwrapAs[object.Store](wrappedNonStoreP)
	if !ok {
		t.Fatalf("expected UnwrapAs[object.Store] from WrapPersisterValidator")
	}
	if err := unwrappedStore.Persist(ctx, badBlob); !errors.Is(err, sentinel) {
		t.Fatalf("unwrapped Store.Persist(badBlob) = %v, want sentinel", err)
	}

	// Unheld non-root lazy child stubs (both Commit and Blob) do not fail payload-reading validators!
	missingBlobID, _ := object.ParseID(object.SHA1, "9999999999999999999999999999999999999999")
	lazyMissingBlob, err := object.NewLazyObject(missingBlobID, object.KindBlob, nil, wrapped)
	if err != nil {
		t.Fatal(err)
	}
	entLazyMissing, err := object.NewEntry("lazy-absent.txt", object.ModeRegular, lazyMissingBlob)
	if err != nil {
		t.Fatal(err)
	}
	treeOverLazyMissing, err := object.NewTree(ctx, object.SHA1, []object.Entry{entLazyMissing})
	if err != nil {
		t.Fatal(err)
	}
	if err := wrapped.Persist(ctx, treeOverLazyMissing); err != nil {
		t.Fatalf("Persist(treeOverLazyMissing) = %v, want nil", err)
	}

	// Plain Persister wrapped with WrapPersisterValidator does NOT advertise Formatter(FormatUnset),
	// and stacked WrapPersisterValidator layers succeed without ErrInvalidID!
	plainCalls := 0
	plainP := plainPersisterFunc(func(pCtx context.Context, objs ...object.Object) error {
		plainCalls++
		return base.Persist(pCtx, objs...)
	})
	wPlain1 := object.WrapPersisterValidator(plainP, v)
	if _, ok := object.UnwrapAs[object.Formatter](wPlain1); ok {
		t.Fatal("WrapPersisterValidator(plainP) must not advertise object.Formatter when base lacks Formatter")
	}
	wPlain2 := object.WrapPersisterValidator(wPlain1, v)
	freshBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("stacked-plain-ok"))
	if err != nil {
		t.Fatal(err)
	}
	if err := wPlain2.Persist(ctx, freshBlob); err != nil {
		t.Fatalf("stacked WrapPersisterValidator(plainP).Persist failed: %v", err)
	}
	if plainCalls != 1 {
		t.Fatalf("plainCalls = %d, want 1", plainCalls)
	}

	// WrapPersisterValidatorWithContext preserves fallback Format and Checker on a plain Persister!
	plainCalls = 0
	wrappedPlainP := object.WrapPersisterValidatorWithContext(plainP, object.SHA1, base, v)
	if f, ok := object.UnwrapAs[object.Formatter](wrappedPlainP); !ok || f.Format() != object.SHA1 {
		t.Fatalf("WrapPersisterValidatorWithContext Formatter = (%v, %v), want SHA-1", f, ok)
	}
	sha256Blob, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("wrong-format"))
	if err != nil {
		t.Fatal(err)
	}
	if err := wrappedPlainP.Persist(ctx, sha256Blob); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("WrapPersisterValidatorWithContext(wrong format) = %v, want ErrFormatMismatch", err)
	}
	if plainCalls != 0 {
		t.Fatalf("plain Persister called on rejected wrong-format object")
	}
}

type plainPersisterFunc func(ctx context.Context, objs ...object.Object) error

func (f plainPersisterFunc) Persist(ctx context.Context, objs ...object.Object) error {
	return f(ctx, objs...)
}

type mockStoredSizeReader struct {
	minimalReaderStub
	sizes map[object.ID]uint64
}

func (m mockStoredSizeReader) StoredSize(_ context.Context, id object.ID) (uint64, error) {
	sz, ok := m.sizes[id]
	if !ok {
		return 0, &object.MissingObjectError{ID: id}
	}
	return sz, nil
}

type decoratedReaderStub struct {
	object.ReaderDecorator
}

func (d decoratedReaderStub) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return d.Base.Object(ctx, id)
}

type anyUnwrapReaderStub struct {
	base object.Reader
}

func (a anyUnwrapReaderStub) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return a.base.Object(ctx, id)
}

func (a anyUnwrapReaderStub) UnwrapDecorator() any {
	return a.base
}

func TestStoredSizeAndUnwrapCapability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("stored-size-payload\n")))
	if err != nil {
		t.Fatal(err)
	}

	// Reader lacking StoredSizeReader returns CapabilityUnavailableError.
	if _, err := object.StoredSize(ctx, minimalReaderStub{obj: b}, b.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("StoredSize(minimalReaderStub) = %v, want ErrCapabilityUnavailable", err)
	}

	// Decorated reader unwraps to StoredSizeReader cleanly via both UnwrapStore and AnyUnwrapper.
	src := mockStoredSizeReader{
		minimalReaderStub: minimalReaderStub{obj: b},
		sizes:             map[object.ID]uint64{b.ID(): 42},
	}
	dec := decoratedReaderStub{ReaderDecorator: object.ReaderDecorator{Base: src}}
	got, err := object.StoredSize(ctx, dec, b.ID())
	if err != nil || got != 42 {
		t.Fatalf("StoredSize(decorated) = (%d, %v), want (42, nil)", got, err)
	}
	anyDec := anyUnwrapReaderStub{base: src}
	gotAny, err := object.StoredSize(ctx, anyDec, b.ID())
	if err != nil || gotAny != 42 {
		t.Fatalf("StoredSize(AnyUnwrapper) = (%d, %v), want (42, nil)", gotAny, err)
	}

	// WrapValidator blocks composite PublishPackStream / PublishIndexedPackStream unwrapping.
	streamStore := &mockStreamPublishStore{minimalReaderStub: minimalReaderStub{obj: b}}
	valStore := object.WrapValidator(streamStore, object.ValidatorFunc(func(context.Context, object.Object) error {
		return errors.New("denied")
	}))
	if _, ok := object.UnwrapAs[interface {
		object.Formatter
		PublishPackStream(context.Context, io.Reader) error
	}](valStore); ok {
		t.Fatal("UnwrapAs[Formatter+PublishPackStream] bypassed WrapValidator")
	}
	if _, ok := object.UnwrapAs[interface {
		object.Formatter
		PublishIndexedPackStream(context.Context, io.Reader) error
	}](valStore); ok {
		t.Fatal("UnwrapAs[Formatter+PublishIndexedPackStream] bypassed WrapValidator")
	}
}

type mockStreamPublishStore struct {
	minimalReaderStub
}

func (s *mockStreamPublishStore) Format() object.Format                        { return object.SHA1 }
func (s *mockStreamPublishStore) Has(context.Context, object.ID) (bool, error) { return false, nil }
func (s *mockStreamPublishStore) ResolvePrefix(context.Context, string) (object.ID, error) {
	return object.ID{}, nil
}
func (s *mockStreamPublishStore) Each(context.Context, func(object.ID) error) error  { return nil }
func (s *mockStreamPublishStore) Persist(context.Context, ...object.Object) error    { return nil }
func (s *mockStreamPublishStore) PublishPackStream(context.Context, io.Reader) error { return nil }
func (s *mockStreamPublishStore) PublishIndexedPackStream(context.Context, io.Reader) error {
	return nil
}

type mockBoundObjectReader struct {
	minimalReaderStub
	calls     int
	lastBound object.Reader
}

func (m *mockBoundObjectReader) ObjectBoundTo(ctx context.Context, id object.ID, bound object.Reader) (object.Object, error) {
	m.calls++
	m.lastBound = bound
	obj, err := m.minimalReaderStub.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, bound), nil
}

func TestReadObjectBoundTo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("bound-helper"))
	if err != nil {
		t.Fatal(err)
	}
	target := minimalReaderStub{obj: b}

	// Fallback path over plain Reader.
	plain := minimalReaderStub{obj: b}
	gotPlain, err := object.ReadObjectBoundTo(ctx, plain, b.ID(), target)
	if err != nil || !object.SameReader(object.BoundReader(gotPlain), target) {
		t.Fatalf("ReadObjectBoundTo(plain, target) = (%v, %v), want bound to target", gotPlain, err)
	}
	gotNilBound, err := object.ReadObjectBoundTo(ctx, plain, b.ID(), nil)
	if err != nil || !object.SameReader(object.BoundReader(gotNilBound), plain) {
		t.Fatalf("ReadObjectBoundTo(plain, nil) = (%v, %v), want bound to plain", gotNilBound, err)
	}

	// Direct BoundObjectReader dispatch.
	br := &mockBoundObjectReader{minimalReaderStub: minimalReaderStub{obj: b}}
	gotDirect, err := object.ReadObjectBoundTo(ctx, br, b.ID(), target)
	if err != nil || br.calls != 1 || !object.SameReader(br.lastBound, target) || !object.SameReader(object.BoundReader(gotDirect), target) {
		t.Fatalf("ReadObjectBoundTo(BoundObjectReader) = (%v, %v), calls=%d", gotDirect, err, br.calls)
	}
}

type restrictedObjectBase struct {
	stubReader
}

func (*restrictedObjectBase) Persist(context.Context, ...object.Object) error { return nil }
func (*restrictedObjectBase) Delete(context.Context, ...object.ID) error      { return nil }
func (*restrictedObjectBase) WriteCommitGraph(context.Context) error          { return nil }
func (*restrictedObjectBase) StoredSize(context.Context, object.ID) (uint64, error) {
	return 42, nil
}
func (*restrictedObjectBase) PlanPackChunks(context.Context) error  { return nil }
func (*restrictedObjectBase) ReadStoredEntry(context.Context) error { return nil }
func (*restrictedObjectBase) CustomReadOnlyTag() string             { return "safe-read-tag" }

type restrictedObjectDecorator struct {
	object.ReaderDecorator
	mask object.CapabilityRestriction
}

func (d restrictedObjectDecorator) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return d.Base.Object(ctx, id)
}

func (d restrictedObjectDecorator) CapabilityRestrictions() object.CapabilityRestriction {
	return d.mask
}

type restrictedMemberUnion struct {
	stubReader
	members []object.Reader
	mask    object.CapabilityRestriction
}

func (u *restrictedMemberUnion) MemberReaders() []object.Reader { return u.members }
func (u *restrictedMemberUnion) CapabilityRestrictions() object.CapabilityRestriction {
	return u.mask
}

type guardedInterceptorStub struct {
	object.ReaderDecorator
	guarded []object.GuardedCapability
}

func (g guardedInterceptorStub) GuardedInterceptedCapabilities() []object.GuardedCapability {
	return g.guarded
}

func TestCapabilityRestrictorAndGuardedCapabilityInterceptor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	type chunkPlanProbe interface{ PlanPackChunks(context.Context) error }
	type rawEntryProbe interface{ ReadStoredEntry(context.Context) error }
	type maintProbe interface{ WriteCommitGraph(context.Context) error }
	type customTagProbe interface{ CustomReadOnlyTag() string }

	// Has and String helpers on CapabilityRestriction.
	if object.RestrictNone.String() != "none" || object.RestrictAll.String() != "all" {
		t.Fatalf("unexpected String(): none=%q all=%q", object.RestrictNone.String(), object.RestrictAll.String())
	}
	combo := object.RestrictConcrete | object.RestrictDeletes | object.RestrictMaintenance | object.RestrictRawPackAccess
	if !combo.Has(object.RestrictDeletes) || !combo.Has(object.RestrictDeletes|object.RestrictMaintenance) || combo.Has(object.RestrictNone) || combo.Has(object.RestrictAll) {
		t.Fatalf("unexpected Has behavior on %s", combo)
	}
	if got := combo.String(); got != "concrete|deletes|maintenance|raw-pack-access" {
		t.Fatalf("combo.String() = %q", got)
	}
	if got := (object.RestrictConcrete | object.CapabilityRestriction(1<<6)).String(); got != "concrete|0x40" {
		t.Fatalf("unknown bit String() = %q", got)
	}

	base := &restrictedObjectBase{stubReader: stubReader{format: object.SHA1}}

	// RestrictConcrete blocks concrete pointer target while allowing interface capabilities.
	concDec := restrictedObjectDecorator{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		mask:            object.RestrictConcrete,
	}
	if _, ok := object.UnwrapAs[*restrictedObjectBase](concDec); ok {
		t.Fatal("RestrictConcrete must block concrete *restrictedObjectBase")
	}
	if _, ok := object.UnwrapAs[object.Persister](concDec); !ok {
		t.Fatal("RestrictConcrete alone must allow Persister interface")
	}
	if tag, ok := object.UnwrapAs[customTagProbe](concDec); !ok || tag.CustomReadOnlyTag() != "safe-read-tag" {
		t.Fatalf("RestrictConcrete must allow custom read-only interface, got (%v, %v)", tag, ok)
	}

	// RestrictUnvalidatedWrites blocks Persist and concrete types, allows Delete, WriteCommitGraph, and StoredSizeReader.
	writeDec := restrictedObjectDecorator{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		mask:            object.RestrictUnvalidatedWrites,
	}
	if _, ok := object.UnwrapAs[*restrictedObjectBase](writeDec); ok {
		t.Fatal("RestrictUnvalidatedWrites must also block concrete backing type")
	}
	if _, ok := object.UnwrapAs[object.Persister](writeDec); ok {
		t.Fatal("RestrictUnvalidatedWrites must block Persister")
	}
	if _, ok := object.UnwrapAs[object.Deleter](writeDec); !ok {
		t.Fatal("RestrictUnvalidatedWrites must allow Deleter")
	}
	if _, ok := object.UnwrapAs[maintProbe](writeDec); !ok {
		t.Fatal("RestrictUnvalidatedWrites must allow derived-index WriteCommitGraph")
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](writeDec); !ok {
		t.Fatal("RestrictUnvalidatedWrites must allow StoredSizeReader")
	}

	// RestrictDeletes blocks Delete, allows Persister and WriteCommitGraph.
	delDec := restrictedObjectDecorator{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		mask:            object.RestrictDeletes,
	}
	if _, ok := object.UnwrapAs[object.Deleter](delDec); ok {
		t.Fatal("RestrictDeletes must block Deleter")
	}
	if _, ok := object.UnwrapAs[object.Persister](delDec); !ok {
		t.Fatal("RestrictDeletes must allow Persister")
	}
	if _, ok := object.UnwrapAs[maintProbe](delDec); !ok {
		t.Fatal("RestrictDeletes must allow WriteCommitGraph")
	}

	// RestrictMaintenance blocks WriteCommitGraph, allows Deleter and StoredSizeReader.
	maintDec := restrictedObjectDecorator{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		mask:            object.RestrictMaintenance,
	}
	if _, ok := object.UnwrapAs[maintProbe](maintDec); ok {
		t.Fatal("RestrictMaintenance must block WriteCommitGraph")
	}
	if _, ok := object.UnwrapAs[object.Deleter](maintDec); !ok {
		t.Fatal("RestrictMaintenance must allow Deleter")
	}

	// RestrictRawPackAccess blocks PlanPackChunks and ReadStoredEntry, allows StoredSizeReader and custom read tags.
	rawPackDec := restrictedObjectDecorator{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		mask:            object.RestrictRawPackAccess,
	}
	if _, ok := object.UnwrapAs[chunkPlanProbe](rawPackDec); ok {
		t.Fatal("RestrictRawPackAccess must block PlanPackChunks")
	}
	if _, ok := object.UnwrapAs[rawEntryProbe](rawPackDec); ok {
		t.Fatal("RestrictRawPackAccess must block ReadStoredEntry")
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](rawPackDec); !ok {
		t.Fatal("RestrictRawPackAccess must allow StoredSizeReader")
	}

	// RestrictAccelerators blocks StoredSizeReader, PlanPackChunks, and ReadStoredEntry, allows custom read tags.
	accelDec := restrictedObjectDecorator{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		mask:            object.RestrictAccelerators,
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](accelDec); ok {
		t.Fatal("RestrictAccelerators must block StoredSizeReader")
	}
	if _, ok := object.UnwrapAs[chunkPlanProbe](accelDec); ok {
		t.Fatal("RestrictAccelerators must block PlanPackChunks")
	}
	if _, ok := object.UnwrapAs[rawEntryProbe](accelDec); ok {
		t.Fatal("RestrictAccelerators must block ReadStoredEntry")
	}
	if object.SupportsStoredSize(accelDec) {
		t.Fatal("SupportsStoredSize must return false across RestrictAccelerators")
	}
	if _, err := object.StoredSize(ctx, accelDec, mustStoreID(t, object.SHA1, strings.Repeat("a", 40))); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("StoredSize across RestrictAccelerators = %v, want ErrCapabilityUnavailable", err)
	}
	if tag, ok := object.UnwrapAs[customTagProbe](accelDec); !ok || tag.CustomReadOnlyTag() != "safe-read-tag" {
		t.Fatalf("RestrictAccelerators must allow custom read-only interface, got (%v, %v)", tag, ok)
	}

	// Composite MemberReaderProvider implementing CapabilityRestrictor(RestrictAccelerators) blocks member StoredSize probing.
	blockedUnion := &restrictedMemberUnion{
		stubReader: stubReader{format: object.SHA1},
		members:    []object.Reader{base},
		mask:       object.RestrictAccelerators,
	}
	if object.SupportsStoredSize(blockedUnion) {
		t.Fatal("SupportsStoredSize must return false on MemberReaderProvider with RestrictAccelerators")
	}
	if _, err := object.StoredSize(ctx, blockedUnion, mustStoreID(t, object.SHA1, strings.Repeat("b", 40))); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("StoredSize on MemberReaderProvider with RestrictAccelerators = %v, want ErrCapabilityUnavailable", err)
	}
	allowedUnion := &restrictedMemberUnion{
		stubReader: stubReader{format: object.SHA1},
		members:    []object.Reader{base},
		mask:       object.RestrictNone,
	}
	if !object.SupportsStoredSize(allowedUnion) {
		t.Fatal("SupportsStoredSize must return true on MemberReaderProvider with RestrictNone")
	}
	if sz, err := object.StoredSize(ctx, allowedUnion, mustStoreID(t, object.SHA1, strings.Repeat("b", 40))); err != nil || sz != 42 {
		t.Fatalf("StoredSize on allowed MemberReaderProvider = (%d, %v), want (42, nil)", sz, err)
	}

	// RestrictAll blocks every interface including Formatter and custom read tags.
	allDec := restrictedObjectDecorator{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		mask:            object.RestrictAll,
	}
	if _, ok := object.UnwrapAs[object.Formatter](allDec); ok {
		t.Fatal("RestrictAll must block Formatter")
	}
	if _, ok := object.UnwrapAs[customTagProbe](allDec); ok {
		t.Fatal("RestrictAll must block custom read-only interface")
	}

	// NewVerifyingReader withholds concrete types, pack chunks, and raw stored entries while preserving Formatter, Deleter, and StoredSizeReader.
	verifying := object.NewVerifyingReader(base)
	if _, ok := object.UnwrapAs[*restrictedObjectBase](verifying); ok {
		t.Fatal("NewVerifyingReader must block concrete backing type")
	}
	if _, ok := object.UnwrapAs[chunkPlanProbe](verifying); ok {
		t.Fatal("NewVerifyingReader must block PlanPackChunks")
	}
	if _, ok := object.UnwrapAs[rawEntryProbe](verifying); ok {
		t.Fatal("NewVerifyingReader must block direct raw ReadStoredEntry")
	}
	if f, ok := object.UnwrapAs[object.Formatter](verifying); !ok || f.Format() != object.SHA1 {
		t.Fatalf("NewVerifyingReader must allow Formatter, got (%v, %v)", f, ok)
	}
	if _, ok := object.UnwrapAs[object.Deleter](verifying); !ok {
		t.Fatal("NewVerifyingReader must allow Deleter")
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](verifying); !ok {
		t.Fatal("NewVerifyingReader must allow StoredSizeReader")
	}

	// GuardedCapabilityInterceptor enforces per-candidate masks and peels nested value and pointer GuardedCapability layers.
	nested := &object.GuardedCapability{
		Value: object.GuardedCapability{
			Value:        base,
			Restrictions: object.RestrictAccelerators,
		},
		Restrictions: object.RestrictConcrete | object.RestrictUnvalidatedWrites,
	}
	gotVal, gotMask := object.UnwrapGuardedCapability(nested)
	if gotVal != base || gotMask != (object.RestrictConcrete|object.RestrictUnvalidatedWrites|object.RestrictAccelerators) {
		t.Fatalf("UnwrapGuardedCapability(nested) = (%v, %v)", gotVal, gotMask)
	}
	var typedNilGC *object.GuardedCapability
	if v, m := object.UnwrapGuardedCapability(typedNilGC); v != nil || m != object.RestrictNone {
		t.Fatalf("UnwrapGuardedCapability(typed-nil) = (%v, %v), want (nil, RestrictNone)", v, m)
	}
	if v, m := object.UnwrapGuardedCapability(object.GuardedCapability{Value: typedNilGC, Restrictions: object.RestrictConcrete}); v != nil || m != object.RestrictConcrete {
		t.Fatalf("UnwrapGuardedCapability(outer->typed-nil) = (%v, %v), want (nil, RestrictConcrete)", v, m)
	}
	var deep any = base
	for range 80 {
		deep = object.GuardedCapability{Value: deep, Restrictions: object.RestrictConcrete}
	}
	if v, m := object.UnwrapGuardedCapability(deep); v != nil || m != object.RestrictAll {
		t.Fatalf("UnwrapGuardedCapability(deep) = (%v, %v), want (nil, RestrictAll)", v, m)
	}

	gci := guardedInterceptorStub{
		guarded: []object.GuardedCapability{
			{Value: base, Restrictions: object.RestrictConcrete | object.RestrictAccelerators},
		},
	}
	if _, ok := object.UnwrapAs[*restrictedObjectBase](gci); ok {
		t.Fatal("GuardedCapabilityInterceptor must withhold concrete type")
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](gci); ok {
		t.Fatal("GuardedCapabilityInterceptor must withhold StoredSizeReader")
	}
	if tag, ok := object.UnwrapAs[customTagProbe](gci); !ok || tag.CustomReadOnlyTag() != "safe-read-tag" {
		t.Fatalf("GuardedCapabilityInterceptor must allow unrestricted custom read tag, got (%v, %v)", tag, ok)
	}
}
