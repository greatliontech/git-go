package repo_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestTranslateMailmapConfigAndApplyToCompatibility(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-config",
		"REQ-mailmap-order",
		"REQ-mailmap-bare",
	)

	ctx := context.Background()
	assertPanicsWithPrefix(t, "config/repo:", func() {
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = repo.TranslateMailmapConfig(nil, nil, config.PathContext{})
	})
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := repo.TranslateMailmapConfig(cancelledCtx, nil, config.PathContext{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("TranslateMailmapConfig(cancelled) = %v, want context.Canceled", err)
	}

	// Nil view yields empty MailmapConfig.
	emptyCfg, err := repo.TranslateMailmapConfig(ctx, nil, config.PathContext{})
	if err != nil || emptyCfg.HasFile || emptyCfg.HasBlob {
		t.Fatalf("TranslateMailmapConfig(nil) = (%+v, %v)", emptyCfg, err)
	}

	// Path expansion (~/) and :(optional) missing-file suppression, plus origin retention.
	view := mustParseINIView(t, config.ScopeLocal, "repo-mailmap.cfg", `
[mailmap]
	file = ~/maps/authors.map
	blob = refs/heads/main:.mailmap-blob
`)
	pctx := config.PathContext{
		Home: opt.Of("/home/dev"),
	}
	mc, err := repo.TranslateMailmapConfig(ctx, view, pctx)
	if err != nil {
		t.Fatalf("TranslateMailmapConfig: %v", err)
	}
	if !mc.HasFile || mc.File != "/home/dev/maps/authors.map" || mc.FileOrigin.Name != "repo-mailmap.cfg" {
		t.Fatalf("File translation = %+v", mc)
	}
	if !mc.HasBlob || mc.Blob != "refs/heads/main:.mailmap-blob" || mc.BlobOrigin.Name != "repo-mailmap.cfg" {
		t.Fatalf("Blob translation = %+v", mc)
	}

	// :(optional) with PathExists returning false marks HasFile=false, and forwards caller ctx.
	optView := mustParseINIView(t, config.ScopeGlobal, "global-mailmap.cfg", `
[mailmap]
	file = :(optional)~/absent.map
`)
	optPctx := config.PathContext{
		Home: opt.Of("/home/dev"),
		PathExists: func(callCtx context.Context, path string) (bool, error) {
			if err := callCtx.Err(); err != nil {
				return false, err
			}
			return path == "/home/dev/present.map", nil
		},
	}
	optMC, err := repo.TranslateMailmapConfig(ctx, optView, optPctx)
	if err != nil || optMC.HasFile || optMC.File != "" {
		t.Fatalf("optional absent mailmap.file = (%+v, %v), want HasFile=false", optMC, err)
	}
	if _, err := repo.TranslateMailmapConfig(cancelledCtx, optView, optPctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("TranslateMailmapConfig optional cancelled = %v, want context.Canceled", err)
	}

	// Valueless mailmap.file or mailmap.blob fails with config.ErrInvalidConfig.
	for _, raw := range []string{"[mailmap]\n\tfile\n", "[mailmap]\n\tblob\n"} {
		badV := mustParseINIView(t, config.ScopeLocal, "bad.cfg", raw)
		if _, bErr := repo.TranslateMailmapConfig(ctx, badV, pctx); !errors.Is(bErr, config.ErrInvalidConfig) {
			t.Fatalf("TranslateMailmapConfig(%q) = %v, want ErrInvalidConfig", raw, bErr)
		}
	}

	// End-to-end AssembleCompatibility precedence: worktree .mailmap < mailmap.blob < mailmap.file.
	objs := newMemObjectStore(object.SHA1)
	ws := mustWorkspaceWithFiles(t, object.SHA1, map[string]string{
		".mailmap": "Worktree Name <wt@example.test> <dev@example.test>\n",
	})
	blobObj := mustBlob(t, objs, "Blob Name <blob@example.test> <dev@example.test>\nBlob Only <b2@example.test> <onlyblob@example.test>\n")

	compatOpts := mc.ApplyToCompatibility(
		mailmap.CompatibilityOptions{
			Worktree: ws,
			Objects:  objs,
		},
		func(path string) mailmap.FileOpener {
			return mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
				if path != "/home/dev/maps/authors.map" {
					return nil, false, nil
				}
				return io.NopCloser(strings.NewReader("File Name <file@example.test> <dev@example.test>\n")), true, nil
			})
		},
		mailmap.BlobResolverFunc(func(_ context.Context, spec string) (object.Object, bool, error) {
			if spec == "refs/heads/main:.mailmap-blob" {
				return blobObj, true, nil
			}
			return nil, false, nil
		}),
	)

	mm, err := mailmap.AssembleCompatibility(ctx, compatOpts)
	if err != nil {
		t.Fatalf("AssembleCompatibility: %v", err)
	}
	resDev := mm.MapIdentity("Original", "dev@example.test")
	if resDev.Name != "File Name" || resDev.Email != "file@example.test" {
		t.Fatalf("dev@example.test resolved to %+v, want File Name <file@example.test>", resDev)
	}
	resBlob := mm.MapIdentity("Original", "onlyblob@example.test")
	if resBlob.Name != "Blob Only" || resBlob.Email != "b2@example.test" {
		t.Fatalf("onlyblob@example.test resolved to %+v, want Blob Only <b2@example.test>", resBlob)
	}

	// Verify FileOrigin and BlobOrigin Detail provenance is retained on compatOpts and SourceError!
	if !strings.Contains(compatOpts.FileOrigin.Detail, "repo-mailmap.cfg") || !strings.Contains(compatOpts.BlobOrigin.Detail, "repo-mailmap.cfg") {
		t.Fatalf("expected FileOrigin/BlobOrigin Detail to retain config origin: file=%+v blob=%+v", compatOpts.FileOrigin, compatOpts.BlobOrigin)
	}
	errCompat := mc.ApplyToCompatibility(
		mailmap.CompatibilityOptions{},
		func(string) mailmap.FileOpener {
			return mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
				return nil, false, errors.New("disk read failed")
			})
		},
		mailmap.BlobResolverFunc(func(context.Context, string) (object.Object, bool, error) {
			return blobObj, true, nil
		}),
	)
	_, srcFailErr := mailmap.AssembleCompatibility(ctx, errCompat)
	var mmSrcErr *mailmap.SourceError
	if !errors.As(srcFailErr, &mmSrcErr) || !strings.Contains(mmSrcErr.Origin.Detail, "repo-mailmap.cfg") {
		t.Fatalf("AssembleCompatibility SourceError = %+v (err=%v), want Origin.Detail mentioning repo-mailmap.cfg", mmSrcErr, srcFailErr)
	}

	// Configured mailmap.file with nil openFile fails upfront with mailmap.ErrInvalidOptions (even on cancelled ctx) rather than silently skipping!
	missingOpenerOpts := mc.ApplyToCompatibility(
		mailmap.CompatibilityOptions{},
		nil,
		mailmap.BlobResolverFunc(func(context.Context, string) (object.Object, bool, error) {
			return blobObj, true, nil
		}),
	)
	if _, err := mailmap.AssembleCompatibility(cancelledCtx, missingOpenerOpts); !errors.Is(err, mailmap.ErrInvalidOptions) {
		t.Fatalf("AssembleCompatibility with configured mailmap.file and nil openFile = %v, want mailmap.ErrInvalidOptions", err)
	}

	// Explicit empty mailmap.blob and mailmap.file reset stale pre-populated options and suppress Bare HEAD:.mailmap default.
	emptyBothView := mustParseINIView(t, config.ScopeLocal, "bare.cfg", "[mailmap]\n\tblob =\n\tfile =\n")
	emptyBothCfg, err := repo.TranslateMailmapConfig(ctx, emptyBothView, config.PathContext{Home: opt.Of("/home/dev")})
	if err != nil {
		t.Fatalf("TranslateMailmapConfig(empty both): %v", err)
	}
	bareOpts := emptyBothCfg.ApplyToCompatibility(mailmap.CompatibilityOptions{
		Bare:       true,
		File:       compatOpts.File,
		FileOrigin: compatOpts.FileOrigin,
		BlobOrigin: compatOpts.BlobOrigin,
	}, nil, nil)
	if bareOpts.File != nil || bareOpts.FileOrigin != (mailmap.SourceOrigin{}) || bareOpts.BlobOrigin != (mailmap.SourceOrigin{}) {
		t.Fatalf("expected empty mailmap.file/blob to clear stale options: %+v", bareOpts)
	}
	bareMM, err := mailmap.AssembleCompatibility(ctx, bareOpts)
	if err != nil {
		t.Fatalf("AssembleCompatibility(bare with empty mailmap.blob): %v", err)
	}
	if got := bareMM.MapIdentity("Orig", "dev@example.test"); got.Name != "Orig" {
		t.Fatalf("expected unmapped identity, got %+v", got)
	}
}
