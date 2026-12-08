package refmem

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
)

// InjectBrokenPureForTest inserts a broken reference entry into p for test suites.
func InjectBrokenPureForTest(p *PureStore, rawName, detail string, rawBytes []byte) {
	p.injectBroken(rawName, detail, rawBytes)
}

// InjectBrokenForTest inserts a broken reference entry into s for test suites.
func InjectBrokenForTest(s *Store, rawName, detail string, rawBytes []byte) {
	s.injectBroken(rawName, detail, rawBytes)
}

type customAuditRecord struct {
	Actor     string
	Operation string
	RefName   string
	OldID     string
	NewID     string
}

type customAuditSQLStore struct {
	*PureStore
	actor string
	mu    sync.Mutex
	audit []customAuditRecord
}

func (s *customAuditSQLStore) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	res, err := s.PureStore.Update(ctx, b)
	if err != nil {
		return res, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range res.Outcomes {
		if !u.Applied {
			continue
		}
		var oldID, newID string
		if u.HasFound && u.Found.IsDirect() {
			oldID = u.Found.TargetID().String()
		}
		if u.Update.New.Kind() == reference.UpdateSet && u.Update.New.Value().IsDirect() {
			newID = u.Update.New.Value().TargetID().String()
		}
		s.audit = append(s.audit, customAuditRecord{
			Actor:     s.actor,
			Operation: "UPDATE",
			RefName:   u.Target.String(),
			OldID:     oldID,
			NewID:     newID,
		})
	}
	return res, nil
}

func pureOID(t *testing.T, format object.Format, hexChar byte) object.ID {
	t.Helper()
	id, err := object.ParseID(format, strings.Repeat(string(hexChar), format.HexSize()))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	return id
}

func pureIdent(sec int64) object.Identity {
	return object.Identity{
		Name:  "Ref Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 120},
	}
}

func TestPureStoreAndCustomAuditSQLStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := pureOID(t, object.SHA1, '1')
	c2 := pureOID(t, object.SHA1, '2')

	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	trunk := reference.MustNewName("refs/heads/trunk")
	copyBranch := reference.MustNewName("refs/heads/copy")

	basePure, err := NewPure(object.SHA1, Options{
		RetargetSymref: head,
	})
	if err != nil {
		t.Fatalf("NewPure: %v", err)
	}
	sqlStore := &customAuditSQLStore{
		PureStore: basePure,
		actor:     "svc-ci-bot",
	}

	// Verify zero reflog capabilities on sqlStore.
	if _, ok := reference.UnwrapAs[reflog.Reader](sqlStore); ok {
		t.Fatal("customAuditSQLStore should not implement reflog.Reader")
	}

	// Partition decorator and namespace decorator over pure store.
	wtStore, storeErr := NewPure(object.SHA1, DefaultOptions())
	if storeErr != nil {
		t.Fatalf("NewPure: %v", storeErr)
	}
	partStore := partition.New(sqlStore, partition.Options{
		Private: wtStore,
		PrivateNames: pattern.Func(func(raw string) bool {
			return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/")
		}),
	})

	if err := reference.Apply(ctx, partStore,
		reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
		reference.Update{Name: main, New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatalf("Apply initial: %v", err)
	}

	resolved, err := reference.Resolve(ctx, partStore, head)
	if err != nil || resolved.ID != c1 {
		t.Fatalf("Resolve(HEAD) = (%+v, %v), want %s", resolved, err, c1)
	}

	// Also seed HEAD on sqlStore directly to verify pure Rename retargeting on sqlStore.
	if err := reference.Apply(ctx, sqlStore,
		reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
	); err != nil {
		t.Fatalf("Apply HEAD on sqlStore: %v", err)
	}

	if _, err := reference.Rename(ctx, sqlStore, main, trunk, reference.TransferOptions{
		RetargetSymref: head,
	}); err != nil {
		t.Fatalf("reference.Rename on pure store: %v", err)
	}
	if hVal, err := sqlStore.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != trunk {
		t.Fatalf("sqlStore HEAD after Rename = (%v, %v), want -> %s", hVal, err, trunk)
	}

	if _, err := reference.Copy(ctx, sqlStore, trunk, copyBranch, reference.TransferOptions{}); err != nil {
		t.Fatalf("reference.Copy on pure store: %v", err)
	}

	nsPfx, err := namespace.NewPrefix("ns1")
	if err != nil {
		t.Fatalf("namespace.NewPrefix: %v", err)
	}
	nsView := namespace.Wrap(sqlStore, nsPfx)
	if err := reference.Apply(ctx, nsView, reference.Update{
		Name: main,
		New:  reference.SetDirect(c2),
	}); err != nil {
		t.Fatalf("Apply on namespace view: %v", err)
	}

	roots, err := reference.NewRootSource(sqlStore).Roots(ctx)
	if err != nil || len(roots) != 2 {
		t.Fatalf("reference.NewRootSource(sqlStore) = (%v, %v), want 2 roots", roots, err)
	}

	dstPure, storeErr2 := NewPure(object.SHA1, DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("NewPure: %v", storeErr2)
	}
	if err := reference.Migrate(ctx, sqlStore, dstPure); err != nil {
		t.Fatalf("reference.Migrate pure: %v", err)
	}
	if got, err := dstPure.Lookup(ctx, copyBranch); err != nil || got.TargetID() != c1 {
		t.Fatalf("dstPure.Lookup(copy) = (%v, %v)", got, err)
	}
	if len(sqlStore.audit) == 0 {
		t.Fatal("expected custom audit records to be populated")
	}

	// Verify reflog.Attach layers Git reflog capabilities onto a PureStore + MemBackend.
	sidecar, storeErr3 := NewMemBackend(object.SHA1, reflog.Properties{
		Retention:      reflog.RetentionSurvivesAllDeletes,
		TrackedSymref:  head,
		RetargetSymref: head,
	})
	if storeErr3 != nil {
		t.Fatalf("NewMemBackend: %v", storeErr3)
	}
	attached := reflog.Attach(dstPure, sidecar)
	attachedLog := attached.(reflog.Store)
	if err := reflog.Apply(ctx, attached, reflog.BatchUpdate{
		Name: trunk,
		Old:  reference.ExpectID(c1),
		New:  reference.SetDirect(c2),
		Log:  opt.Of(reflog.Input{Committer: pureIdent(50), Message: "advance via attach"}),
	}); err != nil {
		t.Fatalf("reflog.Apply on attached store: %v", err)
	}
	hEntries, err := attachedLog.History(ctx, head)
	if err != nil || len(hEntries) != 1 || hEntries[0].NewID != c2 {
		t.Fatalf("attached HEAD history = (%+v, %v)", hEntries, err)
	}
}

