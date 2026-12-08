package partition_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
)

func TestPartitionNewAccessorsLookupEachAndStoreRegions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from partition.New(nil, ...)")
			}
		}()
		_ = partition.New(nil, partition.Options{})
	}()

	priv := newMemLeaf(object.SHA1)
	shrd := newMemLeaf(object.SHA1)

	// Nil Private is unpartitioned without requiring PrivateNames,
	// and nil ValidatorFunc behaves as unset.
	var nilValidator reference.ValidatorFunc
	unpart := partition.New(shrd, partition.Options{
		Validator: nilValidator,
	})
	if upPriv, upShrd := unpart.Partitions(); upPriv != nil || upShrd == nil {
		t.Fatalf("nil Private Partitions() = (%v, %v), want (nil, non-nil)", upPriv, upShrd)
	}
	if unpart.Validator() != nil {
		t.Fatalf("nil ValidatorFunc Validator() = %#v, want nil", unpart.Validator())
	}

	// Non-nil Private with nil pattern.Func PrivateNames panics.
	var nilMatcher pattern.Func
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from non-nil Private with nil PrivateNames")
			}
		}()
		_ = partition.New(shrd, partition.Options{
			Private:      priv,
			PrivateNames: nilMatcher,
		})
	}()

	s := partition.New(shrd, partition.Options{
		Private:      priv,
		PrivateNames: pattern.Func(func(raw string) bool { return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/") }),
	})
	gotPriv, gotShrd := s.Partitions()
	if gotPriv == nil || gotShrd == nil {
		t.Fatalf("Partitions() returned nil")
	}
	if !s.IsPrivate(reference.MustNewName("HEAD")) || s.IsPrivate(reference.MustNewName("refs/heads/main")) {
		t.Fatalf("unexpected IsPrivate classification")
	}
	if s.Format() != object.SHA1 || !s.StoreIdentity().IsSet() || len(s.StoreRegions()) != 2 {
		t.Fatalf("unexpected Format/StoreIdentity/StoreRegions")
	}
	if s.RawStore() == nil || s.WithValidator(nil) == nil {
		t.Fatalf("unexpected RawStore/WithValidator")
	}
	if gotProps, ok := reference.PropertiesOf(s); !ok || gotProps.AtomicScope != reference.AtomicPerStack {
		t.Fatalf("PropertiesOf(s) = (%+v, %v), want AtomicPerStack", gotProps, ok)
	}

	idA := mustID(t, object.SHA1, 'a')
	idB := mustID(t, object.SHA1, 'b')
	if err := reference.Apply(ctx, s,
		reference.Update{Name: reference.MustNewName("HEAD"), New: reference.SetDirect(idA)},
		reference.Update{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(idB)},
	); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	val, err := s.Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || val.TargetID() != idA {
		t.Fatalf("Lookup(HEAD) = (%v, %v)", val, err)
	}
	var names []string
	if err := s.Each(ctx, "", func(r reference.Ref) error {
		names = append(names, r.Name)
		return nil
	}); err != nil || len(names) != 2 {
		t.Fatalf("Each = (%v, %v)", names, err)
	}
}

func TestPartitionNonBindableValidatorEnforcement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	foo := reference.MustNewName("FOO")
	privBad := reference.MustNewName("PRIVATE_BAD")
	ident := object.Identity{Name: "Test", Email: "t@e", When: object.RecordedTime{Seconds: 100}}

	denyCustom := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		switch req.Op {
		case reference.ValidateOpLookup, reference.ValidateOpHistory, reference.ValidateOpUpdateOperand:
			n := req.OriginalName.String()
			if n != "HEAD" && !strings.HasPrefix(n, "refs/") {
				return &reference.InvalidNameError{Name: n, Reason: "denied"}
			}
		}
		return nil
	})

	for _, partitioned := range []bool{false, true} {
		shrd := newNonBindablePartitionLeaf(object.SHA1, reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete})
		_ = reference.Apply(ctx, shrd,
			reference.Update{Name: main, New: reference.SetDirect(c1)},
			reference.Update{Name: foo, New: reference.SetDirect(c1)},
		)
		_ = shrd.AppendHistory(ctx, reflog.AppendRequest{Name: main, NewID: c1, Committer: ident, Message: "m"})
		_ = shrd.AppendHistory(ctx, reflog.AppendRequest{Name: foo, NewID: c1, Committer: ident, Message: "f"})

		var opts partition.Options
		if partitioned {
			priv := newNonBindablePartitionLeaf(object.SHA1, reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete})
			_ = reference.Apply(ctx, priv,
				reference.Update{Name: head, New: reference.SetDirect(c1)},
				reference.Update{Name: privBad, New: reference.SetDirect(c1)},
			)
			_ = priv.AppendHistory(ctx, reflog.AppendRequest{Name: head, NewID: c1, Committer: ident, Message: "h"})
			_ = priv.AppendHistory(ctx, reflog.AppendRequest{Name: privBad, NewID: c1, Committer: ident, Message: "pb"})
			opts.Private = priv
			opts.PrivateNames = pattern.Func(func(raw string) bool { return raw == "HEAD" || raw == "PRIVATE_BAD" })
		}

		s := partition.New(shrd, opts).WithValidator(denyCustom)
		if _, err := s.Lookup(ctx, foo); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("partitioned=%v Lookup(FOO) = %v, want ErrInvalidName", partitioned, err)
		}
		if _, err := s.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: foo, New: reference.SetDirect(c1)}},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("partitioned=%v Update(FOO) = %v, want ErrInvalidName", partitioned, err)
		}
		var brokenNames []string
		if err := s.Each(ctx, "", func(r reference.Ref) error {
			if r.Broken {
				brokenNames = append(brokenNames, r.Name)
			}
			return nil
		}); err != nil {
			t.Fatalf("partitioned=%v Each: %v", partitioned, err)
		}
		if !slices.Contains(brokenNames, "FOO") || (partitioned && !slices.Contains(brokenNames, "PRIVATE_BAD")) {
			t.Fatalf("partitioned=%v Each brokenNames = %v", partitioned, brokenNames)
		}
		oi, ok := reference.UnwrapAs[reference.ObjectIndexReader](s)
		if !ok {
			t.Fatalf("partitioned=%v missing ObjectIndexReader", partitioned)
		}
		idxNames, err := oi.RefsForObject(ctx, c1)
		if err != nil || slices.Contains(idxNames, foo) || slices.Contains(idxNames, privBad) {
			t.Fatalf("partitioned=%v RefsForObject = (%v, %v), leaked invalid names", partitioned, idxNames, err)
		}
		ls, ok := reference.UnwrapAs[reflog.Store](s)
		if !ok {
			t.Fatalf("partitioned=%v missing reflog.Store", partitioned)
		}
		if _, err := ls.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{Name: foo, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "x"})}},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("partitioned=%v UpdateWithLog(FOO) = %v, want ErrInvalidName", partitioned, err)
		}
		if _, err := ls.History(ctx, foo); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("partitioned=%v History(FOO) = %v, want ErrInvalidName", partitioned, err)
		}
		if _, err := ls.HasHistory(ctx, foo); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("partitioned=%v HasHistory(FOO) = %v, want ErrInvalidName", partitioned, err)
		}
		hNames, err := ls.HistoryNames(ctx)
		if err != nil || slices.Contains(hNames, foo) || slices.Contains(hNames, privBad) {
			t.Fatalf("partitioned=%v HistoryNames = (%v, %v), leaked invalid names", partitioned, hNames, err)
		}
		if err := ls.AppendHistory(ctx, reflog.AppendRequest{Name: foo, NewID: c1, Committer: ident, Message: "x"}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("partitioned=%v AppendHistory(FOO) = %v, want ErrInvalidName", partitioned, err)
		}
		if err := ls.ImportHistory(ctx, foo, nil); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("partitioned=%v ImportHistory(FOO) = %v, want ErrInvalidName", partitioned, err)
		}
		if _, err := ls.DeleteHistory(ctx, reflog.DeleteRequest{Name: foo, RemoveAll: true}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("partitioned=%v DeleteHistory(FOO) = %v, want ErrInvalidName", partitioned, err)
		}
		if _, err := ls.TransferHistory(ctx, reflog.TransferRequest{Source: main, Destination: foo, Committer: ident}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("partitioned=%v TransferHistory(main -> FOO) = %v, want ErrInvalidName", partitioned, err)
		}
	}
}

