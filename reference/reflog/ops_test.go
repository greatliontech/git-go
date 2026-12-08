package reflog_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

func TestOpsUpdateApplyExpireRootSourceAndMigrate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	idA := mustID(t, object.SHA1, 'a')
	idB := mustID(t, object.SHA1, 'b')
	name := reference.MustNewName("refs/heads/main")
	ident := object.Identity{
		Name:  "Tester",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}

	src := reflog.Attach(newSimplePureStore(object.SHA1), newStubBackend(reflog.Properties{
		Retention: reflog.RetentionDeletedOnRefDelete,
	}))
	if err := reflog.Apply(ctx, src, reflog.BatchUpdate{
		Name: name,
		New:  reference.SetDirect(idA),
		Log:  opt.Of(reflog.Input{Committer: ident, Message: "first"}),
	}); err != nil {
		t.Fatalf("Apply 1: %v", err)
	}
	if err := reflog.Apply(ctx, src, reflog.BatchUpdate{
		Name: name,
		New:  reference.SetDirect(idB),
		Log:  opt.Of(reflog.Input{Committer: object.Identity{Name: "Tester", Email: "test@example.com", When: object.RecordedTime{Seconds: 1700000100}}, Message: "second"}),
	}); err != nil {
		t.Fatalf("Apply 2: %v", err)
	}

	roots, err := reflog.NewRootSource(src).Roots(ctx)
	if err != nil || !slices.Contains(roots, idA) || !slices.Contains(roots, idB) {
		t.Fatalf("NewRootSource.Roots = (%v, %v)", roots, err)
	}

	dst := reflog.Attach(newSimplePureStore(object.SHA1), newStubBackend(reflog.Properties{
		Retention: reflog.RetentionDeletedOnRefDelete,
	}))
	if err := reflog.Migrate(ctx, src, dst, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	delCap, ok := reference.UnwrapAs[reflog.Deleter](dst)
	if !ok {
		t.Fatalf("dst missing Deleter")
	}
	res, err := reflog.Expire(ctx, delCap, name, 1700000050, true, false, false)
	if err != nil || !res.LogExists {
		t.Fatalf("Expire = (%+v, %v)", res, err)
	}
}

type refsPrefixScanFilter struct{}

func (refsPrefixScanFilter) Validate(context.Context, reference.ValidationRequest) error {
	return nil
}

func (refsPrefixScanFilter) IncludeInScan(raw string) bool {
	return strings.HasPrefix(raw, "refs/")
}

func TestCollectViewRoots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	idMain := mustID(t, object.SHA1, '1')
	idOld := mustID(t, object.SHA1, '2')
	idHidden := mustID(t, object.SHA1, '3')
	ident := object.Identity{
		Name:  "Tester",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}

	rawBase := newSimplePureStore(object.SHA1)
	rawBase.refs["refs/heads/main"] = reference.MustDirect(idMain)
	rawBase.refs["HEAD"] = reference.MustSymbolic(reference.MustNewName("refs/heads/main"))
	rawBase.refs["refs/heads/unborn"] = reference.MustSymbolic(reference.MustNewName("refs/heads/absent"))
	rawBase.refs["HIDDEN_ROOT"] = reference.MustDirect(idHidden)
	rawBase.refs["refs/heads/sym-hidden"] = reference.MustSymbolic(reference.MustNewName("HIDDEN_ROOT"))

	back := newStubBackend(reflog.Properties{})
	_ = back.SetHistory(ctx, reference.MustNewName("HEAD"), []reflog.Entry{{
		OldID:     idOld,
		NewID:     idMain,
		Committer: ident,
		Message:   "commit",
	}}, true)

	store := reflog.Attach(rawBase, back)
	filtered := store.(reference.ValidatorBindable).WithValidator(refsPrefixScanFilter{})

	got, err := reflog.CollectViewRoots(
		ctx,
		object.SHA1,
		filtered,
		reference.MustNewName("HEAD"),
		reference.MustNewName("refs/heads/absent"),
		reference.Name{},
	)
	if err != nil {
		t.Fatalf("CollectViewRoots: %v", err)
	}
	want := object.NormalizeIDSet([]object.ID{idMain, idOld, idHidden})
	if !slices.Equal(got, want) {
		t.Fatalf("CollectViewRoots = %v, want %v", got, want)
	}

	// Format mismatch fails with FormatMismatchError.
	if _, err := reflog.CollectViewRoots(ctx, object.SHA256, filtered); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("CollectViewRoots(SHA256 vs SHA1) = %v, want ErrFormatMismatch", err)
	}

	// Cancelled context fails immediately.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reflog.CollectViewRoots(cctx, object.SHA1, filtered); !errors.Is(err, context.Canceled) {
		t.Fatalf("CollectViewRoots(cancelled) = %v, want context.Canceled", err)
	}

	// Read-only reference.Source + reflog.Reader (without reference.Store or reflog.Lister) collects scanned reflog roots.
	idBranchOld := mustID(t, object.SHA1, '4')
	_ = back.SetHistory(ctx, reference.MustNewName("refs/heads/main"), []reflog.Entry{{
		OldID:     idBranchOld,
		NewID:     idMain,
		Committer: ident,
		Message:   "branch-log",
	}}, true)
	roSrc := readOnlySourceWithHistoryOnly{Source: rawBase, hist: back}
	gotRO, err := reflog.CollectViewRoots(ctx, object.SHA1, roSrc, reference.MustNewName("HEAD"))
	if err != nil {
		t.Fatalf("CollectViewRoots(read-only Source + Reader): %v", err)
	}
	wantRO := object.NormalizeIDSet([]object.ID{idMain, idOld, idHidden, idBranchOld})
	if !slices.Equal(gotRO, wantRO) {
		t.Fatalf("CollectViewRoots(read-only Source) = %v, want %v", gotRO, wantRO)
	}

	// reflog.Update on pure reference.Updater (without BatchUpdater) validates wire-invalid TrackedSymref,
	// and opt.Of(reference.Name{}) disables TrackedSymref cleanly!
	pure := newSimplePureStore(object.SHA1)
	if _, err := reflog.Update(ctx, pure, reflog.Batch{
		TrackedSymref: opt.Of(reference.RawName("bad\nname")),
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("reflog.Update(pure, wire-invalid TrackedSymref) = %v, want ErrInvalidName", err)
	}
	if _, err := reflog.Update(ctx, pure, reflog.Batch{
		TrackedSymref: opt.Of(reference.Name{}),
	}); err != nil {
		t.Fatalf("reflog.Update(pure, disabled TrackedSymref) = %v, want nil", err)
	}
}

