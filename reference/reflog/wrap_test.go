package reflog_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"pgregory.net/rapid"
	"slices"
	"strings"
	"testing"
)

type nonBindableHistoryStore struct {
	*nonBindableStore
	attached   reflog.Store
	logProps   reflog.Properties
	transferFn func(context.Context, reflog.TransferRequest) (reflog.Result, error)
	deleteFn   func(context.Context, reflog.DeleteRequest) (reflog.Result, error)
}

func newNonBindableHistoryStore(format object.Format, props reflog.Properties) (*simplePureStore, *stubBackend, *nonBindableHistoryStore) {
	pure := newSimplePureStore(format)
	backend := newStubBackend(props)
	att := reflog.Attach(pure, backend)
	hs, _ := reference.UnwrapAs[reflog.Store](att)
	return pure, backend, &nonBindableHistoryStore{
		nonBindableStore: &nonBindableStore{base: pure},
		attached:         hs,
		logProps:         props,
	}
}

func (s *nonBindableHistoryStore) ReflogProperties() reflog.Properties {
	return s.logProps
}

func (s *nonBindableHistoryStore) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return s.attached.History(ctx, name)
}

func (s *nonBindableHistoryStore) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return s.attached.HasHistory(ctx, name)
}

func (s *nonBindableHistoryStore) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return s.attached.HistoryNames(ctx)
}

func (s *nonBindableHistoryStore) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return s.attached.UpdateWithLog(ctx, batch)
}

func (s *nonBindableHistoryStore) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return s.attached.AppendHistory(ctx, req)
}

func (s *nonBindableHistoryStore) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	return s.attached.ImportHistory(ctx, name, oldestFirst)
}

func (s *nonBindableHistoryStore) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	if s.deleteFn != nil {
		return s.deleteFn(ctx, req)
	}
	return s.attached.DeleteHistory(ctx, req)
}

func (s *nonBindableHistoryStore) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	if s.transferFn != nil {
		return s.transferFn(ctx, req)
	}
	return s.attached.TransferHistory(ctx, req)
}

type granularHistoryReaderStore struct {
	*nonBindableStore
	logs map[string][]reflog.Entry
}

func (s *granularHistoryReaderStore) History(_ context.Context, name reference.Name) ([]reflog.Entry, error) {
	return slices.Clone(s.logs[name.String()]), nil
}
func (s *granularHistoryReaderStore) HasHistory(_ context.Context, name reference.Name) (bool, error) {
	_, ok := s.logs[name.String()]
	return ok, nil
}
func (s *granularHistoryReaderStore) HistoryNames(_ context.Context) ([]reference.Name, error) {
	var out []reference.Name
	for k := range s.logs {
		out = append(out, reference.RawName(k))
	}
	slices.SortFunc(out, reference.Compare)
	return out, nil
}

type granularAppendOnlyStore struct {
	*nonBindableStore
	appended int
}

func (s *granularAppendOnlyStore) AppendHistory(_ context.Context, _ reflog.AppendRequest) error {
	s.appended++
	return nil
}

func makeHistoryPolicyValidator(commitOnlyID object.ID) reference.Validator {
	return scanMetaValidator{
		scan: func(raw string) bool {
			return raw == "HEAD" || strings.HasPrefix(raw, "refs/")
		},
		meta: func(raw string) bool {
			return raw == "ORIG_HEAD"
		},
		fn: func(_ context.Context, req reference.ValidationRequest) error {
			allowed := func(raw string) error {
				if raw == "HEAD" || raw == "ORIG_HEAD" || strings.HasPrefix(raw, "refs/heads/") || strings.HasPrefix(raw, "refs/tags/") {
					return nil
				}
				return &reference.InvalidNameError{Name: raw, Reason: "disallowed"}
			}
			switch req.Op {
			case reference.ValidateOpLookup, reference.ValidateOpHistory:
				return allowed(req.OriginalName.String())
			case reference.ValidateOpStoredTarget:
				if !strings.HasPrefix(req.StoredTarget, "refs/") {
					return &reference.InvalidNameError{Name: req.StoredTarget, Reason: "forbidden stored target"}
				}
				return nil
			case reference.ValidateOpUpdateOperand:
				return allowed(req.OriginalName.String())
			case reference.ValidateOpUpdateTarget:
				if !req.TargetName.IsZero() {
					if err := allowed(req.TargetName.String()); err != nil {
						return err
					}
					if commitOnlyID.IsSet() && strings.HasPrefix(req.TargetName.String(), "refs/heads/") && req.New.Kind() == reference.UpdateSet && req.New.Value().IsDirect() {
						if req.New.Value().TargetID() == commitOnlyID {
							return &reference.InvalidNewValueError{Name: req.TargetName, Value: req.New.Value(), Reason: "branch target cannot be blob"}
						}
					}
				}
				return nil
			default:
				return nil
			}
		},
	}
}