func TestPartitionNonBindableHistoryDomainAndScrubbing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	dst := reference.MustNewName("refs/heads/dst")
	badSrc := reference.MustNewName("refs/heads/badsrc")
	badDst := reference.MustNewName("refs/heads/baddst")
	foo := reference.MustNewName("FOO")
	ident := object.Identity{Name: "Test", Email: "t@e", When: object.RecordedTime{Seconds: 100}}

	denyStoredFoo := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		switch req.Op {
		case reference.ValidateOpLookup, reference.ValidateOpHistory, reference.ValidateOpUpdateOperand:
			n := req.OriginalName.String()
			if n != "HEAD" && !strings.HasPrefix(n, "refs/") {
				return &reference.InvalidNameError{Name: n, Reason: "denied"}
			}
		case reference.ValidateOpStoredTarget:
			if !strings.HasPrefix(req.StoredTarget, "refs/") {
				return &reference.InvalidNameError{Name: req.StoredTarget, Reason: "stored target must start with refs/"}
			}
		}
		return nil
	})

	type mode struct {
		name        string
		partitioned bool
		withHook    bool
	}
	for _, m := range []mode{
		{name: "unpartitioned", partitioned: false, withHook: false},
		{name: "partitioned-generic", partitioned: true, withHook: false},
		{name: "partitioned-hook", partitioned: true, withHook: true},
	} {
		shrd := newNonBindablePartitionLeaf(object.SHA1, reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete})
		_ = reference.Apply(ctx, shrd,
			reference.Update{Name: main, New: reference.SetDirect(c1)},
			reference.Update{Name: badSrc, NoDeref: true, New: reference.SetSymbolic(foo)},
			reference.Update{Name: badDst, NoDeref: true, New: reference.SetSymbolic(foo)},
		)
		_ = shrd.AppendHistory(ctx, reflog.AppendRequest{Name: main, NewID: c1, Committer: ident, Message: "m"})

		var opts partition.Options
		if m.partitioned {
			priv := newNonBindablePartitionLeaf(object.SHA1, reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete})
			_ = reference.Apply(ctx, priv,
				reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(foo)},
			)
			_ = priv.AppendHistory(ctx, reflog.AppendRequest{Name: head, NewID: c1, Committer: ident, Message: "h"})
			opts.Private = priv
			opts.PrivateNames = pattern.Func(func(raw string) bool { return raw == "HEAD" })
			if m.withHook {
				opts.TransferHook = func(ctx context.Context, _, shared reference.Store, _ func(string) bool, req reflog.TransferRequest) (reflog.Result, error) {
					tr, _ := reference.UnwrapAs[reflog.Transferrer](shared)
					return tr.TransferHistory(ctx, req)
				}
			}
		} else {
			_ = reference.Apply(ctx, shrd,
				reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(foo)},
			)
			_ = shrd.AppendHistory(ctx, reflog.AppendRequest{Name: head, NewID: c1, Committer: ident, Message: "h"})
		}

		s := partition.New(shrd, opts).WithValidator(denyStoredFoo)
		ls, ok := reference.UnwrapAs[reflog.Store](s)
		if !ok {
			t.Fatalf("%s: missing reflog.Store", m.name)
		}

		// DeleteHistory with ExpectedRef on HEAD -> Symbolic("FOO") must return ErrCorrupt, not WrongOldValueError.
		expC1 := reference.ExpectID(c1)
		if _, err := ls.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:        head,
			RemoveAll:   true,
			ExpectedRef: expC1,
		}); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("%s: DeleteHistory(HEAD -> FOO, ExpectedRef) = %v, want ErrCorrupt", m.name, err)
		}
		delRes, err := ls.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      head,
			RemoveAll: true,
		})
		if err != nil {
			t.Fatalf("%s: DeleteHistory(HEAD, RemoveAll) = %v", m.name, err)
		}
		if delRes.HadSourceRef || delRes.HasSourceRef || !delRes.OldSourceRef.IsZero() || !delRes.NewSourceRef.IsZero() {
			t.Fatalf("%s: DeleteHistory leaked forbidden stored Value: %+v", m.name, delRes)
		}

		// TransferHistory from badSrc -> Symbolic("FOO") must return ErrCorrupt (not InvalidHistoryOpError leaking FOO).
		if _, err := ls.TransferHistory(ctx, reflog.TransferRequest{
			Source:      badSrc,
			Destination: dst,
			Committer:   ident,
		}); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("%s: TransferHistory(badSrc -> dst) = %v, want ErrCorrupt", m.name, err)
		}
		// TransferHistory to badDst -> Symbolic("FOO") with OldDestination=c1 must return ErrCorrupt.
		if _, err := ls.TransferHistory(ctx, reflog.TransferRequest{
			Source:         main,
			Destination:    badDst,
			OldDestination: reference.ExpectID(c1),
			Committer:      ident,
		}); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("%s: TransferHistory(main -> badDst, OldDestination=c1) = %v, want ErrCorrupt", m.name, err)
		}
		// TransferHistory to badDst -> Symbolic("FOO") with OldDestination=ExpectNoRef must scrub AlreadyExistsError.Found.
		_, aeErr := ls.TransferHistory(ctx, reflog.TransferRequest{
			Source:         main,
			Destination:    badDst,
			OldDestination: reference.ExpectNoRef(),
			Committer:      ident,
		})
		var ae *reference.AlreadyExistsError
		if !errors.As(aeErr, &ae) || !ae.Found.IsZero() {
			t.Fatalf("%s: TransferHistory(main -> badDst, ExpectNoRef) = (%v, %+v), want AlreadyExistsError with zero Found", m.name, aeErr, ae)
		}
	}
}

