package lfsfs_test

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestStandaloneFactoryValidationResolutionAndOpen(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-standalone-file",
		"REQ-lfs-transfer-standalone-file-policy",
		"REQ-lfs-transfer-precedence",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	var nilRes lfsfs.StandaloneDirResolverFunc
	if dir, found, err := nilRes.ResolveStandaloneDir(ctx, "x", "x", false, nil); err != nil || found || dir != "" {
		t.Fatalf("nil StandaloneDirResolverFunc = (%q, %v, %v)", dir, found, err)
	}

	if _, _, err := lfsfs.NewStandaloneFactory(nil, lfsfs.DefaultOptions()).OpenStandaloneStore(ctx, lfs.StandaloneOpenRequest{}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("nil resolver = %v, want ErrInvalidOptions", err)
	}

	badOpts := lfsfs.DefaultOptions()
	badOpts.LockTimeout = -time.Second
	if _, _, err := lfsfs.NewStandaloneFactory(nilRes, badOpts).OpenStandaloneStore(canceledCtx, lfs.StandaloneOpenRequest{}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("negative LockTimeout = %v, want ErrInvalidOptions", err)
	}

	missFactory := lfsfs.NewStandaloneFactory(lfsfs.StandaloneDirResolverFunc(func(context.Context, string, string, bool, urlpolicy.Policy) (string, bool, error) {
		return "", false, nil
	}), lfsfs.DefaultOptions())
	if _, _, err := missFactory.OpenStandaloneStore(ctx, lfs.StandaloneOpenRequest{Target: "/missing", LocalPath: "/missing"}); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("not-found resolver = %v, want ErrEndpointUnavailable", err)
	}

	rootDir := filepath.Join(t.TempDir(), "lfs-hold")
	okFactory := lfsfs.NewStandaloneFactory(lfsfs.StandaloneDirResolverFunc(func(context.Context, string, string, bool, urlpolicy.Policy) (string, bool, error) {
		return rootDir, true, nil
	}), lfsfs.DefaultOptions())
	rw, closer, err := okFactory.OpenStandaloneStore(ctx, lfs.StandaloneOpenRequest{Target: rootDir, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("OpenStandaloneStore: %v", err)
	}
	putRes, pErr := rw.PutPayload(ctx, bytes.NewReader([]byte("lfsfs-standalone-factory")), lfs.DefaultPutPayloadOptions())
	_ = closer.Close()
	if pErr != nil {
		t.Fatalf("PutPayload: %v", pErr)
	}

	checkStore, err := lfsfs.Open(ctx, rootDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = checkStore.Close() }()
	has, err := checkStore.HasPayload(ctx, putRes.Pair)
	if err != nil || !has {
		t.Fatalf("HasPayload = (%v, %v), want (true, nil)", has, err)
	}
}