func TestPureStoreLockContentionBrokenAndViews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := pureOID(t, object.SHA1, '1')
	c2 := pureOID(t, object.SHA1, '2')
	main := reference.MustNewName("refs/heads/main")
	other := reference.MustNewName("refs/heads/other")

	// Invalid format returns *object.InvalidIDError.
	if _, err := NewPure(object.Format(77), DefaultOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewPure(invalid format) = %v, want ErrInvalidID", err)
	}

	// Context-bounded lock wait (LockTimeout < 0), negative per-batch override error, and immediate contention.
	pWait, storeErr4 := NewPure(object.SHA1, Options{LockTimeout: -1})
	if storeErr4 != nil {
		t.Fatalf("NewPure: %v", storeErr4)
	}
	entered := make(chan struct{})
	releasePrepared := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		_, err := pWait.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: main, New: reference.SetDirect(c1)}},
			Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
				if ev.Phase == reference.PhasePrepared {
					close(entered)
					<-releasePrepared
				}
				return nil
			}),
		})
		errCh <- err
	}()
	<-entered

	// Negative per-batch LockTimeout fails with ErrStorageFailure ahead of cancellation and TransactionHook.
	negDur := opt.Of(-time.Millisecond)
	cancelledNeg, cancelNeg := context.WithCancel(ctx)
	cancelNeg()
	negHookCalled := false
	if _, err := pWait.Update(cancelledNeg, reference.Batch{
		LockTimeout: negDur,
		Updates:     []reference.Update{{Name: other, New: reference.SetDirect(c2)}},
		Callback: reference.TransactionHookFunc(func(context.Context, reference.TransactionEvent) error {
			negHookCalled = true
			return nil
		}),
	}); !errors.Is(err, reference.ErrStorageFailure) || negHookCalled {
		t.Fatalf("negative per-batch LockTimeout = %v (hookCalled=%v), want ErrStorageFailure before ctx/hook", err, negHookCalled)
	}

	// Zero per-batch LockTimeout fails immediately with LockHeldError carrying Update/Name.
	_, lockErr := pWait.Update(ctx, reference.Batch{
		LockTimeout: opt.Of(time.Duration(0)),
		Updates:     []reference.Update{{Name: other, New: reference.SetDirect(c2)}},
	})
	var lh *reference.LockHeldError
	if !errors.As(lockErr, &lh) || lh.Name != other || lh.Update == nil {
		t.Fatalf("zero override contention = (%v, %+v), want LockHeldError with Name=%s", lockErr, lh, other)
	}

	// Cancelled context while waiting under LockTimeout < 0 returns context.Canceled.
	waitCtx, cancelWait := context.WithCancel(ctx)
	cancelWait()
	if _, err := pWait.Update(waitCtx, reference.Batch{
		Updates: []reference.Update{{Name: other, New: reference.SetDirect(c2)}},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled LockTimeout < 0 wait = %v, want context.Canceled", err)
	}

	// Concurrent writer with LockTimeout < 0 waits until prepared holder releases.
	secondDone := make(chan error, 1)
	go func() {
		_, err := pWait.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: other, New: reference.SetDirect(c2)}},
		})
		secondDone <- err
	}()
	close(releasePrepared)
	if err := <-errCh; err != nil {
		t.Fatalf("first writer: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second writer after wait: %v", err)
	}

	// InjectBrokenPureForTest, RawStore, WithValidator, StoreIdentity, and RefsForObject.
	InjectBrokenPureForTest(pWait, "refs/heads/bad\x00wire", "corrupt bytes", []byte("raw"))
	var sawBroken bool
	if err := pWait.Each(ctx, "", func(r reference.Ref) error {
		if r.Name == "refs/heads/bad\x00wire" && r.Broken {
			sawBroken = true
		}
		return nil
	}); err != nil || !sawBroken {
		t.Fatalf("PureStore.Each broken = (saw=%v, err=%v)", sawBroken, err)
	}
	if err := reference.Apply(ctx, pWait, reference.Update{
		Name: reference.RawName("refs/heads/bad\x00wire"),
		Old:  reference.ExpectAny(),
		New:  reference.Delete(),
	}); err != nil {
		t.Fatalf("delete wire-invalid broken ref on PureStore: %v", err)
	}

	v := reference.ValidatorFunc(func(_ context.Context, _ reference.ValidationRequest) error { return nil })
	bound := pWait.WithValidator(v)
	raw := bound.(reference.RawViewProvider).RawStore()
	if pWait.StoreIdentity() != bound.(reference.StoreIdentityReporter).StoreIdentity() ||
		pWait.StoreIdentity() != raw.(reference.StoreIdentityReporter).StoreIdentity() {
		t.Fatal("PureStore views must share StoreIdentity")
	}
	if bound.(reference.ValidatorReporter).Validator() == nil || raw.(reference.ValidatorReporter).Validator() != nil {
		t.Fatal("unexpected Validator on PureStore views")
	}
	refsC1, err := pWait.RefsForObject(ctx, c1)
	if err != nil || !slices.Equal(refsC1, []reference.Name{main}) {
		t.Fatalf("RefsForObject(c1) = (%v, %v), want [%s]", refsC1, err, main)
	}
}

func TestPureStoreProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	names := []reference.Name{
		reference.MustNewName("HEAD"),
		reference.MustNewName("refs/heads/a"),
		reference.MustNewName("refs/heads/a/sub"),
		reference.MustNewName("refs/heads/b"),
	}
	ids := []object.ID{
		pureOID(t, object.SHA1, '1'),
		pureOID(t, object.SHA1, '2'),
	}

	rapid.Check(t, func(rt *rapid.T) {
		p, storeErr5 := NewPure(object.SHA1, DefaultOptions())
		if storeErr5 != nil {
			rt.Fatalf("NewPure: %v", storeErr5)
		}
		steps := rapid.IntRange(1, 20).Draw(rt, "steps")
		for range steps {
			n1 := names[rapid.IntRange(0, len(names)-1).Draw(rt, "n1")]
			n2 := names[rapid.IntRange(0, len(names)-1).Draw(rt, "n2")]
			id := ids[rapid.IntRange(0, len(ids)-1).Draw(rt, "id")]

			switch rapid.IntRange(0, 2).Draw(rt, "op") {
			case 0:
				_, _ = p.Update(ctx, reference.Batch{
					Partial: rapid.Bool().Draw(rt, "partial"),
					Updates: []reference.Update{{Name: n1, NoDeref: true, New: reference.SetDirect(id)}},
				})
			case 1:
				_, _ = p.Update(ctx, reference.Batch{
					Updates: []reference.Update{{Name: n1, NoDeref: true, New: reference.SetSymbolic(n2)}},
				})
			case 2:
				_, _ = p.Update(ctx, reference.Batch{
					Updates: []reference.Update{{Name: n1, NoDeref: true, New: reference.Delete()}},
				})
			}

			var prev string
			seen := make(map[string]reference.Value)
			if err := p.Each(ctx, "", func(r reference.Ref) error {
				if r.Name <= prev {
					rt.Fatalf("Each out of order: %q after %q", r.Name, prev)
				}
				prev = r.Name
				seen[r.Name] = r.Value
				return nil
			}); err != nil {
				rt.Fatalf("Each failed: %v", err)
			}
			for _, cand := range names {
				got, err := p.Lookup(ctx, cand)
				if want, ok := seen[cand.String()]; ok {
					if err != nil || got != want {
						rt.Fatalf("Lookup(%s) = (%v, %v), want (%v, nil)", cand, got, err, want)
					}
				} else if !errors.Is(err, reference.ErrNotExist) {
					rt.Fatalf("Lookup(%s) = (%v, %v), want ErrNotExist", cand, got, err)
				}
			}
		}
	})
}