func TestPartitionConditionalPropertyReporter(t *testing.T) {
	t.Parallel()
	isPriv := pattern.Func(func(raw string) bool { return raw == "HEAD" })

	// 1. Minimal store(s) without PropertyReporter: PropertiesOf returns (_, false).
	singleMinimal := partition.New(newMinimalNoPropsLeaf(object.SHA1), partition.Options{})
	if props, ok := reference.PropertiesOf(singleMinimal); ok {
		t.Fatalf("PropertiesOf(singleMinimal) = (%+v, true), want false", props)
	}

	dualMinimal := partition.New(newMinimalNoPropsLeaf(object.SHA1), partition.Options{
		Private:      newMinimalNoPropsLeaf(object.SHA1),
		PrivateNames: isPriv,
	})
	if props, ok := reference.PropertiesOf(dualMinimal); ok {
		t.Fatalf("PropertiesOf(dualMinimal) = (%+v, true), want false", props)
	}

	// Asymmetric: private has PropertyReporter, shared does not -> false.
	asym := partition.New(newMinimalNoPropsLeaf(object.SHA1), partition.Options{
		Private:      newMemLeaf(object.SHA1),
		PrivateNames: isPriv,
	})
	if props, ok := reference.PropertiesOf(asym); ok {
		t.Fatalf("PropertiesOf(asymmetric) = (%+v, true), want false", props)
	}

	// 2. Explicit Options.Properties override exposes PropertyReporter even over minimal stores.
	override := reference.StoreProperties{
		AtomicScope:           reference.AtomicPerRef,
		CaseConflictsPossible: true,
	}
	withOverride := partition.New(newMinimalNoPropsLeaf(object.SHA1), partition.Options{
		Private:      newMinimalNoPropsLeaf(object.SHA1),
		PrivateNames: isPriv,
		Properties:   opt.Of(override),
	})
	if props, ok := reference.PropertiesOf(withOverride); !ok || props.AtomicScope != reference.AtomicPerRef || !props.CaseConflictsPossible {
		t.Fatalf("PropertiesOf(withOverride) = (%+v, %v), want (%+v, true)", props, ok, override)
	}

	// 3. Single and dual partitions whose underlying stores implement PropertyReporter expose merged properties.
	singleWithProps := partition.New(newMemLeaf(object.SHA1), partition.Options{
		PrivateNames:   isPriv,
		QualifyPrivate: func(raw string) string { return "wt/" + raw },
	})
	if props, ok := reference.PropertiesOf(singleWithProps); !ok || props.AtomicScope != reference.AtomicWholeStore || !props.ScanSnapshot || len(props.RefusedTransitions) != 0 {
		t.Fatalf("PropertiesOf(singleWithProps) = (%+v, %v)", props, ok)
	}
	// PrivateNames is retained even when Private == nil so OpenPeer callers can reuse it.
	if singleWithProps.PrivateNames() == nil || !singleWithProps.PrivateNames().Match("HEAD") || singleWithProps.PrivateNames().Match("refs/heads/main") {
		t.Fatalf("PrivateNames() not retained on unpartitioned store: %v", singleWithProps.PrivateNames())
	}

	dualWhole := partition.New(newMemLeaf(object.SHA1), partition.Options{
		Private:      newMemLeaf(object.SHA1),
		PrivateNames: isPriv,
	})
	dualProps, ok := reference.PropertiesOf(dualWhole)
	if !ok || dualProps.AtomicScope != reference.AtomicPerStack || dualProps.ScanSnapshot ||
		!slices.Equal(dualProps.RefusedTransitions, []reference.RefusedTransition{reference.TransitionCrossStackSwap}) {
		t.Fatalf("PropertiesOf(dualWhole) = (%+v, %v), want AtomicPerStack + ScanSnapshot=false + [TransitionCrossStackSwap]", dualProps, ok)
	}
}

