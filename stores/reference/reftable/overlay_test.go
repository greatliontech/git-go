package refreftable_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference/reftable"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/reftable"
)

func TestZeroOptionCustomNamespacesAndOverlayPartitioning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	sharedDir := filepath.Join(root, "shared")
	privDir := filepath.Join(root, "priv")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(privDir, 0o755); err != nil {
		t.Fatal(err)
	}

	c1 := testID(object.SHA1, 1)
	c2 := testID(object.SHA1, 2)
	ident := testIdent(1700000100)

	shared, err := refreftable.Open(ctx, sharedDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}
	priv, err := refreftable.Open(ctx, privDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}

	mainSym := reference.MustNewName("MAIN")
	stable := reference.MustNewName("channels/stable")
	next := reference.MustNewName("channels/next")
	sessionActive := reference.MustNewName("session/active")
	headCustom := reference.MustNewName("HEAD")

	// Zero-option Open admits custom non-refs/* hierarchies, Each, HistoryNames, TransferHistory, and Compact.
	if _, err := shared.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: stable, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "init stable"})},
			{Name: mainSym, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(stable), Log: opt.Of(reflog.Input{Committer: ident, Message: "point MAIN"})},
		},
	}); err != nil {
		t.Fatalf("zero-option Update custom names: %v", err)
	}

	var names []string
	if err := shared.Each(ctx, "", func(r reference.Ref) error {
		if r.Broken {
			t.Fatalf("unexpected broken ref %+v", r)
		}
		names = append(names, r.Name)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"MAIN", "channels/stable"}) {
		t.Fatalf("Each custom names = %v, want [MAIN channels/stable]", names)
	}

	histNames, err := shared.HistoryNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(histNames, []reference.Name{mainSym, stable}) {
		t.Fatalf("HistoryNames = %v, want [MAIN channels/stable]", histNames)
	}

	if _, err := shared.TransferHistory(ctx, reflog.TransferRequest{
		Source:         stable,
		Destination:    next,
		OldSource:      reference.ExpectID(c1),
		OldDestination: reference.ExpectNoRef(),
		Committer:      ident,
	}); err != nil {
		t.Fatalf("TransferHistory custom names: %v", err)
	}
	if _, err := shared.Compact(ctx, reftable.CompactOptions{}); err != nil {
		t.Fatalf("Compact custom names: %v", err)
	}

	// ApplyOverlayBatch with nil isPrivate routes HEAD and custom names to shared (no hardcoded Git worktree partitioning).
	if _, err := refreftable.ApplyOverlayBatch(ctx, priv, shared, nil, nil, reference.Batch{
		Updates: []reference.Update{
			{Name: headCustom, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatalf("ApplyOverlayBatch(nil isPrivate): %v", err)
	}
	if _, err := priv.Lookup(ctx, headCustom); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("priv.Lookup(HEAD) with nil isPrivate = %v, want ErrNotExist", err)
	}
	if val, err := shared.Lookup(ctx, headCustom); err != nil || val.TargetID() != c1 {
		t.Fatalf("shared.Lookup(HEAD) with nil isPrivate = (%v, %v), want %s", val, err, c1)
	}

	// Custom isPrivate predicate routes session/* to priv and channels/* to shared.
	customPriv := func(raw string) bool { return strings.HasPrefix(raw, "session/") }
	if _, err := refreftable.ApplyOverlayBatch(ctx, priv, shared, customPriv, nil, reference.Batch{
		Updates: []reference.Update{
			{Name: sessionActive, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(next)},
			{Name: next, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)},
		},
	}); err != nil {
		t.Fatalf("ApplyOverlayBatch(customPriv): %v", err)
	}
	if val, err := priv.Lookup(ctx, sessionActive); err != nil || !val.IsSymbolic() || val.Target() != next {
		t.Fatalf("priv.Lookup(session/active) = (%v, %v), want -> channels/next", val, err)
	}
	if _, err := shared.Lookup(ctx, sessionActive); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("shared.Lookup(session/active) = %v, want ErrNotExist", err)
	}
	if val, err := shared.Lookup(ctx, next); err != nil || val.TargetID() != c2 {
		t.Fatalf("shared.Lookup(channels/next) = (%v, %v), want %s", val, err, c2)
	}
}