func TestWrapValidatorAndWrapUpdaterHistoryCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustID(t, object.SHA1, '1')
	c2 := mustID(t, object.SHA1, '2')
	blobID := mustID(t, object.SHA1, 'b')
	ident := object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000100, OffsetMinutes: 0},
	}

	head := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	renamedRef := reference.MustNewName("refs/heads/renamed")
	origHead := reference.MustNewName("ORIG_HEAD")
	deniedRef := reference.RawName("FOO")

	pure, backend, rawStore := newNonBindableHistoryStore(object.SHA1, reflog.Properties{
		TrackedSymref: head,
		MaxEntryBytes: 4096,
	})
	pure.refs[head.String()] = reference.MustSymbolic(mainRef)
	pure.refs[mainRef.String()] = reference.MustDirect(c1)
	backend.logs[mainRef.String()] = []reflog.Entry{{OldID: reference.NullID(object.SHA1), NewID: c1, Committer: ident, Message: "init"}}
	backend.logs["FOO"] = []reflog.Entry{{OldID: reference.NullID(object.SHA1), NewID: c1, Committer: ident, Message: "hidden"}}

	v := makeHistoryPolicyValidator(blobID)
	ws := reference.WrapValidator(rawStore, v)

	hs, ok := reference.UnwrapAs[reflog.Store](ws)
	if !ok {
		t.Fatal("UnwrapAs[reflog.Store] = false, want true")
	}
	if props, hasProps := reflog.PropertiesOf(ws); !hasProps || props.TrackedSymref != head {
		t.Fatalf("reflog.PropertiesOf(ws) = (%+v, %v)", props, hasProps)
	}

	// HistoryNames filters out non-enumerable / invalid names.
	names, err := hs.HistoryNames(ctx)
	if err != nil || !slices.Equal(names, []reference.Name{mainRef}) {
		t.Fatalf("HistoryNames = (%v, %v), want [refs/heads/main]", names, err)
	}

	// Pre-cancelled context checks run AFTER name validation.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := hs.History(cancelledCtx, deniedRef); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("cancelled History(denied) = %v, want ErrInvalidName", err)
	}
	if _, err := hs.History(cancelledCtx, mainRef); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled History(main) = %v, want context.Canceled", err)
	}

	// UpdateWithLog: Tier 2 bad log entry fails whole even in Partial mode.
	badLog := reflog.Input{Committer: ident, Message: "bad\nmsg"}
	if _, err := hs.UpdateWithLog(ctx, reflog.Batch{
		Partial: true,
		Updates: []reflog.BatchUpdate{
			{Name: mainRef, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(badLog)},
		},
	}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("UpdateWithLog(bad log in partial) = %v, want ErrInvalidHistoryEntry", err)
	}

	// UpdateWithLog: partial batch rejects Tier-1 invalid update while committing valid update + ORIG_HEAD metadata effect.
	goodLog := reflog.Input{Committer: ident, Message: "advance"}
	res, err := hs.UpdateWithLog(ctx, reflog.Batch{
		Partial: true,
		Updates: []reflog.BatchUpdate{
			{Name: renamedRef}, // unset New -> Tier-1 rejected
			{Name: mainRef, Old: reference.ExpectID(c1), New: reference.SetDirect(c2), Log: opt.Of(goodLog)},
			{Name: origHead, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1), NoDeref: true},
		},
	})
	if err != nil {
		t.Fatalf("UpdateWithLog(partial): %v", err)
	}
	if len(res.Outcomes) != 3 || !res.Outcomes[0].Rejected || !res.Outcomes[1].Applied || !res.Outcomes[2].Applied {
		t.Fatalf("UpdateWithLog Outcomes = %+v", res.Outcomes)
	}
	markedMeta := false
	for _, eff := range res.Effects {
		if eff.Target == origHead && eff.NonReferenceMetadata {
			markedMeta = true
		}
	}
	if !markedMeta {
		t.Fatalf("UpdateWithLog Effects missing NonReferenceMetadata on ORIG_HEAD: %+v", res.Effects)
	}

	// WrapUpdater also intercepts all reflog capabilities without leaking unvalidated concrete store.
	wu := reference.WrapUpdater(rawStore, v)
	if _, ok := reference.UnwrapAs[*nonBindableHistoryStore](wu); ok {
		t.Fatal("UnwrapAs[*nonBindableHistoryStore](wu) bypassed WrapUpdater")
	}
	if _, ok := reference.UnwrapAs[reference.Store](wu); ok {
		t.Fatal("UnwrapAs[reference.Store](wu) bypassed WrapUpdater")
	}
	bu, hasBU := reference.UnwrapAs[reflog.BatchUpdater](wu)
	if !hasBU {
		t.Fatal("UnwrapAs[reflog.BatchUpdater](wu) = false, want true")
	}
	if _, err := bu.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: deniedRef, New: reference.SetDirect(c1)},
		},
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("WrapUpdater UpdateWithLog(denied) = %v, want ErrInvalidName", err)
	}
	wuApp, hasWUApp := reference.UnwrapAs[reflog.Appender](wu)
	if !hasWUApp {
		t.Fatal("UnwrapAs[reflog.Appender](wu) = false, want true")
	}
	if err := wuApp.AppendHistory(ctx, reflog.AppendRequest{Name: deniedRef, NewID: c1, Committer: ident, Message: "m"}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("WrapUpdater AppendHistory(denied) = %v, want ErrInvalidName", err)
	}
	wuImp, hasWUImp := reference.UnwrapAs[reflog.Importer](wu)
	if !hasWUImp {
		t.Fatal("UnwrapAs[reflog.Importer](wu) = false, want true")
	}
	if err := wuImp.ImportHistory(ctx, deniedRef, nil); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("WrapUpdater ImportHistory(denied) = %v, want ErrInvalidName", err)
	}
	wuDel, hasWUDel := reference.UnwrapAs[reflog.Deleter](wu)
	if !hasWUDel {
		t.Fatal("UnwrapAs[reflog.Deleter](wu) = false, want true")
	}
	if _, err := wuDel.DeleteHistory(ctx, reflog.DeleteRequest{Name: deniedRef, ExpectedRef: reference.ExpectID(c1)}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("WrapUpdater DeleteHistory(denied, constrained) = %v, want ErrInvalidName", err)
	}
	wuTr, hasWUTr := reference.UnwrapAs[reflog.Transferrer](wu)
	if !hasWUTr {
		t.Fatal("UnwrapAs[reflog.Transferrer](wu) = false, want true")
	}
	if _, err := wuTr.TransferHistory(ctx, reflog.TransferRequest{Source: deniedRef, Destination: renamedRef, Committer: ident}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("WrapUpdater TransferHistory(denied) = %v, want ErrInvalidName", err)
	}
	wuHR, hasWUHR := reference.UnwrapAs[reflog.HistoryReader](wu)
	if !hasWUHR {
		t.Fatal("UnwrapAs[reflog.HistoryReader](wu) = false, want true")
	}
	if _, err := wuHR.History(ctx, deniedRef); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("WrapUpdater History(denied) = %v, want ErrInvalidName", err)
	}

	// TransferHistory TOCTOU CAS pinning rejects concurrent mutation into forbidden blob target.
	raceStep := 0
	pure.refs[mainRef.String()] = reference.MustDirect(c1)
	rawStore.transferFn = func(_ context.Context, req reflog.TransferRequest) (reflog.Result, error) {
		raceStep++
		if raceStep == 1 {
			pure.refs[mainRef.String()] = reference.MustDirect(blobID)
		}
		cur := pure.refs[req.Source.String()]
		if req.OldSource.Kind() == reference.ExpectDirect && cur.TargetID() != req.OldSource.ID() {
			return reflog.Result{}, &reference.WrongOldValueError{
				Name:     req.Source,
				Expected: req.OldSource,
				Found:    cur,
			}
		}
		return reflog.Result{Source: req.Source, Destination: req.Destination}, nil
	}
	if _, err := hs.TransferHistory(ctx, reflog.TransferRequest{
		Source:      mainRef,
		Destination: renamedRef,
		OldSource:   reference.ExpectAny(),
		Committer:   ident,
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("TransferHistory TOCTOU into blob = %v, want ErrInvalidNewValue", err)
	}

	// Granular capability exposure: HistoryReader-only and Appender-only stores do NOT claim full reflog.Store.
	hrOnly := reference.WrapValidator(&granularHistoryReaderStore{
		nonBindableStore: &nonBindableStore{base: pure},
		logs:             map[string][]reflog.Entry{mainRef.String(): nil, "FOO": nil},
	}, v)
	if _, full := reference.UnwrapAs[reflog.Store](hrOnly); full {
		t.Fatal("HistoryReader-only store unexpectedly unwrapped as full reflog.Store")
	}
	hrCap, hasHR := reference.UnwrapAs[reflog.HistoryReader](hrOnly)
	if !hasHR {
		t.Fatal("HistoryReader-only store did not unwrap as reflog.HistoryReader")
	}
	if gotNames, hErr := hrCap.HistoryNames(ctx); hErr != nil || !slices.Equal(gotNames, []reference.Name{mainRef}) {
		t.Fatalf("HistoryReader.HistoryNames = (%v, %v)", gotNames, hErr)
	}

	appOnly := reference.WrapValidator(&granularAppendOnlyStore{
		nonBindableStore: &nonBindableStore{base: pure},
	}, v)
	appCap, hasApp := reference.UnwrapAs[reflog.Appender](appOnly)
	if !hasApp {
		t.Fatal("Appender-only store did not unwrap as reflog.Appender")
	}
	if err := appCap.AppendHistory(ctx, reflog.AppendRequest{Name: deniedRef}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Appender(denied) = %v, want ErrInvalidName", err)
	}
}

func TestWrapValidatorHistoryRapidProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	v := makeHistoryPolicyValidator(object.ID{})

	rapid.Check(t, func(rt *rapid.T) {
		seg := rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "seg")
		prefix := rapid.SampledFrom([]string{"refs/heads/", "refs/tags/", "refs/notes/", "custom/"}).Draw(rt, "prefix")
		raw := prefix + seg
		name := reference.MustNewName(raw)

		_, backend, rawStore := newNonBindableHistoryStore(object.SHA1, reflog.Properties{})
		backend.logs[raw] = nil
		ws := reference.WrapValidator(rawStore, v)
		hs, ok := reference.UnwrapAs[reflog.Store](ws)
		if !ok {
			rt.Fatal("missing reflog.Store")
		}
		_, err := hs.HasHistory(ctx, name)
		wantAllowed := strings.HasPrefix(raw, "refs/heads/") || strings.HasPrefix(raw, "refs/tags/")
		if (err == nil) != wantAllowed {
			rt.Fatalf("HasHistory(%q) err=%v, wantAllowed=%v", raw, err, wantAllowed)
		}
	})
}