func TestPartitionPhysicalViewSpecAndPeerCoordinatorRebinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	isPriv := pattern.Func(func(raw string) bool { return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/") })

	// 1. PhysicalViewSpec on unpartitioned and partitioned Store (default "<shared>" and custom labels).
	sharedStore := newMemLeaf(object.SHA1)
	privStore := newMemLeaf(object.SHA1)

	unpart := partition.New(sharedStore, partition.Options{
		PrivateNames: isPriv,
	})
	unpartSpec := unpart.PhysicalViewSpec()
	if unpartSpec.Private != nil || unpartSpec.Shared != sharedStore || unpartSpec.SharedUnexamined != "" {
		t.Fatalf("unpartitioned PhysicalViewSpec = %+v", unpartSpec)
	}

	partDefault := partition.New(sharedStore, partition.Options{
		Private:      privStore,
		PrivateNames: isPriv,
	})
	defSpec := partDefault.PhysicalViewSpec()
	if defSpec.Private != privStore || defSpec.Shared != sharedStore || defSpec.SharedUnexamined != "<shared>" {
		t.Fatalf("default partitioned PhysicalViewSpec = %+v", defSpec)
	}

	partCustom := partition.New(sharedStore, partition.Options{
		Private:           privStore,
		PrivateNames:      isPriv,
		QualifyPrivate:    func(raw string) string { return "worktrees/wt1/" + raw },
		PrivateStackLabel: "worktrees/wt1/reftable",
		SharedUnexamined:  "reftable/<merged-refs>",
	})
	custSpec := partCustom.PhysicalViewSpec()
	if custSpec.Private != privStore || custSpec.Shared != sharedStore ||
		custSpec.PrivateStackLabel != "worktrees/wt1/reftable" ||
		custSpec.SharedUnexamined != "reftable/<merged-refs>" ||
		custSpec.QualifyPrivate("HEAD") != "worktrees/wt1/HEAD" {
		t.Fatalf("custom partitioned PhysicalViewSpec = %+v", custSpec)
	}

	// BindValidator and RawStore propagate Validator onto Shared and Private in PhysicalViewSpec.
	val := reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return nil })
	bound := partCustom.BindValidator(val)
	if bound.Validator() == nil {
		t.Fatal("BindValidator did not set Validator()")
	}
	if boundPhys, ok := bound.PhysicalViewSpec().Shared.(*memLeafStore); !ok || boundPhys.Validator() == nil {
		t.Fatalf("BindValidator did not propagate validator to Shared: %+v", bound.PhysicalViewSpec().Shared)
	}
	rawView := bound.RawStore().(*partition.Store)
	if rawView.Validator() != nil {
		t.Fatal("RawStore did not clear Validator()")
	}
	if rawPhys, ok := rawView.PhysicalViewSpec().Shared.(*memLeafStore); !ok || rawPhys.Validator() != nil {
		t.Fatalf("RawStore did not clear validator on Shared: %+v", rawView.PhysicalViewSpec().Shared)
	}

	// 2. PeerCoordinator symmetric peer linking across New, BindValidator, and RawStore,
	// plus OverlayBatch, OverlayBatchWithLog, and OverlayTransfer dispatch.
	calls := &peerCoordCallCounts{}
	pcPriv := newPeerCoordLeaf(object.SHA1, calls, reflog.Properties{MaxEntryBytes: 1024})
	pcShared := newPeerCoordLeaf(object.SHA1, calls, reflog.Properties{MaxEntryBytes: 2048})
	pcPart := partition.New(pcShared, partition.Options{
		Private:      pcPriv,
		PrivateNames: isPriv,
	})
	assertPeersLinked := func(label string, st *partition.Store) {
		t.Helper()
		p, s := st.Partitions()
		pl := p.(*peerCoordLeaf)
		sl := s.(*peerCoordLeaf)
		if pl.peer != sl || sl.peer != pl {
			t.Fatalf("%s: expected symmetric peer pointers (pl.peer=%p vs sl=%p, sl.peer=%p vs pl=%p)", label, pl.peer, sl, sl.peer, pl)
		}
	}
	assertPeersLinked("New", pcPart)
	pcBound := pcPart.BindValidator(val)
	assertPeersLinked("BindValidator", pcBound)
	pcRaw := pcBound.RawStore().(*partition.Store)
	assertPeersLinked("RawStore", pcRaw)
	if calls.bindCalls != 3 {
		t.Fatalf("BindPeers call count = %d, want 3 (New + BindValidator + RawStore)", calls.bindCalls)
	}

	// PeerCoordinator advertises BatchUpdater and Transferrer even without Reader/Appender on leaves!
	bu, ok := reference.UnwrapAs[reflog.BatchUpdater](pcPart)
	if !ok {
		t.Fatal("expected PeerCoordinator partition to advertise reflog.BatchUpdater")
	}
	tr, ok := reference.UnwrapAs[reflog.Transferrer](pcPart)
	if !ok {
		t.Fatal("expected PeerCoordinator partition to advertise reflog.Transferrer")
	}

	id1 := mustID(t, object.SHA1, '1')
	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	wtA := reference.MustNewName("refs/worktree/a")
	if _, err := pcPart.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: head, New: reference.SetDirect(id1)},
			{Name: main, New: reference.SetDirect(id1)},
		},
	}); err != nil {
		t.Fatalf("PeerCoordinator Update: %v", err)
	}
	if _, err := bu.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{Name: wtA, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("PeerCoordinator UpdateWithLog: %v", err)
	}
	if _, err := tr.TransferHistory(ctx, reflog.TransferRequest{
		Source:      wtA,
		Destination: reference.MustNewName("refs/heads/moved"),
	}); err != nil {
		t.Fatalf("PeerCoordinator TransferHistory: %v", err)
	}
	if calls.batchCalls != 2 || calls.batchLogCalls != 1 || calls.transferCalls != 1 || calls.lastPropsMaxLen != 1024 {
		t.Fatalf("unexpected PeerCoordinator call counts: %+v", *calls)
	}

	// Same StoreIdentity refuses peer binding cleanly.
	sameLeaf := newPeerCoordLeaf(object.SHA1, nil, reflog.Properties{})
	samePart := partition.New(sameLeaf, partition.Options{
		Private:      sameLeaf,
		PrivateNames: isPriv,
	})
	sp, _ := samePart.Partitions()
	if sp.(*peerCoordLeaf).peer != nil {
		t.Fatal("BindPeers should not pair identical underlying stores")
	}
}

