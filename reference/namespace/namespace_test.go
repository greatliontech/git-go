package namespace_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
	"strings"
	"testing"
)

func TestPrefixValidationAndWrapMisuse(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-architecture-compose", "REQ-reference-namespace-prefix")

	var zero namespace.Prefix
	if !zero.IsZero() || zero.String() != "" {
		t.Fatalf("zero Prefix = (%q, IsZero=%v), want empty zero", zero.String(), zero.IsZero())
	}

	validCases := []struct {
		in   string
		want string
	}{
		{"acme", "acme/"},
		{"acme/", "acme/"},
		{"refs/namespaces/acme", "refs/namespaces/acme/"},
		{"refs/namespaces/acme/", "refs/namespaces/acme/"},
		{"tenants/org-1/repo~custom", "tenants/org-1/repo~custom/"},
		{".hidden/ns", ".hidden/ns/"},
		{"ns/.../leaf", "ns/.../leaf/"},
	}
	for _, tc := range validCases {
		p, err := namespace.NewPrefix(tc.in)
		if err != nil {
			t.Fatalf("NewPrefix(%q) unexpected error: %v", tc.in, err)
		}
		if p.IsZero() || p.String() != tc.want {
			t.Fatalf("NewPrefix(%q) = (%q, zero=%v), want %q", tc.in, p.String(), p.IsZero(), tc.want)
		}
		if mp := namespace.MustNewPrefix(tc.in); mp != p {
			t.Fatalf("MustNewPrefix(%q) = %q, want %q", tc.in, mp, p)
		}
	}

	invalidCases := []string{
		"",
		"/",
		"//",
		"/refs/namespaces/acme",
		"refs//namespaces/acme",
		"refs/namespaces/acme//",
		".",
		"./",
		"..",
		"../",
		"refs/./acme",
		"refs/../acme",
		"refs/acme/.",
		"refs/acme/..",
		"refs/acme\x00bad",
		"refs/acme\nbad",
		"refs/acme\rbad",
	}
	for _, bad := range invalidCases {
		if p, err := namespace.NewPrefix(bad); !errors.Is(err, reference.ErrInvalidName) || !p.IsZero() {
			t.Fatalf("NewPrefix(%q) = (%q, %v), want ErrInvalidName", bad, p, err)
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("MustNewPrefix(%q) did not panic", bad)
				}
			}()
			_ = namespace.MustNewPrefix(bad)
		}()
	}

	core := newTestFakeCore(object.SHA1, reference.StoreProperties{})
	base := &bindableStore{core: core}
	validPref := namespace.MustNewPrefix("tenants/acme")

	for _, fn := range []func(){
		func() { _ = namespace.Wrap(nil, validPref) },
		func() { _ = namespace.Wrap(base, namespace.Prefix{}) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected panic on Wrap misuse")
				}
			}()
			fn()
		}()
	}

	// Wrapping a nested namespaced store flattens both prefixes and detaches any
	// parent-space validator.
	parent := namespace.Wrap(base, namespace.MustNewPrefix("tenants")).(reference.ValidatorBindable).WithValidator(tenantPolicyValidator{})
	nested := namespace.Wrap(parent, namespace.MustNewPrefix("acme"))
	if reference.ValidatorOf(nested) != nil {
		t.Fatalf("nested Wrap retained parent-space validator: %v", reference.ValidatorOf(nested))
	}
	id1 := testSHA1ID(0x11)
	if err := reference.Apply(context.Background(), nested, reference.Update{
		Name: reference.MustNewName("custom_root"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(id1),
	}); err != nil {
		t.Fatalf("nested Update(custom_root) = %v, want nil", err)
	}
	if _, ok := core.refs["tenants/acme/custom_root"]; !ok {
		t.Fatalf("expected backing key tenants/acme/custom_root, got %v", core.refs)
	}
}