func TestPureStoreEachPeeled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1 := pureOID(t, object.SHA1, '1')
	tagObj := pureOID(t, object.SHA1, '2')
	peeledTarget := pureOID(t, object.SHA1, '3')

	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	tagAnn := reference.MustNewName("refs/tags/v1")
	tagLight := reference.MustNewName("refs/tags/v2")
	denied := reference.MustNewName("refs/tags/denied")

	peeledVal, err := reference.NewDirectPeeled(tagObj, peeledTarget)
	if err != nil {
		t.Fatal(err)
	}
	directVal, err := reference.NewDirect(c1)
	if err != nil {
		t.Fatal(err)
	}

	p, storeErr6 := NewPure(object.SHA1, DefaultOptions())
	if storeErr6 != nil {
		t.Fatalf("NewPure: %v", storeErr6)
	}
	if _, err := p.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
			{Name: main, New: reference.SetValue(directVal)},
			{Name: tagAnn, New: reference.SetValue(peeledVal)},
			{Name: tagLight, New: reference.SetValue(directVal)},
			{Name: denied, New: reference.SetValue(peeledVal)},
		},
	}); err != nil {
		t.Fatalf("seed PureStore: %v", err)
	}

	var got []reference.Ref
	if err := p.EachPeeled(ctx, "refs/tags/", func(r reference.Ref) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("EachPeeled: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3: %+v", len(got), got)
	}
	if pid, ok := got[0].Value.PeeledID(); !ok || pid != peeledTarget {
		t.Fatalf("denied peeled = (%v, %v), want (%v, true)", pid, ok, peeledTarget)
	}
	if pid, ok := got[1].Value.PeeledID(); !ok || pid != peeledTarget {
		t.Fatalf("v1 peeled = (%v, %v), want (%v, true)", pid, ok, peeledTarget)
	}
	if pid, ok := got[2].Value.PeeledID(); ok || pid.IsSet() {
		t.Fatalf("v2 peeled = (%v, %v), want (zero, false)", pid, ok)
	}

	val := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup && req.OriginalName == denied {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "denied in lookup"}
		}
		return nil
	})
	validated := p.WithValidator(val).(*PureStore)
	got = nil
	if err := validated.EachPeeled(ctx, "refs/tags/", func(r reference.Ref) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("validated.EachPeeled: %v", err)
	}
	if len(got) != 3 || !got[0].Broken {
		t.Fatalf("validated.EachPeeled[0] = %+v, want Broken=true", got)
	}
	if pid, ok := got[1].Value.PeeledID(); !ok || pid != peeledTarget {
		t.Fatalf("validated v1 peeled = (%v, %v), want (%v, true)", pid, ok, peeledTarget)
	}
}