type uncomparablePartitionChild struct {
	base reference.Store
	v    any
}

func (s uncomparablePartitionChild) Format() object.Format { return s.base.Format() }
func (s uncomparablePartitionChild) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return s.base.Lookup(ctx, n)
}
func (s uncomparablePartitionChild) Each(ctx context.Context, p string, fn func(reference.Ref) error) error {
	return s.base.Each(ctx, p, fn)
}
func (s uncomparablePartitionChild) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.base.Update(ctx, b)
}

func TestUncomparableChildPartitionsPreserveDistinctSlotAndRegionIdentities(t *testing.T) {
	t.Parallel()

	isPriv := pattern.Func(func(raw string) bool {
		return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/")
	})
	val := reference.ValidatorFunc(func(_ context.Context, _ reference.ValidationRequest) error {
		return nil
	})
	var nilValFunc reference.ValidatorFunc

	sharedComp := newMemLeaf(object.SHA1)
	uncompPriv1 := uncomparablePartitionChild{base: newMemLeaf(object.SHA1), v: []int{1}}
	uncompPriv2 := uncomparablePartitionChild{base: newMemLeaf(object.SHA1), v: []int{2}}

	p1 := partition.New(sharedComp, partition.Options{
		Private:      uncompPriv1,
		PrivateNames: isPriv,
		Validator:    nilValFunc,
	})
	if p1.Validator() != nil {
		t.Fatal("expected nil ValidatorFunc on Options to normalize to nil")
	}
	p2 := partition.New(sharedComp, partition.Options{
		Private:      uncompPriv2,
		PrivateNames: isPriv,
	})

	headSlot1 := p1.ResolveSlotIdentity("HEAD")
	headSlot2 := p2.ResolveSlotIdentity("HEAD")
	if !headSlot1.Store.IsSet() || !headSlot2.Store.IsSet() {
		t.Fatalf("expected non-zero fallback StoreIDs for uncomparable private stores, got (%v, %v)", headSlot1, headSlot2)
	}
	if headSlot1 == headSlot2 {
		t.Fatalf("distinct uncomparable private partitions collided on HEAD slot %v", headSlot1)
	}
	if p1.ResolveSlotIdentity("refs/heads/main") != p2.ResolveSlotIdentity("refs/heads/main") {
		t.Fatal("expected shared partition slots to match across p1 and p2")
	}

	// Fallback IDs remain stable across BindValidator and RawStore.
	p1Bound := p1.BindValidator(val)
	if reference.ResolveSlotIdentity(p1Bound, "HEAD") != headSlot1 {
		t.Fatal("BindValidator altered private fallback SlotIdentity")
	}
	if p1Bound.BindValidator(nilValFunc).Validator() != nil {
		t.Fatal("BindValidator(nil ValidatorFunc) did not clear validator")
	}
	if reference.ResolveSlotIdentity(p1Bound.RawStore(), "HEAD") != headSlot1 {
		t.Fatal("RawStore altered private fallback SlotIdentity")
	}

	// Uncomparable shared store paired with comparable private store retains BOTH regions
	// and separates private vs shared fallback StoreIDs when both are uncomparable.
	uncompShared := uncomparablePartitionChild{base: newMemLeaf(object.SHA1), v: []int{3}}
	compPriv := newMemLeaf(object.SHA1)
	pMixed := partition.New(uncompShared, partition.Options{
		Private:      compPriv,
		PrivateNames: isPriv,
	})
	regs := pMixed.StoreRegions()
	if len(regs) != 2 || !regs[0].Store.IsSet() || !regs[1].Store.IsSet() || regs[0].Store == regs[1].Store {
		t.Fatalf("StoreRegions(pMixed) = %+v, want 2 distinct set StoreIDs", regs)
	}
	if !reference.SameUnderlyingStore(pMixed, pMixed.RawStore()) {
		t.Fatal("SameUnderlyingStore(pMixed, pMixed.RawStore()) = false")
	}
	if gotSharedSlot := pMixed.ResolveSlotIdentity("refs/heads/main"); gotSharedSlot.Store != regs[1].Store {
		t.Fatalf("ResolveSlotIdentity(shared) Store = %v, want %v", gotSharedSlot.Store, regs[1].Store)
	}

	pBothUncomp := partition.New(uncompShared, partition.Options{
		Private:      uncompPriv1,
		PrivateNames: isPriv,
	})
	if pBothUncomp.ResolveSlotIdentity("HEAD").Store == pBothUncomp.ResolveSlotIdentity("refs/heads/main").Store {
		t.Fatal("expected distinct privFallbackID and sharedFallbackID when both children are uncomparable")
	}
}