func FuzzPrefixAndIsolation(f *testing.F) {
	stipulate.Covers(f, "REQ-reference-namespace-prefix", "REQ-reference-namespace-isolation")
	f.Add("refs/namespaces/acme", "refs/heads/main", "tenants/other/refs/heads/secret")
	f.Add("tenants/t1/", "HEAD", "refs/heads/outside")
	f.Add("", "HEAD", "HEAD")
	f.Add("/leading", "refs/heads/a", "refs/heads/b")
	f.Add("a/../b", "refs/heads/a", "refs/heads/b")

	f.Fuzz(func(t *testing.T, rawPrefix, refName, outsideRef string) {
		p, err := namespace.NewPrefix(rawPrefix)
		if err != nil {
			if !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("NewPrefix(%q) non-InvalidName error: %v", rawPrefix, err)
			}
			return
		}
		if p.IsZero() || !strings.HasSuffix(p.String(), "/") || strings.HasPrefix(p.String(), "/") {
			t.Fatalf("invalid normalized Prefix(%q) = %q", rawPrefix, p.String())
		}

		nTenant, err := reference.NewName(refName)
		if err != nil {
			return
		}
		nOutside, err := reference.NewName(outsideRef)
		if err != nil || strings.HasPrefix(nOutside.String(), p.String()) {
			return
		}

		ctx := context.Background()
		core := newTestFakeCore(object.SHA1, reference.StoreProperties{})
		idOut := testSHA1ID(0x55)
		idIn := testSHA1ID(0x66)
		core.setRaw(nOutside.String(), reference.SnapshotEntry{Value: reference.MustDirect(idOut)})
		core.setRaw(p.String()+nTenant.String(), reference.SnapshotEntry{Value: reference.MustSymbolic(nOutside)})

		ns := namespace.Wrap(&bindableStore{core: core}, p)
		if _, lErr := ns.Lookup(ctx, nTenant); !errors.Is(lErr, reference.ErrCorrupt) {
			t.Fatalf("escaped symref %q -> %q under %q did not fail with ErrCorrupt: %v", nTenant, nOutside, p, lErr)
		}
		_, _ = ns.Update(ctx, reference.Batch{
			Updates: []reference.Update{{
				Name: nTenant,
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(idIn),
			}},
		})
		if core.refs[nOutside.String()].Value.TargetID() != idOut {
			t.Fatalf("out-of-namespace ref %q modified via tenant %q!", nOutside, p)
		}
	})
}

func TestNamespaceRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(t *rapid.T) {
		tenantA := rapid.StringMatching(`tenants/[a-z]{1,6}`).Draw(t, "tenantA")
		tenantB := rapid.StringMatching(`tenants/[a-z]{1,6}`).Draw(t, "tenantB")
		if tenantA == tenantB {
			tenantB += "-other"
		}
		prefA, err := namespace.NewPrefix(tenantA)
		if err != nil {
			t.Fatalf("NewPrefix(%q): %v", tenantA, err)
		}
		prefB, err := namespace.NewPrefix(tenantB)
		if err != nil {
			t.Fatalf("NewPrefix(%q): %v", tenantB, err)
		}

		core := newTestFakeCore(object.SHA1, reference.StoreProperties{AtomicScope: reference.AtomicWholeStore})
		backing := &bindableStore{core: core}
		nsA := namespace.Wrap(backing, prefA)
		nsB := namespace.Wrap(backing, prefB)

		refName := reference.MustNewName(rapid.SampledFrom([]string{
			"HEAD",
			"refs/heads/main",
			"refs/heads/feature",
			"refs/tags/v1",
		}).Draw(t, "refName"))
		idA := testSHA1ID(0x31)
		idB := testSHA1ID(0x42)

		if err := reference.Apply(ctx, nsA, reference.Update{
			Name: refName,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(idA),
		}); err != nil {
			t.Fatalf("nsA Apply: %v", err)
		}
		if err := reference.Apply(ctx, nsB, reference.Update{
			Name: refName,
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(idB),
		}); err != nil {
			t.Fatalf("nsB Apply: %v", err)
		}

		valA, err := nsA.Lookup(ctx, refName)
		if err != nil || valA.TargetID() != idA {
			t.Fatalf("nsA Lookup(%q) = (%v, %v), want %v", refName, valA, err, idA)
		}
		valB, err := nsB.Lookup(ctx, refName)
		if err != nil || valB.TargetID() != idB {
			t.Fatalf("nsB Lookup(%q) = (%v, %v), want %v", refName, valB, err, idB)
		}
	})
}

type peeledBackingStore struct {
	*bindableStore
	peeled map[string]object.ID
}

func (s *peeledBackingStore) WithValidator(v reference.Validator) reference.Store {
	return &peeledBackingStore{
		bindableStore: s.bindableStore.WithValidator(v).(*bindableStore),
		peeled:        s.peeled,
	}
}

func (s *peeledBackingStore) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.bindableStore.Each(ctx, prefix, func(r reference.Ref) error {
		if id, ok := s.peeled[r.Name]; ok && !r.Broken && r.Value.IsDirect() {
			pv, err := reference.NewDirectPeeled(r.Value.TargetID(), id)
			if err != nil {
				return err
			}
			r.Value = pv
		}
		return fn(r)
	})
}

