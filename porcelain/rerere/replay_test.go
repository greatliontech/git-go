package rerere_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/diff/lines"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestResolveVariantOrderContextAdaptationReadOnlyAndFailures(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-disabled",
		"REQ-rerere-replay-order",
		"REQ-rerere-replay-merge",
		"REQ-rerere-installed-input",
		"REQ-rerere-replay-result",
		"REQ-rerere-read-only",
		"REQ-rerere-replay-failure",
	)
	ctx := context.Background()

	store, err := rerere.NewMemStore(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}

	// Recorded conflict with surrounding context A/B, plus a second variant with conflicting context!
	origConflict := strings.Join([]string{
		"ctx-1",
		"ctx-2",
		"<<<<<<< HEAD",
		"ours",
		"=======",
		"theirs",
		">>>>>>> topic",
		"ctx-3",
		"",
	}, "\n")
	normOrig, err := rerere.Normalize(ctx, []byte(origConflict), rerere.DefaultNormalizeOptions(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(1_700_000_000, 0).UTC()

	// Variant 0 modifies `ctx-1` in ways that conflict when `ctx-1` also changed in `thisimage`;
	// Variant 1 resolves only the conflict block cleanly!
	_, _, _ = store.ClaimPreimage(ctx, normOrig.Identity, 0, true, normOrig.Normalized, t0, 0)
	_, _ = store.PublishPostimage(ctx, normOrig.Identity, 0, []byte("conflicting-edit-on-ctx-1\nctx-2\nboth-resolved\nctx-3\n"), t0, 0)

	_, _, _ = store.ClaimPreimage(ctx, normOrig.Identity, 1, true, normOrig.Normalized, t0, 0)
	_, _ = store.PublishPostimage(ctx, normOrig.Identity, 1, []byte("ctx-1\nctx-2\nboth-resolved\nctx-3\n"), t0, 0)

	// Installed conflict has modified `ctx-1` (`modified-ctx-1`) AND reversed sides (`theirs` / `ours`):
	// Variant 0 conflicts on `ctx-1`, so `Resolve` advances to Variant 1 and merges cleanly, retaining `modified-ctx-1` (`REQ-rerere-replay-order`, `REQ-rerere-installed-input`, `REQ-rerere-replay-result`)!
	currentInstalled := strings.Join([]string{
		"modified-ctx-1",
		"ctx-2",
		"<<<<<<< branch",
		"theirs",
		"=======",
		"ours",
		">>>>>>> main",
		"ctx-3",
		"",
	}, "\n")
	res, err := rerere.Resolve(ctx, store, []byte(currentInstalled), rerere.DefaultResolveOptions())
	if err != nil || !res.HasConflict || !res.Settled || !res.HasVariant || res.Variant != 1 {
		t.Fatalf("Resolve = (%+v, %v), want Settled=true Variant=1", res, err)
	}
	wantMerged := "modified-ctx-1\nctx-2\nboth-resolved\nctx-3\n"
	if string(res.MergedBytes) != wantMerged {
		t.Fatalf("MergedBytes = %q, want %q", string(res.MergedBytes), wantMerged)
	}

	// Verify `Resolve` is strictly read-only: postimage mtime on Variant 1 is untouched (`t0`)!
	post1, _ := store.ReadPostimage(ctx, normOrig.Identity, 1)
	if !post1.ModTime.Equal(t0) {
		t.Fatalf("expected Resolve not to touch postimage mtime, got %v want %v", post1.ModTime, t0)
	}

	// Disabled `Resolve` returns `Disabled: true` without inspecting conflicts (`REQ-rerere-disabled`).
	disOpts := rerere.DefaultResolveOptions()
	disOpts.Enabled = false
	disRes, err := rerere.Resolve(ctx, store, []byte("<<<<<<< broken"), disOpts)
	if err != nil || !disRes.Disabled {
		t.Fatalf("disabled Resolve = (%+v, %v)", disRes, err)
	}

	// Merge failure propagates as error rather than declining to try another variant (`REQ-rerere-replay-failure`)!
	boomErr := errors.New("injected algorithm failure")
	failOpts := rerere.DefaultResolveOptions()
	failOpts.Merge.Algorithm = lines.AlgorithmFunc(func(context.Context, []lines.Line, []lines.Line) ([]lines.RangePair, error) {
		return nil, boomErr
	})
	_, mErr := rerere.Resolve(ctx, store, []byte(currentInstalled), failOpts)
	if !errors.Is(mErr, boomErr) {
		t.Fatalf("expected underlying merge error propagated, got %v", mErr)
	}

	// Custom `conflict-marker-size` attribute on `Merge.Attributes` is honored (`REQ-rerere-config`, `REQ-rerere-replay-merge`)!
	attrOpts := rerere.DefaultResolveOptions()
	attrOpts.Path = "custom.txt"
	attrOpts.Merge.Attributes = mergetext.StaticAttributes(mergetext.PathAttributes{
		MarkerSize: 5,
	})
	fiveMarkerDoc := "prefix\n<<<<< a\nours\n=====\ntheirs\n>>>>> b\nsuffix\n"
	fiveRes, err := rerere.Resolve(ctx, store, []byte(fiveMarkerDoc), attrOpts)
	if err != nil || !fiveRes.HasConflict || fiveRes.Identity != normOrig.Identity {
		t.Fatalf("5-marker Resolve = (%+v, %v), want identity %s", fiveRes, err, normOrig.Identity)
	}
}

func TestResolveReplayPreservesSurroundingContextRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-rerere-replay-merge", "REQ-rerere-installed-input", "REQ-rerere-replay-result")
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		store, _ := rerere.NewMemStore(object.SHA1)
		preDoc := "h1\nh2\nh3\nh4\n<<<<<<< a\nside-1\n=======\nside-2\n>>>>>>> b\nf1\nf2\nf3\nf4\n"
		norm, err := rerere.Normalize(ctx, []byte(preDoc), rerere.DefaultNormalizeOptions(object.SHA1))
		if err != nil {
			rt.Fatal(err)
		}
		resWord := rapid.StringMatching(`resolved-[a-z0-9]{1,8}`).Draw(rt, "resWord")
		newHeader := rapid.StringMatching(`hdr-[a-z0-9]{1,8}`).Draw(rt, "newHeader")
		postDoc := "h1\nh2\nh3\nh4\n" + resWord + "\nf1\nf2\nf3\nf4\n"

		_, _, _ = store.ClaimPreimage(ctx, norm.Identity, 0, true, norm.Normalized, time.Unix(100, 0), 0)
		_, _ = store.PublishPostimage(ctx, norm.Identity, 0, []byte(postDoc), time.Unix(100, 0), 0)

		installed := newHeader + "\nh2\nh3\nh4\n<<<<<<< x\nside-2\n=======\nside-1\n>>>>>>> y\nf1\nf2\nf3\nf4\n"
		out, err := rerere.Resolve(ctx, store, []byte(installed), rerere.DefaultResolveOptions())
		if err != nil || !out.Settled {
			rt.Fatalf("Resolve failed: (%+v, %v)", out, err)
		}
		want := newHeader + "\nh2\nh3\nh4\n" + resWord + "\nf1\nf2\nf3\nf4\n"
		if string(out.MergedBytes) != want {
			rt.Fatalf("got %q, want %q", string(out.MergedBytes), want)
		}
	})
}