func TestCombineNamePredicatesRouteOverlayTransferAndSHA256(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	head := reference.MustNewName("HEAD")
	orig := reference.MustNewName("ORIG_HEAD")
	main := reference.MustNewName("refs/heads/main")
	dev := reference.MustNewName("refs/heads/dev")

	if partition.CombineNamePredicates(nil, nil) != nil {
		t.Fatal("CombineNamePredicates(nil, nil) != nil")
	}
	isHeadName := func(n reference.Name) bool { return n == head }
	isOrigName := func(n reference.Name) bool { return n == orig }
	if f := partition.CombineNamePredicates(isHeadName, nil); !f(head) || f(orig) {
		t.Fatal("CombineNamePredicates(isHeadName, nil) mismatch")
	}
	if f := partition.CombineNamePredicates(nil, isOrigName); !f(orig) || f(head) {
		t.Fatal("CombineNamePredicates(nil, isOrigName) mismatch")
	}
	bothNames := partition.CombineNamePredicates(isHeadName, isOrigName)
	if !bothNames(head) || !bothNames(orig) || bothNames(main) {
		t.Fatal("CombineNamePredicates(isHeadName, isOrigName) mismatch")
	}

	isHeadRaw := func(s string) bool { return s == "HEAD" }
	bothRaw := func(s string) bool { return s == "HEAD" || s == "ORIG_HEAD" }

	// Private -> private routes Source/Dest/Symref to priv and OtherView to shared.
	rPriv := partition.RouteOverlayTransfer("priv", "shared", bothRaw, reflog.Properties{RetargetSymref: head}, reflog.TransferRequest{
		Source: head, Destination: orig,
	})
	if rPriv != (partition.OverlayTransferRoute[string]{
		SourceOwner: "priv",
		DestOwner:   "priv",
		SymrefOwner: "priv",
		OtherView:   "shared",
	}) {
		t.Fatalf("RouteOverlayTransfer(priv->priv) = %+v", rPriv)
	}

	// Shared -> shared with private RetargetSymref sets SymrefOwner="priv" and OtherView="priv".
	rSharedWithPrivSym := partition.RouteOverlayTransfer("priv", "shared", bothRaw, reflog.Properties{RetargetSymref: head}, reflog.TransferRequest{
		Source: main, Destination: dev,
	})
	if rSharedWithPrivSym != (partition.OverlayTransferRoute[string]{
		SourceOwner: "shared",
		DestOwner:   "shared",
		SymrefOwner: "priv",
		OtherView:   "priv",
	}) {
		t.Fatalf("RouteOverlayTransfer(shared->shared with priv symref) = %+v", rSharedWithPrivSym)
	}

	// Cross-partition (priv -> shared) leaves OtherView zero, unless privBrick == sharedBrick.
	rCross := partition.RouteOverlayTransfer("priv", "shared", bothRaw, reflog.Properties{}, reflog.TransferRequest{
		Source: head, Destination: main,
	})
	if rCross != (partition.OverlayTransferRoute[string]{
		SourceOwner: "priv",
		DestOwner:   "shared",
		SymrefOwner: "shared",
		OtherView:   "",
	}) {
		t.Fatalf("RouteOverlayTransfer(priv->shared) = %+v", rCross)
	}

	// Shared -> shared with disabled RetargetSymref routes SymrefOwner to shared.
	rSharedDisabledSym := partition.RouteOverlayTransfer("priv", "shared", bothRaw, reflog.Properties{RetargetSymref: head}, reflog.TransferRequest{
		Source: main, Destination: dev, RetargetSymref: opt.Of(reference.Name{}),
	})
	if rSharedDisabledSym != (partition.OverlayTransferRoute[string]{
		SourceOwner: "shared",
		DestOwner:   "shared",
		SymrefOwner: "shared",
		OtherView:   "priv",
	}) {
		t.Fatalf("RouteOverlayTransfer(shared->shared disabled symref) = %+v", rSharedDisabledSym)
	}

	// Full SHA-256 partition round-trip across private + shared stores with reflog history.
	id256A, err := object.ParseID(object.SHA256, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	id256B, err := object.ParseID(object.SHA256, strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{Name: "SHA256", Email: "sha256@example.com", When: object.RecordedTime{Seconds: 1700000500}}
	p256 := partition.New(
		reflog.Attach(newMemLeaf(object.SHA256), newStubReflogBackend(reflog.Properties{})),
		partition.Options{
			Private:          reflog.Attach(newMemLeaf(object.SHA256), newStubReflogBackend(reflog.Properties{})),
			PrivateNames:     pattern.Func(isHeadRaw),
			ReflogProperties: opt.Of(reflog.Properties{TrackedSymref: head, RetargetSymref: head}),
		},
	)
	if p256.Format() != object.SHA256 {
		t.Fatalf("p256.Format() = %v, want SHA256", p256.Format())
	}
	ls256, ok := reference.UnwrapAs[reflog.Store](p256)
	if !ok {
		t.Fatal("missing reflog.Store on SHA256 partition")
	}
	if _, err := ls256.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
			{Name: main, New: reference.SetDirect(id256A), Log: opt.Of(reflog.Input{Committer: ident, Message: "init-256"})},
		},
	}); err != nil {
		t.Fatalf("SHA256 initial seed: %v", err)
	}
	if _, err := ls256.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: head, Old: reference.ExpectID(id256A), New: reference.SetDirect(id256B), Log: opt.Of(reflog.Input{Committer: ident, Message: "advance-256"})},
		},
	}); err != nil {
		t.Fatalf("SHA256 deref update: %v", err)
	}
	valMain, err := p256.Lookup(ctx, main)
	if err != nil || valMain.TargetID() != id256B {
		t.Fatalf("SHA256 Lookup(main) = (%v, %v), want %s", valMain, err, id256B)
	}
	headHist, err := ls256.History(ctx, head)
	if err != nil || len(headHist) != 1 || headHist[0].OldID != id256A || headHist[0].NewID != id256B {
		t.Fatalf("SHA256 History(HEAD) = (%+v, %v)", headHist, err)
	}
}