func TestNamespaceConditionalPeeledScanner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	prefA := namespace.MustNewPrefix("tenants/acme")
	prefB := namespace.MustNewPrefix("tenants/other")

	core := newTestFakeCore(object.SHA1, reference.StoreProperties{AtomicScope: reference.AtomicWholeStore})
	nsPlain := namespace.Wrap(&bindableStore{core: core}, prefA)
	if _, ok := reference.UnwrapAs[reference.PeeledScanner](nsPlain); ok {
		t.Fatal("UnwrapAs[PeeledScanner](nsPlain) = true when backing store lacks PeeledScanner")
	}

	tagID := testSHA1ID(0x71)
	commitID := testSHA1ID(0x72)
	otherID := testSHA1ID(0x73)
	tagName := reference.MustNewName("refs/tags/v1")
	symName := reference.MustNewName("HEAD")

	backing := &peeledBackingStore{
		bindableStore: &bindableStore{core: core},
		peeled: map[string]object.ID{
			prefA.String() + tagName.String(): commitID,
			prefB.String() + tagName.String(): otherID,
		},
	}
	nsA := namespace.Wrap(backing, prefA).(reference.ValidatorBindable).WithValidator(tenantPolicyValidator{})
	nsB := namespace.Wrap(backing, prefB)

	if err := reference.Apply(ctx, nsA,
		reference.Update{Name: tagName, New: reference.SetDirect(tagID)},
		reference.Update{Name: symName, NoDeref: true, New: reference.SetSymbolic(tagName)},
	); err != nil {
		t.Fatalf("seed nsA: %v", err)
	}
	if err := reference.Apply(ctx, nsB, reference.Update{Name: tagName, New: reference.SetDirect(otherID)}); err != nil {
		t.Fatalf("seed nsB: %v", err)
	}

	ps, ok := reference.UnwrapAs[reference.PeeledScanner](nsA)
	if !ok {
		t.Fatal("UnwrapAs[PeeledScanner](nsA) = false")
	}
	var got []reference.Ref
	if err := ps.EachPeeled(ctx, "", func(r reference.Ref) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("EachPeeled: %v", err)
	}
	if len(got) != 2 ||
		got[0].Name != "HEAD" || !got[0].Value.IsSymbolic() || got[0].Value.Target() != tagName ||
		got[1].Name != "refs/tags/v1" || got[1].Value.TargetID() != tagID {
		t.Fatalf("EachPeeled(nsA) = %+v, want [HEAD -> refs/tags/v1, refs/tags/v1]", got)
	}
	if _, hasHeadPeel := got[0].Value.PeeledID(); hasHeadPeel {
		t.Fatalf("symbolic HEAD unexpectedly carried PeeledID: %+v", got[0])
	}
	if pid, hasTagPeel := got[1].Value.PeeledID(); !hasTagPeel || pid != commitID {
		t.Fatalf("EachPeeled(nsA)[1] PeeledID = (%s, %v), want (%s, true)", pid, hasTagPeel, commitID)
	}
}

func TestNamespaceSHA256RoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	idA, err := object.ParseID(object.SHA256, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	idB, err := object.ParseID(object.SHA256, strings.Repeat("2", 64))
	if err != nil {
		t.Fatal(err)
	}
	peeledVal, err := reference.NewDirectPeeled(idA, idB)
	if err != nil {
		t.Fatal(err)
	}

	core := newTestFakeCore(object.SHA256, reference.StoreProperties{AtomicScope: reference.AtomicWholeStore})
	ns := namespace.Wrap(&bindableStore{core: core}, namespace.MustNewPrefix("tenants/sha256"))
	if ns.Format() != object.SHA256 {
		t.Fatalf("ns.Format() = %v, want SHA256", ns.Format())
	}
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	tag := reference.MustNewName("refs/tags/v1")
	if err := reference.Apply(ctx, ns,
		reference.Update{Name: main, New: reference.SetDirect(idA)},
		reference.Update{Name: tag, New: reference.SetValue(peeledVal)},
		reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
	); err != nil {
		t.Fatalf("SHA256 Apply: %v", err)
	}
	if err := reference.Apply(ctx, ns,
		reference.Update{Name: head, Old: reference.ExpectID(idA), New: reference.SetDirect(idB)},
	); err != nil {
		t.Fatalf("SHA256 deref Apply: %v", err)
	}
	got, err := ns.Lookup(ctx, main)
	if err != nil || got.TargetID() != idB {
		t.Fatalf("SHA256 Lookup(main) = (%v, %v), want %s", got, err, idB)
	}
}