type readOnlySourceWithHistoryOnly struct {
	reference.Source
	hist reflog.Reader
}

func (r readOnlySourceWithHistoryOnly) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return r.hist.History(ctx, name)
}

type customSymrefReaderOnlySource struct {
	reference.Source
	hist  reflog.Reader
	props reflog.Properties
}

func (s customSymrefReaderOnlySource) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return s.hist.History(ctx, name)
}

func (s customSymrefReaderOnlySource) ReflogProperties() reflog.Properties {
	return s.props
}

func TestNewRootSourceRejectsHardcodedHeadAndHonorsCustomSymref(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	idBranch := mustID(t, object.SHA1, 'a')
	idSymOld := mustID(t, object.SHA1, 'b')
	ident := object.Identity{
		Name:  "Tester",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}

	raw := newSimplePureStore(object.SHA1)
	raw.refs["refs/heads/main"] = reference.MustDirect(idBranch)
	forbidHead := reference.WrapValidator(&nonBindableStore{base: raw}, reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.OriginalName.String() == "HEAD" {
			return &reference.InvalidNameError{Name: "HEAD", Reason: "HEAD disallowed"}
		}
		return nil
	}))
	hist := readerFunc(func(_ context.Context, name reference.Name) ([]reflog.Entry, error) {
		switch name.String() {
		case "HEAD":
			return nil, &reference.InvalidNameError{Name: "HEAD", Reason: "HEAD disallowed"}
		case "MAIN_HEAD":
			return []reflog.Entry{{OldID: idSymOld, NewID: idBranch, Committer: ident, Message: "switch"}}, nil
		case "refs/heads/main":
			return []reflog.Entry{{OldID: reference.NullID(object.SHA1), NewID: idBranch, Committer: ident, Message: "init"}}, nil
		default:
			return nil, nil
		}
	})

	// Store without reflog.Lister whose validator forbids "HEAD" succeeds cleanly.
	noHeadSrc := customSymrefReaderOnlySource{Source: forbidHead, hist: hist}
	rootsNoHead, err := reflog.NewRootSource(noHeadSrc).Roots(ctx)
	if err != nil || !slices.Equal(rootsNoHead, []object.ID{idBranch}) {
		t.Fatalf("NewRootSource(no HEAD) = (%v, %v), want [%s]", rootsNoHead, err, idBranch)
	}

	// Custom TrackedSymref in ReflogProperties is probed even when scan filters omit root-level symrefs.
	customSymSrc := customSymrefReaderOnlySource{
		Source: forbidHead,
		hist:   hist,
		props:  reflog.Properties{TrackedSymref: reference.MustNewName("MAIN_HEAD")},
	}
	rootsCustom, err := reflog.NewRootSource(customSymSrc).Roots(ctx)
	want := object.NormalizeIDSet([]object.ID{idBranch, idSymOld})
	if err != nil || !slices.Equal(rootsCustom, want) {
		t.Fatalf("NewRootSource(MAIN_HEAD) = (%v, %v), want %v", rootsCustom, err, want)
	}
}

type readerFunc func(context.Context, reference.Name) ([]reflog.Entry, error)

func (f readerFunc) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return f(ctx, name)
}
